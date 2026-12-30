package provision

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mistral-review/cli/internal/state"
)

// listServer is a configurable fake for GET /v1/workflows/deployments (the
// documented list endpoint). Everything else 404s, which the engine treats
// as "unverified".
type listServer struct {
	srv         *httptest.Server
	mu          sync.Mutex
	body        string
	status      int
	workspaceID string
}

func newListServer(t *testing.T) *listServer {
	t.Helper()
	ls := &listServer{status: 200, workspaceID: "ws-key"}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/workflows/deployments", func(w http.ResponseWriter, r *http.Request) {
		ls.mu.Lock()
		body, status := ls.body, ls.status
		ls.mu.Unlock()
		if status != 200 {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"error":"boom"}`)
			return
		}
		if body != "" {
			fmt.Fprint(w, body)
			return
		}
		fmt.Fprintf(w, `{"deployments": [], "next_cursor": null, "workspace_id": %q}`, ls.workspaceID)
	})
	ls.srv = httptest.NewServer(mux)
	t.Cleanup(ls.srv.Close)
	return ls
}

func (ls *listServer) set(body string, status int) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.body, ls.status = body, status
}

// useListServer points the harness Mistral client at the list server.
func (h *harness) useListServer(ls *listServer) {
	h.deps.Mistral.BaseURL = ls.srv.URL
	h.deps.Mistral.HTTP = ls.srv.Client()
}

// setContextJSON makes the harness runner answer `mistral context show
// --json` with the given output (empty = command fails, forcing the
// human-readable fallback).
func (h *harness) setContextJSON(out string) {
	r := h.deps.Runner.(*fakeRunner)
	if out == "" {
		delete(r.outputs, "mistral context show --json")
		return
	}
	r.outputs["mistral context show --json"] = out
}

// recordTarget writes a recorded target into the persisted state.
func (h *harness) recordTarget(t *testing.T, orgName, wsName, orgID, wsID string) {
	t.Helper()
	st, err := h.store.LoadOrNew()
	if err != nil {
		t.Fatal(err)
	}
	st.Config["answers"] = map[string]any{"organization": orgName, "workspace": wsName}
	st.OrganizationID = orgID
	st.WorkspaceID = wsID
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
}

func TestRevalidateTargetDegradedNameMatchIsSilent(t *testing.T) {
	h := newHarness(t)
	ls := newListServer(t)
	ls.set("", 404) // API unreachable for the list endpoint
	h.useListServer(ls)
	h.recordTarget(t, "My Org", "Default Workspace", "", "")
	engine := h.newEngine(t)

	if err := engine.revalidateTarget(context.Background(), "test"); err != nil {
		t.Fatalf("revalidate: %v", err)
	}
	if len(h.ui.confirmCalls) != 0 {
		t.Errorf("degraded name match must not prompt, got confirms: %v", h.ui.confirmCalls)
	}
	if !strings.Contains(h.ui.allOutput(), "display names") && !strings.Contains(h.ui.allOutput(), "match the recorded target") {
		t.Errorf("expected a verification-level note, got: %v", h.ui.shows)
	}
}

func TestRevalidateTargetRenamedWorkspaceMatchedByID(t *testing.T) {
	h := newHarness(t)
	ls := newListServer(t) // workspace_id ws-key
	h.useListServer(ls)
	h.setContextJSON(`{"organization": {"id": "org-1", "name": "My Org"}, "workspace": {"id": "ws-key", "name": "Renamed Workspace"}}`)
	h.recordTarget(t, "My Org", "Old Name", "org-1", "ws-key")
	engine := h.newEngine(t)

	if err := engine.revalidateTarget(context.Background(), "test"); err != nil {
		t.Fatalf("revalidate: %v", err)
	}
	if len(h.ui.confirmCalls) != 0 {
		t.Errorf("an ID-matched rename must not prompt, got: %v", h.ui.confirmCalls)
	}
	if !strings.Contains(h.ui.allOutput(), "renamed") {
		t.Errorf("expected a rename note, got: %v", h.ui.shows)
	}
	// The recorded display name follows the rename (same stable ID).
	a := engine.answers()
	if a.Workspace != "Renamed Workspace" {
		t.Errorf("answers workspace = %q, want the renamed display name", a.Workspace)
	}
}

func TestRevalidateTargetIDMismatchStopsAndResetsPreflight(t *testing.T) {
	h := newHarness(t)
	ls := newListServer(t)
	// The key matches the CURRENT CLI target (coherence holds), but the
	// RECORDED workspace id is different: the target changed since the
	// recording and must be re-confirmed explicitly.
	ls.workspaceID = "ws-OTHER"
	h.useListServer(ls)
	h.setContextJSON(`{"organization": {"id": "org-1", "name": "My Org"}, "workspace": {"id": "ws-OTHER", "name": "Other Workspace"}}`)
	h.recordTarget(t, "My Org", "Default Workspace", "org-1", "ws-key")
	// Mark preflight done, as a resumed run would have it.
	st, _ := h.store.Load()
	st.Steps[StepPreflight] = &state.StepRecord{Status: state.StatusDone}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	engine := h.newEngine(t)

	err := engine.revalidateTarget(context.Background(), "test")
	if err == nil || !strings.Contains(err.Error(), "target changed") {
		t.Fatalf("expected a target-changed stop, got %v", err)
	}
	if len(h.ui.confirmCalls) != 0 {
		t.Errorf("a detected change must stop with an error, not a silent prompt: %v", h.ui.confirmCalls)
	}
	// The preflight step is reset so the rerun re-asks the confirmation.
	st2, _ := h.store.Load()
	if st2.Steps[StepPreflight].Status != state.StatusPending {
		t.Errorf("preflight status = %q, want pending after a detected change", st2.Steps[StepPreflight].Status)
	}
}

func TestRevalidateTargetNameMismatchWithoutIDsStops(t *testing.T) {
	// Issue #11 degraded mode: the workspace was renamed (or the context
	// switched) and no stable IDs are available to disambiguate — the run
	// must stop for explicit re-confirmation, never deploy to the stale name.
	h := newHarness(t)
	ls := newListServer(t)
	ls.set("", 404)
	h.useListServer(ls)
	h.setContextJSON("") // force the human-readable fallback
	h.deps.Runner.(*fakeRunner).outputs["mistral context show"] = "-  Organization: My Org | Workspace: Renamed Workspace\n"
	h.recordTarget(t, "My Org", "Default Workspace", "", "")
	engine := h.newEngine(t)

	err := engine.revalidateTarget(context.Background(), "test")
	if err == nil || !strings.Contains(err.Error(), "target changed") {
		t.Fatalf("expected a target-changed stop, got %v", err)
	}
}

func TestRevalidateTargetKeyRejectedIsConcrete(t *testing.T) {
	h := newHarness(t)
	ls := newListServer(t)
	ls.set("", 401)
	h.useListServer(ls)
	h.recordTarget(t, "My Org", "Default Workspace", "", "")
	engine := h.newEngine(t)

	err := engine.revalidateTarget(context.Background(), "test")
	if err == nil || !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
		t.Fatalf("expected a concrete key error, got %v", err)
	}
}

func TestRevalidateTargetKeyWorkspaceChangedStops(t *testing.T) {
	// The recorded target still matches the CLI session, but MISTRAL_API_KEY
	// now belongs to a different workspace: every API call would act in the
	// wrong workspace.
	h := newHarness(t)
	ls := newListServer(t) // workspace_id ws-key
	ls.workspaceID = "ws-NEW-KEY"
	h.useListServer(ls)
	h.setContextJSON(`{"organization": {"id": "org-1", "name": "My Org"}, "workspace": {"id": "ws-key", "name": "Default Workspace"}}`)
	h.recordTarget(t, "My Org", "Default Workspace", "org-1", "ws-key")
	engine := h.newEngine(t)

	err := engine.revalidateTarget(context.Background(), "test")
	if err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("expected a coherence mismatch stop, got %v", err)
	}
}

func TestRevalidateTargetMigratesNameOnlyState(t *testing.T) {
	// Legacy v0.1.0 state: names only, no stable IDs. Meeting live IDs that
	// match must persist them WITHOUT touching completed steps.
	h := newHarness(t)
	ls := newListServer(t) // workspace_id ws-key
	h.useListServer(ls)
	h.setContextJSON(`{"organization": {"id": "org-1", "name": "My Org"}, "workspace": {"id": "ws-key", "name": "Default Workspace"}}`)
	h.recordTarget(t, "My Org", "Default Workspace", "", "")
	st, _ := h.store.Load()
	st.Steps[StepRelease] = &state.StepRecord{Status: state.StatusDone}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	engine := h.newEngine(t)

	if err := engine.revalidateTarget(context.Background(), "test"); err != nil {
		t.Fatalf("revalidate: %v", err)
	}
	st2, _ := h.store.Load()
	if st2.WorkspaceID != "ws-key" || st2.OrganizationID != "org-1" {
		t.Errorf("migration did not persist the stable IDs: %+v", st2)
	}
	if st2.Steps[StepRelease].Status != state.StatusDone {
		t.Errorf("migration must preserve completed steps: %+v", st2.Steps[StepRelease])
	}
	if !strings.Contains(h.ui.allOutput(), "migrated") {
		t.Errorf("expected a migration note, got: %v", h.ui.shows)
	}
}

func TestStepPreflightDegradedAddsNoPrompt(t *testing.T) {
	// The degraded path (list API 404, human-readable context) must ask
	// EXACTLY the one historical target confirmation — no new prompts.
	h := newHarness(t)
	ls := newListServer(t)
	ls.set("", 404)
	h.useListServer(ls)
	engine := h.newEngine(t)

	if err := engine.stepPreflight(context.Background()); err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if len(h.ui.confirmCalls) != 1 {
		t.Errorf("confirm calls = %d, want exactly 1 (the target confirmation): %v", len(h.ui.confirmCalls), h.ui.confirmCalls)
	}
	if !strings.Contains(h.ui.confirmCalls[0], "Confirm the deployment target") {
		t.Errorf("unexpected confirm: %q", h.ui.confirmCalls[0])
	}
	st, _ := h.store.Load()
	if st.WorkspaceID != "" {
		t.Errorf("degraded preflight must not record an unconfirmed WorkspaceID: %q", st.WorkspaceID)
	}
}

func TestStepPreflightRecordsConfirmedIDs(t *testing.T) {
	h := newHarness(t)
	ls := newListServer(t) // workspace_id ws-key
	h.useListServer(ls)
	h.setContextJSON(`{"organization": {"id": "org-1", "name": "My Org"}, "workspace": {"id": "ws-key", "name": "Default Workspace"}}`)
	engine := h.newEngine(t)

	if err := engine.stepPreflight(context.Background()); err != nil {
		t.Fatalf("preflight: %v", err)
	}
	st, _ := h.store.Load()
	if st.WorkspaceID != "ws-key" {
		t.Errorf("WorkspaceID = %q, want the confirmed key workspace ws-key", st.WorkspaceID)
	}
	if st.OrganizationID != "org-1" {
		t.Errorf("OrganizationID = %q", st.OrganizationID)
	}
	if !strings.Contains(h.ui.allOutput(), "coherence verified") {
		t.Errorf("expected a coherence note, got: %v", h.ui.shows)
	}
}

func TestStepPreflightCoherenceMismatchStopsBeforeConfirm(t *testing.T) {
	// CLI session targets ws-A, the API key belongs to ws-B: stop BEFORE the
	// target confirmation and before any resource creation (issue #8/#11).
	h := newHarness(t)
	ls := newListServer(t)
	ls.workspaceID = "ws-B"
	h.useListServer(ls)
	h.setContextJSON(`{"organization": {"id": "org-1", "name": "My Org"}, "workspace": {"id": "ws-A", "name": "Default Workspace"}}`)
	engine := h.newEngine(t)

	err := engine.stepPreflight(context.Background())
	if err == nil || !strings.Contains(err.Error(), "target mismatch") {
		t.Fatalf("expected a coherence mismatch, got %v", err)
	}
	if len(h.ui.confirmCalls) != 0 {
		t.Errorf("no confirmation may happen on a verified mismatch: %v", h.ui.confirmCalls)
	}
	if len(h.fs.deployCalls) != 0 || h.fs.count("github.conversions") != 0 {
		t.Error("no remote resource may be created on a coherence mismatch")
	}
}

func TestConfirmPostDeployWorkspaceRecordsConfirmedID(t *testing.T) {
	h := newHarness(t)
	ls := newListServer(t) // workspace_id ws-key
	h.useListServer(ls)
	engine := h.newEngine(t)

	// The deploy block says the worker went to ws-key, and the key acts in
	// ws-key: the common workspace is confirmed for the secrets step (#12).
	if err := engine.confirmPostDeployWorkspace(context.Background(), "ws-key", "org-1"); err != nil {
		t.Fatalf("confirmPostDeployWorkspace: %v", err)
	}
	if engine.st.WorkspaceID != "ws-key" {
		t.Errorf("WorkspaceID = %q, want ws-key", engine.st.WorkspaceID)
	}
	if engine.st.Resources.DeploymentWorkspaceID != "ws-key" {
		t.Errorf("DeploymentWorkspaceID = %q", engine.st.Resources.DeploymentWorkspaceID)
	}
}

func TestConfirmPostDeployWorkspaceMismatchStops(t *testing.T) {
	h := newHarness(t)
	ls := newListServer(t) // key acts in ws-key
	h.useListServer(ls)
	engine := h.newEngine(t)

	// The worker deployed into a DIFFERENT workspace than the key acts in:
	// the following API steps would target the wrong workspace.
	err := engine.confirmPostDeployWorkspace(context.Background(), "ws-ELSEWHERE", "org-1")
	if err == nil || !strings.Contains(err.Error(), "different workspace") {
		t.Fatalf("expected a post-deploy mismatch stop, got %v", err)
	}
	if engine.st.WorkspaceID != "" {
		t.Errorf("WorkspaceID must stay unconfirmed on a mismatch: %q", engine.st.WorkspaceID)
	}
}

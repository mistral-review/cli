package provision

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/mistralapi"
)

// ---------------------------------------------------------------------------
// Pure reconciliation logic
// ---------------------------------------------------------------------------

func snapOf(ok bool, workspaceID string, deps ...mistralapi.DeploymentSummary) deploymentSnapshot {
	s := deploymentSnapshot{ok: ok, workspaceID: workspaceID, byID: map[string]mistralapi.DeploymentSummary{}, byName: map[string][]mistralapi.DeploymentSummary{}}
	for _, d := range deps {
		s.list = append(s.list, d)
		if d.ID != "" {
			s.byID[d.ID] = d
		}
		if d.Name != "" {
			s.byName[d.Name] = append(s.byName[d.Name], d)
		}
	}
	return s
}

func TestReconcileCreatedByNameDiff(t *testing.T) {
	before := snapOf(true, "ws", mistralapi.DeploymentSummary{ID: "d1", Name: "other"})
	after := snapOf(true, "ws",
		mistralapi.DeploymentSummary{ID: "d1", Name: "other"},
		mistralapi.DeploymentSummary{ID: "d2", Name: "mistral-review-worker"})
	ident := reconcileDeployedDeployment(before, after, "mistral-review-worker", "", "")
	if !ident.ok || ident.id != "d2" || ident.origin != "created" {
		t.Errorf("ident = %+v", ident)
	}
}

func TestReconcileUpdatedExistingName(t *testing.T) {
	before := snapOf(true, "ws", mistralapi.DeploymentSummary{ID: "d1", Name: "mistral-review-worker"})
	after := snapOf(true, "ws", mistralapi.DeploymentSummary{ID: "d1", Name: "mistral-review-worker"})
	ident := reconcileDeployedDeployment(before, after, "mistral-review-worker", "", "")
	if !ident.ok || ident.origin != "updated" {
		t.Errorf("ident = %+v, want updated", ident)
	}
}

func TestReconcileByRecordedIDAdoptsCurrentName(t *testing.T) {
	// The deployment was RENAMED: the stable ID matches, the name changed.
	before := snapOf(true, "ws", mistralapi.DeploymentSummary{ID: "d1", Name: "old-name"})
	after := snapOf(true, "ws", mistralapi.DeploymentSummary{ID: "d1", Name: "new-name"})
	ident := reconcileDeployedDeployment(before, after, "", "old-name", "d1")
	if !ident.ok || ident.name != "new-name" || ident.id != "d1" {
		t.Errorf("ident = %+v", ident)
	}
}

func TestReconcileRecordedIDGoneIsAmbiguousNotRetargeted(t *testing.T) {
	// The recorded deployment vanished: never silently re-target a name.
	before := snapOf(true, "ws", mistralapi.DeploymentSummary{ID: "d1", Name: "worker"})
	after := snapOf(true, "ws", mistralapi.DeploymentSummary{ID: "d9", Name: "worker"})
	ident := reconcileDeployedDeployment(before, after, "worker", "worker", "d1")
	if ident.ok {
		t.Errorf("a gone recorded ID must not reconcile silently: %+v", ident)
	}
	if len(ident.ambiguous) == 0 {
		t.Errorf("expected verified candidates, got none")
	}
}

func TestReconcileDuplicateNamesAreAmbiguous(t *testing.T) {
	after := snapOf(true, "ws",
		mistralapi.DeploymentSummary{ID: "d1", Name: "worker"},
		mistralapi.DeploymentSummary{ID: "d2", Name: "worker"})
	ident := reconcileDeployedDeployment(snapOf(true, "ws"), after, "worker", "", "")
	if ident.ok {
		t.Errorf("duplicate names must be ambiguous: %+v", ident)
	}
	if len(ident.ambiguous) != 2 {
		t.Errorf("ambiguous candidates = %d, want 2", len(ident.ambiguous))
	}
}

func TestReconcileNoNameSingleNewDeploymentIsCandidateNotAdopted(t *testing.T) {
	// No parsed name: exactly one new deployment appeared during our deploy.
	// It is surfaced as a verified candidate for explicit confirmation —
	// never adopted solely because it is new.
	before := snapOf(true, "ws", mistralapi.DeploymentSummary{ID: "d1", Name: "other"})
	after := snapOf(true, "ws",
		mistralapi.DeploymentSummary{ID: "d1", Name: "other"},
		mistralapi.DeploymentSummary{ID: "d2", Name: "fresh"})
	ident := reconcileDeployedDeployment(before, after, "", "", "")
	if ident.ok {
		t.Errorf("a new deployment must not be auto-adopted without a name: %+v", ident)
	}
	if len(ident.ambiguous) != 1 || ident.ambiguous[0].ID != "d2" {
		t.Errorf("ambiguous = %+v", ident.ambiguous)
	}
}

func TestReconcileUnavailableAfterSnapshot(t *testing.T) {
	ident := reconcileDeployedDeployment(snapOf(false, ""), snapOf(false, ""), "worker", "", "")
	if ident.ok || len(ident.ambiguous) > 0 {
		t.Errorf("an unavailable snapshot must yield the zero identity (legacy fallback): %+v", ident)
	}
}

func TestReconcileNameNotVisibleFallsBack(t *testing.T) {
	after := snapOf(true, "ws", mistralapi.DeploymentSummary{ID: "d1", Name: "other"})
	ident := reconcileDeployedDeployment(snapOf(true, "ws"), after, "missing", "", "")
	if ident.ok || len(ident.ambiguous) > 0 {
		t.Errorf("a name absent from the list must fall back, got %+v", ident)
	}
}

func TestSnapshotUnavailableWithoutKey(t *testing.T) {
	h := newHarness(t)
	h.deps.Mistral.APIKey = ""
	engine := h.newEngine(t)
	if snap := engine.snapshotDeployments(context.Background()); snap.ok {
		t.Error("snapshot must be unavailable without an API key")
	}
}

func TestExpectedDeployNamesDeduplicates(t *testing.T) {
	names := expectedDeployNames(nil, "rec", "")
	if len(names) != 1 || names[0] != "rec" {
		t.Errorf("names = %v", names)
	}
	names = expectedDeployNames(nil, "rec", "rec")
	if len(names) != 1 {
		t.Errorf("duplicate names must be deduplicated: %v", names)
	}
}

// ---------------------------------------------------------------------------
// Engine-level: automatic identity discovery removes the routine prompts
// ---------------------------------------------------------------------------

// proxyListServer serves the deployments list itself and reverse-proxies
// every other Mistral path to the harness fake server, so a full setup can
// run with a working list endpoint.
type proxyListServer struct {
	*listServer
	deployed *bool
}

func newProxyListServer(t *testing.T, h *harness, listBody func() string) *proxyListServer {
	t.Helper()
	ls := &listServer{status: 200, workspaceID: "ws-1"}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/workflows/deployments", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, listBody())
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Reverse-proxy everything else to the harness fake Mistral server.
		req, err := http.NewRequest(r.Method, h.fs.mistralSrv.URL+r.URL.String(), r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		resp, err := h.fs.mistralSrv.Client().Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
	ls.srv = httptest.NewServer(mux)
	t.Cleanup(ls.srv.Close)
	return &proxyListServer{listServer: ls}
}

func TestStepDeployAutomaticIdentityRemovesRoutinePrompts(t *testing.T) {
	// Issue #13 acceptance: with a working deployments API, the routine
	// "paste the name" and "created or pre-existing?" prompts disappear and
	// the identity (name, stable ID, origin) is recorded automatically.
	h := newHarness(t)
	deployed := false
	pls := newProxyListServer(t, h, func() string {
		if deployed {
			return `{"deployments": [{"id": "dep-1", "name": "mistral-review-worker", "created_at": "2026-01-01T00:00:00Z", "is_active": true, "worker_count": 1, "active_worker_count": 1, "managed": {"service_id": "svc-1", "name": "mistral-review-worker", "spec": {"type": "workflows_worker"}, "status": {"phase": "active"}, "stopped": false}}], "next_cursor": null, "workspace_id": "ws-1"}`
		}
		return `{"deployments": [], "next_cursor": null, "workspace_id": "ws-1"}`
	})
	h.useListServer(pls.listServer)

	originalDeploy := h.deps.Deploy
	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		name, err := originalDeploy(ctx, workDir, org, workspace, fromDisk, log)
		deployed = true
		return name, err
	}

	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}

	for _, c := range h.ui.confirmCalls {
		if strings.Contains(c, "Did this deploy CREATE") {
			t.Errorf("the routine created/pre-existing prompt must be gone when the API verifies the origin: %q", c)
		}
	}
	for _, q := range h.ui.askCalls {
		if strings.Contains(q, "Paste the real deployment name") {
			t.Errorf("the routine paste-name prompt must be gone when the API verifies the identity: %q", q)
		}
	}
	st, _ := h.store.Load()
	if st.Resources.DeploymentName != "mistral-review-worker" || st.Resources.DeploymentID != "dep-1" {
		t.Errorf("identity not recorded automatically: %+v", st.Resources)
	}
	if st.Resources.DeploymentPreexisting {
		t.Errorf("a deployment absent before the deploy must be recorded as created")
	}
	// The deploy block (ws-1) matches the key workspace (ws-1): the confirmed
	// workspace ID is recorded for the secrets agent (issue #12 contract).
	if st.WorkspaceID != "ws-1" {
		t.Errorf("WorkspaceID = %q, want the confirmed ws-1", st.WorkspaceID)
	}
	if !strings.Contains(h.ui.allOutput(), "verified via the API") {
		t.Errorf("expected an automatic-identity note, got: %v", h.ui.shows)
	}
}

func TestStepDeploySameNamePreexistingRequiresConfirmation(t *testing.T) {
	// A same-name deployment that already exists must be surfaced as a
	// verified candidate BEFORE deploying over it — never overwritten
	// blindly (issue #13).
	h := newHarness(t)
	pls := newProxyListServer(t, h, func() string {
		return `{"deployments": [{"id": "dep-9", "name": "mistral-review-worker", "created_at": "2025-06-01T00:00:00Z", "is_active": true, "worker_count": 1, "active_worker_count": 1, "managed": {"service_id": "svc-1", "name": "mistral-review-worker", "spec": {"type": "workflows_worker"}, "status": {"phase": "active"}, "stopped": false}}], "next_cursor": null, "workspace_id": "ws-1"}`
	})
	h.useListServer(pls.listServer)
	h.ui.confirmAnswers["Deploy onto the existing deployment"] = false

	engine := h.newEngine(t)
	err := h.runSetup(t, engine)
	if err == nil || !strings.Contains(err.Error(), "stopped to avoid overwriting") {
		t.Fatalf("expected an overwrite-protection stop, got %v", err)
	}
	if len(h.fs.deployCalls) != 0 {
		t.Errorf("no deploy may happen after refusing the same-name candidate: %v", h.fs.deployCalls)
	}
	found := false
	for _, c := range h.ui.confirmCalls {
		if strings.Contains(c, "Deploy onto the existing deployment") {
			found = true
		}
	}
	if !found {
		t.Errorf("the verified-candidate confirmation must be shown: %v", h.ui.confirmCalls)
	}
}

func TestStepDeploySameNamePreexistingConfirmedRecordsOrigin(t *testing.T) {
	h := newHarness(t)
	h.fs.deploymentID = "dep-9"
	pls := newProxyListServer(t, h, func() string {
		return `{"deployments": [{"id": "dep-9", "name": "mistral-review-worker", "created_at": "2025-06-01T00:00:00Z", "is_active": true, "worker_count": 1, "active_worker_count": 1, "managed": {"service_id": "svc-1", "name": "mistral-review-worker", "spec": {"type": "workflows_worker"}, "status": {"phase": "active"}, "stopped": false}}], "next_cursor": null, "workspace_id": "ws-1"}`
	})
	h.useListServer(pls.listServer)
	// defaultConfirm=true answers yes to the same-name candidate gate.

	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	st, _ := h.store.Load()
	if !st.Resources.DeploymentPreexisting {
		t.Errorf("a deployment that existed before the deploy must be recorded as pre-existing")
	}
	if st.Resources.DeploymentID != "dep-9" {
		t.Errorf("DeploymentID = %q, want dep-9", st.Resources.DeploymentID)
	}
	// The origin was determined automatically: no routine created-confirm.
	for _, c := range h.ui.confirmCalls {
		if strings.Contains(c, "Did this deploy CREATE") {
			t.Errorf("the routine created/pre-existing prompt must not appear: %q", c)
		}
	}
}

func TestStepDeployAmbiguousResumeReconcilesInsteadOfRedeploying(t *testing.T) {
	// Issue #11: after an ambiguous deploy attempt, the resume must
	// reconcile against the live list and reuse the verified deployment
	// instead of blindly retrying a billable deploy.
	h := newHarness(t)
	deployed := false
	pls := newProxyListServer(t, h, func() string {
		if deployed {
			return `{"deployments": [{"id": "dep-1", "name": "mistral-review-worker", "is_active": true, "worker_count": 1, "active_worker_count": 1, "managed": {"service_id": "svc-1", "name": "mistral-review-worker", "spec": {"type": "workflows_worker"}, "status": {"phase": "active"}, "stopped": false}}], "next_cursor": null, "workspace_id": "ws-1"}`
		}
		return `{"deployments": [], "next_cursor": null, "workspace_id": "ws-1"}`
	})
	h.useListServer(pls.listServer)

	// First attempt: the deploy call fails AFTER the remote call was marked
	// (the deployment may exist remotely — ambiguous).
	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		deployed = true
		return "", fmt.Errorf("deploy: connection lost after upload")
	}
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err == nil {
		t.Fatal("expected the first deploy attempt to fail")
	}
	firstCalls := len(h.fs.deployCalls)

	// Resume: the list now shows the deployment the failed attempt created.
	// The guard must offer reuse; the default confirm answers yes.
	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		return "mistral-review-worker", nil
	}
	engine2 := h.newEngine(t)
	if err := h.runSetup(t, engine2); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(h.fs.deployCalls) != firstCalls {
		t.Errorf("the resume must not redeploy blindly: deploy calls %d -> %d", firstCalls, len(h.fs.deployCalls))
	}
	st, _ := h.store.Load()
	if st.Resources.DeploymentName != "mistral-review-worker" || st.Resources.DeploymentID != "dep-1" {
		t.Errorf("reused deployment not recorded: %+v", st.Resources)
	}
	if st.Resources.DeploymentWorkspaceID != "ws-1" {
		t.Errorf("reused deployment workspace = %q, want verified list workspace ws-1", st.Resources.DeploymentWorkspaceID)
	}
	if !st.Resources.DeploymentPreexisting {
		t.Errorf("a reused deployment must be recorded as pre-existing")
	}
	found := false
	for _, c := range h.ui.confirmCalls {
		if strings.Contains(c, "Reuse this existing deployment") {
			found = true
		}
	}
	if !found {
		t.Errorf("the reuse confirmation must be shown on an ambiguous resume: %v", h.ui.confirmCalls)
	}
}

func TestPickVerifiedCandidate(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	candidates := []mistralapi.DeploymentSummary{
		{ID: "d1", Name: "worker"},
		{ID: "d2", Name: "worker"},
	}
	h.ui.askAnswers["exact deployment ID"] = "d2"
	d, chosen, err := engine.pickVerifiedCandidate(context.Background(), candidates)
	if err != nil || !chosen || d.ID != "d2" {
		t.Errorf("pick = %+v, %v, %v", d, chosen, err)
	}

	h.ui.askAnswers["exact deployment ID"] = ""
	if _, chosen, err := engine.pickVerifiedCandidate(context.Background(), candidates); err != nil || chosen {
		t.Errorf("empty answer must decline: chosen=%v err=%v", chosen, err)
	}

	h.ui.askAnswers["exact deployment ID"] = "bogus"
	if _, _, err := engine.pickVerifiedCandidate(context.Background(), candidates); err == nil {
		t.Error("an ID outside the verified candidates must be refused")
	}
}

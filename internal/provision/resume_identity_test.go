package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/state"
)

func useNameOnlyRecoveryCLI(h *secretsHarness) {
	r := goodFakeRunner()
	r.outputs["mistral context show --json"] = `{"organization":"my-org","workspace":"my-workspace"}`
	h.deps.Runner = r
}

// newLegacyResumeEngine builds the exact resumed shape from the report:
// preflight through deploy are done, secrets is waiting_manual, and all stable
// IDs are absent while display names and local credentials remain available.
func newLegacyResumeEngine(t *testing.T) (*secretsHarness, *Engine, *int) {
	t.Helper()
	h := newSecretsHarness(t, true)
	useNameOnlyRecoveryCLI(h)
	eng := h.newEngine(t, defaultSecretsAnswers())
	st := eng.State()
	clearStableIdentity(t, h, eng)
	st.OrganizationID = ""
	st.Resources.DeploymentBlock = json.RawMessage(`{"organizationId":"org-1","workspaceId":"ws-1","workflow":"mistral-review-worker"}`)
	for _, id := range SetupSteps {
		status := state.StatusDone
		if id == StepSecrets {
			status = state.StatusWaitingManual
		}
		st.Steps[id] = &state.StepRecord{Status: status, Attempts: 1, UpdatedAt: time.Now()}
	}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	deployCalls := 0
	h.deps.Deploy = func(ctx context.Context, workDir, organization, workspace string, fromDisk bool, log io.Writer) (string, error) {
		deployCalls++
		return "", nil
	}
	resumed, err := New(h.deps)
	if err != nil {
		t.Fatalf("load legacy engine: %v", err)
	}
	return h, resumed, &deployCalls
}

func assertNoRecoveryMutations(t *testing.T, h *secretsHarness) {
	t.Helper()
	assertNoSecretMutations(t, h)
	if len(h.ui.manuals) != 0 {
		t.Errorf("uncertain recovery used the manual fallback: %v", h.ui.manuals)
	}
}

func TestLegacyWaitingManualResumeRecoversAndProvisionsWithoutRerunningSteps(t *testing.T) {
	h, eng, deployCalls := newLegacyResumeEngine(t)
	h.fs.beforePut = func(name string) {
		st, err := h.store.Load()
		if err != nil {
			t.Errorf("read state before PUT %s: %v", name, err)
			return
		}
		if st.WorkspaceID != testWorkspaceID || st.Resources.DeploymentID != testDeploymentID || st.Resources.DeploymentWorkspaceID != testWorkspaceID {
			t.Errorf("PUT %s arrived before recovered identity was persisted: %+v", name, st)
		}
	}
	if err := eng.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0"}); err != nil {
		t.Fatalf("legacy resume: %v", err)
	}
	if *deployCalls != 0 {
		t.Fatalf("resume redeployed the worker %d times", *deployCalls)
	}
	if got := len(h.fs.puts()); got != len(expectedSecretNames) {
		t.Fatalf("automatic PUTs = %d, want %d", got, len(expectedSecretNames))
	}
	if got := len(h.fs.patches()); got != 1 {
		t.Fatalf("automatic binding PATCHes = %d, want 1", got)
	}
	if len(h.ui.manuals) != 0 {
		t.Fatalf("legacy resume used manual Studio instructions: %v", h.ui.manuals)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.WorkspaceID != testWorkspaceID || st.Resources.DeploymentID != testDeploymentID || st.Resources.DeploymentWorkspaceID != testWorkspaceID {
		t.Errorf("stable identity was not migrated: %+v", st)
	}
	if !st.Resources.DeploymentPreexisting {
		t.Error("recovered existing deployment was not preserved as pre-existing")
	}
	for _, id := range []string{StepPreflight, StepConfig, StepRelease, StepGitHubApp, StepDeploy} {
		if st.Steps[id].Status != state.StatusDone {
			t.Errorf("completed step %s changed to %s", id, st.Steps[id].Status)
		}
	}
	if st.Steps[StepSecrets].Status != state.StatusDone {
		t.Errorf("secrets status = %s, want done", st.Steps[StepSecrets].Status)
	}
	if strings.Contains(h.ui.allOutput(), "already completed — skipping") {
		t.Error("engine emitted duplicate per-step skip prose")
	}
	h.assertNoSecretLeaks(t, testSecretsPEM, testSecretsAPIKey, "wh-secret", "cs-secret")
}

func TestLegacyResumeDeclinePersistsNothingAndSendsNoMutation(t *testing.T) {
	h, eng, deployCalls := newLegacyResumeEngine(t)
	h.ui.confirmAnswers["Confirm the deployment target"] = false
	err := eng.runStep(context.Background(), StepSecrets, eng.stepSecrets)
	if err == nil || !strings.Contains(err.Error(), "recovered target refused") {
		t.Fatalf("expected recovered-target refusal, got %v", err)
	}
	assertNoRecoveryMutations(t, h)
	if *deployCalls != 0 {
		t.Error("declined recovery redeployed")
	}
	st, loadErr := h.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if st.WorkspaceID != "" || st.Resources.DeploymentID != "" || st.Resources.DeploymentWorkspaceID != "" {
		t.Errorf("declined recovery persisted an identity: %+v", st)
	}
	if st.Steps[StepSecrets].Status == state.StatusDone {
		t.Error("declined recovery marked secrets done")
	}
}

func TestLegacyResumeRejectsSavedIDAndCLIMismatches(t *testing.T) {
	t.Run("saved deployment ID", func(t *testing.T) {
		h, eng, _ := newLegacyResumeEngine(t)
		st := eng.State()
		st.Resources.DeploymentID = "dep-not-in-live-list"
		if err := h.store.Save(st); err != nil {
			t.Fatal(err)
		}
		eng2, err := New(h.deps)
		if err != nil {
			t.Fatal(err)
		}
		err = eng2.runStep(context.Background(), StepSecrets, eng2.stepSecrets)
		if err == nil || !strings.Contains(err.Error(), "absent") {
			t.Fatalf("expected saved-ID refusal, got %v", err)
		}
		assertNoRecoveryMutations(t, h)
	})
	t.Run("CLI workspace", func(t *testing.T) {
		h, eng, _ := newLegacyResumeEngine(t)
		r := h.deps.Runner.(*fakeRunner)
		r.outputs["mistral context show --json"] = `{"organization":{"id":"org-1","name":"my-org"},"workspace":{"id":"ws-other","name":"my-workspace"}}`
		err := eng.runStep(context.Background(), StepSecrets, eng.stepSecrets)
		if err == nil || !strings.Contains(err.Error(), "CLI context targets workspace") {
			t.Fatalf("expected CLI/key mismatch refusal, got %v", err)
		}
		assertNoRecoveryMutations(t, h)
	})
	t.Run("saved workspace", func(t *testing.T) {
		h, eng, _ := newLegacyResumeEngine(t)
		st := eng.State()
		st.WorkspaceID = "ws-saved-other"
		if err := h.store.Save(st); err != nil {
			t.Fatal(err)
		}
		eng2, err := New(h.deps)
		if err != nil {
			t.Fatal(err)
		}
		err = eng2.runStep(context.Background(), StepSecrets, eng2.stepSecrets)
		if err == nil || !strings.Contains(err.Error(), "does not match the API key workspace") {
			t.Fatalf("expected saved-workspace refusal, got %v", err)
		}
		assertNoRecoveryMutations(t, h)
	})
	t.Run("CLI unavailable with confirmed IDs", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		useNameOnlyRecoveryCLI(h)
		eng := h.newEngine(t, defaultSecretsAnswers())
		r := h.deps.Runner.(*fakeRunner)
		delete(r.outputs, "mistral context show --json")
		delete(r.outputs, "mistral context show")
		err := eng.runStep(context.Background(), StepSecrets, eng.stepSecrets)
		if err == nil || !strings.Contains(err.Error(), "cannot validate the Mistral CLI context") {
			t.Fatalf("expected CLI-context refusal, got %v", err)
		}
		assertNoRecoveryMutations(t, h)
	})
}

func TestLegacyResumeRefusesDuplicateNameCollision(t *testing.T) {
	h, eng, _ := newLegacyResumeEngine(t)
	h.fs.mu.Lock()
	first := h.fs.deploymentViewLocked()
	second := h.fs.deploymentViewLocked()
	first["id"] = "dep-collision-a"
	second["id"] = "dep-collision-b"
	body, _ := json.Marshal(map[string]any{
		"deployments": []any{first, second}, "next_cursor": nil, "workspace_id": testWorkspaceID,
	})
	h.fs.listBody = string(body)
	h.fs.mu.Unlock()
	err := eng.runStep(context.Background(), StepSecrets, eng.stepSecrets)
	if err == nil || !strings.Contains(err.Error(), "several deployments match") {
		t.Fatalf("expected duplicate-name refusal, got %v", err)
	}
	assertNoRecoveryMutations(t, h)
}

func TestLegacyResumeFollowsPaginationBeforeRecovery(t *testing.T) {
	h, eng, _ := newLegacyResumeEngine(t)
	h.fs.mu.Lock()
	target := h.fs.deploymentViewLocked()
	h.fs.mu.Unlock()
	firstPage, _ := json.Marshal(map[string]any{"deployments": []any{}, "next_cursor": "page-2", "workspace_id": testWorkspaceID})
	secondPage, _ := json.Marshal(map[string]any{"deployments": []any{target}, "next_cursor": nil, "workspace_id": testWorkspaceID})
	h.fs.beforeList = func(call int) {
		h.fs.mu.Lock()
		defer h.fs.mu.Unlock()
		if call == 1 {
			h.fs.listBody = string(firstPage)
		} else {
			h.fs.listBody = string(secondPage)
		}
	}
	if err := eng.runStep(context.Background(), StepSecrets, eng.stepSecrets); err != nil {
		t.Fatalf("paginated recovery: %v", err)
	}
	if h.fs.lists() < 2 {
		t.Fatalf("recovery made %d list calls, want at least 2", h.fs.lists())
	}
	if len(h.fs.puts()) != len(expectedSecretNames) || len(h.fs.patches()) != 1 {
		t.Errorf("paginated recovery mutations = %d PUTs/%d PATCHes", len(h.fs.puts()), len(h.fs.patches()))
	}
}

func TestFreshInstallWithMissingIDsRecoversFromConfiguredName(t *testing.T) {
	h := newSecretsHarness(t, true)
	useNameOnlyRecoveryCLI(h)
	eng := h.newEngine(t, defaultSecretsAnswers())
	st := eng.State()
	clearStableIdentity(t, h, eng)
	st.Resources.DeploymentBlock = nil
	st.Resources.WorkDir = ""
	st.Steps = map[string]*state.StepRecord{}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	eng2, err := New(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng2.runStep(context.Background(), StepSecrets, eng2.stepSecrets); err != nil {
		t.Fatalf("fresh missing-ID recovery: %v", err)
	}
	if len(h.fs.puts()) != len(expectedSecretNames) || len(h.fs.patches()) != 1 {
		t.Errorf("fresh recovery mutations = %d PUTs/%d PATCHes", len(h.fs.puts()), len(h.fs.patches()))
	}
}

func TestLegacyResumeRefusesInactiveRegisteredWorker(t *testing.T) {
	h, eng, _ := newLegacyResumeEngine(t)
	h.fs.deploymentActive = false
	h.fs.deploymentWorkerCount = 1
	h.fs.deploymentActiveWorkerCount = 0
	h.fs.deploymentPhase = "inactive"
	err := eng.runStep(context.Background(), StepSecrets, eng.stepSecrets)
	if err == nil || !strings.Contains(err.Error(), "inactive registered worker") {
		t.Fatalf("expected inactive-worker refusal, got %v", err)
	}
	assertNoRecoveryMutations(t, h)
	if strings.Contains(h.ui.allOutput(), "complete binding list was verified") {
		t.Error("inactive worker was reported as successfully provisioned")
	}
}

func TestInitialNullManagedSecretsRefusesBlindReplaceAndBlocksUnverifiedContinuation(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.initialNullSecrets = true
	h.fs.deploymentActive = false
	h.fs.deploymentWorkerCount = 0
	h.fs.deploymentActiveWorkerCount = 0
	h.fs.deploymentPhase = "provisioning"
	eng := h.newEngine(t, defaultSecretsAnswers())
	err := h.runSecretsStep(t, eng)
	if err == nil || !strings.Contains(err.Error(), "binding") || !strings.Contains(err.Error(), "rerun") {
		t.Fatalf("unreadable initial null bindings did not produce an actionable refusal: %v", err)
	}
	if len(h.fs.puts()) != len(expectedSecretNames) || len(h.fs.patches()) != 0 {
		t.Fatalf("initial null mutations = %d PUTs/%d PATCHes, want automatic values and no replacing PATCH", len(h.fs.puts()), len(h.fs.patches()))
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if metadata.Binding != nil {
		t.Fatalf("null initial bindings produced a verified record: %+v", metadata.Binding)
	}
	if len(h.ui.manuals) != 1 || !strings.Contains(h.ui.manuals[0], "Bind the workspace secrets manually") {
		t.Fatalf("only the blocked binding resource should fall back, got %v", h.ui.manuals)
	}
	if strings.Contains(h.ui.allOutput(), "complete binding list was verified") || strings.Contains(h.ui.allOutput(), "Read it locally from") {
		t.Error("null initial bindings were claimed as verified or exposed a PEM-copy flow")
	}
}

func TestInitialNullDetailCannotOverwriteNonNullListBindings(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.initialNullSecrets = true
	h.fs.deploymentActive = false
	h.fs.deploymentWorkerCount = 0
	h.fs.deploymentActiveWorkerCount = 0
	h.fs.deploymentPhase = "provisioning"
	h.fs.mu.Lock()
	view := h.fs.deploymentViewLocked()
	managed := view["managed"].(map[string]any)
	spec := managed["spec"].(map[string]any)
	spec["secrets"] = []any{map[string]any{"env_var_name": "UNRELATED", "reference": "secret:workspace:keep"}}
	body, _ := json.Marshal(map[string]any{"deployments": []any{view}, "next_cursor": nil, "workspace_id": testWorkspaceID})
	h.fs.listBody = string(body)
	h.fs.mu.Unlock()
	eng := h.newEngine(t, defaultSecretsAnswers())
	err := h.runSecretsStep(t, eng)
	if err == nil || !strings.Contains(err.Error(), "managed.spec.secrets contradiction") {
		t.Fatalf("expected explicit list/detail contradiction refusal, got %v", err)
	}
	if len(h.fs.puts()) != 0 || len(h.fs.patches()) != 0 {
		t.Errorf("contradiction permitted mutations: %d PUTs/%d PATCHes", len(h.fs.puts()), len(h.fs.patches()))
	}
	if metadata := loadSecretsMetadataFromStore(t, h.store); metadata.Binding != nil {
		t.Errorf("contradictory binding responses produced a verified record: %+v", metadata.Binding)
	}
}

func TestActiveNullManagedSecretsNeverBlindlyReplacesBindings(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.initialNullSecrets = true // active, registered worker: null remains unknown for PATCH safety
	eng := h.newEngine(t, defaultSecretsAnswers())
	err := h.runSecretsStep(t, eng)
	if err == nil || !strings.Contains(err.Error(), "binding") || !strings.Contains(err.Error(), "rerun") {
		t.Fatalf("active null bindings were accepted without a fresh readable verification: %v", err)
	}
	if len(h.fs.patches()) != 0 {
		t.Error("active null list was treated as permission for a replacing PATCH")
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if metadata.Binding != nil {
		t.Errorf("active null list produced a verified binding record: %+v", metadata.Binding)
	}
	if len(h.ui.manuals) != 1 || !strings.Contains(h.ui.manuals[0], "Bind the workspace secrets manually") {
		t.Errorf("only the blocked binding resource should fall back, got %v", h.ui.manuals)
	}
	if strings.Contains(h.ui.allOutput(), "Read it locally from") || strings.Contains(h.ui.allOutput(), "Paste each value directly") {
		t.Error("binding fallback reintroduced PEM/manual value copying")
	}
}

func TestRecoveryRefusalHasActionableRetryAndNoPEM(t *testing.T) {
	h, eng, _ := newLegacyResumeEngine(t)
	h.fs.deploymentPresent = false
	err := eng.runStep(context.Background(), StepSecrets, eng.stepSecrets)
	if err == nil || !strings.Contains(err.Error(), "rerun setup") {
		t.Fatalf("expected actionable absent-target retry, got %v", err)
	}
	assertNoRecoveryMutations(t, h)
	if strings.Contains(err.Error(), testSecretsPEM) || strings.Contains(h.ui.allOutput(), testSecretsPEM) {
		t.Error("recovery error leaked PEM material")
	}
}

func TestRecoveryCandidateDescriptionDoesNotLeakCredentials(t *testing.T) {
	h, eng, _ := newLegacyResumeEngine(t)
	h.ui.confirmAnswers["Confirm the deployment target"] = false
	_ = eng.runStep(context.Background(), StepSecrets, eng.stepSecrets)
	output := h.ui.allOutput()
	for _, secret := range []string{testSecretsPEM, testSecretsAPIKey, "wh-secret", "cs-secret"} {
		if strings.Contains(output, secret) {
			t.Errorf("recovery output leaked %q", secret)
		}
	}
	if !strings.Contains(output, fmt.Sprintf("deployment %q", testDeployment)) {
		t.Error("recovery confirmation did not identify the exact deployment")
	}
}

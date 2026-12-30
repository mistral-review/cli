package provision

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mistral-review/cli/internal/mistralapi"
)

// mutationTimeoutTransport lets the fake upstream apply one mutation, then
// reports a timeout to the caller. This models the dangerous ambiguous case.
type mutationTimeoutTransport struct {
	base    http.RoundTripper
	method  string
	mu      sync.Mutex
	pending bool
}

func (t *mutationTimeoutTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	intercept := r.Method == t.method && t.pending
	if intercept {
		t.pending = false
	}
	t.mu.Unlock()
	if !intercept {
		return t.base.RoundTrip(r)
	}
	resp, err := t.base.RoundTrip(r)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	return nil, context.DeadlineExceeded
}

func timeoutNextMutation(h *secretsHarness, method string) *mutationTimeoutTransport {
	base := h.fs.srv.Client().Transport
	if base == nil {
		base = http.DefaultTransport
	}
	transport := &mutationTimeoutTransport{base: base, method: method, pending: true}
	h.deps.Mistral.HTTP = &http.Client{Transport: transport}
	return transport
}

func assertNoSecretMutations(t *testing.T, h *secretsHarness) {
	t.Helper()
	if len(h.fs.puts()) != 0 || len(h.fs.patches()) != 0 {
		t.Errorf("unexpected mutations: %d PUTs, %d PATCHes", len(h.fs.puts()), len(h.fs.patches()))
	}
}

func TestProvisionWorkspaceSecretsTwoInstallsSameWorkspaceAreIsolated(t *testing.T) {
	shared := newFakeMistralSecrets(t)
	// Keep this test focused on workspace-secret names. The failed deployment
	// GET forces the manual binding fallback for both isolated installations;
	// without a fresh readable repair, both runs must fail verification.
	shared.getStatus = http.StatusInternalServerError
	first := newSecretsHarnessWithFake(t, true, shared)
	first.namespace = ""
	second := newSecretsHarnessWithFake(t, true, shared)
	second.namespace = ""

	firstEngine := first.newEngine(t, defaultSecretsAnswers())
	secondEngine := second.newEngine(t, defaultSecretsAnswers())
	shared.beforePut = func(name string) {
		metadata := []WorkspaceSecretMetadata{
			loadSecretsMetadataFromStore(t, first.store),
			loadSecretsMetadataFromStore(t, second.store),
		}
		matches := 0
		for _, candidate := range metadata {
			if candidate.Namespace == "" {
				continue
			}
			prefix, err := mistralapi.WorkspaceSecretNamePrefix(candidate.Namespace)
			if err != nil {
				t.Errorf("invalid persisted namespace: %v", err)
				continue
			}
			if strings.HasPrefix(name, prefix) {
				matches++
			}
		}
		if matches != 1 {
			t.Errorf("PUT %s arrived before exactly one matching namespace was persisted (matches %d)", name, matches)
		}
	}
	if err := first.runSecretsStep(t, firstEngine); err == nil || !strings.Contains(err.Error(), "could not be verified") {
		t.Fatalf("first install passed with unreadable manual bindings: %v", err)
	}
	if err := second.runSecretsStep(t, secondEngine); err == nil || !strings.Contains(err.Error(), "could not be verified") {
		t.Fatalf("second install passed with unreadable manual bindings: %v", err)
	}
	firstMetadata := loadSecretsMetadataFromStore(t, first.store)
	secondMetadata := loadSecretsMetadataFromStore(t, second.store)
	if firstMetadata.Namespace == "" || secondMetadata.Namespace == "" {
		t.Fatalf("namespaces were not persisted: %q, %q", firstMetadata.Namespace, secondMetadata.Namespace)
	}
	if err := mistralapi.ValidateWorkspaceSecretNamespace(firstMetadata.Namespace); err != nil {
		t.Fatal(err)
	}
	if err := mistralapi.ValidateWorkspaceSecretNamespace(secondMetadata.Namespace); err != nil {
		t.Fatal(err)
	}
	if firstMetadata.Namespace == secondMetadata.Namespace {
		t.Fatal("two installs received the same namespace")
	}

	puts := shared.puts()
	if len(puts) != 12 {
		t.Fatalf("expected 12 PUTs across two installs, got %d", len(puts))
	}
	firstPrefix, _ := mistralapi.WorkspaceSecretNamePrefix(firstMetadata.Namespace)
	secondPrefix, _ := mistralapi.WorkspaceSecretNamePrefix(secondMetadata.Namespace)
	seen := map[string]struct{}{}
	for index, put := range puts {
		prefix := firstPrefix
		if index >= 6 {
			prefix = secondPrefix
		}
		if !strings.HasPrefix(put.name, prefix) {
			t.Errorf("PUT %d name %q does not use its install prefix %q", index, put.name, prefix)
		}
		if _, duplicate := seen[put.name]; duplicate {
			t.Errorf("cross-install secret name collision at %q", put.name)
		}
		seen[put.name] = struct{}{}
	}
	if len(seen) != 12 {
		t.Fatalf("unique names = %d, want 12", len(seen))
	}
	if len(shared.patches()) != 0 {
		t.Error("failed target GET must not send a replacing PATCH")
	}
	if !strings.Contains(strings.Join(first.ui.manuals, "\n"), firstMetadata.Namespace) ||
		!strings.Contains(strings.Join(second.ui.manuals, "\n"), secondMetadata.Namespace) {
		t.Error("manual binding fallback did not use each install's namespace")
	}
	first.assertNoSecretLeaks(t, testSecretsPEM, testSecretsAPIKey, "wh-secret", "cs-secret")
	second.assertNoSecretLeaks(t, testSecretsPEM, testSecretsAPIKey, "wh-secret", "cs-secret")
}

func TestProvisionWorkspaceSecretsPersistsIntentBeforeEveryPut(t *testing.T) {
	h := newSecretsHarness(t, true)
	eng := h.newEngine(t, defaultSecretsAnswers())
	var calls atomic.Int32
	h.fs.beforePut = func(name string) {
		calls.Add(1)
		metadata := loadSecretsMetadataFromStore(t, h.store)
		intent, ok := metadata.WriteIntents[name]
		if !ok {
			t.Errorf("PUT %s arrived without a persisted intent", name)
			return
		}
		if intent.Status != SecretIntentInProgress || intent.Namespace != testSecretNamespace || intent.ValueSHA256 == "" {
			t.Errorf("PUT %s has invalid persisted intent: %+v", name, intent)
		}
		if _, owned := metadata.Operations[name]; owned {
			t.Errorf("PUT %s was marked owned before its response", name)
		}
	}
	if err := h.runSecretsStep(t, eng); err != nil {
		t.Fatalf("provision: %v", err)
	}
	if int(calls.Load()) != len(expectedSecretNames) {
		t.Fatalf("intent hook calls = %d, want %d", calls.Load(), len(expectedSecretNames))
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if len(metadata.Operations) != len(expectedSecretNames) || len(metadata.WriteIntents) != 0 {
		t.Errorf("unexpected final metadata: %+v", metadata)
	}
}

func TestProvisionWorkspaceSecretsTimeoutRequiresExplicitReconciliation(t *testing.T) {
	h := newSecretsHarness(t, true)
	eng := h.newEngine(t, defaultSecretsAnswers())
	timeoutNextMutation(h, http.MethodPut)
	firstErr := h.runSecretsStep(t, eng)
	if firstErr == nil || !strings.Contains(firstErr.Error(), "outcome ambiguous") || !strings.Contains(firstErr.Error(), "NOT marked owned") {
		t.Fatalf("expected an ambiguous, unowned write error, got %v", firstErr)
	}
	if len(h.fs.puts()) != 1 {
		t.Fatalf("PUT attempts = %d, want 1", len(h.fs.puts()))
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if len(metadata.Operations) != 0 || metadata.WriteIntents[expectedSecretNames[0]].Status != SecretIntentUncertain {
		t.Fatalf("timeout created ownership or lost intent: %+v", metadata)
	}

	h.deps.Mistral.HTTP = h.fs.srv.Client()
	h.ui.confirmAnswers["Reconciliation required for workspace secret"] = false
	refusedErr := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
	if refusedErr == nil || !strings.Contains(refusedErr.Error(), "reconciliation refused") {
		t.Fatalf("expected reconciliation refusal, got %v", refusedErr)
	}
	if len(h.fs.puts()) != 1 {
		t.Fatalf("refused reconciliation retried the timeout: %d PUTs", len(h.fs.puts()))
	}
	if metadata := loadSecretsMetadataFromStore(t, h.store); len(metadata.Operations) != 0 {
		t.Fatalf("refused reconciliation marked ownership: %+v", metadata.Operations)
	}

	h.ui.confirmAnswers["Reconciliation required for workspace secret"] = true
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err != nil {
		t.Fatalf("explicitly reconciled retry: %v", err)
	}
	if len(h.fs.puts()) != 7 {
		t.Fatalf("total PUTs = %d, want 7 (timeout + six authorized writes)", len(h.fs.puts()))
	}
	metadata = loadSecretsMetadataFromStore(t, h.store)
	if len(metadata.Operations) != 6 || len(metadata.WriteIntents) != 0 || metadata.Binding == nil || !metadata.Binding.Verified {
		t.Errorf("unexpected reconciled metadata: %+v", metadata)
	}
	for _, err := range []error{firstErr, refusedErr} {
		if strings.Contains(err.Error(), testSecretsPEM) || strings.Contains(err.Error(), testSecretsAPIKey) {
			t.Errorf("error leaked a credential: %v", err)
		}
	}
	h.assertNoSecretLeaks(t, testSecretsPEM, testSecretsAPIKey, "wh-secret", "cs-secret")
}

func TestProvisionWorkspaceSecretsDefiniteRejectionCanRetry(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.putDefault = http.StatusForbidden
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err == nil {
		t.Fatal("expected the initial 403")
	}
	h.fs.putDefault = http.StatusOK
	h.ui.confirmAnswers["Reconciliation required for workspace secret"] = false
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err != nil {
		t.Fatalf("retry after definite rejection: %v", err)
	}
	for _, call := range h.ui.confirmCalls {
		if strings.Contains(call, "Reconciliation required for workspace secret") {
			t.Error("a definite 403 rejection must not require uncertain-write reconciliation")
		}
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if len(metadata.Operations) != 6 || len(metadata.WriteIntents) != 0 {
		t.Errorf("unexpected metadata after rejected-write retry: %+v", metadata)
	}
}

func TestProvisionWorkspaceSecretsLegacyMetadataRefused(t *testing.T) {
	tests := map[string]func(*Engine){
		"operation": func(eng *Engine) {
			eng.State().Config[secretOpsConfigKey] = map[string]WorkspaceSecretOperation{
				"mistral-review-github-app-id": {
					EnvVar: "GITHUB_APP_ID", SecretName: "mistral-review-github-app-id",
					Kind: SecretOpCreated, WorkspaceID: testWorkspaceID, ValueSHA256: "legacy",
				},
			}
		},
		"binding": func(eng *Engine) {
			eng.State().Config[secretBindingConfigKey] = WorkspaceSecretBindingRecord{
				Deployment: testDeployment, WorkspaceID: testWorkspaceID,
				BindingsSHA256: "legacy", Verified: true,
			}
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			h := newSecretsHarness(t, true)
			h.namespace = ""
			eng := h.newEngine(t, defaultSecretsAnswers())
			mutate(eng)
			if err := h.store.Save(eng.State()); err != nil {
				t.Fatal(err)
			}
			err := h.runSecretsStep(t, eng)
			if err == nil || !strings.Contains(err.Error(), "legacy or incomplete") {
				t.Fatalf("expected legacy metadata refusal, got %v", err)
			}
			assertNoSecretMutations(t, h)
			if h.fs.gets() != 0 {
				t.Errorf("legacy metadata refusal made %d remote GETs", h.fs.gets())
			}
			if metadata := loadSecretsMetadataFromStore(t, h.store); metadata.Namespace != "" {
				t.Errorf("legacy metadata was silently migrated to namespace %q", metadata.Namespace)
			}
		})
	}
}

func testBindingJSON(envVar, reference string) string {
	return fmt.Sprintf(`{"env_var_name":%q,"reference":%q}`, envVar, reference)
}

func TestProvisionWorkspaceSecretsBindingCollisionsRefused(t *testing.T) {
	tests := []struct {
		name     string
		bindings []string
		want     string
	}{
		{
			name:     "legacy fixed-prefix reference",
			bindings: []string{testBindingJSON("GITHUB_APP_ID", "secret:workspace:mistral-review-github-app-id")},
			want:     "legacy binding",
		},
		{
			name:     "another owner's reference",
			bindings: []string{testBindingJSON("GITHUB_APP_ID", "secret:workspace:someone-elses-secret")},
			want:     "binding collision",
		},
		{
			name:     "unrecorded exact-match adoption",
			bindings: []string{testBindingJSON("GITHUB_APP_ID", "secret:workspace:"+expectedSecretNames[0])},
			want:     "no ownership record",
		},
		{
			name: "duplicate unrelated env var",
			bindings: []string{
				testBindingJSON("EXISTING_VAR", "secret:workspace:first"),
				testBindingJSON("EXISTING_VAR", "secret:workspace:second"),
			},
			want: "duplicate bindings",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newSecretsHarness(t, true)
			h.fs.getBody = fmt.Sprintf(`{"id":%q,"name":%q,"is_active":true,"worker_count":1,"active_worker_count":1,"managed":{"service_id":"svc-1","name":%q,"spec":{"type":"workflows_worker","secrets":[%s]},"status":{"phase":"active"},"stopped":false},"workers":[]}`, testDeploymentID, testDeployment, testDeployment, strings.Join(tc.bindings, ","))
			err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
			assertNoSecretMutations(t, h)
			if len(loadOpsFromStore(t, h.store)) != 0 || loadBindingRecFromStore(t, h.store) != nil {
				t.Error("a refused collision created ownership metadata")
			}
			if len(h.ui.confirmCalls) != 0 {
				t.Errorf("collision was not refused before confirmation: %v", h.ui.confirmCalls)
			}
		})
	}
}

func TestProvisionWorkspaceSecretsRepairsDriftBehindVerifiedRecord(t *testing.T) {
	h := newSecretsHarness(t, true)
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err != nil {
		t.Fatalf("initial provisioning: %v", err)
	}

	// Simulate out-of-band drift after the verified record was written.
	h.fs.mu.Lock()
	filtered := h.fs.applied[:0]
	for _, raw := range h.fs.applied {
		if mistralapi.BindingEnvVar(raw) != "TRIGGER_KEYWORD" {
			filtered = append(filtered, raw)
		}
	}
	h.fs.applied = filtered
	h.fs.mu.Unlock()

	h.resetSecretsStep(t)
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err != nil {
		t.Fatalf("drift repair: %v", err)
	}
	if len(h.fs.puts()) != 6 {
		t.Errorf("unchanged values were rewritten during drift repair: %d PUTs", len(h.fs.puts()))
	}
	if len(h.fs.patches()) != 2 {
		t.Fatalf("missing required binding was not repaired with a new PATCH: %d", len(h.fs.patches()))
	}
	found := false
	for _, raw := range h.fs.applied {
		if mistralapi.BindingEnvVar(raw) == "TRIGGER_KEYWORD" {
			found = true
		}
	}
	if !found {
		t.Error("TRIGGER_KEYWORD is still missing after the repair")
	}
	if record := loadBindingRecFromStore(t, h.store); record == nil || !record.Verified {
		t.Errorf("repaired binding was not verified: %+v", record)
	}
}

func TestProvisionWorkspaceSecretsOldRecordGetFailureIsNotCurrentVerification(t *testing.T) {
	h := newSecretsHarness(t, true)
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err != nil {
		t.Fatalf("initial provisioning: %v", err)
	}
	changed := defaultSecretsAnswers()
	changed.AllowedRepositories = []string{"octocat/hello", "octocat/world"}
	h.resetSecretsStep(t)
	h.fs.getStatus = http.StatusInternalServerError
	h.ui.mu.Lock()
	h.ui.shows = nil
	h.ui.fails = nil
	h.ui.confirmCalls = nil
	h.ui.manuals = nil
	h.ui.mu.Unlock()

	err := h.runSecretsStep(t, h.newEngine(t, changed))
	if err == nil || !strings.Contains(err.Error(), "could not be verified") {
		t.Fatalf("manual fallback after target GET failure returned success without fresh verification: %v", err)
	}
	if len(h.fs.patches()) != 1 {
		t.Errorf("failed target GET sent a new PATCH: %d", len(h.fs.patches()))
	}
	output := h.ui.allOutput()
	if !strings.Contains(output, "No current binding state is claimed as verified") || len(h.ui.manuals) == 0 {
		t.Errorf("old verified record did not fall back explicitly: %s", output)
	}
	if strings.Contains(output, "present and unchanged in the target read-back") || strings.Contains(output, "complete binding list was verified") {
		t.Errorf("unreadable current target was claimed as verified: %s", output)
	}
}

func TestProvisionWorkspaceSecretsEmptyTargetNameRefused(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.getBody = `{"id":"dep-1","is_active":true,"worker_count":1,"active_worker_count":1,"managed":{"service_id":"svc-1","spec":{"type":"workflows_worker","secrets":[]},"status":{"phase":"active"},"stopped":false},"workers":[]}`
	err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
	if err == nil || !strings.Contains(err.Error(), "incoherent target") {
		t.Fatalf("expected an unverified-target refusal, got %v", err)
	}
	assertNoSecretMutations(t, h)
}

// TestProvisionWorkspaceSecretsLegacyDetailShapeFailsClosed proves that the
// pre-review legacy wire shape — a top-level spec.secrets and a top-level
// status object, with no "managed" key — is never accepted on the mutation
// path. The documented bindings live at managed.spec.secrets and the managed
// state gates every automatic mutation, so this response fails closed before
// any PUT or PATCH.
func TestProvisionWorkspaceSecretsLegacyDetailShapeFailsClosed(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.getBody = `{"id":"dep-1","name":"mistral-review-worker","is_active":true,"worker_count":1,"active_worker_count":1,"spec":{"secrets":[{"env_var_name":"EXISTING_VAR","reference":"secret:workspace:existing-secret"}]},"status":{"phase":"active","stopped":false}}`
	err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
	if err == nil {
		t.Fatal("a legacy detail shape without managed must fail closed")
	}
	assertNoSecretMutations(t, h)
	if rec := loadBindingRecFromStore(t, h.store); rec != nil {
		t.Errorf("no verified binding record may be persisted from a legacy shape: %+v", rec)
	}
}

// TestProvisionWorkspaceSecretsDetailIDContradictionRefused proves that a
// detail response whose stable ID contradicts the fresh list verification is
// refused before any mutation: identity checks rely on the fresh list plus
// the exact detail ID/name, and contradictions are rejected, never resolved
// by adopting one side.
func TestProvisionWorkspaceSecretsDetailIDContradictionRefused(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.getBody = `{"id":"dep-OTHER","name":"mistral-review-worker","is_active":true,"worker_count":1,"active_worker_count":1,"managed":{"service_id":"svc-1","name":"mistral-review-worker","spec":{"type":"workflows_worker","secrets":[]},"status":{"phase":"active"},"stopped":false},"workers":[]}`
	err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
	if err == nil || !strings.Contains(err.Error(), "refusing automatic adoption or mutation") {
		t.Fatalf("expected a detail/list ID contradiction refusal, got %v", err)
	}
	assertNoSecretMutations(t, h)
}

// TestProvisionWorkspaceSecretsLegacyListShapeFailsClosed proves that a
// deployments list whose items carry only the legacy top-level status shape
// (no "managed" object) cannot authorize automatic mutations, even when the
// identity fields match exactly.
func TestProvisionWorkspaceSecretsLegacyListShapeFailsClosed(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.listBody = `{"deployments":[{"id":"dep-1","name":"mistral-review-worker","is_active":true,"worker_count":1,"active_worker_count":1,"status":{"phase":"active","stopped":false}}],"next_cursor":null,"workspace_id":"ws-1"}`
	err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
	if err == nil || !strings.Contains(err.Error(), "managed") {
		t.Fatalf("expected a managed-state refusal on the legacy list shape, got %v", err)
	}
	assertNoSecretMutations(t, h)
}

func TestProvisionWorkspaceSecretsBindingTimeoutRequiresReconciliation(t *testing.T) {
	h := newSecretsHarness(t, true)
	timeoutNextMutation(h, http.MethodPatch)
	firstErr := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
	if firstErr == nil || !strings.Contains(firstErr.Error(), "NOT marked verified") {
		t.Fatalf("expected ambiguous binding error, got %v", firstErr)
	}
	if len(h.fs.puts()) != 6 || len(h.fs.patches()) != 1 {
		t.Fatalf("unexpected first-attempt calls: %d PUTs, %d PATCHes", len(h.fs.puts()), len(h.fs.patches()))
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if metadata.Binding != nil || metadata.BindingIntent == nil || metadata.BindingIntent.Status != SecretIntentUncertain {
		t.Fatalf("timeout marked binding verified or lost intent: %+v", metadata)
	}

	h.deps.Mistral.HTTP = h.fs.srv.Client()
	h.ui.confirmAnswers["Reconciliation required for deployment binding"] = false
	refusedErr := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
	if refusedErr == nil || !strings.Contains(refusedErr.Error(), "binding reconciliation refused") {
		t.Fatalf("expected binding reconciliation refusal, got %v", refusedErr)
	}
	if len(h.fs.patches()) != 1 || loadBindingRecFromStore(t, h.store) != nil {
		t.Error("refused binding reconciliation retried or marked the binding verified")
	}

	h.ui.confirmAnswers["Reconciliation required for deployment binding"] = true
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err != nil {
		t.Fatalf("reconciled binding read-back: %v", err)
	}
	if len(h.fs.patches()) != 1 {
		t.Errorf("matching read-back should not need another PATCH, got %d", len(h.fs.patches()))
	}
	metadata = loadSecretsMetadataFromStore(t, h.store)
	if metadata.Binding == nil || !metadata.Binding.Verified || metadata.BindingIntent != nil || !strings.Contains(metadata.Binding.Note, "reconciled") {
		t.Errorf("binding was not explicitly reconciled from the matching read-back: %+v", metadata)
	}
	h.assertNoSecretLeaks(t, testSecretsPEM, testSecretsAPIKey, "wh-secret", "cs-secret")
}

func TestProvisionWorkspaceSecretsPostPatchGetFailureIsNotVerified(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.getStatusByCall = map[int]int{3: http.StatusInternalServerError}
	err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
	if err == nil || !strings.Contains(err.Error(), "post-PATCH read-back failed") || !strings.Contains(err.Error(), "NOT marked verified") {
		t.Fatalf("expected unreadable post-PATCH verification error, got %v", err)
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if metadata.Binding != nil || metadata.BindingIntent == nil || metadata.BindingIntent.Status != SecretIntentUncertain {
		t.Fatalf("unreadable read-back created a verified record: %+v", metadata)
	}
	if strings.Contains(h.ui.allOutput(), "complete binding list was verified") {
		t.Error("unreadable post-PATCH GET was claimed as verified")
	}

	// The next target GET can read the applied list. Explicit reconciliation
	// may record that matching read-back, but must not send a duplicate PATCH.
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err != nil {
		t.Fatalf("reconcile readable read-back: %v", err)
	}
	if len(h.fs.patches()) != 1 {
		t.Errorf("reconciliation sent a duplicate PATCH: %d", len(h.fs.patches()))
	}
	metadata = loadSecretsMetadataFromStore(t, h.store)
	if metadata.Binding == nil || !metadata.Binding.Verified || metadata.BindingIntent != nil {
		t.Errorf("matching read-back was not reconciled correctly: %+v", metadata)
	}
}

// ---------------------------------------------------------------------------
// stepSecrets integration: the real step path (issue #12 wiring)
// ---------------------------------------------------------------------------

func clearStableIdentity(t *testing.T, h *secretsHarness, eng *Engine) {
	t.Helper()
	st := eng.State()
	st.WorkspaceID = ""
	st.Resources.DeploymentID = ""
	st.Resources.DeploymentWorkspaceID = ""
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
}

// setWorkspaceID persists a confirmed workspace ID and optional deployment
// workspace ID into the harness state, simulating what the identity
// workstream (issues #11/#13) records before the secrets step runs. It
// updates both the persisted store and the engine's in-memory state.
func setWorkspaceID(t *testing.T, h *secretsHarness, eng *Engine, workspaceID, deploymentWorkspaceID string) {
	t.Helper()
	st := eng.State()
	st.WorkspaceID = workspaceID
	st.Resources.DeploymentWorkspaceID = deploymentWorkspaceID
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
}

// runStepSecrets runs the REAL stepSecrets entrypoint through runStep, not
// provisionWorkspaceSecrets directly: this proves the integration wiring.
func runStepSecrets(t *testing.T, h *secretsHarness, eng *Engine) error {
	t.Helper()
	return eng.runStep(context.Background(), StepSecrets, eng.stepSecrets)
}

func TestStepSecretsRoutesToAutomaticProvisioningWhenWorkspaceIDConfirmed(t *testing.T) {
	h := newSecretsHarness(t, true)
	eng := h.newEngine(t, defaultSecretsAnswers())
	setWorkspaceID(t, h, eng, testWorkspaceID, testWorkspaceID)

	if err := runStepSecrets(t, h, eng); err != nil {
		t.Fatalf("stepSecrets: %v", err)
	}

	// The automatic path wrote namespaced secrets via PUT.
	puts := h.fs.puts()
	if len(puts) == 0 {
		t.Fatal("expected automatic secret PUTs, got none — stepSecrets did not route to provisionWorkspaceSecrets")
	}
	for _, put := range puts {
		if put.ws != testWorkspaceID {
			t.Errorf("PUT workspace = %q, want %q", put.ws, testWorkspaceID)
		}
		prefix, err := mistralapi.WorkspaceSecretNamePrefix(testSecretNamespace)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(put.name, prefix) {
			t.Errorf("PUT name %q does not use the per-install namespace prefix %q", put.name, prefix)
		}
	}
	// The binding was applied and verified.
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if metadata.Binding == nil || !metadata.Binding.Verified {
		t.Errorf("expected a verified binding record, got %+v", metadata.Binding)
	}
	h.assertNoSecretLeaks(t, testSecretsPEM, "cs-secret", "wh-secret", testSecretsAPIKey)
}

func TestStepSecretsRecoversWhenWorkspaceIDEmpty(t *testing.T) {
	h := newSecretsHarness(t, true)
	eng := h.newEngine(t, defaultSecretsAnswers())
	// WorkspaceID deliberately left empty: legacy name-only install. The
	// recovery confirmation is explicit in the fake UI (defaultConfirm=true).
	clearStableIdentity(t, h, eng)

	if err := runStepSecrets(t, h, eng); err != nil {
		t.Fatalf("stepSecrets legacy recovery: %v", err)
	}
	if puts := h.fs.puts(); len(puts) != len(expectedSecretNames) {
		t.Errorf("legacy recovery sent %d automatic PUTs, want %d", len(puts), len(expectedSecretNames))
	}
	if patches := h.fs.patches(); len(patches) != 1 {
		t.Errorf("legacy recovery sent %d automatic PATCHes, want 1", len(patches))
	}
	if gets := h.fs.gets(); gets == 0 {
		t.Error("legacy recovery did not read fresh managed deployment details")
	}
	if len(h.ui.manuals) != 0 {
		t.Errorf("legacy recovery fell back to the wholesale manual flow: %v", h.ui.manuals)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.WorkspaceID != testWorkspaceID || st.Resources.DeploymentID != testDeploymentID || st.Resources.DeploymentWorkspaceID != testWorkspaceID {
		t.Errorf("recovered stable IDs were not persisted: %+v", st)
	}
	for _, marker := range []string{"Read it locally from", "Paste each value directly into Studio", "Create the workspace secrets in Mistral Studio"} {
		if strings.Contains(h.ui.allOutput(), marker) {
			t.Errorf("legacy recovery emitted manual credential-copy marker %q", marker)
		}
	}
	h.assertNoSecretLeaks(t, testSecretsPEM, "cs-secret", "wh-secret", testSecretsAPIKey)
}

func TestStepSecretsRefusesOnDeploymentWorkspaceMismatch(t *testing.T) {
	h := newSecretsHarness(t, true)
	eng := h.newEngine(t, defaultSecretsAnswers())
	// The worker was deployed into ws-other but the confirmed installation
	// workspace is ws-1: a verifiable identity contradiction.
	setWorkspaceID(t, h, eng, testWorkspaceID, "ws-other")

	err := runStepSecrets(t, h, eng)
	if err == nil {
		t.Fatal("expected a refusal on deployment workspace mismatch")
	}
	if !strings.Contains(err.Error(), "different workspace") && !strings.Contains(err.Error(), "ws-other") {
		t.Errorf("error does not explain the workspace mismatch: %v", err)
	}
	// No mutation was sent before the refusal.
	assertNoSecretMutations(t, h)
}

func TestStepSecretsResumeSafeOnRerun(t *testing.T) {
	h := newSecretsHarness(t, true)
	eng := h.newEngine(t, defaultSecretsAnswers())
	setWorkspaceID(t, h, eng, testWorkspaceID, testWorkspaceID)

	if err := runStepSecrets(t, h, eng); err != nil {
		t.Fatalf("first run: %v", err)
	}
	firstPuts := len(h.fs.puts())
	firstPatches := len(h.fs.patches())
	if firstPuts == 0 {
		t.Fatal("first run sent no PUTs")
	}

	// Simulate an update-style rerun: reset the step to pending.
	h.resetSecretsStep(t)
	eng2 := h.newEngine(t, defaultSecretsAnswers())
	setWorkspaceID(t, h, eng2, testWorkspaceID, testWorkspaceID)

	if err := runStepSecrets(t, h, eng2); err != nil {
		t.Fatalf("second run: %v", err)
	}
	// Resume must be safe: no duplicate PUTs, no duplicate PATCH.
	if got := len(h.fs.puts()); got != firstPuts {
		t.Errorf("resume sent duplicate PUTs: first %d, total %d", firstPuts, got)
	}
	if got := len(h.fs.patches()); got != firstPatches {
		t.Errorf("resume sent duplicate PATCHes: first %d, total %d", firstPatches, got)
	}
}

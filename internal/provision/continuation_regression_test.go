package provision

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/state"
)

func TestSetupPendingWorkerBlocksWebhookAndTriggerAndResumeDoesNotDuplicateWrites(t *testing.T) {
	h := newHarness(t)
	h.fs.deploymentActive = false
	h.fs.deploymentWorkerCount = 0
	h.fs.deploymentActiveWorkerCount = 0
	h.fs.deploymentPhase = "provisioning"

	err := h.runSetup(t, h.newEngine(t))
	if err == nil {
		t.Fatal("setup passed secrets with a zero-worker pending deployment")
	}
	if !strings.Contains(err.Error(), "pending") || !strings.Contains(err.Error(), "rerun") {
		t.Fatalf("pending-worker error is not actionable and resumable: %v", err)
	}
	if got := h.fs.count("mistral.webhooks"); got != 0 {
		t.Fatalf("webhook created while worker registration was pending: %d", got)
	}
	if got := h.fs.count("mistral.triggers"); got != 0 {
		t.Fatalf("trigger created while worker registration was pending: %d", got)
	}
	putsBefore := len(h.fs.secretPuts)
	patchesBefore := h.fs.count("mistral.deployment.PATCH")
	if putsBefore == 0 || patchesBefore == 0 {
		t.Fatalf("initial zero-worker provisioning was not allowed to write values/bindings: PUTs=%d PATCHes=%d", putsBefore, patchesBefore)
	}
	st, loadErr := h.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if st.Steps[StepSecrets] != nil && st.Steps[StepSecrets].Status == state.StatusDone {
		t.Fatal("pending worker left the secrets step marked done")
	}

	// Registration is an external, explicitly authorized Studio action. Once
	// it is visible, resume must only read and continue; it must not repeat
	// the already recorded values or replacing PATCH.
	h.fs.mu.Lock()
	h.fs.deploymentActive = true
	h.fs.deploymentWorkerCount = 1
	h.fs.deploymentActiveWorkerCount = 1
	h.fs.deploymentPhase = "active"
	h.fs.mu.Unlock()
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("resume after registered worker became active: %v", err)
	}
	if got := len(h.fs.secretPuts); got != putsBefore {
		t.Errorf("resume duplicated secret PUTs: %d -> %d", putsBefore, got)
	}
	if got := h.fs.count("mistral.deployment.PATCH"); got != patchesBefore {
		t.Errorf("resume duplicated binding PATCHes: %d -> %d", patchesBefore, got)
	}
	if got := h.fs.count("mistral.webhooks"); got != 1 {
		t.Errorf("webhook creations after resume = %d, want 1", got)
	}
	if got := h.fs.count("mistral.triggers"); got != 1 {
		t.Errorf("trigger creations after resume = %d, want 1", got)
	}
}

func TestProvisionWorkspaceSecretsNoOpStillRequiresActiveRegistration(t *testing.T) {
	h := newSecretsHarness(t, true)
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err != nil {
		t.Fatalf("initial active provisioning: %v", err)
	}
	putsBefore, patchesBefore := len(h.fs.puts()), len(h.fs.patches())

	h.fs.deploymentActive = false
	h.fs.deploymentWorkerCount = 0
	h.fs.deploymentActiveWorkerCount = 0
	h.fs.deploymentPhase = "provisioning"
	h.resetSecretsStep(t)
	err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
	if err == nil {
		t.Fatal("read-back no-op passed with a pending zero-worker deployment")
	}
	if !strings.Contains(err.Error(), "pending") || !strings.Contains(err.Error(), "rerun") {
		t.Fatalf("no-op pending error is not actionable: %v", err)
	}
	if len(h.fs.puts()) != putsBefore || len(h.fs.patches()) != patchesBefore {
		t.Fatalf("pending no-op wrote duplicates: PUTs %d->%d PATCHes %d->%d", putsBefore, len(h.fs.puts()), patchesBefore, len(h.fs.patches()))
	}

	h.fs.deploymentActive = true
	h.fs.deploymentWorkerCount = 1
	h.fs.deploymentActiveWorkerCount = 1
	h.fs.deploymentPhase = "active"
	h.resetSecretsStep(t)
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err != nil {
		t.Fatalf("active no-op resume: %v", err)
	}
	if len(h.fs.puts()) != putsBefore || len(h.fs.patches()) != patchesBefore {
		t.Fatalf("active no-op resume wrote duplicates: PUTs %d->%d PATCHes %d->%d", putsBefore, len(h.fs.puts()), patchesBefore, len(h.fs.patches()))
	}
}

func TestManualSecretsEnterDoesNotVerifyUnreadableBindings(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.initialNullSecrets = true
	err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers()))
	if err == nil {
		t.Fatal("manual Enter was accepted while the binding resource remained unreadable")
	}
	if !strings.Contains(err.Error(), "binding") || !strings.Contains(err.Error(), "rerun") {
		t.Fatalf("unreadable manual verification error is not actionable: %v", err)
	}
	if len(h.fs.puts()) != len(expectedSecretNames) || len(h.fs.patches()) != 0 {
		t.Fatalf("manual fallback changed the value-only safety contract: PUTs=%d PATCHes=%d", len(h.fs.puts()), len(h.fs.patches()))
	}
	if record := loadBindingRecFromStore(t, h.store); record != nil {
		t.Fatalf("unreadable manual bindings were recorded as verified: %+v", record)
	}
}

type manualBindingHookUI struct {
	*fakeUI
	onManual func()
}

func (u *manualBindingHookUI) Manual(ctx context.Context, step ManualStep) error {
	if u.onManual != nil {
		u.onManual()
	}
	return u.fakeUI.Manual(ctx, step)
}

func TestManualSecretsVerifiedBindingsRequireFreshReadBack(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.initialNullSecrets = true
	eng := h.newEngine(t, defaultSecretsAnswers())
	desired, err := eng.desiredWorkspaceSecretsInNamespace(testWorkspaceID, testSecretNamespace)
	if err != nil {
		t.Fatal(err)
	}
	getsAtManual := -1
	hook := &manualBindingHookUI{fakeUI: h.ui, onManual: func() {
		getsAtManual = h.fs.gets()
		// Model the user adding exactly the requested references in Studio;
		// no value or PEM is copied through the UI.
		bindings := make([]json.RawMessage, 0, len(desired)+1)
		bindings = append(bindings, json.RawMessage(`{"env_var_name":"EXISTING_VAR","reference":"secret:workspace:existing-secret","extra":"keep-me"}`))
		for _, item := range desired {
			bindings = append(bindings, mistralapi.NewBinding(item.binding.EnvVar, item.binding.Reference()))
		}
		h.fs.mu.Lock()
		h.fs.applied = bindings
		h.fs.initialNullSecrets = false
		h.fs.mu.Unlock()
	}}
	h.deps.UI = hook
	eng.deps.UI = hook

	if err := h.runSecretsStep(t, eng); err != nil {
		t.Fatalf("verified manual bindings were rejected: %v", err)
	}
	if getsAtManual < 0 || h.fs.gets() <= getsAtManual {
		t.Fatal("manual confirmation returned without a fresh deployment read-back")
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if len(metadata.Operations) != len(expectedSecretNames) {
		t.Fatalf("manual binding confirmation created unexpected ownership operations: %+v", metadata.Operations)
	}
	if metadata.BindingIntent != nil {
		t.Fatalf("manual fallback created a replacing-PATCH intent: %+v", metadata.BindingIntent)
	}
	if strings.Contains(h.ui.allOutput(), testSecretsPEM) || strings.Contains(h.ui.allOutput(), "Paste each value") {
		t.Fatal("manual binding fallback exposed a credential-copy flow")
	}
	if metadata.Binding == nil || !metadata.Binding.Verified || !metadata.Binding.Manual {
		t.Fatalf("verified manual references did not retain their manual, non-ownership origin: %+v", metadata.Binding)
	}
}

func TestSetupCompletedSecretsStepCannotBypassPendingGuard(t *testing.T) {
	h := newHarness(t)
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("initial active setup: %v", err)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	// Model state written by the vulnerable version: secrets is done, while
	// the later resources have not been created in this resume attempt.
	for _, id := range []string{StepWebhook, StepTrigger, StepHookURL, StepInstall, StepVerify} {
		rec := st.Steps[id]
		if rec == nil {
			rec = &state.StepRecord{}
			st.Steps[id] = rec
		}
		rec.Status = state.StatusPending
		rec.RemoteCalled = false
		rec.Detail = ""
	}
	st.Resources.WebhookID = ""
	st.Resources.WebhookURL = ""
	st.Resources.TriggerID = ""
	st.Resources.InstallationID = 0
	st.Resources.FirstReviewTested = false
	st.Resources.FirstReviewDetail = ""
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	h.fs.mu.Lock()
	h.fs.deploymentActive = false
	h.fs.deploymentWorkerCount = 0
	h.fs.deploymentActiveWorkerCount = 0
	h.fs.deploymentPhase = "provisioning"
	h.fs.counts["mistral.webhooks"] = 0
	h.fs.counts["mistral.triggers"] = 0
	h.fs.mu.Unlock()
	putsBefore := len(h.fs.secretPuts)
	patchesBefore := h.fs.count("mistral.deployment.PATCH")

	err = h.runSetup(t, h.newEngine(t))
	requirePendingRegistration(t, err)
	if got := h.fs.count("mistral.webhooks"); got != 0 {
		t.Fatalf("completed secrets step bypassed the pending guard: %d webhooks", got)
	}
	if got := h.fs.count("mistral.triggers"); got != 0 {
		t.Fatalf("completed secrets step bypassed the pending guard: %d triggers", got)
	}
	if len(h.fs.secretPuts) != putsBefore || h.fs.count("mistral.deployment.PATCH") != patchesBefore {
		t.Fatal("the read-only completed-step guard repeated secret mutations")
	}

	h.fs.mu.Lock()
	h.fs.deploymentActive = true
	h.fs.deploymentWorkerCount = 1
	h.fs.deploymentActiveWorkerCount = 1
	h.fs.deploymentPhase = "active"
	h.fs.mu.Unlock()
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("resume after active registration: %v", err)
	}
	if got := h.fs.count("mistral.webhooks"); got != 1 {
		t.Errorf("webhook creations after verified resume = %d, want 1", got)
	}
	if got := h.fs.count("mistral.triggers"); got != 1 {
		t.Errorf("trigger creations after verified resume = %d, want 1", got)
	}
	if len(h.fs.secretPuts) != putsBefore || h.fs.count("mistral.deployment.PATCH") != patchesBefore {
		t.Fatal("completed-step resume duplicated secret writes")
	}
}

func TestManualSecretsPendingResumePreservesVerificationWithoutOwnership(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.initialNullSecrets = true
	h.fs.deploymentActive = false
	h.fs.deploymentWorkerCount = 0
	h.fs.deploymentActiveWorkerCount = 0
	h.fs.deploymentPhase = "provisioning"
	eng := h.newEngine(t, defaultSecretsAnswers())
	desired, err := eng.desiredWorkspaceSecretsInNamespace(testWorkspaceID, testSecretNamespace)
	if err != nil {
		t.Fatal(err)
	}
	hook := &manualBindingHookUI{fakeUI: h.ui, onManual: func() {
		bindings := make([]json.RawMessage, 0, len(desired)+1)
		bindings = append(bindings, json.RawMessage(`{"env_var_name":"EXISTING_VAR","reference":"secret:workspace:existing-secret","extra":"keep-me"}`))
		for _, item := range desired {
			bindings = append(bindings, mistralapi.NewBinding(item.binding.EnvVar, item.binding.Reference()))
		}
		h.fs.mu.Lock()
		h.fs.applied = bindings
		h.fs.initialNullSecrets = false
		h.fs.mu.Unlock()
	}}
	h.deps.UI = hook
	eng.deps.UI = hook

	err = h.runSecretsStep(t, eng)
	requirePendingRegistration(t, err)
	if len(h.fs.puts()) != len(expectedSecretNames) || len(h.fs.patches()) != 0 {
		t.Fatalf("manual initial provisioning mutations = %d PUTs/%d PATCHes", len(h.fs.puts()), len(h.fs.patches()))
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if metadata.Binding == nil || !metadata.Binding.Verified || !metadata.Binding.Manual || !strings.Contains(metadata.Binding.Note, "no ownership") {
		t.Fatalf("manual pending verification was not preserved without ownership: %+v", metadata.Binding)
	}
	putsBefore, patchesBefore := len(h.fs.puts()), len(h.fs.patches())

	h.fs.mu.Lock()
	h.fs.deploymentActive = true
	h.fs.deploymentWorkerCount = 1
	h.fs.deploymentActiveWorkerCount = 1
	h.fs.deploymentPhase = "active"
	h.fs.mu.Unlock()
	hook.onManual = func() { t.Error("manual confirmation was repeated on resume") }
	h.resetSecretsStep(t)
	if err := h.runSecretsStep(t, h.newEngine(t, defaultSecretsAnswers())); err != nil {
		t.Fatalf("manual pending resume after active registration: %v", err)
	}
	if len(h.fs.puts()) != putsBefore || len(h.fs.patches()) != patchesBefore {
		t.Fatalf("manual pending resume duplicated writes: PUTs %d->%d PATCHes %d->%d", putsBefore, len(h.fs.puts()), patchesBefore, len(h.fs.patches()))
	}
	metadata = loadSecretsMetadataFromStore(t, h.store)
	if len(metadata.Operations) != len(expectedSecretNames) || metadata.Binding == nil || !metadata.Binding.Manual {
		t.Fatalf("manual resume created ownership or lost manual origin: %+v", metadata)
	}
	h.assertNoSecretLeaks(t, testSecretsPEM, testSecretsAPIKey)
}

package provision

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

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

// externalCallCounter wraps an HTTP client transport so a test can count every
// request the engine makes through that client, including endpoints the fake
// services do not record themselves (such as the deployments list).
type externalCallCounter struct {
	base  http.RoundTripper
	mu    sync.Mutex
	calls int
}

func (c *externalCallCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.base.RoundTrip(r)
}

func (c *externalCallCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// wrapExternalCallCounters instruments the Mistral, GitHub and release HTTP
// clients of the harness, so a run that must stay local can assert that all
// three counters remain at zero.
func wrapExternalCallCounters(h *harness) (mistral, github, release *externalCallCounter) {
	wrap := func(client *http.Client) *externalCallCounter {
		base := client.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		counter := &externalCallCounter{base: base}
		client.Transport = counter
		return counter
	}
	return wrap(h.deps.Mistral.HTTP), wrap(h.deps.GitHub.HTTP), wrap(h.deps.Release.HTTP)
}

// TestSetupCompletedSecretsEmptyStateFailsClosedWhenDownstreamPending proves
// that a skipped secrets step never bypasses verification, even for an entirely
// empty synthetic state: as soon as ONE downstream step still needs to run, the
// resume fails closed at the continuation guard, before any external call or
// resource creation.
func TestSetupCompletedSecretsEmptyStateFailsClosedWhenDownstreamPending(t *testing.T) {
	for _, pending := range secretsContinuationDownstreamSteps {
		t.Run(pending, func(t *testing.T) {
			h := newHarness(t)
			// Synthetic empty state: no configuration, no confirmed target, no
			// credentials — but secrets is marked done and exactly one downstream
			// step still needs to run. This is the shape a vulnerable or
			// hand-edited state can take; it must never skip verification.
			st := state.NewState(time.Now())
			for _, id := range SetupSteps {
				st.Steps[id] = &state.StepRecord{Status: state.StatusDone, UpdatedAt: time.Now()}
			}
			st.Steps[pending] = &state.StepRecord{Status: state.StatusPending, UpdatedAt: time.Now()}
			if err := h.store.Save(st); err != nil {
				t.Fatal(err)
			}
			mistralCalls, githubCalls, releaseCalls := wrapExternalCallCounters(h)

			err := h.runSetup(t, h.newEngine(t))
			if err == nil {
				t.Fatalf("empty completed state with pending %s step bypassed verification", pending)
			}
			if !strings.Contains(err.Error(), "no unambiguous verified binding record") {
				t.Fatalf("empty state did not fail closed at the continuation guard: %v", err)
			}
			if got := h.fs.count("mistral.webhooks"); got != 0 {
				t.Errorf("webhook created while verification was bypassed: %d", got)
			}
			if got := h.fs.count("mistral.triggers"); got != 0 {
				t.Errorf("trigger created while verification was bypassed: %d", got)
			}
			if n := mistralCalls.count() + githubCalls.count() + releaseCalls.count(); n != 0 {
				t.Errorf("fail-closed guard made %d external calls, want 0", n)
			}
			if len(h.fs.deployCalls) != 0 {
				t.Errorf("deploy ran %d times although every step was skipped", len(h.fs.deployCalls))
			}
			// The guard stops the run before runStep executes the pending step.
			after, loadErr := h.store.Load()
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if rec := after.Steps[pending]; rec == nil || rec.Status != state.StatusPending {
				t.Errorf("pending downstream step %s was executed despite the blocked guard: %+v", pending, rec)
			}
		})
	}
}

// TestSetupFullyCompletedRealStateResumeMakesZeroExternalCalls proves the other
// side of the gate: when every step is done, the resume is a pure no-op and
// makes ZERO external calls — including read-only reverification — even though
// the persisted state is real (configuration, confirmed target, deployment
// identity, credentials and a verified binding record all exist).
func TestSetupFullyCompletedRealStateResumeMakesZeroExternalCalls(t *testing.T) {
	h := newHarness(t)
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("initial setup: %v", err)
	}
	// Sanity: the persisted state is real, so the no-op resume below cannot
	// pass through an empty-state shape.
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Config) == 0 || st.WorkspaceID == "" || st.Resources.DeploymentName == "" || st.Resources.GitHubAppID == 0 {
		t.Fatalf("initial setup did not persist a real state: %+v", st)
	}
	if !h.store.HasCredentials() {
		t.Fatal("initial setup did not persist credentials")
	}
	for _, id := range SetupSteps {
		if rec := st.Steps[id]; rec == nil || rec.Status != state.StatusDone {
			t.Fatalf("step %s is not done after the initial setup: %+v", id, rec)
		}
	}

	// Instrument every external client AFTER the initial run.
	mistralCalls, githubCalls, releaseCalls := wrapExternalCallCounters(h)
	h.fs.mu.Lock()
	countsBefore := map[string]int{}
	for k, v := range h.fs.counts {
		countsBefore[k] = v
	}
	putsBefore := len(h.fs.secretPuts)
	deploysBefore := len(h.fs.deployCalls)
	h.fs.mu.Unlock()

	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("fully completed resume: %v", err)
	}

	if n := mistralCalls.count() + githubCalls.count() + releaseCalls.count(); n != 0 {
		t.Errorf("fully completed resume made %d external HTTP calls, want 0", n)
	}
	h.fs.mu.Lock()
	for k, v := range h.fs.counts {
		if countsBefore[k] != v {
			t.Errorf("resume hit %s: count %d -> %d", k, countsBefore[k], v)
		}
	}
	if len(h.fs.secretPuts) != putsBefore {
		t.Errorf("resume duplicated secret PUTs: %d -> %d", putsBefore, len(h.fs.secretPuts))
	}
	if len(h.fs.deployCalls) != deploysBefore {
		t.Errorf("resume re-ran deploy: %d -> %d", deploysBefore, len(h.fs.deployCalls))
	}
	h.fs.mu.Unlock()
}

// failDeploymentDetailAfterSecretsDone is a log writer that fails the fake
// deployment DETAIL endpoint as soon as the engine logs the secrets step as
// done — exactly between a freshly run secrets step and the webhook
// continuation checkpoint. Any deployment read after that point can only come
// from a double-check of the continuation guard, which then cannot pass
// silently.
type failDeploymentDetailAfterSecretsDone struct {
	inner io.Writer
	fs    *fakeServices
	once  sync.Once
}

func (w *failDeploymentDetailAfterSecretsDone) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "step "+StepSecrets+": done") {
		w.once.Do(func() {
			w.fs.mu.Lock()
			w.fs.deploymentGetFails = true
			w.fs.mu.Unlock()
		})
	}
	return w.inner.Write(p)
}

// TestSetupFreshSecretsRunIsNotDoubleCheckedByContinuationGuard proves that a
// secrets step which ran fresh in the current call — and therefore already
// verified the current worker and bindings itself — is not re-verified by the
// continuation guard before the downstream steps run.
func TestSetupFreshSecretsRunIsNotDoubleCheckedByContinuationGuard(t *testing.T) {
	h := newHarness(t)
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("initial setup: %v", err)
	}
	// Reset the secrets and webhook steps: the resume runs secrets FRESH and
	// still has downstream work pending, so a continuation guard call would
	// not be gated away by the fully-completed no-op rule.
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Steps[StepSecrets] = &state.StepRecord{Status: state.StatusPending, UpdatedAt: time.Now()}
	st.Steps[StepWebhook] = &state.StepRecord{Status: state.StatusPending, UpdatedAt: time.Now()}
	st.Resources.WebhookID = ""
	st.Resources.WebhookURL = ""
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	putsBefore := len(h.fs.secretPuts)
	patchesBefore := h.fs.count("mistral.deployment.PATCH")

	h.deps.Log = &failDeploymentDetailAfterSecretsDone{inner: h.logBuf, fs: h.fs}

	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("resume with a freshly run secrets step was double-checked by the guard: %v", err)
	}
	if got := h.fs.count("mistral.webhooks"); got != 2 {
		t.Errorf("webhook creations = %d, want 2 (initial run + resume)", got)
	}
	if len(h.fs.secretPuts) != putsBefore || h.fs.count("mistral.deployment.PATCH") != patchesBefore {
		t.Error("fresh no-op secrets run duplicated secret writes")
	}
}

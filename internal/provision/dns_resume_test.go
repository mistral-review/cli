package provision

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/netutil"
	"github.com/mistral-review/cli/internal/state"
)

// hookPatchFaultTransport intercepts PATCH /app/hook/config and fails it
// with scripted transport errors; every other request delegates to the fake
// GitHub server. It models the observed glitches: pre-send DNS failures
// ("lookup api.github.com: no such host") and ambiguous mid-write failures.
type hookPatchFaultTransport struct {
	next http.RoundTripper

	mu         sync.Mutex
	dnsFails   int32 // remaining pre-send DNS failures to inject
	ambiguous  bool  // fail with an ambiguous mid-write error instead of DNS
	patchCalls int32
}

func (t *hookPatchFaultTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/app/hook/config") {
		t.mu.Lock()
		t.patchCalls++
		fail := t.dnsFails > 0
		if fail {
			t.dnsFails--
		}
		amb := t.ambiguous
		t.mu.Unlock()
		if fail {
			if amb {
				// Connection established then dropped mid-write: the
				// PATCH may have reached GitHub — never replayable.
				return nil, &net.OpError{Op: "write", Net: "tcp", Err: errors.New("connection reset by peer")}
			}
			return nil, &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &net.DNSError{Err: "no such host", Name: r.URL.Hostname(), IsNotFound: true},
			}
		}
	}
	return t.next.RoundTrip(r)
}

func (t *hookPatchFaultTransport) calls() int32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.patchCalls
}

func (t *hookPatchFaultTransport) setDNSFails(n int32) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.dnsFails = n
}

// installHookPatchFault swaps the harness GitHub client's transport for the
// fault injector and gives it a fast, bounded DNS retry policy.
func installHookPatchFault(h *harness, dnsFails int32, ambiguous bool) *hookPatchFaultTransport {
	ft := &hookPatchFaultTransport{
		next:      h.fs.githubSrv.Client().Transport,
		dnsFails:  dnsFails,
		ambiguous: ambiguous,
	}
	h.deps.GitHub.HTTP = &http.Client{Transport: ft}
	h.deps.GitHub.DNSRetry = netutil.RetryPolicy{
		MaxAttempts: 3,
		Sleep:       func(context.Context, time.Duration) error { return nil },
	}
	return ft
}

// manifestCodeFaultTransport injects pre-send DNS failures only into the
// manifest conversion POST; all other requests stay on the loopback fake.
type manifestCodeFaultTransport struct {
	next     http.RoundTripper
	failures int32
	calls    int32
}

func (t *manifestCodeFaultTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/app-manifests/") {
		call := atomic.AddInt32(&t.calls, 1)
		if call <= atomic.LoadInt32(&t.failures) {
			return nil, &net.OpError{
				Op:  "dial",
				Net: "tcp",
				Err: &net.DNSError{Err: "no such host", Name: r.URL.Hostname(), IsNotFound: true},
			}
		}
	}
	return t.next.RoundTrip(r)
}

func installManifestCodeDNSFault(h *harness, failures int32) *manifestCodeFaultTransport {
	ft := &manifestCodeFaultTransport{next: h.fs.githubSrv.Client().Transport, failures: failures}
	h.deps.GitHub.HTTP = &http.Client{Transport: ft}
	h.deps.GitHub.DNSRetry = netutil.RetryPolicy{
		MaxAttempts: 3,
		Sleep:       func(context.Context, time.Duration) error { return nil },
	}
	return ft
}

// abortManualUI aborts the next Manual call once, modelling a user who
// types "abort" (or hits Ctrl-C) at the manual hook URL instructions.
type abortManualUI struct {
	*fakeUI
	abortNext int32
}

func (u *abortManualUI) Manual(ctx context.Context, step ManualStep) error {
	if atomic.CompareAndSwapInt32(&u.abortNext, 1, 0) {
		u.fakeUI.Manual(ctx, step) // record what was shown
		return fmt.Errorf("manual step %q aborted by user", step.Title)
	}
	return u.fakeUI.Manual(ctx, step)
}

// routineRecordingUI records ConfirmRoutine calls separately from gate
// Confirm calls so tests can assert the routine/gate classification.
type routineRecordingUI struct {
	*fakeUI
	mu           sync.Mutex
	routineCalls []string
}

func (u *routineRecordingUI) ConfirmRoutine(ctx context.Context, message string) (bool, error) {
	u.mu.Lock()
	u.routineCalls = append(u.routineCalls, message)
	u.mu.Unlock()
	return u.fakeUI.Confirm(ctx, message)
}

func (u *routineRecordingUI) routines() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.routineCalls...)
}

// enterOnlyUI models the terminal defaults: Enter accepts a routine prompt
// (Yes), accepts an empty Ask value, and refuses a safety-gate Confirm (No).
// Manual retains fakeUI's Enter-means-done behavior.
type enterOnlyUI struct {
	*fakeUI
}

func (u *enterOnlyUI) Confirm(ctx context.Context, message string) (bool, error) {
	u.fakeUI.mu.Lock()
	u.fakeUI.confirmCalls = append(u.fakeUI.confirmCalls, message)
	u.fakeUI.mu.Unlock()
	return false, nil
}

func (u *enterOnlyUI) ConfirmRoutine(ctx context.Context, message string) (bool, error) {
	u.fakeUI.mu.Lock()
	u.fakeUI.confirmCalls = append(u.fakeUI.confirmCalls, message)
	u.fakeUI.mu.Unlock()
	return true, nil
}

func (u *enterOnlyUI) Ask(ctx context.Context, prompt, defaultValue string) (string, error) {
	u.fakeUI.mu.Lock()
	u.fakeUI.askCalls = append(u.fakeUI.askCalls, prompt)
	u.fakeUI.mu.Unlock()
	return "", nil
}

func TestHookURLPersistentDNSStopsWithNetworkErrorAndNoManualFallback(t *testing.T) {
	h := newHarness(t)
	ft := installHookPatchFault(h, 100, false)
	engine := h.newEngine(t)

	err := h.runSetup(t, engine)
	if err == nil {
		t.Fatal("setup succeeded, want the persistent DNS failure")
	}
	msg := err.Error()
	for _, want := range []string{"network error", "DNS", "not a credentials problem"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q:\n%s", want, msg)
		}
	}
	for _, blame := range []string{"MISTRAL_API_KEY", "API key"} {
		if strings.Contains(msg, blame) {
			t.Errorf("error blames %q, want network-specific:\n%s", blame, msg)
		}
	}
	// No manual URL confirmation on a network failure.
	for _, m := range h.ui.manuals {
		if strings.Contains(m, "webhook URL manually") {
			t.Errorf("persistent DNS fell back to the manual URL flow:\n%s", m)
		}
	}
	// Bounded retries: exactly 3 PATCH attempts.
	if got := ft.calls(); got != 3 {
		t.Errorf("PATCH attempts = %d, want bounded 3", got)
	}
	// Everything before hook_url completed exactly once.
	for key, want := range map[string]int{
		"github.conversions": 1,
		"mistral.webhooks":   1,
		"mistral.triggers":   1,
	} {
		if got := h.fs.count(key); got != want {
			t.Errorf("count %s = %d, want %d", key, got, want)
		}
	}
	st, lerr := h.store.Load()
	if lerr != nil {
		t.Fatal(lerr)
	}
	for _, id := range []string{StepPreflight, StepConfig, StepRelease, StepGitHubApp, StepDeploy, StepSecrets, StepWebhook, StepTrigger} {
		if st.Steps[id] == nil || st.Steps[id].Status != state.StatusDone {
			t.Errorf("step %s status = %+v, want done", id, st.Steps[id])
		}
	}
	if st.Steps[StepHookURL] == nil || st.Steps[StepHookURL].Status != state.StatusFailed {
		t.Errorf("hook_url status = %+v, want failed (resumable)", st.Steps[StepHookURL])
	}
}

func TestHookURLResumeAfterDNSRecoveryRetriesWithoutRedoingCompletedSteps(t *testing.T) {
	h := newHarness(t)
	ft := installHookPatchFault(h, 100, false)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err == nil {
		t.Fatal("first run succeeded, want the persistent DNS failure")
	}

	// DNS recovers; the operator reruns the same command.
	ft.setDNSFails(0)
	resumed := h.newEngine(t)
	if err := h.runSetup(t, resumed); err != nil {
		t.Fatalf("resume: %v", err)
	}

	// The PATCH was retried (3 failed attempts + 1 successful retry) and
	// no completed step was redone.
	if got := ft.calls(); got != 4 {
		t.Errorf("PATCH attempts = %d, want 4 (3 failed + 1 resumed)", got)
	}
	for key, want := range map[string]int{
		"github.conversions": 1,
		"mistral.webhooks":   1,
		"mistral.triggers":   1,
	} {
		if got := h.fs.count(key); got != want {
			t.Errorf("count %s = %d, want %d — a completed step was redone", key, got, want)
		}
	}
	h.fs.mu.Lock()
	deploys := len(h.fs.deployCalls)
	h.fs.mu.Unlock()
	if deploys != 1 {
		t.Errorf("deploy calls = %d, want 1 — the resume redid the deploy", deploys)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range SetupSteps {
		if st.Steps[id] == nil || st.Steps[id].Status != state.StatusDone {
			t.Errorf("step %s status = %+v, want done after resume", id, st.Steps[id])
		}
	}
}

func TestHookURLTransientDNSRetriedWithNarration(t *testing.T) {
	h := newHarness(t)
	ft := installHookPatchFault(h, 2, false)
	engine := h.newEngine(t)

	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if got := ft.calls(); got != 3 {
		t.Errorf("PATCH attempts = %d, want 3 (2 glitches + success)", got)
	}
	// The retry was narrated instead of looking like a hang.
	found := false
	for _, s := range h.ui.shows {
		if strings.Contains(s, "retrying") {
			found = true
		}
	}
	if !found {
		t.Error("transient DNS retry was not narrated")
	}
}

func TestDNSRetryNarrationDoesNotLeakManifestCode(t *testing.T) {
	h := newHarness(t)
	const code = "manifest-code-narration-secret"
	h.browser.code = code
	ft := installManifestCodeDNSFault(h, 1)
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if got := atomic.LoadInt32(&ft.calls); got != 2 {
		t.Fatalf("conversion attempts = %d, want 2 (one DNS glitch + success)", got)
	}
	output := h.ui.allOutput()
	for _, leak := range []string{code, "/app-manifests/"} {
		if strings.Contains(output, leak) {
			t.Errorf("retry narration leaked %q:\n%s", leak, output)
		}
	}
	if !strings.Contains(output, "temporary DNS failure") || !strings.Contains(output, "retrying") {
		t.Errorf("safe fixed retry narration missing:\n%s", output)
	}
}

func TestManifestCodeTerminalErrorDoesNotLeakURLOrCode(t *testing.T) {
	h := newHarness(t)
	const code = "manifest-code-terminal-secret"
	h.browser.code = code
	ft := installManifestCodeDNSFault(h, 100)
	err := h.runSetup(t, h.newEngine(t))
	if err == nil {
		t.Fatal("setup succeeded, want persistent manifest DNS failure")
	}
	if got := atomic.LoadInt32(&ft.calls); got != 3 {
		t.Fatalf("conversion attempts = %d, want bounded 3", got)
	}
	output := h.ui.allOutput() + "\n" + err.Error()
	for _, leak := range []string{code, "/app-manifests/", "Post \"http"} {
		if strings.Contains(output, leak) {
			t.Errorf("terminal error leaked %q:\n%s", leak, output)
		}
	}
}

func TestHookURLAmbiguousFailureKeepsLegitimateManualFlow(t *testing.T) {
	h := newHarness(t)
	ft := installHookPatchFault(h, 1, true)
	engine := h.newEngine(t)

	// An ambiguous mid-write failure is NOT retried and still falls back to
	// the legitimate manual path.
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if got := ft.calls(); got != 1 {
		t.Errorf("PATCH attempts = %d, want 1: an ambiguous write must not be replayed", got)
	}
	found := false
	for _, m := range h.ui.manuals {
		if strings.Contains(m, "webhook URL manually") {
			found = true
		}
	}
	if !found {
		t.Error("ambiguous API failure lost the legitimate manual fallback")
	}
}

func TestHookURLWaitingManualAfterAbortResumeRequiresReconciliation(t *testing.T) {
	h := newHarness(t)
	ft := installHookPatchFault(h, 1, true) // one ambiguous failure -> manual fallback
	ui := &abortManualUI{fakeUI: h.ui, abortNext: 1}
	h.deps.UI = ui
	engine := h.newEngine(t)

	// The user aborts at the manual instructions after the ambiguous PATCH.
	if err := h.runSetup(t, engine); err == nil {
		t.Fatal("setup succeeded, want the manual abort")
	}
	if got := ft.calls(); got != 1 {
		t.Fatalf("PATCH attempts = %d, want 1 before the abort", got)
	}

	// Model the persisted waiting_manual hook_url state left by the abort.
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	rec := h.store.Step(st, StepHookURL)
	rec.Status = state.StatusWaitingManual
	rec.RemoteCalled = true
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}

	// Enter on resume must refuse the default-No reconciliation gate, not
	// replay the ambiguous PATCH through the routine default-Yes prompt.
	ft.setDNSFails(0)
	ft.mu.Lock()
	ft.ambiguous = false
	ft.mu.Unlock()
	h.deps.UI = &enterOnlyUI{fakeUI: h.ui}
	for attempt := 1; attempt <= 2; attempt++ {
		resumed := h.newEngine(t)
		err := h.runSetup(t, resumed)
		if err == nil {
			t.Fatalf("resume attempt %d succeeded, want reconciliation refusal", attempt)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "reconciliation") {
			t.Errorf("resume attempt %d error = %q, want reconciliation guidance", attempt, err)
		}
		if got := ft.calls(); got != 1 {
			t.Fatalf("PATCH attempts after resume %d = %d, want no replay (1 total)", attempt, got)
		}
	}
	for key, want := range map[string]int{
		"github.conversions": 1,
		"mistral.webhooks":   1,
		"mistral.triggers":   1,
	} {
		if got := h.fs.count(key); got != want {
			t.Errorf("count %s = %d, want %d — a completed step was redone", key, got, want)
		}
	}

	// A crash after MarkStep cleared the old marker must not make the next
	// Enter resume replay the PATCH either.
	st, err = h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	rec = h.store.Step(st, StepHookURL)
	rec.Status = state.StatusInProgress
	rec.RemoteCalled = false
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	crashResume := h.newEngine(t)
	if err := h.runSetup(t, crashResume); err == nil {
		t.Fatal("crash-state resume succeeded, want reconciliation refusal")
	}
	if got := ft.calls(); got != 1 {
		t.Errorf("PATCH attempts after crash-state resume = %d, want no replay (1 total)", got)
	}

	st, err = h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Steps[StepHookURL].Status != state.StatusFailed || !st.Steps[StepHookURL].RemoteCalled {
		t.Errorf("hook_url record = %+v, want failed with ambiguity preserved", st.Steps[StepHookURL])
	}
}

func TestHookURLAmbiguousResumeExplicitReconciliationAllowsOnePatch(t *testing.T) {
	h := newHarness(t)
	ft := installHookPatchFault(h, 1, true)
	h.deps.UI = &abortManualUI{fakeUI: h.ui, abortNext: 1}
	if err := h.runSetup(t, h.newEngine(t)); err == nil {
		t.Fatal("initial setup succeeded, want manual abort")
	}
	if got := ft.calls(); got != 1 {
		t.Fatalf("PATCH attempts before resume = %d, want 1", got)
	}

	ft.setDNSFails(0)
	ft.mu.Lock()
	ft.ambiguous = false
	ft.mu.Unlock()
	// The fake read-back is empty, so this explicit confirmation authorizes
	// one fresh PATCH rather than recording a matching read-back.
	h.deps.UI = h.ui
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("explicitly reconciled resume: %v", err)
	}
	if got := ft.calls(); got != 2 {
		t.Errorf("PATCH attempts = %d, want exactly one explicitly authorized retry (2 total)", got)
	}
	if joined := strings.Join(h.ui.confirmCalls, "\n"); !strings.Contains(joined, "Reconciliation required for the GitHub App webhook URL") {
		t.Errorf("explicit reconciliation gate was not asked; confirmations:\n%s", joined)
	}
}

func TestAmbiguousCreationBlankIDEnterOnlySendsNoPOST(t *testing.T) {
	tests := []struct {
		name     string
		step     string
		countKey string
		clear    func(*state.State)
		run      func(*Engine) error
	}{
		{
			name:     "webhook",
			step:     StepWebhook,
			countKey: "mistral.webhooks",
			clear: func(st *state.State) {
				st.Resources.WebhookID = ""
				st.Resources.WebhookURL = ""
				st.Resources.WebhookPreexisting = false
			},
			run: func(e *Engine) error {
				return e.runStep(context.Background(), StepWebhook, e.stepWebhook)
			},
		},
		{
			name:     "trigger",
			step:     StepTrigger,
			countKey: "mistral.triggers",
			clear: func(st *state.State) {
				st.Resources.TriggerID = ""
				st.Resources.TriggerPreexisting = false
			},
			run: func(e *Engine) error {
				return e.runStep(context.Background(), StepTrigger, e.stepTrigger)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			if err := h.runSetup(t, h.newEngine(t)); err != nil {
				t.Fatalf("initial setup: %v", err)
			}
			st, err := h.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			tt.clear(st)
			st.Steps[tt.step] = &state.StepRecord{
				Status:       state.StatusFailed,
				RemoteCalled: true,
				Attempts:     1,
				UpdatedAt:    time.Now(),
			}
			if err := h.store.Save(st); err != nil {
				t.Fatal(err)
			}
			before := h.fs.count(tt.countKey)
			h.deps.UI = &enterOnlyUI{fakeUI: h.ui}
			engine := h.newEngine(t)
			if err := tt.run(engine); err == nil {
				t.Fatal("Enter-only ambiguous resume succeeded, want default-No refusal")
			}
			if got := h.fs.count(tt.countKey); got != before {
				t.Errorf("POST count = %d, want unchanged at %d after blank ID + Enter", got, before)
			}
		})
	}
}

func TestRoutineConfirmClassification(t *testing.T) {
	h := newHarness(t)
	ui := &routineRecordingUI{fakeUI: h.ui}
	h.deps.UI = ui
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}

	routines := ui.routines()
	joined := strings.Join(routines, "\n")
	// Happy-path confirmations are routine (Enter confirms Yes).
	for _, want := range []string{
		"Confirm these derived values",
		"Create the Mistral webhook",
		"Create the trigger",
		"Point the GitHub App webhook",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("routine confirm missing %q; routines:\n%s", want, joined)
		}
	}
	// Safety gates must NEVER go through ConfirmRoutine: they keep the
	// explicit default-No Confirm.
	for _, gate := range []string{
		"Confirm the deployment target",
		"Allow ALL repositories",
		"Allow ALL authors",
		"Enable automatic reviews",
		"Customize review budgets",
		"The workspace will be billed",
		"Test a first review",
	} {
		if strings.Contains(joined, gate) {
			t.Errorf("safety gate %q was asked as a routine (default-Yes) confirm", gate)
		}
	}
	// And the gates were still asked at all (default-No Confirm path).
	gates := strings.Join(h.ui.confirmCalls, "\n")
	for _, want := range []string{
		"Confirm the deployment target",
		"The workspace will be billed",
	} {
		if !strings.Contains(gates, want) {
			t.Errorf("safety gate %q was not asked at all", want)
		}
	}

	// Re-running the config step with previous answers asks "Keep them?"
	// as a routine confirm too.
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	h.store.Step(st, StepConfig).Status = state.StatusPending
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("second setup: %v", err)
	}
	if joined := strings.Join(ui.routines(), "\n"); !strings.Contains(joined, "Keep them?") {
		t.Errorf("keep-previous-answers confirm not routine; routines:\n%s", joined)
	}
}

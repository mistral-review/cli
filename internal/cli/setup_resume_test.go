package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/webui"
)

// seedCompletedPinnedState writes a fully-completed setup state that records
// the given release version, so a rerun must resume that exact version
// rather than the default.
func seedCompletedPinnedState(t *testing.T, home, version string) {
	t.Helper()
	store := state.NewStore(home)
	st := state.NewState(time.Now())
	for _, id := range provision.SetupSteps {
		st.Steps[id] = &state.StepRecord{Status: state.StatusDone, UpdatedAt: time.Now()}
	}
	st.Resources.ReleaseVersion = version
	if err := store.Save(st); err != nil {
		t.Fatalf("seed state: %v", err)
	}
}

// countingRejectServer answers every request 404 and counts hits, so tests
// can prove that early-refusal and completed-stage paths perform ZERO
// requests of any kind. All service base URL flags point at it.
func countingRejectServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"not found"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// serviceArgs points every service base URL flag at the given server.
func serviceArgs(url string) []string {
	return []string{
		"--github-api-url", url,
		"--release-base-url", url,
		"--mistral-api-url", url,
	}
}

// TestSetupPlainRerunThroughRunSetupResumesCompletedPin is the S1 guard
// through the real CLI entry point: a plain `setup` rerun (no
// --release-version) on a completed pinned install — stable or prerelease —
// must exit 0, never hit the downgrade guard, and preserve the recorded full
// version string.
func TestSetupPlainRerunThroughRunSetupResumesCompletedPin(t *testing.T) {
	for _, pin := range []string{"0.1.1", "0.3.0-rc.1"} {
		t.Run(pin, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			seedCompletedPinnedState(t, home, pin)
			t.Setenv("MISTRAL_API_KEY", "test-key")

			stdout := &syncBuffer{}
			stderr := &syncBuffer{}
			code := Run([]string{"setup", "--home", home, "--ui", "terminal", "--no-browser"},
				strings.NewReader(""), stdout, stderr)
			if code != 0 {
				t.Fatalf("plain rerun on a completed %s install exited %d, want 0\nstdout:\n%s\nstderr:\n%s",
					pin, code, stdout.String(), stderr.String())
			}
			if combined := stdout.String() + stderr.String(); strings.Contains(combined, "refusing to downgrade") {
				t.Errorf("plain rerun hit the downgrade guard:\n%s", combined)
			}
			st, err := state.NewStore(home).Load()
			if err != nil {
				t.Fatalf("load state: %v", err)
			}
			if st.Resources.ReleaseVersion != pin {
				t.Errorf("recorded version = %q, want the full pin %q preserved", st.Resources.ReleaseVersion, pin)
			}
		})
	}
}

// TestSetupCompletedResumeExplicitPinAddsNoRequests is the CI run 53149764575
// failure-1 regression through the real CLI entry point: a completed setup
// resumed WITH an explicit pin equal to the recorded version must exit 0 and
// perform ZERO requests — completed stages skip both the official metadata
// validation and the fetch. On the previous head the upfront pin validation
// performed an exact-tag GET and this exited 1 / counted 1 request.
func TestSetupCompletedResumeExplicitPinAddsNoRequests(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	seedCompletedPinnedState(t, home, "0.1.0")
	srv, hits := countingRejectServer(t)
	t.Setenv("MISTRAL_API_KEY", "test-key")

	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	args := append([]string{"setup", "--home", home, "--release-version", "0.1.0", "--ui", "terminal", "--no-browser"}, serviceArgs(srv.URL)...)
	code := Run(args, strings.NewReader(""), stdout, stderr)
	if code != 0 {
		t.Fatalf("completed resume with explicit pin exited %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("completed resume with explicit pin performed %d requests, want 0 (completed stages skip validation and fetch)", n)
	}
	st, err := state.NewStore(home).Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if st.Resources.ReleaseVersion != "0.1.0" {
		t.Errorf("recorded version = %q, want 0.1.0 preserved", st.Resources.ReleaseVersion)
	}
}

// TestSetupInterruptedRCPinPrintsPinnedResumeCommandTerminal is the S2
// regression for the terminal path plus the CI failure-2 zero-request
// guarantee: an interrupted setup with an explicit RC pin must print the
// resume command carrying the FULL RC string, and the early refusal
// (preflight) must perform ZERO requests — executing the printed command
// re-prints it and still performs none. On the previous head the upfront
// validation both dropped the pin from the printed command and performed an
// exact-tag GET before the key/target/input refusals.
func TestSetupInterruptedRCPinPrintsPinnedResumeCommandTerminal(t *testing.T) {
	oldRunner := newRunner
	t.Cleanup(func() { newRunner = oldRunner })
	newRunner = func() preflight.Runner { return missingToolsRunner{} }
	t.Setenv("MISTRAL_API_KEY", "test-key")

	srv, hits := countingRejectServer(t)
	home := filepath.Join(t.TempDir(), "home")
	base := append([]string{"--home", home, "--ui", "terminal", "--no-browser"}, serviceArgs(srv.URL)...)

	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	code := Run(append([]string{"setup", "--release-version", "0.3.0-rc.1"}, base...),
		strings.NewReader(""), stdout, stderr)
	if code != 1 {
		t.Fatalf("exit code = %d, want 1 (preflight failure)\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	wantResume := "Rerun `mistral-review setup --release-version 0.3.0-rc.1` to resume"
	if !strings.Contains(stderr.String(), wantResume) {
		t.Fatalf("stderr missing the pinned resume command %q:\n%s", wantResume, stderr.String())
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("early refusal performed %d requests, want 0 (validation belongs to the release step, which preflight never reaches)", n)
	}

	// Execute the printed resume command (plus the fake-service flags a real
	// user would not need): the full RC pin is carried, the early refusal
	// still performs zero requests, and no pin-validation refusal appears.
	m := regexp.MustCompile("Rerun `([^`]+)` to resume").FindStringSubmatch(stderr.String())
	if m == nil {
		t.Fatalf("no resume command found in stderr:\n%s", stderr.String())
	}
	if m[1] != "mistral-review setup --release-version 0.3.0-rc.1" {
		t.Fatalf("printed resume command = %q, want the full RC pin", m[1])
	}
	rerunArgs := append(strings.Fields(m[1])[1:], base...)
	stdout2 := &syncBuffer{}
	stderr2 := &syncBuffer{}
	if code := Run(rerunArgs, strings.NewReader(""), stdout2, stderr2); code != 1 {
		t.Fatalf("resume-command rerun exit code = %d, want 1 (preflight failure)\nstderr:\n%s", code, stderr2.String())
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("resume-command rerun performed %d requests total, want 0", n)
	}
	for _, unwanted := range []string{"does not exist", "invalid version", "refusing to downgrade"} {
		if strings.Contains(stderr2.String(), unwanted) {
			t.Errorf("resume-command rerun hit a pin refusal containing %q:\n%s", unwanted, stderr2.String())
		}
	}
	if !strings.Contains(stderr2.String(), wantResume) {
		t.Errorf("resume-command rerun did not reprint the pinned resume command:\n%s", stderr2.String())
	}
}

// TestSetupInterruptedRCPinPrintsPinnedResumeCommandWeb is the S2 regression
// for the web assistant path plus the zero-request guarantee: the final page
// rendered after an interrupted explicit RC pin setup must carry the full
// pinned resume command, the terminal stderr line must match, and the early
// refusal must perform zero requests.
func TestSetupInterruptedRCPinPrintsPinnedResumeCommandWeb(t *testing.T) {
	oldRunner, oldBrowser := newRunner, openBrowserFunc
	t.Cleanup(func() { newRunner, openBrowserFunc = oldRunner, oldBrowser })
	newRunner = func() preflight.Runner { return missingToolsRunner{} }
	openBrowserFunc = visitingOpenFunc(t)
	assistantCh := captureAssistant(t, time.Hour, time.Hour) // only the close click ends the window
	t.Setenv("MISTRAL_API_KEY", "test-key")

	srv, hits := countingRejectServer(t)
	home := filepath.Join(t.TempDir(), "home")
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		args := append([]string{
			"setup", "--home", home, "--ui", "web",
			"--release-version", "0.3.0-rc.1",
		}, serviceArgs(srv.URL)...)
		done <- Run(args, strings.NewReader(""), stdout, stderr)
	}()

	var assistant *webui.Server
	select {
	case assistant = <-assistantCh:
	case <-time.After(5 * time.Second):
		t.Fatal("assistant never started")
	}
	waitForAssistantURL(t, stdout)

	// The engine fails at preflight; the final error page is served while
	// the run waits inside its bounded window.
	html := pollFinalPage(t, assistant.URL(), "Setup stopped")
	for _, want := range []string{
		"Setup stopped",
		"Resume the setup",
		"mistral-review setup --release-version 0.3.0-rc.1",
		`action="/api/close"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("error page missing %q", want)
		}
	}

	// The run is still alive inside the final-page window.
	select {
	case code := <-done:
		t.Fatalf("run exited early with code %d, want it to wait for the browser", code)
	default:
	}

	// The user closes the assistant from the final page: the run exits 1.
	resp, err := http.PostForm(assistant.URL()+"/api/close", url.Values{"token": {assistant.Token()}})
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("close status = %d, want 200", resp.StatusCode)
	}
	select {
	case code := <-done:
		if code != 1 {
			t.Errorf("exit code = %d, want 1 (setup failed)", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not exit after the assistant was closed")
	}
	if !strings.Contains(stderr.String(), "Rerun `mistral-review setup --release-version 0.3.0-rc.1` to resume") {
		t.Errorf("stderr missing the pinned resume command:\n%s", stderr.String())
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("early refusal performed %d requests, want 0", n)
	}
}

// seedStepsDone writes a state where only the given steps are marked done,
// so a rerun resumes at the first pending step.
func seedStepsDone(t *testing.T, home string, done ...string) {
	t.Helper()
	store := state.NewStore(home)
	st := state.NewState(time.Now())
	for _, id := range done {
		st.Steps[id] = &state.StepRecord{Status: state.StatusDone, UpdatedAt: time.Now()}
	}
	if err := store.Save(st); err != nil {
		t.Fatalf("seed state: %v", err)
	}
}

// recordedRequest captures one request hitting a fake service.
type recordedRequest struct {
	Method string
	Path   string
}

// recordingRejectServer answers every request 404 and records method+path,
// so tests can prove exactly which requests a path performs.
func recordingRejectServer(t *testing.T) (*httptest.Server, func() []recordedRequest) {
	t.Helper()
	var mu sync.Mutex
	var reqs []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, recordedRequest{Method: r.Method, Path: r.URL.Path})
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"not found"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedRequest(nil), reqs...)
	}
}

// TestSetupExplicitRCPinValidatesInReleaseStepThroughRun is the review T2
// wiring regression through the real CLI entry point: with preflight and
// config done and the release step pending, an explicit RC pin must perform
// EXACTLY ONE request — the official exact-tag metadata GET inside the
// release step — and fail closed when that metadata is absent. This test
// pins the CLI wiring that enables validation: removing ExplicitPin from
// runSetup would instead fetch checksums with no metadata validation, and
// removing the WorkerReleases wiring would perform no request and fail
// closed on the missing metadata source (both probed in a disposable copy).
func TestSetupExplicitRCPinValidatesInReleaseStepThroughRun(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	seedStepsDone(t, home, provision.StepPreflight, provision.StepConfig)
	srv, requests := recordingRejectServer(t)
	t.Setenv("MISTRAL_API_KEY", "test-key")

	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	args := append([]string{"setup", "--home", home, "--release-version", "0.3.0-rc.1", "--ui", "terminal", "--no-browser"}, serviceArgs(srv.URL)...)
	code := Run(args, strings.NewReader(""), stdout, stderr)
	if code == 0 {
		t.Fatalf("expected a fail-closed refusal on the 404 metadata, got exit 0\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
	reqs := requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %v, want exactly one: the official exact-tag metadata GET inside the release step", reqs)
	}
	wantPath := "/repos/mistral-review/workflow/releases/tags/v0.3.0-rc.1"
	if reqs[0].Method != http.MethodGet || reqs[0].Path != wantPath {
		t.Errorf("request = %s %s, want GET %s (official metadata validation before any download)", reqs[0].Method, reqs[0].Path, wantPath)
	}
	if !strings.Contains(stdout.String(), "does not exist") {
		t.Errorf("stdout missing the fail-closed refusal for the absent tag:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "Rerun `mistral-review setup --release-version 0.3.0-rc.1` to resume") {
		t.Errorf("stderr missing the pinned resume command (S2):\n%s", stderr.String())
	}
}

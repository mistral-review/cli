package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/webui"
)

// seedCompletedPinnedState writes a fully-completed setup state that records
// the given release version, so a plain rerun must resume that exact version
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

// addPrereleaseWorkerRelease publishes a fake prerelease worker release on
// the fake GitHub API with honest prerelease metadata and the lockstep
// minimum-cli-version marker equal to the version, and counts by-tag hits.
func addPrereleaseWorkerRelease(s *e2eServices, version string) {
	body := fmt.Sprintf(`{"tag_name":%q,"name":%q,"draft":false,"prerelease":true,"published_at":"2024-01-01T00:00:00Z","body":%q,"assets":[{"name":%q},{"name":%q}]}`,
		"v"+version, "v"+version, "minimum-cli-version: "+version, release.AssetName(version), release.ChecksumsFile)
	s.ghMux.HandleFunc("/repos/mistral-review/workflow/releases/tags/v"+version, func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.counts["worker.release."+version]++
		s.mu.Unlock()
		fmt.Fprint(w, body)
	})
}

// TestSetupPlainRerunThroughRunSetupResumesCompletedPin is the S1 regression
// through the real CLI entry point: a plain `setup` rerun (no
// --release-version) on a completed pinned install — stable or prerelease —
// must exit 0, never hit the downgrade guard, and preserve the recorded full
// version string. On the revision-2 tree this exited 1 with "refusing to
// downgrade through setup" because runSetup still passed the 0.1.0 default.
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

// TestSetupInterruptedRCPinPrintsPinnedResumeCommandTerminal is the S2
// regression for the terminal path: an interrupted setup with an explicit RC
// pin must print the resume command carrying the FULL RC string, and
// executing that printed command must re-validate the same RC pin against
// the official metadata — never fall back to the stable default. On the
// revision-2 tree the printed command was the bare "mistral-review setup".
func TestSetupInterruptedRCPinPrintsPinnedResumeCommandTerminal(t *testing.T) {
	services := newE2EServices(t)
	addPrereleaseWorkerRelease(services, "0.3.0-rc.1")
	withCLIVersion(t, "0.3.0-rc.1")
	oldRunner := newRunner
	t.Cleanup(func() { newRunner = oldRunner })
	newRunner = func() preflight.Runner { return missingToolsRunner{} }
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home")
	base := []string{
		"--home", home, "--ui", "terminal", "--no-browser",
		"--github-api-url", services.ghSrv.URL,
		"--release-base-url", services.relSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
	}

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

	// Execute the printed resume command (plus the fake-service flags a real
	// user would not need): the RC pin must be re-validated, not dropped.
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
	if got := services.count("worker.release.0.3.0-rc.1"); got != 2 {
		t.Errorf("RC by-tag metadata hits = %d, want 2 (the printed command re-validated the same RC pin)", got)
	}
	if strings.Contains(stderr2.String(), "refusing to downgrade") || strings.Contains(stderr2.String(), "invalid version") {
		t.Errorf("resume-command rerun hit a pin refusal:\n%s", stderr2.String())
	}
	if !strings.Contains(stderr2.String(), wantResume) {
		t.Errorf("resume-command rerun did not reprint the pinned resume command:\n%s", stderr2.String())
	}
}

// TestSetupInterruptedRCPinPrintsPinnedResumeCommandWeb is the S2 regression
// for the web assistant path: the final page rendered after an interrupted
// explicit RC pin setup must carry the full pinned resume command, and the
// terminal stderr line must match. On the revision-2 tree the web page
// rendered the bare "mistral-review setup" default.
func TestSetupInterruptedRCPinPrintsPinnedResumeCommandWeb(t *testing.T) {
	services := newE2EServices(t)
	addPrereleaseWorkerRelease(services, "0.3.0-rc.1")
	withCLIVersion(t, "0.3.0-rc.1")
	oldRunner, oldBrowser := newRunner, openBrowserFunc
	t.Cleanup(func() { newRunner, openBrowserFunc = oldRunner, oldBrowser })
	newRunner = func() preflight.Runner { return missingToolsRunner{} }
	openBrowserFunc = visitingOpenFunc(t)
	assistantCh := captureAssistant(t, time.Hour, time.Hour) // only the close click ends the window
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home")
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- Run([]string{
			"setup", "--home", home, "--ui", "web",
			"--release-version", "0.3.0-rc.1",
			"--github-api-url", services.ghSrv.URL,
			"--release-base-url", services.relSrv.URL,
			"--mistral-api-url", services.iSrv.URL,
		}, strings.NewReader(""), stdout, stderr)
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
}

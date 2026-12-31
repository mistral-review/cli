package cli

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/state"
)

// openerRecorder records every URL the real browser opener is asked to open.
type openerRecorder struct {
	mu   sync.Mutex
	urls []string
}

func (r *openerRecorder) open(url string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.urls = append(r.urls, url)
	return nil
}

func (r *openerRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.urls...)
}

// runScriptedSetup drives a full terminal setup through the real CLI wiring
// (fake services, scripted stdin, played manifest callback) and returns the
// captured output. extraArgs are appended to the base arguments.
func runScriptedSetup(t *testing.T, extraArgs ...string) (stdout, stderr string, exitCode int) {
	t.Helper()
	stdout, stderr, exitCode, _, _ = runScriptedSetupFixture(t, extraArgs...)
	return stdout, stderr, exitCode
}

// runScriptedSetupFixture also returns the home and fake services so a
// subsequent real CLI update can resume the exact simulated installation.
func runScriptedSetupFixture(t *testing.T, extraArgs ...string) (stdout, stderr string, exitCode int, home string, services *e2eServices) {
	t.Helper()
	services = newE2EServices(t)

	oldRunner, oldDeploy := newRunner, deployFunc
	defer func() { newRunner, deployFunc = oldRunner, oldDeploy }()
	newRunner = func() preflight.Runner { return fakeRunner{} }
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		writeE2EDeploymentBlock(t, workDir)
		services.markDeployed()
		return "mistral-review-worker", nil
	}
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home = t.TempDir() + "/home"
	args := []string{
		"setup",
		"--home", home,
		"--release-base-url", services.relSrv.URL,
		"--github-api-url", services.ghSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
		"--ui", "terminal",
	}
	args = append(args, extraArgs...)

	out := &syncBuffer{}
	errOut := &syncBuffer{}
	stdin := strings.NewReader(strings.Join([]string{
		"y", "", "octocat", "octocat/hello", "", "", "n", "octocat", "", "", "n",
		"y", "y", "y", "y", "y", "y", "y", "", "n",
	}, "\n"))
	done := make(chan int, 1)
	go func() { done <- Run(args, stdin, out, errOut) }()

	// Play the browser: registration page, then the manifest callback.
	registerURL := waitForRegisterURL(t, out)
	resp, err := http.Get(registerURL)
	if err != nil {
		t.Fatalf("get registration page: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := regexp.MustCompile(`state=([A-Za-z0-9_-]+)`).FindSubmatch(body)
	if m == nil {
		t.Fatalf("no state in registration page:\n%s", body)
	}
	assistantURL := registerURL[:strings.Index(registerURL, "/github/")]
	cbResp, err := http.Get(assistantURL + "/github/manifest/callback?code=e2e-code&state=" + string(m[1]))
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	cbResp.Body.Close()

	select {
	case code := <-done:
		exitCode = code
	case <-time.After(30 * time.Second):
		t.Fatalf("setup did not finish\nstdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
	}
	return out.String(), errOut.String(), exitCode, home, services
}

// TestSetupOpensInstallPageThroughRealWiring proves the moved browser open
// fires through the real CLI wiring (assistant opener) for the installation
// page, while the copyable link stays in the output.
func TestSetupOpensInstallPageThroughRealWiring(t *testing.T) {
	recorder := &openerRecorder{}
	oldBrowser := openBrowserFunc
	defer func() { openBrowserFunc = oldBrowser }()
	openBrowserFunc = func() func(string) error { return recorder.open }

	stdout, stderr, code := runScriptedSetup(t)
	if code != 0 {
		t.Fatalf("exit = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	installURL := "https://github.com/apps/my-app/installations/new"
	found := false
	for _, u := range recorder.snapshot() {
		if u == installURL {
			found = true
		}
	}
	if !found {
		t.Errorf("opener never asked to open the installation page %q; got %v", installURL, recorder.snapshot())
	}
	if !strings.Contains(stdout, installURL) {
		t.Errorf("copyable installation link missing from output:\n%s", stdout)
	}
}

// TestSetupNoBrowserNeverOpensButKeepsCopyableLink proves --no-browser
// registers no opener at all (the factory is never invoked) while the
// installation link remains copyable in the output.
func TestSetupNoBrowserNeverOpensButKeepsCopyableLink(t *testing.T) {
	recorder := &openerRecorder{}
	factoryCalls := 0
	oldBrowser := openBrowserFunc
	defer func() { openBrowserFunc = oldBrowser }()
	openBrowserFunc = func() func(string) error {
		factoryCalls++
		return recorder.open
	}

	stdout, stderr, code := runScriptedSetup(t, "--no-browser")
	if code != 0 {
		t.Fatalf("exit = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if factoryCalls != 0 {
		t.Errorf("opener factory invoked %d times with --no-browser, want 0", factoryCalls)
	}
	if got := recorder.snapshot(); len(got) != 0 {
		t.Errorf("opener called with --no-browser: %v", got)
	}
	installURL := "https://github.com/apps/my-app/installations/new"
	if !strings.Contains(stdout, installURL) {
		t.Errorf("copyable installation link missing with --no-browser:\n%s", stdout)
	}
}

// TestSetupInstallReopenFromTerminal drives the install manual step with an
// explicit "o" + Enter reopen request through the real terminal UI, proving
// the page is re-opened without marking the step done, then Enter confirms.
func TestSetupInstallReopenFromTerminal(t *testing.T) {
	recorder := &openerRecorder{}
	oldBrowser := openBrowserFunc
	defer func() { openBrowserFunc = oldBrowser }()
	openBrowserFunc = func() func(string) error { return recorder.open }

	// Same scripted run as runScriptedSetup but with "o" before the install
	// manual confirmation: the reopen must not consume the confirmation.
	services := newE2EServices(t)
	oldRunner, oldDeploy := newRunner, deployFunc
	defer func() { newRunner, deployFunc = oldRunner, oldDeploy }()
	newRunner = func() preflight.Runner { return fakeRunner{} }
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		writeE2EDeploymentBlock(t, workDir)
		services.markDeployed()
		return "mistral-review-worker", nil
	}
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := t.TempDir() + "/home"
	args := []string{
		"setup",
		"--home", home,
		"--release-base-url", services.relSrv.URL,
		"--github-api-url", services.ghSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
		"--ui", "terminal",
	}
	out := &syncBuffer{}
	errOut := &syncBuffer{}
	stdin := strings.NewReader(strings.Join([]string{
		"y", "", "octocat", "octocat/hello", "", "", "n", "octocat", "", "", "n",
		"y", "y", "y", "y", "y", "y", "y",
		"o", // reopen the installation page at the manual prompt
		"",  // manual: app installed (Enter confirms)
		"n", // first review test: no
	}, "\n"))
	done := make(chan int, 1)
	go func() { done <- Run(args, stdin, out, errOut) }()

	registerURL := waitForRegisterURL(t, out)
	resp, err := http.Get(registerURL)
	if err != nil {
		t.Fatalf("get registration page: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := regexp.MustCompile(`state=([A-Za-z0-9_-]+)`).FindSubmatch(body)
	if m == nil {
		t.Fatalf("no state in registration page:\n%s", body)
	}
	assistantURL := registerURL[:strings.Index(registerURL, "/github/")]
	cbResp, err := http.Get(assistantURL + "/github/manifest/callback?code=e2e-code&state=" + string(m[1]))
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	cbResp.Body.Close()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit = %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("setup did not finish\nstdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
	}

	installURL := "https://github.com/apps/my-app/installations/new"
	opens := 0
	for _, u := range recorder.snapshot() {
		if u == installURL {
			opens++
		}
	}
	if opens != 2 {
		t.Errorf("installation page opened %d times, want 2 (initial + explicit 'o' reopen); got %v", opens, recorder.snapshot())
	}
	// The reopen did not mark the step done early: the installation was
	// verified through the JWT list after the final Enter confirmation.
	st, err := state.NewStore(home).Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.InstallationID != 7 {
		t.Errorf("InstallationID = %d, want 7 (JWT verification after the reopen flow)", st.Resources.InstallationID)
	}
	if st.Steps[provision.StepInstall] == nil || st.Steps[provision.StepInstall].Status != state.StatusDone {
		t.Errorf("install step = %+v, want done", st.Steps[provision.StepInstall])
	}
}

package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/terminalui"
	"github.com/mistral-review/cli/internal/webui"
)

// syncBuffer is a goroutine-safe writer for capturing CLI output while the
// test reads it concurrently.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

type fakeRunner struct{}

func (fakeRunner) LookPath(file string) (string, error) { return "/bin/" + file, nil }
func (fakeRunner) Output(name string, args ...string) (string, error) {
	switch name + " " + strings.Join(args, " ") {
	case "gh auth status":
		return "github.com\n  ✓ Logged in to github.com account octocat\n", nil
	case "mistral whoami --json":
		return `{"signedIn":true,"expired":false,"apiKeySet":true}`, nil
	case "mistral context show":
		return "-  Organization: Test Org | Workspace: Test Workspace\n", nil
	default:
		return "version 1.0", nil
	}
}

const e2eManifest = `{"schemaVersion":4,"kind":"app","name":"mistral-review","modules":[{"type":"app","name":"worker","path":"apps/worker"}]}`

func e2eArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := map[string]string{"mistral.json": e2eManifest, "apps/worker/main.py": "print('worker')"}
	for name, content := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(content))})
		_, _ = tw.Write([]byte(content))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

type e2eServices struct {
	mu     sync.Mutex
	counts map[string]int
	ghSrv  *httptest.Server
	iSrv   *httptest.Server
	relSrv *httptest.Server
	pemPEM string
}

func newE2EServices(t *testing.T) *e2eServices {
	t.Helper()
	s := &e2eServices{counts: map[string]int{}}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s.pemPEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))

	count := func(key string) {
		s.mu.Lock()
		s.counts[key]++
		s.mu.Unlock()
	}

	ghMux := http.NewServeMux()
	ghMux.HandleFunc("/app-manifests/", func(w http.ResponseWriter, r *http.Request) {
		count("conversions")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id": 42, "slug": "my-app", "client_id": "cid", "client_secret": "client-secret-e2e", "webhook_secret": "whsec", "pem": %q}`, s.pemPEM)
	})
	ghMux.HandleFunc("/app/hook/config", func(w http.ResponseWriter, r *http.Request) {
		count("hookconfig." + r.Method)
		fmt.Fprint(w, `{}`)
	})
	ghMux.HandleFunc("/app/installations", func(w http.ResponseWriter, r *http.Request) {
		count("installations")
		fmt.Fprint(w, `[{"id": 7, "account": {"login": "octocat"}, "repository_selection": "selected"}]`)
	})
	s.ghSrv = httptest.NewServer(ghMux)
	t.Cleanup(s.ghSrv.Close)

	iMux := http.NewServeMux()
	iMux.HandleFunc("/v1/webhooks", func(w http.ResponseWriter, r *http.Request) {
		count("webhooks")
		fmt.Fprint(w, `{"id": "wh-1", "url": "https://hooks.example/wh-1"}`)
	})
	iMux.HandleFunc("/v1/triggers", func(w http.ResponseWriter, r *http.Request) {
		count("triggers")
		fmt.Fprint(w, `{"id": "tr-1"}`)
	})
	iMux.HandleFunc("/v1/workflows/deployments/mistral-review-worker", func(w http.ResponseWriter, r *http.Request) {
		count("deployment." + r.Method)
		if r.Method == http.MethodGet {
			fmt.Fprint(w, `{"name": "mistral-review-worker", "spec": {"secrets": []}}`)
			return
		}
		fmt.Fprint(w, `{}`)
	})
	iMux.HandleFunc("/v1/triggers/tr-1/events", func(w http.ResponseWriter, r *http.Request) {
		count("events")
		fmt.Fprint(w, `[]`)
	})
	s.iSrv = httptest.NewServer(iMux)
	t.Cleanup(s.iSrv.Close)

	archive := e2eArchive(t)
	sum := sha256.Sum256(archive)
	rMux := http.NewServeMux()
	rMux.HandleFunc("/v0.1.0/"+release.ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), release.AssetName("0.1.0"))
	})
	rMux.HandleFunc("/v0.1.0/"+release.AssetName("0.1.0"), func(w http.ResponseWriter, r *http.Request) {
		w.Write(archive)
	})
	s.relSrv = httptest.NewServer(rMux)
	t.Cleanup(s.relSrv.Close)
	return s
}

func (s *e2eServices) count(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[key]
}

// writeE2EDeploymentBlock simulates the real deploy tool writing the
// deployment target block into the extracted mistral.json.
func writeE2EDeploymentBlock(t *testing.T, workDir string) {
	t.Helper()
	manifestPath := filepath.Join(workDir, release.ManifestFile)
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Errorf("fake deploy: read manifest: %v", err)
		return
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Errorf("fake deploy: parse manifest: %v", err)
		return
	}
	raw["deployment"] = json.RawMessage(`{"organizationId":"org-1","workspaceId":"ws-1","workflow":"mistral-review-worker"}`)
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		t.Errorf("fake deploy: marshal manifest: %v", err)
		return
	}
	if err := os.WriteFile(manifestPath, out, 0o600); err != nil {
		t.Errorf("fake deploy: write manifest: %v", err)
	}
}

// TestSetupEndToEnd drives the real CLI wiring: flags -> engine -> real
// loopback web assistant -> fake services, with the GitHub manifest callback
// simulated over HTTP exactly like a browser would do it.
func TestSetupEndToEnd(t *testing.T) {
	services := newE2EServices(t)

	// Inject fakes through the test seams.
	oldRunner, oldDeploy, oldBrowser := newRunner, deployFunc, openBrowserFunc
	defer func() { newRunner, deployFunc, openBrowserFunc = oldRunner, oldDeploy, oldBrowser }()
	newRunner = func() preflight.Runner { return fakeRunner{} }
	var deployCalls []string
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		deployCalls = append(deployCalls, org+"/"+workspace)
		writeE2EDeploymentBlock(t, workDir)
		return "mistral-review-worker", nil
	}
	openBrowserFunc = func() func(string) error { return func(string) error { return nil } }
	// Exercise the hidden-prompt key path: the key is "typed" (never echoed)
	// and held in the process environment only. The leak assertions below
	// then prove a PROMPTED key never reaches output or state through the
	// whole engine. The env-var path is covered by
	// TestStatusPageConcurrentWithEngine.
	t.Setenv("MISTRAL_API_KEY", "")
	t.Cleanup(func() { os.Unsetenv("MISTRAL_API_KEY") })
	oldPrompt := promptHiddenKey
	defer func() { promptHiddenKey = oldPrompt }()
	promptHiddenKey = func(ctx context.Context, ui *terminalui.UI, prompt string) (string, error) {
		return "test-key", nil
	}

	home := filepath.Join(t.TempDir(), "home")
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	// Scripted terminal answers, in prompt order (empty line = default).
	stdin := strings.NewReader(strings.Join([]string{
		"y",             // confirm target org/workspace
		"",              // owner type (default user)
		"octocat",       // owner login
		"octocat/hello", // repositories
		"",              // app name (default)
		"",              // app URL (default)
		"n",             // automatic PR reviews: no
		"octocat",       // allowed authors
		"",              // model (default)
		"",              // reasoning effort (default)
		"n",             // advanced budgets: no
		// github_app: no stdin; the test plays the browser over HTTP below
		"y", // confirm derived bot login/keyword
		"y", // confirm deploy
		"y", // confirm the deploy created a NEW deployment
		"",  // manual: secrets created in Studio
		"y", // confirm bindings
		"y", // confirm webhook creation
		"y", // confirm trigger creation
		"y", // confirm hook URL update
		"",  // manual: app installed
		"n", // first review test: no
	}, "\n"))

	done := make(chan int, 1)
	go func() {
		done <- Run([]string{
			"setup",
			"--home", home,
			"--release-base-url", services.relSrv.URL,
			"--github-api-url", services.ghSrv.URL,
			"--mistral-api-url", services.iSrv.URL,
			"--ui", "terminal",
			"--no-browser",
		}, stdin, stdout, stderr)
	}()

	// Play the browser: wait for the registration URL in the output, load the
	// registration page, extract the state, then hit the loopback callback.
	registerURL := waitForRegisterURL(t, stdout)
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
	stateParam := string(m[1])
	assistantURL := registerURL[:strings.Index(registerURL, "/github/")]
	cbResp, err := http.Get(assistantURL + "/github/manifest/callback?code=e2e-code&state=" + stateParam)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d", cbResp.StatusCode)
	}

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("setup did not finish\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}

	// All steps done in the persisted state.
	store := state.NewStore(home)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range provision.SetupSteps {
		if st.Steps[id] == nil || st.Steps[id].Status != state.StatusDone {
			t.Errorf("step %s = %+v", id, st.Steps[id])
		}
	}
	if st.Resources.GitHubAppSlug != "my-app" || st.Resources.WebhookID != "wh-1" || st.Resources.TriggerID != "tr-1" || st.Resources.InstallationID != 7 {
		t.Errorf("unexpected resources: %+v", st.Resources)
	}

	// Each remote resource created exactly once; deploy on the confirmed target.
	for key, want := range map[string]int{"conversions": 1, "webhooks": 1, "triggers": 1, "hookconfig.PATCH": 1, "installations": 1} {
		if got := services.count(key); got != want {
			t.Errorf("count %s = %d, want %d", key, got, want)
		}
	}
	if len(deployCalls) != 1 || deployCalls[0] != "Test Org/Test Workspace" {
		t.Errorf("deploy calls = %v", deployCalls)
	}

	// Credentials on disk with user-only permissions; no secret in state.json or outputs.
	if err := state.CheckFilePermissions(filepath.Join(home, state.CredentialsFile)); err != nil {
		t.Errorf("credentials permissions: %v", err)
	}
	stateData, _ := os.ReadFile(filepath.Join(home, state.StateFile))
	allOutput := stdout.String() + stderr.String() + string(stateData)
	for _, secret := range []string{"whsec", "client-secret-e2e", "PRIVATE KEY", "test-key"} {
		if strings.Contains(allOutput, secret) {
			t.Errorf("output or state leaks %q", secret)
		}
	}
	// The summary shows both mentions.
	if !strings.Contains(stdout.String(), "@my-app review") || !strings.Contains(stdout.String(), "@my-app security") {
		t.Error("summary should show normal and security mentions")
	}
}

func waitForRegisterURL(t *testing.T, stdout *syncBuffer) string {
	t.Helper()
	re := regexp.MustCompile(`http://127\.0\.0\.1:\d+/github/manifest/register\?id=[a-f0-9]+`)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if m := re.FindString(stdout.String()); m != "" {
			return m
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("registration URL never appeared\nstdout:\n%s", stdout.String())
	return ""
}

func TestVersionCommand(t *testing.T) {
	var out bytes.Buffer
	if code := Run([]string{"version"}, strings.NewReader(""), &out, &bytes.Buffer{}); code != 0 {
		t.Errorf("exit = %d", code)
	}
	if !strings.Contains(out.String(), "mistral-review") {
		t.Errorf("output = %q", out.String())
	}
}

func TestUnknownCommand(t *testing.T) {
	var errOut bytes.Buffer
	if code := Run([]string{"frobnicate"}, strings.NewReader(""), &bytes.Buffer{}, &errOut); code != 2 {
		t.Errorf("exit = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "unknown command") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestDoctorEmptyHome(t *testing.T) {
	oldRunner := newRunner
	defer func() { newRunner = oldRunner }()
	newRunner = func() preflight.Runner { return fakeRunner{} }
	var out bytes.Buffer
	code := Run([]string{"doctor", "--home", t.TempDir()}, strings.NewReader(""), &out, &bytes.Buffer{})
	if code != 1 {
		t.Errorf("exit = %d, want 1 (failing checks)", code)
	}
	if !strings.Contains(out.String(), "local state") {
		t.Errorf("output = %q", out.String())
	}
}

func TestUninstallEmptyHome(t *testing.T) {
	var errOut bytes.Buffer
	code := Run([]string{"uninstall", "--home", t.TempDir()}, strings.NewReader(""), &bytes.Buffer{}, &errOut)
	if code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "no local installation") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestUpdateRequiresVersion(t *testing.T) {
	var errOut bytes.Buffer
	code := Run([]string{"update", "--home", t.TempDir()}, strings.NewReader(""), &bytes.Buffer{}, &errOut)
	if code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "--release-version") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

// TestStatusPageConcurrentWithEngine drives a real setup while hammering the
// assistant status page from other goroutines. Run with -race: this proves
// the web status and the engine share no unsynchronized memory — the status
// page reads the persisted state, which is written atomically (temp file +
// rename). Before the fix it read the engine's in-memory map concurrently
// with the engine's writes and the race detector fired.
func TestStatusPageConcurrentWithEngine(t *testing.T) {
	services := newE2EServices(t)

	oldRunner, oldDeploy, oldBrowser := newRunner, deployFunc, openBrowserFunc
	defer func() { newRunner, deployFunc, openBrowserFunc = oldRunner, oldDeploy, oldBrowser }()
	newRunner = func() preflight.Runner { return fakeRunner{} }
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		writeE2EDeploymentBlock(t, workDir)
		return "mistral-review-worker", nil
	}
	openBrowserFunc = func() func(string) error { return func(string) error { return nil } }
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home")
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	stdin := strings.NewReader(strings.Join([]string{
		"y", "", "octocat", "octocat/hello", "", "", "n", "octocat", "", "", "n",
		"y", "y", "y", "", "y", "y", "y", "y", "", "n",
	}, "\n"))

	done := make(chan int, 1)
	go func() {
		done <- Run([]string{
			"setup",
			"--home", home,
			"--release-base-url", services.relSrv.URL,
			"--github-api-url", services.ghSrv.URL,
			"--mistral-api-url", services.iSrv.URL,
			"--ui", "terminal",
			"--no-browser",
		}, stdin, stdout, stderr)
	}()

	// Play the browser callback as soon as the registration URL appears.
	registerURL := waitForRegisterURL(t, stdout)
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

	// Hammer the status page from several goroutines while the engine runs.
	stop := make(chan struct{})
	var hammers sync.WaitGroup
	for i := 0; i < 4; i++ {
		hammers.Add(1)
		go func() {
			defer hammers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				r, err := http.Get(assistantURL + "/")
				if err == nil {
					_, _ = io.Copy(io.Discard, r.Body)
					r.Body.Close()
				}
			}
		}()
	}

	select {
	case code := <-done:
		close(stop)
		hammers.Wait()
		if code != 0 {
			t.Fatalf("exit code = %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
		}
	case <-time.After(30 * time.Second):
		close(stop)
		hammers.Wait()
		t.Fatalf("setup did not finish\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
}

var (
	_ = github.NewClient
	_ = json.Marshal
)

// ---------------------------------------------------------------------------
// Issue #7 lifecycle: the final-page window of interactive web runs
// ---------------------------------------------------------------------------

// missingToolsRunner fails every tool lookup: preflight stops the setup
// before any prompt or remote call.
type missingToolsRunner struct{}

func (missingToolsRunner) LookPath(file string) (string, error) { return "", fmt.Errorf("not found") }
func (missingToolsRunner) Output(name string, args ...string) (string, error) {
	return "", fmt.Errorf("not found")
}

// captureAssistant overrides the newAssistant seam: the created server gets
// the given final-page window and is delivered on the returned channel.
func captureAssistant(t *testing.T, grace, hardCap time.Duration) <-chan *webui.Server {
	t.Helper()
	old := newAssistant
	t.Cleanup(func() { newAssistant = old })
	ch := make(chan *webui.Server, 1)
	newAssistant = func() (*webui.Server, error) {
		s, err := webui.New()
		if err != nil {
			return nil, err
		}
		s.SetFinalWindow(grace, hardCap)
		ch <- s
		return s, nil
	}
	return ch
}

// seedCompletedState persists a state where every setup step is done: the
// engine then skips all steps and Setup returns without any prompt.
func seedCompletedState(t *testing.T, home string) {
	t.Helper()
	store := state.NewStore(home)
	st := state.NewState(time.Now())
	for _, id := range provision.SetupSteps {
		st.Steps[id] = &state.StepRecord{Status: state.StatusDone, UpdatedAt: time.Now()}
	}
	if err := store.Save(st); err != nil {
		t.Fatalf("seed state: %v", err)
	}
}

func waitForAssistantURL(t *testing.T, stdout *syncBuffer) string {
	t.Helper()
	re := regexp.MustCompile(`http://127\.0\.0\.1:\d+`)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if m := re.FindString(stdout.String()); m != "" {
			return m
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("assistant URL never appeared\nstdout:\n%s", stdout.String())
	return ""
}

// pollFinalPage fetches the home page until it renders the final state
// (identified by the close form, which only exists after Finish).
func pollFinalPage(t *testing.T, url, marker string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get(url + "/")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			html := string(body)
			if strings.Contains(html, marker) {
				return html
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("final page (marker %q) never served on %s", marker, url)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestKeepAssistantForFinalPage proves the gating of the final-page window:
// only an interactive web run keeps the assistant alive after the engine
// returns; terminal mode, automation and already-interrupted runs exit
// without extra delay.
func TestKeepAssistantForFinalPage(t *testing.T) {
	old := stdinIsTerminal
	defer func() { stdinIsTerminal = old }()

	liveCtx := context.Background()
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name     string
		uiMode   string
		terminal bool
		ctx      context.Context
		want     bool
	}{
		{"interactive web run", "web", true, liveCtx, true},
		{"terminal mode keeps no window", "terminal", true, liveCtx, false},
		{"web automation (non-terminal stdin)", "web", false, liveCtx, false},
		{"web run already interrupted (Ctrl-C)", "web", true, cancelledCtx, false},
		{"terminal automation", "terminal", false, liveCtx, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdinIsTerminal = func(io.Reader) bool { return tc.terminal }
			if got := keepAssistantForFinalPage(tc.uiMode, strings.NewReader(""), tc.ctx); got != tc.want {
				t.Errorf("keepAssistantForFinalPage(%q, terminal=%v, ctx.Err=%v) = %v, want %v",
					tc.uiMode, tc.terminal, tc.ctx.Err() != nil, got, tc.want)
			}
		})
	}
}

// TestSetupWebInteractiveServesFinalErrorPageThenExits drives a real
// interactive web run that fails fast (missing tools): the loopback assistant
// must stay up after the engine returns, serve the error page with the resume
// instructions, and let the run exit once the user closes the assistant —
// instead of killing the loopback before the browser sees anything.
func TestSetupWebInteractiveServesFinalErrorPageThenExits(t *testing.T) {
	oldRunner, oldStdin := newRunner, stdinIsTerminal
	t.Cleanup(func() { newRunner, stdinIsTerminal = oldRunner, oldStdin })
	newRunner = func() preflight.Runner { return missingToolsRunner{} }
	stdinIsTerminal = func(io.Reader) bool { return true }
	assistantCh := captureAssistant(t, time.Hour, time.Hour) // only the close click ends the window
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home")
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"setup", "--home", home, "--ui", "web", "--no-browser"}, strings.NewReader(""), stdout, stderr)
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
		"required tools are missing",
		"Resume the setup",
		"mistral-review setup",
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
	if !strings.Contains(stderr.String(), "Setup stopped") {
		t.Error("stderr missing the setup-stopped report")
	}
}

// TestSetupWebInteractiveServesFinalSuccessPageThenExits drives a real
// interactive web run whose steps are all already done (resume no-op): the
// assistant serves the completion page with its close form, and the run exits
// 0 by itself when the bounded grace window after the first serve elapses.
func TestSetupWebInteractiveServesFinalSuccessPageThenExits(t *testing.T) {
	oldStdin := stdinIsTerminal
	t.Cleanup(func() { stdinIsTerminal = oldStdin })
	stdinIsTerminal = func(io.Reader) bool { return true }
	assistantCh := captureAssistant(t, 150*time.Millisecond, 3*time.Second)
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home")
	seedCompletedState(t, home)
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"setup", "--home", home, "--ui", "web", "--no-browser"}, strings.NewReader(""), stdout, stderr)
	}()

	var assistant *webui.Server
	select {
	case assistant = <-assistantCh:
	case <-time.After(5 * time.Second):
		t.Fatal("assistant never started")
	}
	waitForAssistantURL(t, stdout)

	// Poll until the final page (close form) is served; that first serve
	// starts the grace countdown.
	html := pollFinalPage(t, assistant.URL(), `action="/api/close"`)
	if !strings.Contains(html, "Setup complete") {
		t.Error("final page missing the completion screen")
	}
	servedAt := time.Now()

	// The run is still alive inside the window...
	select {
	case code := <-done:
		t.Fatalf("run exited early with code %d, want it to wait for the browser", code)
	default:
	}

	// ...and exits 0 by itself once the grace window elapses (bounded
	// shutdown without any user click).
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit code = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not exit after the bounded window elapsed")
	}
	if elapsed := time.Since(servedAt); elapsed > 2*time.Second {
		t.Errorf("run exited %v after the final page was served, want the ~150ms grace window", elapsed)
	}
	if !strings.Contains(stdout.String(), "Setup finished") {
		t.Error("stdout missing the setup-finished report")
	}
}

// TestSetupWebAutomationExitsWithoutDelay proves the other side of the
// gating: with a non-terminal stdin (automation, CI, pipes), a web run exits
// as soon as the engine returns — no final-page window, no extra delay.
func TestSetupWebAutomationExitsWithoutDelay(t *testing.T) {
	// Long windows: if the gating wrongly entered the window, the run would
	// block on them and the test would fail on the timeout below.
	assistantCh := captureAssistant(t, time.Hour, time.Hour)
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home")
	seedCompletedState(t, home)
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"setup", "--home", home, "--ui", "web", "--no-browser"}, strings.NewReader(""), stdout, stderr)
	}()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit code = %d, want 0\nstderr:\n%s", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("automation run did not exit promptly (final-page window wrongly entered?)")
	}
	if strings.Contains(stdout.String(), "stays available briefly") {
		t.Error("automation run entered the interactive final-page window")
	}
	if !strings.Contains(stdout.String(), "Setup finished") {
		t.Error("stdout missing the setup-finished report")
	}

	// The assistant was closed together with the run.
	select {
	case s := <-assistantCh:
		closed := make(chan struct{})
		go func() { s.WaitClosed(context.Background()); close(closed) }()
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Error("assistant still alive after the automation run exited")
		}
	default:
		t.Error("assistant seam never used")
	}
}

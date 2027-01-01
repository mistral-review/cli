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

const e2ePromptManifest = `{
  "schemaVersion": 1,
  "maxChars": 100000,
  "modes": {
    "general": {
      "default": "prompts/review.md",
      "override": "prompts/custom/review.md",
      "placeholders": ["REVIEW_MODE", "BOT_NAME"]
    },
    "security": {
      "default": "prompts/security.md",
      "override": "prompts/custom/security.md",
      "placeholders": ["REVIEW_MODE", "BOT_NAME"]
    }
  }
}`

const (
	e2eGeneralDefault  = "You are {{BOT_NAME}} reviewing in {{REVIEW_MODE}} mode.\n"
	e2eSecurityDefault = "You are {{BOT_NAME}} reviewing security in {{REVIEW_MODE}} mode.\n"
)

// e2eArchive now also carries a contract-valid prompt set (manifest plus
// defaults with exact placeholders) so end-to-end fixtures can exercise the
// customized prompt lifecycle through cli.Run. No prompts/custom/ entries:
// internal/release refuses archives that ship them.
func e2eArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	files := map[string]string{
		"mistral.json":          e2eManifest,
		"apps/worker/main.py":   "print('worker')",
		"prompts/manifest.json": e2ePromptManifest,
		"prompts/review.md":     e2eGeneralDefault,
		"prompts/security.md":   e2eSecurityDefault,
	}
	for name, content := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(content))})
		_, _ = tw.Write([]byte(content))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func e2eWorkerReleaseJSON(version string) string {
	return fmt.Sprintf(`{"tag_name":%q,"name":%q,"draft":false,"prerelease":false,"published_at":"2024-01-01T00:00:00Z","body":%q,"assets":[{"name":%q},{"name":%q}]}`,
		"v"+version, "v"+version, "minimum-cli-version: 0.1.0", release.AssetName(version), release.ChecksumsFile)
}

// useReleasedCLIVersion keeps the production fail-closed dev-version policy
// intact while allowing CLI integration fixtures to exercise released-worker
// compatibility markers.
func useReleasedCLIVersion(t *testing.T) {
	t.Helper()
	old := Version
	Version = "0.1.0"
	t.Cleanup(func() { Version = old })
}

type e2eServices struct {
	mu                sync.Mutex
	counts            map[string]int
	ghSrv             *httptest.Server
	iSrv              *httptest.Server
	relSrv            *httptest.Server
	ghMux             *http.ServeMux
	relMux            *http.ServeMux
	archive           []byte
	archiveSum        [32]byte
	workerVersions    []string
	pemPEM            string
	deploymentSecrets []json.RawMessage
	deployed          bool
	releaseFailures   int
}

func newE2EServices(t *testing.T) *e2eServices {
	t.Helper()
	s := &e2eServices{counts: map[string]int{}, workerVersions: []string{"0.1.1", "0.1.0"}}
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
	s.ghMux = ghMux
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
	// Worker discovery and pin validation use this same fake GitHub API;
	// no CLI test may fall through to the public GitHub endpoints.
	for _, version := range []string{"0.1.0", "0.1.1"} {
		version := version
		ghMux.HandleFunc("/repos/mistral-review/workflow/releases/tags/v"+version, func(w http.ResponseWriter, r *http.Request) {
			count("worker.release." + version)
			fmt.Fprint(w, e2eWorkerReleaseJSON(version))
		})
	}
	ghMux.HandleFunc("/repos/mistral-review/workflow/releases", func(w http.ResponseWriter, r *http.Request) {
		count("worker.discovery")
		s.mu.Lock()
		versions := append([]string(nil), s.workerVersions...)
		s.mu.Unlock()
		releases := make([]string, 0, len(versions))
		for _, version := range versions {
			releases = append(releases, e2eWorkerReleaseJSON(version))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(releases, ","))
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
	iMux.HandleFunc("/v1/secrets/workspaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		count("secret.put")
		// Decode and discard the fake value. Never log or persist it.
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{}`)
	})
	// managedView returns the documented ManagedDeploymentResponse shape.
	// PATCHed bindings are retained so a subsequent detail GET can verify the
	// same read-back contract as the installed-process harness.
	managedView := func() map[string]any {
		s.mu.Lock()
		defer s.mu.Unlock()
		secrets := append([]json.RawMessage{}, s.deploymentSecrets...)
		return map[string]any{
			"service_id": "svc-1",
			"name":       "mistral-review-worker",
			"spec": map[string]any{
				"type":    "workflows_worker",
				"secrets": secrets,
			},
			"resources":  map[string]any{"replicas": 1},
			"status":     map[string]any{"phase": "active"},
			"created_at": "2026-01-01T00:00:00Z",
			"updated_at": "2026-01-01T00:00:00Z",
			"stopped":    false,
		}
	}
	iMux.HandleFunc("/v1/workflows/deployments", func(w http.ResponseWriter, r *http.Request) {
		count("deployment.list")
		s.mu.Lock()
		deployed := s.deployed
		s.mu.Unlock()
		deployments := []any{}
		if deployed {
			deployments = append(deployments, map[string]any{
				"id":                  "dep-1",
				"name":                "mistral-review-worker",
				"created_at":          "2026-01-01T00:00:00Z",
				"updated_at":          "2026-01-01T00:00:00Z",
				"last_heartbeat":      "2026-01-01T00:00:00Z",
				"is_active":           true,
				"worker_count":        1,
				"active_worker_count": 1,
				"managed":             managedView(),
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"deployments":  deployments,
			"next_cursor":  nil,
			"workspace_id": "ws-1",
		})
	})
	iMux.HandleFunc("/v1/workflows/deployments/mistral-review-worker", func(w http.ResponseWriter, r *http.Request) {
		count("deployment." + r.Method)
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                  "dep-1",
				"name":                "mistral-review-worker",
				"created_at":          "2026-01-01T00:00:00Z",
				"updated_at":          "2026-01-01T00:00:00Z",
				"last_heartbeat":      "2026-01-01T00:00:00Z",
				"is_active":           true,
				"worker_count":        1,
				"active_worker_count": 1,
				"managed":             managedView(),
				"workers":             []any{},
			})
		case http.MethodPatch:
			var payload struct {
				Spec struct {
					Secrets []json.RawMessage `json:"secrets"`
				} `json:"spec"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, "invalid deployment PATCH", http.StatusBadRequest)
				return
			}
			secrets := payload.Spec.Secrets
			if secrets == nil {
				secrets = []json.RawMessage{}
			}
			s.mu.Lock()
			s.deploymentSecrets = append([]json.RawMessage{}, secrets...)
			s.mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(managedView())
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	iMux.HandleFunc("/v1/triggers/tr-1/events", func(w http.ResponseWriter, r *http.Request) {
		count("events")
		fmt.Fprint(w, `{"data": []}`)
	})
	s.iSrv = httptest.NewServer(iMux)
	t.Cleanup(s.iSrv.Close)

	archive := e2eArchive(t)
	sum := sha256.Sum256(archive)
	s.archive = archive
	s.archiveSum = sum
	rMux := http.NewServeMux()
	s.relMux = rMux
	for _, version := range []string{"0.1.0", "0.1.1"} {
		version := version
		rMux.HandleFunc("/v"+version+"/"+release.ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
			count("release.checksums." + version)
			if s.failReleaseRequest() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), release.AssetName(version))
		})
		rMux.HandleFunc("/v"+version+"/"+release.AssetName(version), func(w http.ResponseWriter, r *http.Request) {
			count("release.archive." + version)
			if s.failReleaseRequest() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(archive)
		})
	}
	s.relSrv = httptest.NewServer(rMux)
	t.Cleanup(s.relSrv.Close)
	return s
}

func (s *e2eServices) count(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[key]
}

func (s *e2eServices) failReleaseRequest() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.releaseFailures == 0 {
		return false
	}
	s.releaseFailures--
	return true
}

func (s *e2eServices) markDeployed() {
	s.mu.Lock()
	s.deployed = true
	s.mu.Unlock()
}

// addWorkerRelease publishes another fake worker version after a test has
// started. The discovery handler reads workerVersions dynamically, allowing a
// regression to prove that a clean refusal permits genuine rediscovery.
func (s *e2eServices) addWorkerRelease(version string) {
	s.ghMux.HandleFunc("/repos/mistral-review/workflow/releases/tags/v"+version, func(w http.ResponseWriter, r *http.Request) {
		s.count("worker.release." + version)
		fmt.Fprint(w, e2eWorkerReleaseJSON(version))
	})
	s.relMux.HandleFunc("/v"+version+"/"+release.ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
		if s.failReleaseRequest() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(s.archiveSum[:]), release.AssetName(version))
	})
	s.relMux.HandleFunc("/v"+version+"/"+release.AssetName(version), func(w http.ResponseWriter, r *http.Request) {
		if s.failReleaseRequest() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(s.archive)
	})
	s.mu.Lock()
	s.workerVersions = append([]string{version}, s.workerVersions...)
	s.mu.Unlock()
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
		services.markDeployed()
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
		"y", // confirm automatic workspace secret writes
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
	// Credentials live in the vault backend file (vault-credentials.json), not
	// the legacy credentials.json.
	if err := state.CheckFilePermissions(filepath.Join(home, state.VaultFile)); err != nil {
		t.Errorf("vault credentials permissions: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, state.CredentialsFile)); !os.IsNotExist(err) {
		t.Errorf("legacy credentials.json should not exist after vault-backed setup")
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

// TestSetupResumeFullyCompletedRealStateMakesZeroExternalCalls drives a real
// full setup through the CLI wiring, then reruns `setup` on the completed
// installation: the resume is a pure no-op — every step skips, the secrets
// continuation guard has no downstream work left to verify, and not a single
// external call (not even a read-only reverification) may reach the fake
// services, even though the persisted state is real.
func TestSetupResumeFullyCompletedRealStateMakesZeroExternalCalls(t *testing.T) {
	services := newE2EServices(t)

	oldRunner, oldDeploy, oldBrowser := newRunner, deployFunc, openBrowserFunc
	defer func() { newRunner, deployFunc, openBrowserFunc = oldRunner, oldDeploy, oldBrowser }()
	newRunner = func() preflight.Runner { return fakeRunner{} }
	var deployCalls []string
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		deployCalls = append(deployCalls, org+"/"+workspace)
		writeE2EDeploymentBlock(t, workDir)
		services.markDeployed()
		return "mistral-review-worker", nil
	}
	openBrowserFunc = func() func(string) error { return func(string) error { return nil } }
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home")
	args := []string{
		"setup",
		"--home", home,
		"--release-base-url", services.relSrv.URL,
		"--github-api-url", services.ghSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
		"--ui", "terminal",
		"--no-browser",
	}

	// First run: full provisioning, same scripted answers as TestSetupEndToEnd.
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	stdin := strings.NewReader(strings.Join([]string{
		"y", "", "octocat", "octocat/hello", "", "", "n", "octocat", "", "", "n",
		"y", "y", "y", "y", "y", "y", "y", "", "n",
	}, "\n"))
	done := make(chan int, 1)
	go func() { done <- Run(args, stdin, stdout, stderr) }()

	// Play the browser: registration page, then the manifest callback.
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

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("initial setup exit code = %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("initial setup did not finish\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
	if len(deployCalls) != 1 {
		t.Fatalf("initial setup deploy calls = %v, want exactly one", deployCalls)
	}

	// Snapshot every external counter after the completed run.
	services.mu.Lock()
	countsBefore := map[string]int{}
	for k, v := range services.counts {
		countsBefore[k] = v
	}
	services.mu.Unlock()

	// Second run: resume on the fully completed installation. stdin is empty —
	// any prompt would fail the run — and any external call would move a counter.
	stdout2 := &syncBuffer{}
	stderr2 := &syncBuffer{}
	if code := Run(args, strings.NewReader(""), stdout2, stderr2); code != 0 {
		t.Fatalf("resume exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout2.String(), stderr2.String())
	}
	if !strings.Contains(stdout2.String(), "Setup finished") {
		t.Errorf("resume stdout missing the setup-finished report:\n%s", stdout2.String())
	}
	services.mu.Lock()
	for k, v := range services.counts {
		if countsBefore[k] != v {
			t.Errorf("resume made an external call to %s: count %d -> %d", k, countsBefore[k], v)
		}
	}
	services.mu.Unlock()
	if len(deployCalls) != 1 {
		t.Errorf("resume re-ran deploy: %v", deployCalls)
	}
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

func TestUpdateVersionIsOptional(t *testing.T) {
	services := newE2EServices(t)
	useReleasedCLIVersion(t)
	t.Setenv("MISTRAL_API_KEY", "test-key")
	var out, errOut bytes.Buffer
	code := Run([]string{
		"update", "--home", filepath.Join(t.TempDir(), "home"),
		"--github-api-url", services.ghSrv.URL,
		"--release-base-url", services.relSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
	}, strings.NewReader(""), &out, &errOut)
	if code != 1 {
		t.Errorf("exit = %d, want 1 (no existing installation)", code)
	}
	if !strings.Contains(errOut.String(), "no existing installation") {
		t.Errorf("stderr = %q, want an early installation error", errOut.String())
	}
	if got := services.count("worker.discovery"); got != 0 {
		t.Errorf("missing installation performed %d discovery calls, want zero", got)
	}
	if strings.Contains(out.String()+errOut.String(), "Worker update plan") {
		t.Errorf("missing installation rendered a plan: %q%s", out.String(), errOut.String())
	}
	if strings.Contains(errOut.String(), "update requires --release-version") {
		t.Errorf("stderr = %q, version must be optional", errOut.String())
	}
}

func TestSetupRejectsUnknownTheme(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "")
	var errOut bytes.Buffer
	code := Run([]string{"setup", "--home", t.TempDir(), "--theme", "sepia"}, strings.NewReader(""), &bytes.Buffer{}, &errOut)
	if code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "unknown theme") {
		t.Errorf("stderr = %q, want the unknown-theme error", errOut.String())
	}
}

// TestSetupAcceptsThemeValues proves --theme auto|light|dark passes flag
// validation and the run reaches the provisioning-key prompt — before any
// network call, browser or real user state (stdin is a pipe here, so the
// hidden key prompt refuses and the run stops).
func TestSetupAcceptsThemeValues(t *testing.T) {
	for _, theme := range []string{"auto", "light", "dark"} {
		t.Run(theme, func(t *testing.T) {
			t.Setenv("MISTRAL_API_KEY", "")
			var errOut bytes.Buffer
			code := Run([]string{"setup", "--home", t.TempDir(), "--theme", theme}, strings.NewReader(""), &bytes.Buffer{}, &errOut)
			if strings.Contains(errOut.String(), "unknown theme") {
				t.Fatalf("--theme %s rejected: %s", theme, errOut.String())
			}
			if code != 1 || !strings.Contains(errOut.String(), "MISTRAL_API_KEY") {
				t.Errorf("--theme %s: exit=%d stderr=%q, want the key-prompt refusal", theme, code, errOut.String())
			}
		})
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
		services.markDeployed()
		return "mistral-review-worker", nil
	}
	openBrowserFunc = func() func(string) error { return func(string) error { return nil } }
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home")
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	stdin := strings.NewReader(strings.Join([]string{
		"y", "", "octocat", "octocat/hello", "", "", "n", "octocat", "", "", "n",
		"y", "y", "y", "y", "y", "y", "y", "", "n",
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

// visitingOpenFunc simulates the auto-opened browser: every loopback URL the
// CLI opens is actually fetched, so the assistant records a visit before the
// engine starts. Non-loopback URLs are never fetched (no external calls).
func visitingOpenFunc(t *testing.T) func() func(string) error {
	t.Helper()
	return func() func(string) error {
		return func(u string) error {
			if !strings.HasPrefix(u, "http://127.0.0.1:") {
				return nil
			}
			resp, err := http.Get(u)
			if err != nil {
				return err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return nil
		}
	}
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
// only a web run that a browser actually visited keeps the assistant alive
// after the engine returns; terminal mode, runs no browser connected to and
// already-interrupted runs exit without extra delay. stdin being a terminal
// is deliberately not part of the signal.
func TestKeepAssistantForFinalPage(t *testing.T) {
	liveCtx := context.Background()
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name    string
		uiMode  string
		visited bool
		ctx     context.Context
		want    bool
	}{
		{"web run with a browser connected", "web", true, liveCtx, true},
		{"web run no browser connected (automation)", "web", false, liveCtx, false},
		{"web run already interrupted (Ctrl-C)", "web", true, cancelledCtx, false},
		{"terminal mode keeps no window", "terminal", true, liveCtx, false},
		{"terminal automation", "terminal", false, liveCtx, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := keepAssistantForFinalPage(tc.uiMode, tc.visited, tc.ctx); got != tc.want {
				t.Errorf("keepAssistantForFinalPage(%q, visited=%v, ctx.Err=%v) = %v, want %v",
					tc.uiMode, tc.visited, tc.ctx.Err() != nil, got, tc.want)
			}
		})
	}
}

// TestSetupWebInteractiveServesFinalErrorPageThenExits drives a real web run
// that fails fast (missing tools) with a browser actually connected (the
// auto-open fetches the loopback page, and stdin is NOT a terminal — piped
// automation style): the loopback assistant must stay up after the engine
// returns, serve the error page with the resume instructions, and let the run
// exit once the user closes the assistant — instead of killing the loopback
// before the browser sees anything.
func TestSetupWebInteractiveServesFinalErrorPageThenExits(t *testing.T) {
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
		done <- Run([]string{"setup", "--home", home, "--ui", "web"}, strings.NewReader(""), stdout, stderr)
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

// TestSetupWebInteractiveServesFinalSuccessPageThenExits drives a real web
// run whose steps are all already done (resume no-op) with a browser actually
// connected: the assistant serves the completion page with its close form,
// and the run exits 0 by itself when the bounded grace window after the first
// serve elapses.
func TestSetupWebInteractiveServesFinalSuccessPageThenExits(t *testing.T) {
	oldBrowser := openBrowserFunc
	t.Cleanup(func() { openBrowserFunc = oldBrowser })
	openBrowserFunc = visitingOpenFunc(t)
	// Leave enough scheduling headroom for the nonblocking alive check below
	// on loaded -race runners; the automatic bounded exit is still asserted.
	assistantCh := captureAssistant(t, time.Second, 5*time.Second)
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home")
	seedCompletedState(t, home)
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	done := make(chan int, 1)
	go func() {
		done <- Run([]string{"setup", "--home", home, "--ui", "web"}, strings.NewReader(""), stdout, stderr)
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
	if elapsed := time.Since(servedAt); elapsed > 3*time.Second {
		t.Errorf("run exited %v after the final page was served, want the ~1s grace window", elapsed)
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

// TestSetupWebNoBrowserConnectedExitsWithoutDelay proves the hang fix on the
// other side of the gating: even with a TERMINAL stdin (the old signal that
// wrongly entered the final-page window), a web run that no browser ever
// connected to exits as soon as the engine returns — it never waits out the
// bounded window.
func TestSetupWebNoBrowserConnectedExitsWithoutDelay(t *testing.T) {
	oldStdin := stdinIsTerminal
	t.Cleanup(func() { stdinIsTerminal = oldStdin })
	stdinIsTerminal = func(io.Reader) bool { return true } // a TTY, but no browser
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
		t.Fatal("run without any browser connected did not exit promptly (final-page window wrongly entered?)")
	}
	if strings.Contains(stdout.String(), "stays available briefly") {
		t.Error("run without a browser entered the interactive final-page window")
	}

	// The assistant was closed together with the run.
	select {
	case s := <-assistantCh:
		if s.Visited() {
			t.Error("assistant reports a visit although no browser connected")
		}
		closed := make(chan struct{})
		go func() { s.WaitClosed(context.Background()); close(closed) }()
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Error("assistant still alive after the run exited")
		}
	default:
		t.Error("assistant seam never used")
	}
}

// ---------------------------------------------------------------------------
// Update web mode: abort handler, accurate outcome, final-page lifecycle
// ---------------------------------------------------------------------------

// seedUpdateState persists a state that `mistral-review update` accepts: an
// existing installation with a recorded deployment target block.
func seedUpdateState(t *testing.T, home string) {
	t.Helper()
	store := state.NewStore(home)
	st := state.NewState(time.Now())
	st.Resources.GitHubAppID = 42
	st.Resources.DeploymentName = "mistral-review-worker"
	st.Resources.DeploymentBlock = json.RawMessage(`{"organizationId":"org-1","workspaceId":"ws-1","workflow":"mistral-review-worker"}`)
	if err := store.Save(st); err != nil {
		t.Fatalf("seed state: %v", err)
	}
}

// waitForStepStatus polls the persisted state until the step reaches the
// wanted status.
func waitForStepStatus(t *testing.T, home, id, want string) {
	t.Helper()
	store := state.NewStore(home)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st, err := store.Load()
		if err == nil {
			if rec := st.Steps[id]; rec != nil && rec.Status == want {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("step %s never reached status %s", id, want)
}

// blockingRunner blocks the first tool lookup until released, so a test can
// abort the run while the engine is mid-step. blocked is closed once the
// first lookup is actually parked inside the barrier, letting the test prove
// the engine was genuinely blocked — not merely marked in progress — when
// the abort arrived.
type blockingRunner struct {
	release chan struct{}
	blocked chan struct{}
	once    sync.Once
}

func (r *blockingRunner) LookPath(file string) (string, error) {
	r.once.Do(func() { close(r.blocked); <-r.release })
	return "", fmt.Errorf("not found")
}

func (r *blockingRunner) Output(name string, args ...string) (string, error) {
	return "", fmt.Errorf("not found")
}

// TestUpdateWebServesFinalErrorPageThenExits drives `update --ui web` with no
// existing installation: the engine refuses immediately, and because a browser
// actually connected (auto-open visit, piped stdin) the assistant serves the
// final error page with the UPDATE resume instructions until the user closes
// it. It also proves the abort handler is installed (an idle abort is honored
// instead of answering "no abort handler installed").
func TestUpdateWebServesFinalErrorPageThenExits(t *testing.T) {
	services := newE2EServices(t)
	useReleasedCLIVersion(t)
	oldBrowser := openBrowserFunc
	t.Cleanup(func() { openBrowserFunc = oldBrowser })
	openBrowserFunc = visitingOpenFunc(t)
	assistantCh := captureAssistant(t, time.Hour, time.Hour) // only the close click ends the window
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home") // empty: no existing installation
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	done := make(chan int, 1)
	go func() {
		done <- Run([]string{
			"update", "--home", home, "--release-version", "0.1.1", "--ui", "web",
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

	// The final error page is served while the run waits inside its window.
	html := pollFinalPage(t, assistant.URL(), "Update stopped")
	for _, want := range []string{
		"Update stopped",
		"no existing installation",
		"Resume the update",
		"mistral-review update --release-version 0.1.1",
		`action="/api/close"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("update error page missing %q", want)
		}
	}
	for _, unwanted := range []string{"Setup stopped", "Resume the setup"} {
		if strings.Contains(html, unwanted) {
			t.Errorf("update error page shows setup copy %q", unwanted)
		}
	}

	// The abort handler is installed: an idle abort (no prompt pending,
	// empty identifier) is honored, not refused with "no abort handler".
	resp, err := http.PostForm(assistant.URL()+"/api/abort", url.Values{"token": {assistant.Token()}})
	if err != nil {
		t.Fatalf("abort: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "abort requested") {
		t.Errorf("abort endpoint answered %q, want the honored-abort confirmation", body)
	}

	// The run is still alive inside the final-page window.
	select {
	case code := <-done:
		t.Fatalf("run exited early with code %d, want it to wait for the browser", code)
	default:
	}

	// The user closes the assistant from the final page: the run exits 1.
	resp, err = http.PostForm(assistant.URL()+"/api/close", url.Values{"token": {assistant.Token()}})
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
			t.Errorf("exit code = %d, want 1 (update failed)", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not exit after the assistant was closed")
	}
	if !strings.Contains(stderr.String(), "Update stopped") {
		t.Error("stderr missing the update-stopped report")
	}
	if !strings.Contains(stderr.String(), "Rerun `mistral-review update --release-version 0.1.1`") {
		t.Error("stderr missing the update resume command")
	}
}

// TestUpdateWebAbortCancelsRun proves the update abort button actually
// cancels the run (the nil-handler bug): with the engine blocked mid-step,
// an idle abort from the assistant page cancels the update context, the
// engine unwinds as interrupted, the final page shows the aborted update with
// its resume command, and closing the assistant exits the process non-zero.
func TestUpdateWebAbortCancelsRun(t *testing.T) {
	services := newE2EServices(t)
	useReleasedCLIVersion(t)
	oldRunner, oldBrowser := newRunner, openBrowserFunc
	t.Cleanup(func() { newRunner, openBrowserFunc = oldRunner, oldBrowser })
	runner := &blockingRunner{release: make(chan struct{}), blocked: make(chan struct{})}
	newRunner = func() preflight.Runner { return runner }
	openBrowserFunc = visitingOpenFunc(t)
	assistantCh := captureAssistant(t, time.Hour, time.Hour)
	t.Setenv("MISTRAL_API_KEY", "test-key")

	home := filepath.Join(t.TempDir(), "home")
	seedUpdateState(t, home)
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}

	done := make(chan int, 1)
	go func() {
		done <- Run([]string{
			"update", "--home", home, "--release-version", "0.1.1", "--ui", "web",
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

	// The engine is blocked inside the preflight step: the step is marked in
	// progress AND the first tool lookup is actually parked in the barrier.
	waitForStepStatus(t, home, provision.StepPreflight, state.StatusInProgress)
	select {
	case <-runner.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("engine never entered the runner barrier")
	}

	// The browser aborts the run from the assistant page (idle abort: no
	// prompt is pending, empty identifier).
	resp, err := http.PostForm(assistant.URL()+"/api/abort", url.Values{"token": {assistant.Token()}})
	if err != nil {
		t.Fatalf("abort: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("abort status = %d, want 200", resp.StatusCode)
	}

	// Release the blocked tool lookup: the engine unwinds with the
	// cancelled context.
	close(runner.release)

	// The final page shows the aborted update with its resume command.
	html := pollFinalPage(t, assistant.URL(), "Update aborted")
	for _, want := range []string{
		"Update aborted",
		"mistral-review update --release-version 0.1.1",
		`action="/api/close"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("aborted update page missing %q", want)
		}
	}

	// The engine unwound as interrupted, not as an ordinary failure: the step
	// stays pending (resumable) because no remote call was reached.
	store := state.NewStore(home)
	st, err := store.Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if rec := st.Steps[provision.StepPreflight]; rec == nil || rec.Status != state.StatusPending {
		t.Errorf("preflight record = %+v, want pending (interrupted before any remote call)", rec)
	}

	// No remote mutation: the abort landed in the read-only preflight, so no
	// fake service may have received a mutating call.
	for _, key := range []string{
		"conversions", "webhooks", "triggers", "secret.put",
		"hookconfig.PATCH", "hookconfig.PUT", "hookconfig.POST",
		"deployment.PATCH", "deployment.POST", "deployment.PUT", "deployment.DELETE",
	} {
		if got := services.count(key); got != 0 {
			t.Errorf("remote mutation %s: %d calls, want zero", key, got)
		}
	}

	// Dismiss via Close: the process exits non-zero.
	resp, err = http.PostForm(assistant.URL()+"/api/close", url.Values{"token": {assistant.Token()}})
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	resp.Body.Close()
	select {
	case code := <-done:
		if code == 0 {
			t.Error("exit code = 0, want non-zero (aborted update)")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not exit after the assistant was closed")
	}
	if !strings.Contains(stderr.String(), "Update stopped") {
		t.Error("stderr missing the update-stopped report")
	}
	if !strings.Contains(stderr.String(), "Rerun `mistral-review update --release-version 0.1.1`") {
		t.Error("stderr missing the update resume command")
	}
}

// TestUpdateTerminalReportsOutcomeAndResume proves the terminal update path
// prints an accurate outcome and resume instruction (previously it returned
// the bare engine error with no resume guidance).
func TestUpdateTerminalReportsOutcomeAndResume(t *testing.T) {
	services := newE2EServices(t)
	useReleasedCLIVersion(t)
	t.Setenv("MISTRAL_API_KEY", "test-key")
	home := filepath.Join(t.TempDir(), "home") // no existing installation
	var stdout, stderr bytes.Buffer
	code := Run([]string{
		"update", "--home", home, "--release-version", "0.1.1",
		"--github-api-url", services.ghSrv.URL,
		"--release-base-url", services.relSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
	}, strings.NewReader(""), &stdout, &stderr)
	if code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "Update stopped") {
		t.Errorf("stderr missing the update-stopped report:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "Rerun `mistral-review update --release-version 0.1.1`") {
		t.Errorf("stderr missing the update resume command:\n%s", stderr.String())
	}
}

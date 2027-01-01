package provision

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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

type fakeUI struct {
	mu             sync.Mutex
	confirmAnswers map[string]bool
	askAnswers     map[string]string
	defaultConfirm bool
	shows          []string
	manuals        []string
	fails          []string
	confirmCalls   []string
	askCalls       []string
}

func (f *fakeUI) Confirm(ctx context.Context, message string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.confirmCalls = append(f.confirmCalls, message)
	for sub, ans := range f.confirmAnswers {
		if strings.Contains(message, sub) {
			return ans, nil
		}
	}
	return f.defaultConfirm, nil
}

func (f *fakeUI) Ask(ctx context.Context, prompt, defaultValue string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.askCalls = append(f.askCalls, prompt)
	for sub, ans := range f.askAnswers {
		if strings.Contains(prompt, sub) {
			return ans, nil
		}
	}
	return defaultValue, nil
}

func (f *fakeUI) Show(ctx context.Context, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shows = append(f.shows, message)
}

func (f *fakeUI) Manual(ctx context.Context, step ManualStep) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.manuals = append(f.manuals, step.Title+"\n"+strings.Join(step.Instructions, "\n"))
	return nil
}

func (f *fakeUI) Fail(ctx context.Context, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fails = append(f.fails, err.Error())
}

func (f *fakeUI) allOutput() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, s := range f.shows {
		b.WriteString(s + "\n")
	}
	for _, s := range f.fails {
		b.WriteString(s + "\n")
	}
	for _, s := range f.confirmCalls {
		b.WriteString(s + "\n")
	}
	for _, s := range f.askCalls {
		b.WriteString(s + "\n")
	}
	for _, s := range f.manuals {
		b.WriteString(s + "\n")
	}
	return b.String()
}

type fakeBrowser struct {
	mu     sync.Mutex
	code   string
	err    error
	block  bool // block until ctx done (simulates a user who never finishes)
	opened []string
	states map[string]time.Time
}

func (b *fakeBrowser) Open(url string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.opened = append(b.opened, url)
	return nil
}

func (b *fakeBrowser) CallbackURL() string { return "http://127.0.0.1:9999/github/manifest/callback" }

func (b *fakeBrowser) RegisterManifestState(s string, expiresAt time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.states == nil {
		b.states = map[string]time.Time{}
	}
	b.states[s] = expiresAt
	return nil
}

func (b *fakeBrowser) WaitForManifestCode(ctx context.Context, s string) (string, error) {
	b.mu.Lock()
	_, ok := b.states[s]
	block := b.block
	code, err := b.code, b.err
	b.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("unknown state")
	}
	if block {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return code, err
}

func (b *fakeBrowser) RegistrationURL(m github.Manifest, s, creationURL string) (string, error) {
	return "http://127.0.0.1:9999/github/manifest/register?id=abc", nil
}

type fakeRunner struct {
	paths   map[string]string
	outputs map[string]string
}

func (f *fakeRunner) LookPath(file string) (string, error) {
	if p, ok := f.paths[file]; ok {
		return p, nil
	}
	return "", fmt.Errorf("not found")
}

func (f *fakeRunner) Output(name string, args ...string) (string, error) {
	key := name + " " + strings.Join(args, " ")
	if out, ok := f.outputs[key]; ok {
		return out, nil
	}
	return "", fmt.Errorf("unexpected command: %s", key)
}

func goodFakeRunner() *fakeRunner {
	return &fakeRunner{
		paths: map[string]string{"gh": "/bin/gh", "mistral": "/bin/mistral", "git": "/bin/git", "curl": "/bin/curl"},
		outputs: map[string]string{
			"gh --version":          "gh version 2.40.0",
			"mistral --version":     "mistral 0.26.1",
			"git --version":         "git version 2.43.0",
			"curl --version":        "curl 8.4.0",
			"gh auth status":        "github.com\n  ✓ Logged in to github.com account octocat\n",
			"mistral whoami --json": `{"signedIn":true,"expired":false,"apiKeySet":true}`,
			"mistral context show":  "-  Organization: My Org | Workspace: Default Workspace\n",
		},
	}
}

// fakeServices bundles the fake GitHub, Mistral and release servers with
// request counters.
type fakeServices struct {
	mu sync.Mutex

	githubSrv  *httptest.Server
	mistralSrv *httptest.Server
	releaseSrv *httptest.Server

	pemPEM []byte

	counts map[string]int
	bodies map[string][]map[string]any
	// log records every request across the fake services in order
	// ("<service> <METHOD> <path>") for call-ordering and request-count
	// assertions (explicit-pin validation ordering, early-refusal zero
	// request guarantees). pinMetadata holds the by-tag release metadata
	// served at /repos/mistral-review/workflow/releases/tags/v<version>,
	// keyed by version without the v prefix.
	log         []string
	pinMetadata map[string]string

	webhookFailures   int  // number of times POST /v1/webhooks returns 500 after recording
	webhookSecretLeak bool // echo the secret in error bodies (redaction test)
	deployCalls       []deployCall

	deploymentGetFails bool   // GET deployment returns 500
	deploymentGetBody  string // override GET deployment response body
	// deploymentSecrets tracks the current spec.secrets list of the fake
	// deployment, updated by PATCH and returned by GET, so the automatic
	// secrets provisioning (issue #12) can run its read-merge-write and
	// post-PATCH verification against a stateful fake.
	deploymentSecrets           []json.RawMessage
	deploymentPatched           bool
	deploymentExists            bool
	deploymentID                string
	deploymentWorkspaceID       string
	deploymentActive            bool
	deploymentWorkerCount       int
	deploymentActiveWorkerCount int
	deploymentStatusObject      bool
	deploymentStopped           bool
	deploymentPhase             string
	deploymentListBody          string
	deploymentListStatus        int
	secretPuts                  []string // recorded PUT /v1/secrets/workspaces/... names
	eventsResponses             []string // GET trigger events bodies, served in order (last repeats)
	eventsCalls                 int
	eventsFail                  bool // GET trigger events returns 500
	releaseAbsent               bool // release server returns 404 for every asset (worker release not published)
}

type deployCall struct {
	workDir, org, workspace string
	fromDisk                bool
}

const testManifest = `{"schemaVersion":4,"kind":"app","name":"mistral-review","modules":[{"type":"app","name":"worker","path":"apps/worker"}]}`

func buildArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newFakeServices(t *testing.T) *fakeServices {
	t.Helper()
	fs := &fakeServices{
		counts:       map[string]int{},
		bodies:       map[string][]map[string]any{},
		deploymentID: "dep-1", deploymentWorkspaceID: "ws-1",
		deploymentActive: true, deploymentWorkerCount: 1, deploymentActiveWorkerCount: 1,
		deploymentStatusObject: true, deploymentPhase: "active", deploymentListStatus: http.StatusOK,
		pinMetadata: map[string]string{
			"0.1.0": pinMetadataJSON("0.1.0", false, ""),
			"0.1.1": pinMetadataJSON("0.1.1", false, "minimum-cli-version: 0.1.0"),
		},
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	fs.pemPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})

	record := func(key string, r *http.Request) map[string]any {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		fs.counts[key]++
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		fs.bodies[key] = append(fs.bodies[key], body)
		return body
	}

	// --- Fake GitHub API ---
	ghMux := http.NewServeMux()
	ghMux.HandleFunc("/app-manifests/", func(w http.ResponseWriter, r *http.Request) {
		record("github.conversions", r)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"id": 42, "slug": "my-app", "client_id": "cid", "client_secret": "cs-secret", "webhook_secret": "wh-secret", "pem": %q}`, string(fs.pemPEM))
	})
	ghMux.HandleFunc("/app/hook/config", func(w http.ResponseWriter, r *http.Request) {
		record("github.hookconfig."+r.Method, r)
		fmt.Fprint(w, `{}`)
	})
	ghMux.HandleFunc("/app/installations", func(w http.ResponseWriter, r *http.Request) {
		record("github.installations", r)
		fmt.Fprint(w, `[{"id": 7, "account": {"login": "octocat"}, "repository_selection": "selected"}]`)
	})
	// By-tag worker release metadata for explicit-pin validation
	// (release.ValidatePinnedRelease). Unknown versions answer 404, which
	// the discoverer maps to "release does not exist".
	ghMux.HandleFunc("/repos/mistral-review/workflow/releases/tags/", func(w http.ResponseWriter, r *http.Request) {
		version := strings.TrimPrefix(r.URL.Path, "/repos/mistral-review/workflow/releases/tags/v")
		fs.mu.Lock()
		body, ok := fs.pinMetadata[version]
		fs.mu.Unlock()
		if r.Method != http.MethodGet || !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"not found"}`)
			return
		}
		fmt.Fprint(w, body)
	})
	fs.githubSrv = httptest.NewServer(fs.logMiddleware("github", ghMux))
	t.Cleanup(fs.githubSrv.Close)

	// --- Fake Mistral API ---
	iMux := http.NewServeMux()
	iMux.HandleFunc("/v1/webhooks", func(w http.ResponseWriter, r *http.Request) {
		body := record("mistral.webhooks", r)
		fs.mu.Lock()
		fail := fs.webhookFailures > 0
		if fail {
			fs.webhookFailures--
		}
		leak := fs.webhookSecretLeak
		fs.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			if leak {
				fmt.Fprintf(w, `{"error": "failed with secret %v"}`, body["secret"])
			} else {
				fmt.Fprint(w, `{"error": "boom"}`)
			}
			return
		}
		fmt.Fprint(w, `{"id": "wh-1", "url": "https://hooks.mistral.example/wh-1"}`)
	})
	iMux.HandleFunc("/v1/triggers", func(w http.ResponseWriter, r *http.Request) {
		record("mistral.triggers", r)
		fmt.Fprint(w, `{"id": "tr-1"}`)
	})
	iMux.HandleFunc("/v1/workflows/deployments", fs.serveDeploymentList)
	iMux.HandleFunc("/v1/workflows/deployments/mistral-review-worker", func(w http.ResponseWriter, r *http.Request) {
		// Read the body upfront so the PATCH handler can inspect it after
		// record() consumes the original reader.
		var bodyBytes []byte
		if r.Body != nil {
			bodyBytes, _ = io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}
		record("mistral.deployment."+r.Method, r)
		fs.mu.Lock()
		getFails := fs.deploymentGetFails
		getBody := fs.deploymentGetBody
		fs.mu.Unlock()
		if r.Method == http.MethodGet {
			if getFails {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"error": "boom"}`)
				return
			}
			if getBody != "" {
				fmt.Fprint(w, getBody)
				return
			}
			fs.mu.Lock()
			secrets := fs.deploymentSecrets
			fs.mu.Unlock()
			if secrets == nil {
				secrets = []json.RawMessage{json.RawMessage(`{"env_var_name": "EXISTING_VAR", "reference": "secret:workspace:existing-secret"}`)}
			}
			body, _ := json.Marshal(fs.deploymentDetailView(secrets))
			fmt.Fprint(w, string(body))
			return
		}
		if r.Method == http.MethodPatch {
			// Record the PATCHed bindings so a post-PATCH GET read-back
			// returns them (the automatic secrets flow verifies the result).
			var payload struct {
				Spec struct {
					Secrets []json.RawMessage `json:"secrets"`
				} `json:"spec"`
			}
			if err := json.Unmarshal(bodyBytes, &payload); err == nil && payload.Spec.Secrets != nil {
				fs.mu.Lock()
				fs.deploymentSecrets = payload.Spec.Secrets
				fs.deploymentPatched = true
				fs.mu.Unlock()
			}
			fmt.Fprint(w, `{}`)
			return
		}
		fmt.Fprint(w, `{}`)
	})
	// Fake workspace secrets PUT endpoint (issue #12): record the secret
	// name and return success. The value is never echoed back.
	iMux.HandleFunc("/v1/secrets/workspaces/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		record("mistral.secretPut", r)
		fs.mu.Lock()
		fs.secretPuts = append(fs.secretPuts, r.URL.Path)
		fs.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{}`)
	})
	iMux.HandleFunc("/v1/triggers/tr-1/events", func(w http.ResponseWriter, r *http.Request) {
		record("mistral.events", r)
		fs.mu.Lock()
		fail := fs.eventsFail
		var body string
		if fs.eventsCalls < len(fs.eventsResponses) {
			body = fs.eventsResponses[fs.eventsCalls]
		} else if len(fs.eventsResponses) > 0 {
			body = fs.eventsResponses[len(fs.eventsResponses)-1]
		} else {
			body = `{"data": []}`
		}
		fs.eventsCalls++
		fs.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error": "boom"}`)
			return
		}
		fmt.Fprint(w, body)
	})
	fs.mistralSrv = httptest.NewServer(fs.logMiddleware("mistral", iMux))
	t.Cleanup(fs.mistralSrv.Close)

	// --- Fake release server (v0.1.0, v0.1.1 and the v0.3.0-rc.1 prerelease) ---
	rMux := http.NewServeMux()
	for _, version := range []string{"0.1.0", "0.1.1", "0.3.0-rc.1"} {
		version := version
		archive := buildArchive(t, map[string]string{"mistral.json": testManifest, "apps/worker/main.py": "print('v" + version + "')"})
		sum := sha256.Sum256(archive)
		rMux.HandleFunc("/v"+version+"/"+release.ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
			fs.mu.Lock()
			absent := fs.releaseAbsent
			fs.mu.Unlock()
			if absent {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error": "not found"}`)
				return
			}
			fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), release.AssetName(version))
		})
		rMux.HandleFunc("/v"+version+"/"+release.AssetName(version), func(w http.ResponseWriter, r *http.Request) {
			fs.mu.Lock()
			absent := fs.releaseAbsent
			fs.mu.Unlock()
			if absent {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"error": "not found"}`)
				return
			}
			w.Write(archive)
		})
	}
	fs.releaseSrv = httptest.NewServer(fs.logMiddleware("release", rMux))
	t.Cleanup(fs.releaseSrv.Close)
	return fs
}

func (fs *fakeServices) serveDeploymentList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	status := fs.deploymentListStatus
	if status == 0 {
		status = http.StatusOK
	}
	if status != http.StatusOK {
		w.WriteHeader(status)
		fmt.Fprint(w, `{"error":"boom"}`)
		return
	}
	if fs.deploymentListBody != "" {
		fmt.Fprint(w, fs.deploymentListBody)
		return
	}
	deployments := []any{}
	if fs.deploymentExists {
		deployments = append(deployments, fs.deploymentViewLocked())
	}
	out, _ := json.Marshal(map[string]any{
		"deployments":  deployments,
		"next_cursor":  nil,
		"workspace_id": fs.deploymentWorkspaceID,
	})
	fmt.Fprint(w, string(out))
}

func (fs *fakeServices) deploymentViewLocked() map[string]any {
	phase := fs.deploymentPhase
	if phase == "" {
		if fs.deploymentActive {
			phase = "active"
		} else {
			phase = "inactive"
		}
	}
	// Documented DeploymentResponse shape: the managed service state lives
	// under "managed" — managed.status is the observed-state object and
	// managed.stopped is its sibling flag. There is no top-level status or
	// spec, and no item-level workspace_id (the list envelope carries it).
	managed := map[string]any{
		"service_id": "svc-1",
		"name":       "mistral-review-worker",
		"spec":       map[string]any{"type": "workflows_worker"},
		"stopped":    fs.deploymentStopped,
	}
	if fs.deploymentStatusObject {
		managed["status"] = map[string]any{"phase": phase}
	}
	return map[string]any{
		"id":                  fs.deploymentID,
		"name":                "mistral-review-worker",
		"created_at":          "2026-01-01T00:00:00Z",
		"updated_at":          "2026-01-01T00:00:00Z",
		"last_heartbeat":      "2026-01-01T00:00:00Z",
		"is_active":           fs.deploymentActive,
		"worker_count":        fs.deploymentWorkerCount,
		"active_worker_count": fs.deploymentActiveWorkerCount,
		"managed":             managed,
	}
}

func (fs *fakeServices) deploymentDetailView(secrets []json.RawMessage) map[string]any {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	view := fs.deploymentViewLocked()
	// Documented DeploymentDetailResponse shape: the bindings read back on
	// GET live at managed.spec.secrets.
	if managed, ok := view["managed"].(map[string]any); ok {
		if spec, ok := managed["spec"].(map[string]any); ok {
			spec["secrets"] = secrets
		}
	}
	view["workers"] = []any{}
	return view
}

func (fs *fakeServices) count(key string) int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.counts[key]
}

// logMiddleware records every request in order ("<service> <METHOD> <path>")
// before delegating, for call-ordering and request-count assertions.
func (fs *fakeServices) logMiddleware(service string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fs.mu.Lock()
		fs.log = append(fs.log, service+" "+r.Method+" "+r.URL.Path)
		fs.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

// requestLog returns a copy of the ordered request log.
func (fs *fakeServices) requestLog() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]string(nil), fs.log...)
}

// pinMetadataJSON builds by-tag release metadata for the fake GitHub API,
// mirroring the e2e stack's workerRelease shape.
func pinMetadataJSON(version string, prerelease bool, body string, extraAssets ...string) string {
	assets := []string{release.AssetName(version), release.ChecksumsFile}
	assets = append(assets, extraAssets...)
	assetJSON := make([]string, 0, len(assets))
	for _, a := range assets {
		assetJSON = append(assetJSON, fmt.Sprintf(`{"name":%q}`, a))
	}
	return fmt.Sprintf(`{"tag_name":%q,"name":%q,"draft":false,"prerelease":%t,"published_at":"2024-01-01T00:00:00Z","body":%q,"assets":[%s]}`,
		"v"+version, "v"+version, prerelease, body, strings.Join(assetJSON, ","))
}

func (fs *fakeServices) lastBody(key string) map[string]any {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	bodies := fs.bodies[key]
	if len(bodies) == 0 {
		return nil
	}
	return bodies[len(bodies)-1]
}

// harness bundles everything a test needs.
type harness struct {
	t       *testing.T
	fs      *fakeServices
	ui      *fakeUI
	browser *fakeBrowser
	store   *state.Store
	logBuf  *bytes.Buffer
	deps    Deps
}

// writeFakeDeploymentBlock simulates the real deploy tool: after a deploy it
// writes the complete deployment target block into the extracted
// mistral.json of the work directory.
func writeFakeDeploymentBlock(t *testing.T, workDir string) {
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

func newHarness(t *testing.T) *harness {
	t.Helper()
	fs := newFakeServices(t)
	ui := &fakeUI{
		confirmAnswers: map[string]bool{
			"automatic reviews on pull request": false,
			"Customize review budgets":          false,
			"Test a first review":               false,
		},
		askAnswers: map[string]string{
			"owner type":              "user",
			"owner login":             "octocat",
			"Repositories to review":  "octocat/hello",
			"Allowed trigger authors": "octocat",
		},
		defaultConfirm: true,
	}
	browser := &fakeBrowser{code: "code-123"}
	store := state.NewStore(filepath.Join(t.TempDir(), "home"))
	logBuf := &bytes.Buffer{}

	ghClient := github.NewClient()
	ghClient.APIBase = fs.githubSrv.URL
	ghClient.HTTP = fs.githubSrv.Client()

	iClient := mistralapi.NewClient("test-mistral-key")
	iClient.BaseURL = fs.mistralSrv.URL
	iClient.HTTP = fs.mistralSrv.Client()

	fetcher := release.Fetcher{BaseURL: fs.releaseSrv.URL, HTTP: fs.releaseSrv.Client()}

	deps := Deps{
		Store:   store,
		Runner:  goodFakeRunner(),
		Release: fetcher,
		GitHub:  ghClient,
		Mistral: iClient,
		// Official metadata source for explicit-pin validation in the
		// release step, plus a released CLI version for marker checks.
		WorkerReleases: release.Discoverer{APIBase: fs.githubSrv.URL, HTTP: fs.githubSrv.Client()},
		CLIVersion:     "9.9.9",
		Deploy: func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
			fs.mu.Lock()
			fs.deployCalls = append(fs.deployCalls, deployCall{workDir: workDir, org: org, workspace: workspace, fromDisk: fromDisk})
			fs.mu.Unlock()
			writeFakeDeploymentBlock(t, workDir)
			fs.mu.Lock()
			fs.deploymentExists = true
			fs.mu.Unlock()
			return "mistral-review-worker", nil
		},
		UI:      ui,
		Browser: browser,
		Log:     logBuf,
	}
	return &harness{t: t, fs: fs, ui: ui, browser: browser, store: store, logBuf: logBuf, deps: deps}
}

func (h *harness) newEngine(t *testing.T) *Engine {
	t.Helper()
	engine, err := New(h.deps)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	return engine
}

func (h *harness) runSetup(t *testing.T, engine *Engine) error {
	t.Helper()
	return engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true})
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestSetupHappyPath(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// Every step done.
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range SetupSteps {
		if st.Steps[id] == nil || st.Steps[id].Status != state.StatusDone {
			t.Errorf("step %s status = %+v", id, st.Steps[id])
		}
	}

	// Exactly one creation per remote resource.
	for key, want := range map[string]int{
		"github.conversions":      1,
		"mistral.webhooks":        1,
		"mistral.triggers":        1,
		"github.hookconfig.PATCH": 1,
	} {
		if got := h.fs.count(key); got != want {
			t.Errorf("count %s = %d, want %d", key, got, want)
		}
	}

	// Deploy called once with the confirmed target.
	h.fs.mu.Lock()
	deploys := append([]deployCall(nil), h.fs.deployCalls...)
	h.fs.mu.Unlock()
	if len(deploys) != 1 {
		t.Fatalf("deploy calls = %d", len(deploys))
	}
	if deploys[0].org != "My Org" || deploys[0].workspace != "Default Workspace" || !deploys[0].fromDisk {
		t.Errorf("bad deploy call: %+v", deploys[0])
	}

	// Secrets PATCH preserves the existing binding and adds the credentials.
	patchBody := h.fs.lastBody("mistral.deployment.PATCH")
	spec, ok := patchBody["spec"].(map[string]any)
	if !ok {
		t.Fatalf("patch body missing spec: %v", patchBody)
	}
	secrets, ok := spec["secrets"].([]any)
	if !ok {
		t.Fatalf("patch body missing secrets: %v", spec)
	}
	names := map[string]bool{}
	for _, s := range secrets {
		names[s.(map[string]any)["env_var_name"].(string)] = true
	}
	for _, want := range []string{"EXISTING_VAR", "GITHUB_APP_ID", "GITHUB_APP_PRIVATE_KEY", "GITHUB_APP_BOT_LOGIN", "TRIGGER_KEYWORD", "ALLOWED_REPOSITORIES", "ALLOWED_TRIGGER_AUTHORS"} {
		if !names[want] {
			t.Errorf("binding %s missing from PATCH: %v", want, names)
		}
	}

	// Trigger targets the workflow name, not the deployment name.
	triggerBody := h.fs.lastBody("mistral.triggers")
	action := triggerBody["action"].(map[string]any)
	if action["primitive_id"] != "mistral-review" {
		t.Errorf("trigger primitive_id = %v", action["primitive_id"])
	}
	if triggerBody["event_source_id"] != "wh-1" {
		t.Errorf("trigger event_source_id = %v", triggerBody["event_source_id"])
	}

	// Hook config points at the Mistral webhook URL with the same secret.
	hookBody := h.fs.lastBody("github.hookconfig.PATCH")
	if hookBody["url"] != "https://hooks.mistral.example/wh-1" || hookBody["content_type"] != "json" || hookBody["secret"] != "wh-secret" {
		t.Errorf("bad hook config: %v", hookBody)
	}

	// Resources recorded.
	if st.Resources.GitHubAppID != 42 || st.Resources.GitHubAppSlug != "my-app" {
		t.Errorf("bad app resources: %+v", st.Resources)
	}
	if st.Resources.WebhookID != "wh-1" || st.Resources.TriggerID != "tr-1" || st.Resources.InstallationID != 7 {
		t.Errorf("bad resources: %+v", st.Resources)
	}
	if st.Resources.BotLogin != "my-app[bot]" || st.Resources.TriggerKeyword != "@my-app" {
		t.Errorf("bad bot identity: %+v", st.Resources)
	}

	// Credentials stored with user-only permissions, state file without any secret value.
	credPath := filepath.Join(h.store.Dir(), state.CredentialsFile)
	if err := state.CheckFilePermissions(credPath); err != nil {
		t.Errorf("credentials permissions: %v", err)
	}
	assertNoSecretsAnywhere(t, h, "wh-secret", "cs-secret", string(h.fs.pemPEM), "test-mistral-key")

	// The app-installation manual step remains, while secrets use the
	// verified automatic path with namespaced PUTs and a stable-ID record.
	joined := strings.Join(h.ui.manuals, " | ")
	if !strings.Contains(joined, "Install the GitHub App") {
		t.Errorf("app installation manual step not surfaced: %v", h.ui.manuals)
	}
	if len(h.fs.secretPuts) == 0 {
		t.Fatal("automatic setup sent no workspace-secret PUTs")
	}
	metadata, err := ReadWorkspaceSecretMetadata(st.Config)
	if err != nil {
		t.Fatal(err)
	}
	if metadata.Binding == nil || !metadata.Binding.Verified || metadata.Binding.DeploymentID != "dep-1" {
		t.Errorf("automatic binding was not verified against the stable deployment ID: %+v", metadata.Binding)
	}
	for _, envVar := range []string{"ALLOWED_REPOSITORIES", "ALLOWED_TRIGGER_AUTHORS"} {
		name, nameErr := mistralapi.WorkspaceSecretName(metadata.Namespace, envVar)
		if nameErr != nil {
			t.Fatal(nameErr)
		}
		found := false
		for _, path := range h.fs.secretPuts {
			if strings.HasSuffix(path, "/"+name) {
				found = true
			}
		}
		if !found {
			t.Errorf("automatic PUT for %s (%s) was not observed", envVar, name)
		}
	}
	// Mentions displayed in the summary.
	if !strings.Contains(h.ui.allOutput(), "@my-app review") || !strings.Contains(h.ui.allOutput(), "@my-app security") {
		t.Error("summary should display normal and security mentions")
	}
}

func TestSetupResumeSkipsCompletedSteps(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	before := map[string]int{
		"github.conversions": h.fs.count("github.conversions"),
		"mistral.webhooks":   h.fs.count("mistral.webhooks"),
		"mistral.triggers":   h.fs.count("mistral.triggers"),
	}
	deploysBefore := len(h.fs.deployCalls)

	// A fresh engine on the same store resumes: everything is skipped.
	engine2 := h.newEngine(t)
	if err := h.runSetup(t, engine2); err != nil {
		t.Fatalf("resume setup: %v", err)
	}
	for key, want := range before {
		if got := h.fs.count(key); got != want {
			t.Errorf("resume re-created %s: count %d -> %d", key, want, got)
		}
	}
	if len(h.fs.deployCalls) != deploysBefore {
		t.Errorf("resume re-ran deploy: %d -> %d", deploysBefore, len(h.fs.deployCalls))
	}
}

func TestSetupInterruptAndResume(t *testing.T) {
	h := newHarness(t)
	h.browser.block = true // user never completes the manifest flow

	engine := h.newEngine(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- engine.Setup(ctx, SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true})
	}()
	// Wait until the github_app step is in progress, then interrupt.
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := h.store.Load()
		if st != nil && st.Steps[StepGitHubApp] != nil && st.Steps[StepGitHubApp].Status == state.StatusInProgress {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("github_app step never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("expected interruption error")
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	// The manifest flow had been opened: the browser may already have
	// created the App, so the interruption is AMBIGUOUS — the step is
	// marked failed (not pending) and the duplicate guard must fire on
	// resume.
	rec := st.Steps[StepGitHubApp]
	if got := rec.Status; got != state.StatusFailed {
		t.Errorf("interrupted step status = %q, want failed (ambiguous)", got)
	}
	if !strings.Contains(rec.Detail, "ambiguous") {
		t.Errorf("interrupted step detail = %q, want ambiguous marker", rec.Detail)
	}
	if h.fs.count("github.conversions") != 0 {
		t.Error("no conversion should have happened during the interrupted attempt")
	}

	// Resume with a cooperative browser: the duplicate guard fires first
	// (the default confirm answers yes — no App was really created in the
	// fake), then the flow completes without duplicates.
	h.browser.block = false
	engine2 := h.newEngine(t)
	if err := h.runSetup(t, engine2); err != nil {
		t.Fatalf("resume: %v", err)
	}
	guardSeen := false
	for _, c := range h.ui.confirmCalls {
		if strings.Contains(c, "SECOND App") {
			guardSeen = true
		}
	}
	if !guardSeen {
		t.Error("the duplicate-App guard should fire on resume after an ambiguous interruption")
	}
	if got := h.fs.count("github.conversions"); got != 1 {
		t.Errorf("conversions = %d, want exactly 1", got)
	}
	if got := h.fs.count("mistral.webhooks"); got != 1 {
		t.Errorf("webhooks = %d, want exactly 1", got)
	}
}

// TestInterruptBeforeRemoteCallStaysPending proves an interruption BEFORE
// any remote call leaves the step pending for a clean resume.
func TestInterruptBeforeRemoteCallStaysPending(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- engine.runStep(ctx, StepPreflight, func(ctx context.Context) error {
			<-ctx.Done() // blocked locally, no remote call marked
			return ctx.Err()
		})
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("expected interruption error")
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := st.Steps[StepPreflight].Status; got != state.StatusPending {
		t.Errorf("status = %q, want pending (no remote call was reached)", got)
	}
}

// TestInterruptDuringPostIsAmbiguous proves an interruption while a remote
// POST may be in flight marks the step failed so the guard fires on resume.
func TestInterruptDuringPostIsAmbiguous(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- engine.runStep(ctx, StepWebhook, func(ctx context.Context) error {
			if err := engine.markRemoteCall(StepWebhook); err != nil {
				return err
			}
			<-ctx.Done() // cancelled while the POST may be in flight
			return ctx.Err()
		})
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("expected interruption error")
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	rec := st.Steps[StepWebhook]
	if rec.Status != state.StatusFailed || !strings.Contains(rec.Detail, "ambiguous") {
		t.Errorf("status = %q detail = %q, want failed+ambiguous", rec.Status, rec.Detail)
	}
	// On resume the guard sees the ambiguous attempt.
	engine2 := h.newEngine(t)
	err = engine2.runStep(context.Background(), StepWebhook, func(ctx context.Context) error {
		if !engine2.ambiguous(StepWebhook) {
			t.Error("guard should see the interrupted POST as ambiguous")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("resume runStep: %v", err)
	}
}

// TestCrashInProgressTriggersGuard simulates a process crash while a step
// was in_progress after its remote call: the persisted marker must make the
// next run treat the attempt as ambiguous.
func TestCrashInProgressTriggersGuard(t *testing.T) {
	h := newHarness(t)
	st, err := h.store.LoadOrNew()
	if err != nil {
		t.Fatal(err)
	}
	st.Steps[StepTrigger] = &state.StepRecord{
		Status:       state.StatusInProgress,
		RemoteCalled: true,
		UpdatedAt:    time.Now(),
	}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	engine := h.newEngine(t)
	err = engine.runStep(context.Background(), StepTrigger, func(ctx context.Context) error {
		if !engine.ambiguous(StepTrigger) {
			t.Error("crashed in_progress attempt with remote call must be ambiguous")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("runStep: %v", err)
	}
}

// TestCrashBeforeRemoteCallIsNotAmbiguous is the counterpart: a crash
// before any remote call must NOT trigger the duplicate guard.
func TestCrashBeforeRemoteCallIsNotAmbiguous(t *testing.T) {
	h := newHarness(t)
	st, err := h.store.LoadOrNew()
	if err != nil {
		t.Fatal(err)
	}
	st.Steps[StepTrigger] = &state.StepRecord{
		Status:       state.StatusInProgress,
		RemoteCalled: false,
		UpdatedAt:    time.Now(),
	}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	engine := h.newEngine(t)
	err = engine.runStep(context.Background(), StepTrigger, func(ctx context.Context) error {
		if engine.ambiguous(StepTrigger) {
			t.Error("crash before any remote call must not be ambiguous")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("runStep: %v", err)
	}
}

// TestRunStepSaveErrorStopsBeforeAction proves a persistence failure at
// step start stops the run BEFORE the step function executes.
func TestRunStepSaveErrorStopsBeforeAction(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	// A regular file at the store path makes every persist fail on all OSes;
	// Unix mode bits do not enforce Windows directory ACLs.
	if err := os.WriteFile(h.store.Dir(), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	called := false
	err := engine.runStep(context.Background(), StepPreflight, func(ctx context.Context) error {
		called = true
		return nil
	})
	if err == nil {
		t.Fatal("expected a save error")
	}
	if called {
		t.Error("step function must not run when its start cannot be persisted")
	}
}

func TestSetupRefusalCreatesNothing(t *testing.T) {
	h := newHarness(t)
	h.ui.confirmAnswers["Confirm the deployment target"] = false
	engine := h.newEngine(t)
	err := h.runSetup(t, engine)
	if err == nil {
		t.Fatal("expected refusal error")
	}
	for _, key := range []string{"github.conversions", "mistral.webhooks", "mistral.triggers"} {
		if h.fs.count(key) != 0 {
			t.Errorf("%s called despite refusal", key)
		}
	}
	if len(h.fs.deployCalls) != 0 {
		t.Error("deploy called despite refusal")
	}
	st, _ := h.store.Load()
	if st.Steps[StepPreflight].Status != state.StatusFailed {
		t.Errorf("preflight status = %q", st.Steps[StepPreflight].Status)
	}
}

// TestSetupFailsWhenWorkerReleaseAbsent drives the REAL engine against fake
// services whose release server returns 404 for every worker asset (the
// worker release is not published). The setup must fail at the release step
// WITHOUT creating any remote resource: no GitHub App conversion, no
// webhook, no trigger, no deploy. This is the engine-level guarantee that
// docs/provisioning.md step 3 describes for AI agents.
func TestSetupFailsWhenWorkerReleaseAbsent(t *testing.T) {
	h := newHarness(t)
	h.fs.releaseAbsent = true
	engine := h.newEngine(t)
	err := h.runSetup(t, engine)
	if err == nil {
		t.Fatal("expected setup to fail when the worker release is absent")
	}

	// No remote resource may have been created: the release step gates
	// everything after it.
	for _, key := range []string{
		"github.conversions",
		"mistral.webhooks",
		"mistral.triggers",
		"github.hookconfig.PATCH",
		"github.installations",
		"mistral.deployment.PATCH",
	} {
		if got := h.fs.count(key); got != 0 {
			t.Errorf("%s called %d times despite absent worker release", key, got)
		}
	}
	if len(h.fs.deployCalls) != 0 {
		t.Errorf("deploy called %d times despite absent worker release", len(h.fs.deployCalls))
	}

	// The release step must be the one that failed; preflight and config
	// (read-only / local-only) may have completed.
	st, _ := h.store.Load()
	if st.Steps[StepRelease] == nil || st.Steps[StepRelease].Status != state.StatusFailed {
		t.Errorf("release step status = %+v, want failed", st.Steps[StepRelease])
	}
	// No resource identifier may be recorded.
	if st.Resources.GitHubAppID != 0 || st.Resources.WebhookID != "" || st.Resources.TriggerID != "" || st.Resources.DeploymentName != "" {
		t.Errorf("resources recorded despite absent worker release: %+v", st.Resources)
	}
}

func TestSetupMissingToolBlocksPreflight(t *testing.T) {
	h := newHarness(t)
	delete(h.deps.Runner.(*fakeRunner).paths, "mistral")
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err == nil {
		t.Fatal("expected missing tool error")
	}
	if h.fs.count("github.conversions") != 0 || len(h.fs.deployCalls) != 0 {
		t.Error("no remote call should happen when preflight fails")
	}
	if !strings.Contains(h.ui.allOutput(), "MISSING") {
		t.Error("missing tool should be explained")
	}
}

func TestWebhookAmbiguousFailureResumeNoDuplicate(t *testing.T) {
	h := newHarness(t)
	// First attempt: the server records the creation but answers 500.
	h.fs.webhookFailures = 1
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err == nil {
		t.Fatal("expected webhook failure")
	}
	if got := h.fs.count("mistral.webhooks"); got != 1 {
		t.Fatalf("webhook POSTs = %d", got)
	}

	// Resume: the user provides the ID and URL of the webhook that was
	// actually created; the installer must not POST again.
	h.ui.askAnswers["paste its ID"] = "wh-1"
	h.ui.askAnswers["Paste the URL of that existing webhook"] = "https://hooks.mistral.example/wh-1"
	engine2 := h.newEngine(t)
	if err := h.runSetup(t, engine2); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got := h.fs.count("mistral.webhooks"); got != 1 {
		t.Errorf("duplicate webhook created: POSTs = %d", got)
	}
	st, _ := h.store.Load()
	if st.Resources.WebhookID != "wh-1" || !st.Resources.WebhookPreexisting {
		t.Errorf("webhook not recorded as reused: %+v", st.Resources)
	}
}

func TestUpdatePreservesInstallation(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	credsBefore, err := os.ReadFile(filepath.Join(h.store.Dir(), state.CredentialsFile))
	if err != nil {
		t.Fatal(err)
	}

	engine2 := h.newEngine(t)
	err = engine2.Update(context.Background(), UpdateOptions{ReleaseVersion: "0.1.1", FromDisk: true})
	if err != nil {
		t.Fatalf("update: %v", err)
	}

	// No new App, webhook or trigger.
	for _, key := range []string{"github.conversions", "mistral.webhooks", "mistral.triggers", "github.hookconfig.PATCH"} {
		if got := h.fs.count(key); got != 1 {
			t.Errorf("update re-created %s: count = %d", key, got)
		}
	}
	// The worker was redeployed on the same confirmed stable target IDs.
	if len(h.fs.deployCalls) != 2 {
		t.Fatalf("deploy calls = %d, want 2", len(h.fs.deployCalls))
	}
	if h.fs.deployCalls[1].org != "org-1" || h.fs.deployCalls[1].workspace != "ws-1" {
		t.Errorf("update changed target: %+v", h.fs.deployCalls[1])
	}
	// The new release was fetched and recorded.
	st, _ := h.store.Load()
	if st.Resources.ReleaseVersion != "0.1.1" {
		t.Errorf("release version = %q", st.Resources.ReleaseVersion)
	}
	// Credentials untouched.
	credsAfter, _ := os.ReadFile(filepath.Join(h.store.Dir(), state.CredentialsFile))
	if !bytes.Equal(credsBefore, credsAfter) {
		t.Error("update modified the credentials file")
	}
	if st.Resources.GitHubAppID != 42 {
		t.Errorf("update changed the GitHub App: %+v", st.Resources)
	}
}

func TestUpdateRequiresExistingInstallation(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	err := engine.Update(context.Background(), UpdateOptions{ReleaseVersion: "0.1.1"})
	if err == nil || !strings.Contains(err.Error(), "run setup first") {
		t.Fatalf("expected 'run setup first' error, got %v", err)
	}
}

func TestSecretsNeverLeak(t *testing.T) {
	h := newHarness(t)
	// The fake Mistral echoes the webhook secret in its error body.
	h.fs.webhookSecretLeak = true
	h.fs.webhookFailures = 1
	engine := h.newEngine(t)
	err := h.runSetup(t, engine)
	if err == nil {
		t.Fatal("expected failure")
	}
	// The returned error itself must be redacted.
	if strings.Contains(err.Error(), "wh-secret") {
		t.Errorf("returned error leaks the secret: %v", err)
	}
	assertNoSecretsAnywhere(t, h, "wh-secret", "cs-secret", string(h.fs.pemPEM), "test-mistral-key")
}

func TestAutoReviewOptInShowsCostWarning(t *testing.T) {
	h := newHarness(t)
	h.ui.confirmAnswers["automatic reviews on pull request"] = true
	h.ui.askAnswers["Which pull_request actions"] = "opened"
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	out := h.ui.allOutput()
	if !strings.Contains(out, "cost") {
		t.Error("cost explanation was not shown before enabling automatic reviews")
	}
	// The trigger config now includes pull_request events.
	st, _ := h.store.Load()
	raw, _ := json.Marshal(st.Config["answers"])
	if !strings.Contains(string(raw), "pull_request") {
		t.Errorf("config should include pull_request events: %s", raw)
	}
	// The chosen action set differs from the worker default, so it must be
	// bound as an override.
	patchBody := h.fs.lastBody("mistral.deployment.PATCH")
	spec := patchBody["spec"].(map[string]any)
	found := false
	for _, s := range spec["secrets"].([]any) {
		if s.(map[string]any)["env_var_name"] == "TRIGGER_ACTIONS" {
			found = true
		}
	}
	if !found {
		t.Error("TRIGGER_ACTIONS binding missing after opt-in with a non-default action set")
	}
}

func TestAllowAllTransmitsWildcardOnlyOnExplicitChoice(t *testing.T) {
	h := newHarness(t)
	// Explicit global authorization for both allowlists.
	h.ui.askAnswers["Repositories to review"] = ""
	h.ui.askAnswers["Allowed trigger authors"] = ""
	h.ui.confirmAnswers["Allow ALL repositories"] = true
	h.ui.confirmAnswers["Allow ALL authors"] = true
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// The automatic PUT values, not merely the displayed instructions, must
	// carry the explicit wildcard for both allowlists.
	h.fs.mu.Lock()
	putBodies := append([]map[string]any(nil), h.fs.bodies["mistral.secretPut"]...)
	putPaths := append([]string(nil), h.fs.secretPuts...)
	h.fs.mu.Unlock()
	wildcard := map[string]bool{}
	for i, path := range putPaths {
		if i >= len(putBodies) || putBodies[i]["value"] != "*" {
			continue
		}
		if strings.HasSuffix(path, "-allowed-repositories") {
			wildcard["repositories"] = true
		}
		if strings.HasSuffix(path, "-allowed-trigger-authors") {
			wildcard["authors"] = true
		}
	}
	if !wildcard["repositories"] || !wildcard["authors"] {
		t.Errorf("automatic allowlist PUTs did not preserve both explicit wildcards: paths=%v wildcard=%v", putPaths, wildcard)
	}
	// The explanations of the global authorization were shown.
	out := h.ui.allOutput()
	if !strings.Contains(out, "installed repositories only") {
		t.Error("the repository global authorization must explain 'installed repositories only'")
	}
	// Both allowlist bindings are transmitted to the worker.
	patchBody := h.fs.lastBody("mistral.deployment.PATCH")
	spec := patchBody["spec"].(map[string]any)
	names := map[string]bool{}
	for _, s := range spec["secrets"].([]any) {
		names[s.(map[string]any)["env_var_name"].(string)] = true
	}
	for _, want := range []string{"ALLOWED_REPOSITORIES", "ALLOWED_TRIGGER_AUTHORS"} {
		if !names[want] {
			t.Errorf("binding %s missing from PATCH: %v", want, names)
		}
	}
	// The persisted config records the explicit choice.
	st, _ := h.store.Load()
	raw, _ := json.Marshal(st.Config["answers"])
	if !strings.Contains(string(raw), `"allowAllRepositories":true`) || !strings.Contains(string(raw), `"allowAllAuthors":true`) {
		t.Errorf("config should record the explicit allow-all choices: %s", raw)
	}
}

func TestGitHubAppRetryAsksAboutDuplicate(t *testing.T) {
	h := newHarness(t)
	// First attempt fails at the conversion (ambiguous: the App may exist).
	h.fs.mu.Lock()
	h.fs.counts["github.conversions"] = 0
	h.fs.mu.Unlock()
	h.browser.err = fmt.Errorf("conversion failed")
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err == nil {
		t.Fatal("expected github_app failure")
	}
	// Resume: the duplicate-awareness confirm appears; refusing stops safely.
	h.browser.err = nil
	h.ui.confirmAnswers["SECOND App"] = false
	engine2 := h.newEngine(t)
	err := h.runSetup(t, engine2)
	if err == nil || !strings.Contains(err.Error(), "duplicate App") {
		t.Fatalf("expected duplicate-app stop, got %v", err)
	}
	if h.fs.count("github.conversions") != 0 {
		t.Error("no conversion should happen after refusing the duplicate warning")
	}
}

// ---------------------------------------------------------------------------
// Item 1 — update: deployment block persistence, reinjection, staged commit
// ---------------------------------------------------------------------------

func TestSetupPersistsDeploymentBlockOutsideWorkDir(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Resources.DeploymentBlock) == 0 {
		t.Fatal("the real deployment block must be persisted in the state store")
	}
	if !strings.Contains(string(st.Resources.DeploymentBlock), "org-1") {
		t.Errorf("unexpected block content: %s", st.Resources.DeploymentBlock)
	}
	// The block lives in state.json, not only inside the work directory.
	stateData, err := os.ReadFile(filepath.Join(h.store.Dir(), state.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stateData), "deploymentBlock") {
		t.Error("state.json should carry the deploymentBlock")
	}
}

func TestUpdateReinjectsPersistedBlockBeforeDeploy(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	st, _ := h.store.Load()
	oldWorkDir := st.Resources.WorkDir

	// Capture the manifest as the deploy sees it on update.
	var manifestAtDeploy map[string]json.RawMessage
	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		data, err := os.ReadFile(filepath.Join(workDir, release.ManifestFile))
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(data, &manifestAtDeploy); err != nil {
			return "", err
		}
		writeFakeDeploymentBlock(t, workDir)
		return "mistral-review-worker", nil
	}

	engine2 := h.newEngine(t)
	if err := engine2.Update(context.Background(), UpdateOptions{ReleaseVersion: "0.1.1", FromDisk: true}); err != nil {
		t.Fatalf("update: %v", err)
	}
	block, ok := manifestAtDeploy["deployment"]
	if !ok {
		t.Fatal("the clean extraction must carry the reinjected deployment block at deploy time")
	}
	// Semantic comparison: MarshalIndent may re-indent raw JSON, the content
	// must be exactly the persisted block, unknown fields included.
	var gotBlock, wantBlock any
	if err := json.Unmarshal(block, &gotBlock); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(st.Resources.DeploymentBlock, &wantBlock); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotBlock, wantBlock) {
		t.Errorf("reinjected block = %s, want exactly the persisted %s", block, st.Resources.DeploymentBlock)
	}
	// The active release changed only after the successful deploy.
	st2, _ := h.store.Load()
	if st2.Resources.ReleaseVersion != "0.1.1" {
		t.Errorf("release version = %q, want 0.1.1", st2.Resources.ReleaseVersion)
	}
	if st2.Resources.WorkDir == oldWorkDir {
		t.Error("work dir should point at the new extraction after a successful update")
	}
}

func TestUpdateFailedDeployKeepsActiveState(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	st, _ := h.store.Load()
	oldVersion, oldWorkDir, oldSHA := st.Resources.ReleaseVersion, st.Resources.WorkDir, st.Resources.ReleaseSHA256

	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		return "", fmt.Errorf("deploy boom")
	}
	engine2 := h.newEngine(t)
	if err := engine2.Update(context.Background(), UpdateOptions{ReleaseVersion: "0.1.1", FromDisk: true}); err == nil {
		t.Fatal("expected update failure")
	}
	st2, _ := h.store.Load()
	if st2.Resources.ReleaseVersion != oldVersion || st2.Resources.WorkDir != oldWorkDir || st2.Resources.ReleaseSHA256 != oldSHA {
		t.Errorf("active state changed despite the failed update: version=%q workdir=%q",
			st2.Resources.ReleaseVersion, st2.Resources.WorkDir)
	}
}

// TestUpdateFailedDeployKeepsActiveStatePrerelease mirrors the stable
// failed-deploy guarantee for a prerelease target: the active installation
// stays untouched and the pending target preserves the FULL RC string for a
// later resume.
func TestUpdateFailedDeployKeepsActiveStatePrerelease(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	st, _ := h.store.Load()
	oldVersion, oldWorkDir, oldSHA := st.Resources.ReleaseVersion, st.Resources.WorkDir, st.Resources.ReleaseSHA256

	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		return "", fmt.Errorf("deploy boom")
	}
	engine2 := h.newEngine(t)
	if err := engine2.Update(context.Background(), UpdateOptions{ReleaseVersion: "0.3.0-rc.1", FromDisk: true}); err == nil {
		t.Fatal("expected update failure")
	}
	st2, _ := h.store.Load()
	if st2.Resources.ReleaseVersion != oldVersion || st2.Resources.WorkDir != oldWorkDir || st2.Resources.ReleaseSHA256 != oldSHA {
		t.Errorf("active state changed despite the failed prerelease update: version=%q workdir=%q",
			st2.Resources.ReleaseVersion, st2.Resources.WorkDir)
	}
	if st2.Resources.PendingReleaseVersion != "0.3.0-rc.1" {
		t.Errorf("PendingReleaseVersion = %q, want the full 0.3.0-rc.1 preserved for resume", st2.Resources.PendingReleaseVersion)
	}
}

func TestUpdateRefusesAbsentOrIncoherentTarget(t *testing.T) {
	for name, mutate := range map[string]func(*state.State){
		"absent block": func(st *state.State) { st.Resources.DeploymentBlock = nil },
		"incoherent block": func(st *state.State) {
			st.Resources.DeploymentBlock = json.RawMessage(`{"organizationId":""}`)
		},
		"absent name": func(st *state.State) { st.Resources.DeploymentName = "" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			engine := h.newEngine(t)
			if err := h.runSetup(t, engine); err != nil {
				t.Fatalf("setup: %v", err)
			}
			st, _ := h.store.Load()
			mutate(st)
			if err := h.store.Save(st); err != nil {
				t.Fatal(err)
			}
			deploysBefore := len(h.fs.deployCalls)
			engine2 := h.newEngine(t)
			err := engine2.Update(context.Background(), UpdateOptions{ReleaseVersion: "0.1.1", FromDisk: true})
			if err == nil {
				t.Fatal("update must refuse an absent or incoherent target")
			}
			if len(h.fs.deployCalls) != deploysBefore {
				t.Error("no deploy may happen when the target is absent or incoherent")
			}
		})
	}
}

func TestUpdateSameVersionRedeploysIdempotently(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	engine2 := h.newEngine(t)
	if err := engine2.Update(context.Background(), UpdateOptions{ReleaseVersion: "0.1.0", FromDisk: true}); err != nil {
		t.Fatalf("same-version update: %v", err)
	}
	if len(h.fs.deployCalls) != 2 {
		t.Errorf("deploy calls = %d, want 2", len(h.fs.deployCalls))
	}
}

func TestRedeployPreservesPreexistingFlag(t *testing.T) {
	h := newHarness(t)
	// The verified list shows the same stable deployment before the first
	// deploy, so its origin is pre-existing without a name-only prompt.
	h.fs.deploymentExists = true
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	st, _ := h.store.Load()
	if !st.Resources.DeploymentPreexisting {
		t.Fatal("pre-existing deployment must be recorded as such")
	}
	// The update redeploy must preserve the flag, never reset it to created.
	engine2 := h.newEngine(t)
	if err := engine2.Update(context.Background(), UpdateOptions{ReleaseVersion: "0.1.1", FromDisk: true}); err != nil {
		t.Fatalf("update: %v", err)
	}
	st2, _ := h.store.Load()
	if !st2.Resources.DeploymentPreexisting {
		t.Error("redeploy transformed a pre-existing deployment into a created one")
	}
}

func TestDeployNeverGuessesName(t *testing.T) {
	h := newHarness(t)
	// The deploy output carries no parseable name and the user pastes nothing.
	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		writeFakeDeploymentBlock(t, workDir)
		return "", nil
	}
	engine := h.newEngine(t)
	err := h.runSetup(t, engine)
	if err == nil || !strings.Contains(err.Error(), "refusing to guess") {
		t.Fatalf("expected a name-guess refusal, got %v", err)
	}
	st, _ := h.store.Load()
	if st.Resources.DeploymentName != "" {
		t.Errorf("deployment name must never be guessed, got %q", st.Resources.DeploymentName)
	}
}

// ---------------------------------------------------------------------------
// Item 4 — PATCH spec.secrets safety
// ---------------------------------------------------------------------------

func requireSetupSecretsVerificationFailure(t *testing.T, h *harness, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "rerun") {
		t.Fatalf("setup passed without fresh secrets verification: %v", err)
	}
	for _, key := range []string{"mistral.webhooks", "mistral.triggers"} {
		if got := h.fs.count(key); got != 0 {
			t.Errorf("%s called %d times despite unverified secrets", key, got)
		}
	}
	st, loadErr := h.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if st.Steps[StepSecrets] != nil && st.Steps[StepSecrets].Status == state.StatusDone {
		t.Error("unverified secrets were marked done")
	}
	joined := strings.Join(h.ui.manuals, " | ")
	if !strings.Contains(joined, "manually in Mistral Studio") {
		t.Errorf("the manual Studio fallback must be surfaced: %v", h.ui.manuals)
	}
}

func TestSecretsNoPatchWhenGetFails(t *testing.T) {
	h := newHarness(t)
	h.fs.deploymentGetFails = true
	engine := h.newEngine(t)
	err := h.runSetup(t, engine)
	requireSetupSecretsVerificationFailure(t, h, err)
	if got := h.fs.count("mistral.deployment.PATCH"); got != 0 {
		t.Errorf("PATCH must not be sent when the GET fails, got %d", got)
	}
}

func TestSecretsNoPatchWhenListAbsent(t *testing.T) {
	h := newHarness(t)
	h.fs.deploymentGetBody = `{"id": "dep-1", "name": "mistral-review-worker", "is_active": true, "worker_count": 1, "active_worker_count": 1, "managed": {"service_id": "svc-1", "name": "mistral-review-worker", "spec": {"type": "workflows_worker"}, "status": {"phase": "active"}, "stopped": false}, "workers": []}`
	engine := h.newEngine(t)
	err := h.runSetup(t, engine)
	requireSetupSecretsVerificationFailure(t, h, err)
	if got := h.fs.count("mistral.deployment.PATCH"); got != 0 {
		t.Errorf("PATCH must not be sent when the bindings list is absent, got %d", got)
	}
}

func TestSecretsRefusesIncoherentTargetName(t *testing.T) {
	h := newHarness(t)
	// The GET answers with a DIFFERENT deployment name.
	h.fs.deploymentGetBody = `{"id": "dep-1", "name": "someone-elses-deployment", "is_active": true, "worker_count": 1, "active_worker_count": 1, "managed": {"service_id": "svc-1", "name": "someone-elses-deployment", "spec": {"type": "workflows_worker", "secrets": []}, "status": {"phase": "active"}, "stopped": false}, "workers": []}`
	engine := h.newEngine(t)
	err := h.runSetup(t, engine)
	if err == nil || !strings.Contains(err.Error(), "incoherent target") {
		t.Fatalf("expected an incoherent-target refusal, got %v", err)
	}
	if got := h.fs.count("mistral.deployment.PATCH"); got != 0 {
		t.Errorf("PATCH must not be sent on a name mismatch, got %d", got)
	}
}

func TestSecretsPatchPreservesUnknownFields(t *testing.T) {
	h := newHarness(t)
	h.fs.deploymentSecrets = []json.RawMessage{
		json.RawMessage(`{"env_var_name":"EXISTING_VAR","reference":"secret:workspace:existing-secret","extra":"keep-me"}`),
	}
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	patchBody := h.fs.lastBody("mistral.deployment.PATCH")
	spec, ok := patchBody["spec"].(map[string]any)
	if !ok {
		t.Fatalf("patch body missing spec: %v", patchBody)
	}
	secrets, ok := spec["secrets"].([]any)
	if !ok {
		t.Fatalf("patch body missing secrets: %v", spec)
	}
	found := false
	for _, s := range secrets {
		entry := s.(map[string]any)
		if entry["env_var_name"] == "EXISTING_VAR" {
			found = true
			if entry["extra"] != "keep-me" {
				t.Errorf("unknown field lost on the preserved binding: %v", entry)
			}
			if entry["reference"] != "secret:workspace:existing-secret" {
				t.Errorf("reference changed on the preserved binding: %v", entry)
			}
		}
	}
	if !found {
		t.Error("the unrelated existing binding must be preserved in the PATCH")
	}
}

func TestSecretsRefusesEmptyDeploymentName(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	patchesBefore := h.fs.count("mistral.deployment.PATCH")
	st, _ := h.store.Load()
	st.Resources.DeploymentName = ""
	st.Steps[StepSecrets] = &state.StepRecord{Status: state.StatusPending, UpdatedAt: time.Now()}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	engine2 := h.newEngine(t)
	err := engine2.runStep(context.Background(), StepSecrets, engine2.stepSecrets)
	if err == nil || !strings.Contains(err.Error(), "refusing to guess") {
		t.Fatalf("expected a target-guess refusal, got %v", err)
	}
	if got := h.fs.count("mistral.deployment.PATCH"); got != patchesBefore {
		t.Error("no PATCH may be sent without a recorded deployment name")
	}
}

// ---------------------------------------------------------------------------
// Item 5 — first review: only NEW events count, never declared on old ones
// ---------------------------------------------------------------------------

func setupVerifyEngine(t *testing.T, h *harness) *Engine {
	t.Helper()
	engine := h.newEngine(t)
	engine.pollInterval = time.Millisecond
	engine.st.Resources.TriggerID = "tr-1"
	engine.st.Resources.GitHubAppSlug = "my-app"
	engine.st.Resources.TriggerKeyword = "@my-app"
	h.ui.confirmAnswers["Test a first review"] = true
	h.ui.askAnswers["URL of the test pull request"] = "https://github.com/octocat/hello/pull/1"
	return engine
}

func TestVerifyIgnoresPreExistingEvents(t *testing.T) {
	h := newHarness(t)
	// One old event exists before the test starts and nothing new arrives.
	h.fs.eventsResponses = []string{`{"data": [{"event_id": "ev-old", "trigger_id": "tr-1", "source_id": "wh-1", "status": "TRIGGERED", "received_at": "2025-01-01T00:00:00Z"}]}`}
	engine := setupVerifyEngine(t, h)
	if err := engine.stepVerify(context.Background()); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if engine.st.Resources.FirstReviewTested {
		t.Error("a pre-existing event must NOT declare the first review tested")
	}
	if !strings.Contains(engine.st.Resources.FirstReviewDetail, "no NEW") {
		t.Errorf("detail = %q, want a 'no NEW event' explanation", engine.st.Resources.FirstReviewDetail)
	}
}

func TestVerifyCountsOnlyNewEvents(t *testing.T) {
	h := newHarness(t)
	// Baseline empty; a new event appears on the first poll.
	h.fs.eventsResponses = []string{
		`{"data": []}`,
		`{"data": [{"event_id": "ev-new", "trigger_id": "tr-1", "source_id": "wh-1", "status": "TRIGGERED", "received_at": "2025-01-02T00:00:00Z"}]}`,
	}
	engine := setupVerifyEngine(t, h)
	if err := engine.stepVerify(context.Background()); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if !engine.st.Resources.FirstReviewTested {
		t.Fatal("a new event after the baseline should mark the review tested")
	}
	// The event cannot be tied to the PR URL: the detail must disclaim it.
	if !strings.Contains(engine.st.Resources.FirstReviewDetail, "does NOT prove") {
		t.Errorf("detail must disclaim PR linkage: %q", engine.st.Resources.FirstReviewDetail)
	}
}

func TestVerifyNoBaselineNeverDeclaresTested(t *testing.T) {
	h := newHarness(t)
	h.fs.eventsFail = true // the history cannot be read at all
	engine := setupVerifyEngine(t, h)
	if err := engine.stepVerify(context.Background()); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if engine.st.Resources.FirstReviewTested {
		t.Error("without a baseline the review must never be declared tested")
	}
	if !strings.Contains(engine.st.Resources.FirstReviewDetail, "no baseline") {
		t.Errorf("detail = %q, want a 'no baseline' explanation", engine.st.Resources.FirstReviewDetail)
	}
}

// assertNoSecretsAnywhere scans the state file, credentials-adjacent outputs,
// the log buffer and every UI message for secret values.
func assertNoSecretsAnywhere(t *testing.T, h *harness, secrets ...string) {
	t.Helper()
	stateData, err := os.ReadFile(filepath.Join(h.store.Dir(), state.StateFile))
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{
		"state.json": string(stateData),
		"log":        h.logBuf.String(),
		"ui":         h.ui.allOutput(),
	}
	for name, content := range outputs {
		for _, secret := range secrets {
			if secret != "" && strings.Contains(content, secret) {
				t.Errorf("%s contains secret value %.12q...", name, secret)
			}
		}
	}
	// The PEM must not appear in state.json either (it lives only in
	// credentials.json).
	if strings.Contains(string(stateData), "PRIVATE KEY") {
		t.Error("state.json contains PEM material")
	}
}

var _ = config.DefaultAnswers // keep import used if tests change

// ---------------------------------------------------------------------------
// Typed widget integration (issue #9): Select/MultiSelect in stepConfig
// ---------------------------------------------------------------------------

// fakeUIWithWidgets extends fakeUI with the optional typed widgets, proving
// the engine type-asserts and uses them when available.
type fakeUIWithWidgets struct {
	*fakeUI
	selectCalls      []string
	multiSelectCalls []string
	selectAnswers    map[string]string // title substring -> answer
	multiAnswers     map[string][]string
}

func (f *fakeUIWithWidgets) Select(ctx context.Context, title string, options []string, defaultValue string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.selectCalls = append(f.selectCalls, title)
	for sub, ans := range f.selectAnswers {
		if strings.Contains(title, sub) {
			return ans, nil
		}
	}
	return defaultValue, nil
}

func (f *fakeUIWithWidgets) MultiSelect(ctx context.Context, title string, options []string, defaults []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.multiSelectCalls = append(f.multiSelectCalls, title)
	for sub, ans := range f.multiAnswers {
		if strings.Contains(title, sub) {
			return ans, nil
		}
	}
	return defaults, nil
}

func TestStepConfigUsesTypedSelectWhenAvailable(t *testing.T) {
	h := newHarness(t)
	widgetUI := &fakeUIWithWidgets{
		fakeUI: &fakeUI{
			confirmAnswers: map[string]bool{
				"automatic reviews on pull request": true, // opt in to reach the PR actions MultiSelect
				"Customize review budgets":          false,
			},
			askAnswers: map[string]string{
				"owner login":             "octocat",
				"Repositories to review":  "octocat/hello",
				"Allowed trigger authors": "octocat",
			},
			defaultConfirm: true,
		},
		selectAnswers: map[string]string{
			"owner type":       "org",
			"Reasoning effort": "high",
		},
		multiAnswers: map[string][]string{
			"pull_request actions": {"opened", "reopened"},
		},
	}
	h.deps.UI = widgetUI

	engine := h.newEngine(t)
	// Seed the Mistral target that the preflight step would have recorded:
	// stepConfig validates it but does not collect it.
	seedConfigTarget(t, engine, "my-org", "my-workspace")

	// Run only the config step.
	if err := engine.runStep(context.Background(), StepConfig, engine.stepConfig); err != nil {
		t.Fatalf("stepConfig: %v\nUI output: %s", err, widgetUI.allOutput())
	}

	// The owner type Select must have been used (not a free-text Ask).
	foundOwnerSelect := false
	for _, call := range widgetUI.selectCalls {
		if strings.Contains(call, "owner type") {
			foundOwnerSelect = true
		}
	}
	if !foundOwnerSelect {
		t.Errorf("expected a Select call for owner type, got selectCalls=%v askCalls=%v", widgetUI.selectCalls, widgetUI.askCalls)
	}
	// The reasoning effort Select must have been used.
	foundEffortSelect := false
	for _, call := range widgetUI.selectCalls {
		if strings.Contains(call, "Reasoning effort") {
			foundEffortSelect = true
		}
	}
	if !foundEffortSelect {
		t.Errorf("expected a Select call for reasoning effort, got %v", widgetUI.selectCalls)
	}
	// The PR actions MultiSelect must have been used (auto reviews opted in).
	foundPRMulti := false
	for _, call := range widgetUI.multiSelectCalls {
		if strings.Contains(call, "pull_request actions") {
			foundPRMulti = true
		}
	}
	if !foundPRMulti {
		t.Errorf("expected a MultiSelect call for PR actions, got %v", widgetUI.multiSelectCalls)
	}

	// The answers must reflect the widget choices.
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	answersRaw, ok := st.Config["answers"].(map[string]any)
	if !ok {
		t.Fatal("answers not persisted")
	}
	if answersRaw["ownerType"] != "org" {
		t.Errorf("ownerType = %v, want org (from Select)", answersRaw["ownerType"])
	}
	if answersRaw["reasoningEffort"] != "high" {
		t.Errorf("reasoningEffort = %v, want high (from Select)", answersRaw["reasoningEffort"])
	}
}

func TestStepConfigFallsBackToAskWhenWidgetsUnavailable(t *testing.T) {
	h := newHarness(t)
	// h.ui is a plain fakeUI without Select/MultiSelect: the engine must
	// fall back to Ask with the same safe defaults.
	engine := h.newEngine(t)
	seedConfigTarget(t, engine, "my-org", "my-workspace")
	if err := engine.runStep(context.Background(), StepConfig, engine.stepConfig); err != nil {
		t.Fatalf("stepConfig: %v\nUI output: %s", err, h.ui.allOutput())
	}

	// The owner type must have been asked via Ask (free-text fallback).
	foundOwnerAsk := false
	for _, call := range h.ui.askCalls {
		if strings.Contains(call, "owner type") {
			foundOwnerAsk = true
		}
	}
	if !foundOwnerAsk {
		t.Errorf("expected an Ask fallback for owner type, got %v", h.ui.askCalls)
	}
}

// seedConfigTarget records the Mistral target organization/workspace in the
// engine's answers, simulating what the preflight step persists before
// stepConfig runs. stepConfig validates these fields but does not collect
// them itself.
func seedConfigTarget(t *testing.T, engine *Engine, org, workspace string) {
	t.Helper()
	a := engine.answers()
	a.Organization = org
	a.Workspace = workspace
}

// TestSetupPrereleaseRecordsFullVersionString proves the engine setup path
// accepts a strict prerelease version (validated upstream by the CLI pin
// path) and records the FULL version string verbatim in the release version,
// work directory and archive path — no truncation of the RC suffix.
func TestSetupPrereleaseRecordsFullVersionString(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.3.0-rc.1", FromDisk: true}); err != nil {
		t.Fatalf("prerelease setup refused: %v", err)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if st.Resources.ReleaseVersion != "0.3.0-rc.1" {
		t.Errorf("ReleaseVersion = %q, want the full 0.3.0-rc.1", st.Resources.ReleaseVersion)
	}
	if !strings.Contains(st.Resources.WorkDir, "0.3.0-rc.1") {
		t.Errorf("WorkDir = %q, want it to contain the full RC version", st.Resources.WorkDir)
	}
	if !strings.Contains(st.Resources.ArchivePath, "0.3.0-rc.1") {
		t.Errorf("ArchivePath = %q, want it to contain the full RC version", st.Resources.ArchivePath)
	}
	if len(h.fs.deployCalls) == 0 {
		t.Error("the prerelease setup should have deployed")
	}
}

// TestSetupRefusesDowngradeBelowRecorded proves the setup backstop: a setup
// never silently downgrades the recorded worker, stable or prerelease, and
// the recorded state is preserved. Deliberate version changes go through
// update --release-version --allow-downgrade.
func TestSetupRefusesDowngradeBelowRecorded(t *testing.T) {
	t.Run("recorded prerelease vs requested stable", func(t *testing.T) {
		h := newHarness(t)
		engine := h.newEngine(t)
		if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.3.0-rc.1", FromDisk: true}); err != nil {
			t.Fatalf("prerelease setup: %v", err)
		}
		deploysBefore := len(h.fs.deployCalls)
		engine2 := h.newEngine(t)
		err := engine2.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true})
		if err == nil || !strings.Contains(err.Error(), "refusing to downgrade through setup") {
			t.Fatalf("expected a downgrade refusal, got %v", err)
		}
		if !strings.Contains(err.Error(), "mistral-review update --release-version 0.1.0 --allow-downgrade") {
			t.Errorf("refusal should point at the deliberate update path: %v", err)
		}
		if len(h.fs.deployCalls) != deploysBefore {
			t.Error("no deploy may happen for a refused setup downgrade")
		}
		st, loadErr := h.store.Load()
		if loadErr != nil {
			t.Fatalf("load state: %v", loadErr)
		}
		if st.Resources.ReleaseVersion != "0.3.0-rc.1" {
			t.Errorf("recorded version changed despite the refusal: %q", st.Resources.ReleaseVersion)
		}
	})
	t.Run("recorded stable vs requested older stable", func(t *testing.T) {
		h := newHarness(t)
		engine := h.newEngine(t)
		if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.1", FromDisk: true}); err != nil {
			t.Fatalf("setup 0.1.1: %v", err)
		}
		engine2 := h.newEngine(t)
		err := engine2.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true})
		if err == nil || !strings.Contains(err.Error(), "refusing to downgrade through setup") {
			t.Fatalf("expected a downgrade refusal, got %v", err)
		}
		st, loadErr := h.store.Load()
		if loadErr != nil {
			t.Fatalf("load state: %v", loadErr)
		}
		if st.Resources.ReleaseVersion != "0.1.1" {
			t.Errorf("recorded version changed despite the refusal: %q", st.Resources.ReleaseVersion)
		}
	})
}

// TestSetupPlainRerunResumesAfterFailedDeploy proves the plain-rerun resume
// contract at the engine level: an explicit pin (stable or prerelease) whose
// deploy step failed is resumed by a PLAIN rerun (empty requested version)
// at the recorded version — the rerun performs exactly one deploy, of the
// same pinned work directory, the full version string is preserved, and no
// erroneous downgrade refusal fires. The explicit-pin downgrade guard is
// untouched (covered by TestSetupRefusesDowngradeBelowRecorded).
func TestSetupPlainRerunResumesAfterFailedDeploy(t *testing.T) {
	for _, pin := range []string{"0.1.1", "0.3.0-rc.1"} {
		t.Run(pin, func(t *testing.T) {
			h := newHarness(t)
			realDeploy := h.deps.Deploy
			h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
				return "", fmt.Errorf("deploy boom")
			}
			engine := h.newEngine(t)
			if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: pin, FromDisk: true}); err == nil {
				t.Fatal("expected the pinned setup to fail at the deploy step")
			}
			// The release step recorded the pin before the deploy failed.
			st, err := h.store.Load()
			if err != nil {
				t.Fatalf("load state: %v", err)
			}
			if st.Resources.ReleaseVersion != pin {
				t.Fatalf("recorded version = %q, want the full pin %q", st.Resources.ReleaseVersion, pin)
			}

			// Plain rerun: no version requested. It must resolve to the
			// recorded pin, not refuse and not fall back to the default.
			h.deps.Deploy = realDeploy
			engine2 := h.newEngine(t)
			if err := engine2.Setup(context.Background(), SetupOptions{FromDisk: true}); err != nil {
				t.Fatalf("plain rerun refused or failed: %v", err)
			}
			if len(h.fs.deployCalls) != 1 {
				t.Fatalf("deploy calls after the rerun = %d, want exactly 1 (the retry)", len(h.fs.deployCalls))
			}
			if !strings.Contains(h.fs.deployCalls[0].workDir, pin) {
				t.Errorf("rerun deployed workDir %q, want it to carry the pinned version %q (no fallback to the default worker)", h.fs.deployCalls[0].workDir, pin)
			}
			st2, err := h.store.Load()
			if err != nil {
				t.Fatalf("load state: %v", err)
			}
			if st2.Resources.ReleaseVersion != pin {
				t.Errorf("recorded version after the rerun = %q, want the full pin %q preserved", st2.Resources.ReleaseVersion, pin)
			}
		})
	}
}

// TestSetupPlainRerunOnCompletedInstall proves a plain rerun (empty requested
// version) on a COMPLETED pinned install — stable or prerelease — resumes
// without any erroneous downgrade refusal: every completed stage skips, no
// new deploy happens (the total stays at the initial setup's single deploy),
// and the recorded full version string is preserved.
func TestSetupPlainRerunOnCompletedInstall(t *testing.T) {
	for _, pin := range []string{"0.1.1", "0.3.0-rc.1"} {
		t.Run(pin, func(t *testing.T) {
			h := newHarness(t)
			engine := h.newEngine(t)
			if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: pin, FromDisk: true}); err != nil {
				t.Fatalf("pinned setup: %v", err)
			}
			if len(h.fs.deployCalls) != 1 {
				t.Fatalf("initial setup deploy calls = %d, want 1", len(h.fs.deployCalls))
			}

			engine2 := h.newEngine(t)
			if err := engine2.Setup(context.Background(), SetupOptions{FromDisk: true}); err != nil {
				t.Fatalf("plain rerun on a completed install refused or failed: %v", err)
			}
			if len(h.fs.deployCalls) != 1 {
				t.Errorf("plain rerun deployed again: total deploy calls = %d, want 1 (completed stages skip, no redeploy)", len(h.fs.deployCalls))
			}
			st, err := h.store.Load()
			if err != nil {
				t.Fatalf("load state: %v", err)
			}
			if st.Resources.ReleaseVersion != pin {
				t.Errorf("recorded version after the rerun = %q, want the full pin %q preserved", st.Resources.ReleaseVersion, pin)
			}
		})
	}
}

// TestSetupRefusesMalformedWorkerPin proves the setup version gate refuses
// malformed versions (including malformed prerelease shapes and non-strict
// cores with leading zeros) up front.
func TestSetupRefusesMalformedWorkerPin(t *testing.T) {
	for _, v := range []string{"0.3.0-rc..1", "0.3.0-01", "latest", "v0.3.0", "01.2.3", "1.2.03", "0.3.0-rc.1+build"} {
		h := newHarness(t)
		engine := h.newEngine(t)
		err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: v, FromDisk: true})
		if err == nil || !strings.Contains(err.Error(), "invalid worker release version") {
			t.Errorf("version %q: expected an invalid-version refusal, got %v", v, err)
		}
	}
}

// TestUpdateAcceptsPrereleaseTargetShape proves the engine update gate
// accepts a strict semver prerelease target (the pin itself is validated
// upstream by the CLI resolution layer): the run gets past version
// validation and fails later at the release fetch, never at the gate.
func TestUpdateAcceptsPrereleaseTargetShape(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := h.runSetup(t, engine); err != nil {
		t.Fatalf("setup: %v", err)
	}
	engine2 := h.newEngine(t)
	// 0.3.0-rc.9 is a valid prerelease shape the fixture server does not
	// serve, so the run must fail at the fetch, not at the gate.
	err := engine2.Update(context.Background(), UpdateOptions{ReleaseVersion: "0.3.0-rc.9", FromDisk: true})
	if err == nil {
		t.Fatal("expected the update to fail at the release fetch (no such fixture), not to succeed")
	}
	if strings.Contains(err.Error(), "invalid target release version") {
		t.Fatalf("the engine gate refused a valid prerelease target shape: %v", err)
	}
}

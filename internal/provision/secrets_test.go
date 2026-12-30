package provision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/state"
)

// ---------------------------------------------------------------------------
// Fake upstream (httptest only — no real API, cloud, credentials or env)
// ---------------------------------------------------------------------------

// putCall records one PUT /v1/secrets/workspaces/{ws}/{name}.
type putCall struct {
	ws, name, value string
}

// fakeMistralSecrets is a fake Mistral upstream for the workspace-secrets and
// deployment endpoints used by provisionWorkspaceSecrets.
type fakeMistralSecrets struct {
	mu  sync.Mutex
	srv *httptest.Server

	putCalls           []putCall
	putStatus          map[string]int // per secret name; default putDefaultStatus
	putDefault         int
	putEchoLeak        bool         // echo the value in error bodies (redaction test)
	beforePut          func(string) // observes persisted intent before the request
	getCount           int
	getStatus          int         // default 200
	getStatusByCall    map[int]int // optional per-call override, including post-PATCH
	getBody            string      // override GET body ("" = default/applied)
	patchCalls         []map[string]any
	patchStatus        int               // default 200
	applied            []json.RawMessage // server-side bindings after a PATCH
	dropOnReadBack     bool              // post-PATCH GET omits one required binding
	initialNullSecrets bool              // serve explicit null until the first PATCH applies a list

	listCount                   int
	listStatus                  int
	listBody                    string // optional complete list-response override
	beforeList                  func(call int)
	deploymentPresent           bool
	deploymentID                string
	deploymentWorkspaceID       string
	deploymentActive            bool
	deploymentWorkerCount       int
	deploymentActiveWorkerCount int
	deploymentStatusObject      bool
	deploymentStatusEmpty       bool // emit "status": {} (phase is optional in the schema)
	deploymentStatusNullPhase   bool // emit "status": {"phase": null} (phase is nullable)
	deploymentStopped           bool
	deploymentPhase             string
	deploymentManagedAbsent     bool // omit the managed key entirely (fail-closed tests)
	deploymentManagedNull       bool // emit "managed": null (fail-closed tests)
}

func defaultDeploymentBindings() []json.RawMessage {
	return []json.RawMessage{
		json.RawMessage(`{"env_var_name": "EXISTING_VAR", "reference": "secret:workspace:existing-secret", "extra": "keep-me"}`),
		json.RawMessage(`{"env_var_name": "ANOTHER_VAR", "reference": "secret:workspace:another"}`),
	}
}

func newFakeMistralSecrets(t *testing.T) *fakeMistralSecrets {
	t.Helper()
	f := &fakeMistralSecrets{
		putStatus: map[string]int{}, putDefault: http.StatusOK, getStatus: http.StatusOK, patchStatus: http.StatusOK,
		listStatus: http.StatusOK, deploymentPresent: true, deploymentID: testDeploymentID, deploymentWorkspaceID: testWorkspaceID,
		deploymentActive: true, deploymentWorkerCount: 1, deploymentActiveWorkerCount: 1,
		deploymentStatusObject: true, deploymentPhase: "active",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/secrets/workspaces/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/v1/secrets/workspaces/")
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) != 2 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		value, _ := body["value"].(string)
		if f.beforePut != nil {
			f.beforePut(parts[1])
		}
		f.putCalls = append(f.putCalls, putCall{ws: parts[0], name: parts[1], value: value})
		status := f.putDefault
		if s, ok := f.putStatus[parts[1]]; ok {
			status = s
		}
		if status >= 400 {
			w.WriteHeader(status)
			if f.putEchoLeak {
				fmt.Fprintf(w, `{"error": "failed with value %s"}`, value)
			} else {
				fmt.Fprint(w, `{"error": "boom"}`)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{}`)
	})
	mux.HandleFunc("/v1/workflows/deployments", f.serveList)
	mux.HandleFunc("/v1/workflows/deployments/mistral-review-worker", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			f.getCount++
			status := f.getStatus
			if callStatus, ok := f.getStatusByCall[f.getCount]; ok {
				status = callStatus
			}
			if status != http.StatusOK {
				w.WriteHeader(status)
				fmt.Fprint(w, `{"error": "boom"}`)
				return
			}
			if f.getBody != "" {
				fmt.Fprint(w, f.getBody)
				return
			}
			items := f.applied
			if items == nil && !f.initialNullSecrets {
				items = defaultDeploymentBindings()
			}
			if f.dropOnReadBack {
				filtered := make([]json.RawMessage, 0, len(items))
				for _, raw := range items {
					if mistralapi.BindingEnvVar(raw) != "TRIGGER_KEYWORD" {
						filtered = append(filtered, raw)
					}
				}
				items = filtered
			}
			response := f.deploymentViewLocked()
			// Documented DeploymentDetailResponse shape: the bindings read
			// back on GET live at managed.spec.secrets.
			if managed, ok := response["managed"].(map[string]any); ok {
				if spec, ok := managed["spec"].(map[string]any); ok {
					if items == nil {
						spec["secrets"] = nil
					} else {
						spec["secrets"] = items
					}
				}
			}
			response["workers"] = []any{}
			out, _ := json.Marshal(response)
			fmt.Fprint(w, string(out))
		case http.MethodPatch:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.patchCalls = append(f.patchCalls, body)
			if f.patchStatus != http.StatusOK {
				w.WriteHeader(f.patchStatus)
				fmt.Fprint(w, `{"error": "boom"}`)
				return
			}
			// Simulate the server applying the replacing PATCH.
			f.applied = nil
			if spec, ok := body["spec"].(map[string]any); ok {
				if secrets, ok := spec["secrets"].([]any); ok {
					for _, s := range secrets {
						raw, _ := json.Marshal(s)
						f.applied = append(f.applied, raw)
					}
				}
			}
			fmt.Fprint(w, `{}`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeMistralSecrets) serveList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	f.mu.Lock()
	f.listCount++
	call := f.listCount
	hook := f.beforeList
	f.mu.Unlock()
	if hook != nil {
		hook(call)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	status := f.listStatus
	if status == 0 {
		status = http.StatusOK
	}
	if status != http.StatusOK {
		w.WriteHeader(status)
		fmt.Fprint(w, `{"error":"boom"}`)
		return
	}
	if f.listBody != "" {
		fmt.Fprint(w, f.listBody)
		return
	}
	deployments := []any{}
	if f.deploymentPresent {
		deployments = append(deployments, f.deploymentViewLocked())
	}
	out, _ := json.Marshal(map[string]any{
		"deployments":  deployments,
		"next_cursor":  nil,
		"workspace_id": f.deploymentWorkspaceID,
	})
	fmt.Fprint(w, string(out))
}

// deploymentViewLocked returns the same synthetic identity and activity from
// list and detail handlers, in the documented DeploymentResponse shape: the
// managed service state lives under "managed" (managed.status object,
// managed.stopped sibling flag); there is no top-level status/spec and no
// item-level workspace_id. Tests can make it incoherent deliberately.
func (f *fakeMistralSecrets) deploymentViewLocked() map[string]any {
	phase := f.deploymentPhase
	if phase == "" {
		if f.deploymentActive {
			phase = "active"
		} else {
			phase = "inactive"
		}
	}
	view := map[string]any{
		"id":                  f.deploymentID,
		"name":                testDeployment,
		"created_at":          "2026-01-01T00:00:00Z",
		"updated_at":          "2026-01-01T00:00:00Z",
		"last_heartbeat":      "2026-01-01T00:00:00Z",
		"is_active":           f.deploymentActive,
		"worker_count":        f.deploymentWorkerCount,
		"active_worker_count": f.deploymentActiveWorkerCount,
	}
	if f.deploymentManagedNull {
		view["managed"] = nil
		return view
	}
	if f.deploymentManagedAbsent {
		return view
	}
	spec := map[string]any{"type": "workflows_worker"}
	if f.initialNullSecrets && f.applied == nil {
		spec["secrets"] = nil
	}
	managed := map[string]any{
		"service_id": "svc-1",
		"name":       testDeployment,
		"spec":       spec,
		"stopped":    f.deploymentStopped,
	}
	if f.deploymentStatusObject {
		status := map[string]any{}
		switch {
		case f.deploymentStatusNullPhase:
			status["phase"] = nil
		case !f.deploymentStatusEmpty:
			status["phase"] = phase
		}
		managed["status"] = status
	}
	view["managed"] = managed
	return view
}

func (f *fakeMistralSecrets) lists() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCount
}

func (f *fakeMistralSecrets) puts() []putCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]putCall(nil), f.putCalls...)
}

func (f *fakeMistralSecrets) gets() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getCount
}

func (f *fakeMistralSecrets) patches() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.patchCalls...)
}

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

const (
	testSecretsPEM      = "-----BEGIN RSA PRIVATE KEY-----\nMIIBFakeKeyMaterial\nLineTwo\n-----END RSA PRIVATE KEY-----\n"
	testSecretsAPIKey   = "test-mistral-key"
	testWorkspaceID     = "ws-1"
	testDeployment      = "mistral-review-worker"
	testDeploymentID    = "dep-1"
	testSecretNamespace = "0123456789abcdef0123456789abcdef"
)

type secretsHarness struct {
	t         *testing.T
	fs        *fakeMistralSecrets
	ui        *fakeUI
	store     *state.Store
	logBuf    *bytes.Buffer
	deps      Deps
	namespace string
}

func defaultSecretsAnswers() config.Answers {
	a := config.DefaultAnswers()
	a.OwnerType = "user"
	a.OwnerLogin = "octocat"
	a.Repositories = []string{"octocat/hello"}
	a.AllowedRepositories = []string{"octocat/hello"}
	a.AllowedTriggerAuthors = []string{"octocat"}
	a.Organization = "my-org"
	a.Workspace = "my-workspace"
	return a
}

func answersConfigMap(t *testing.T, a config.Answers) map[string]any {
	t.Helper()
	data, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// newSecretsHarness builds an engine harness with fake credentials persisted
// in a temp store and a fake Mistral upstream. withCredentials=false simulates
// a store without credentials.json.
func newSecretsHarness(t *testing.T, withCredentials bool) *secretsHarness {
	t.Helper()
	return newSecretsHarnessWithFake(t, withCredentials, newFakeMistralSecrets(t))
}

func newSecretsHarnessWithFake(t *testing.T, withCredentials bool, fs *fakeMistralSecrets) *secretsHarness {
	t.Helper()
	ui := &fakeUI{confirmAnswers: map[string]bool{}, defaultConfirm: true}
	store := state.NewStore(filepath.Join(t.TempDir(), "home"))
	if withCredentials {
		creds := &state.Credentials{
			GitHubAppID:   424242,
			GitHubAppSlug: "my-app",
			ClientID:      "cid",
			ClientSecret:  "cs-secret",
			WebhookSecret: "wh-secret",
			PEM:           testSecretsPEM,
		}
		if err := store.SaveCredentials(creds); err != nil {
			t.Fatal(err)
		}
	}
	iClient := mistralapi.NewClient(testSecretsAPIKey)
	iClient.BaseURL = fs.srv.URL
	iClient.HTTP = fs.srv.Client()
	logBuf := &bytes.Buffer{}
	deps := Deps{
		Store:   store,
		Mistral: iClient,
		UI:      ui,
		Log:     logBuf,
		Now:     func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
	}
	return &secretsHarness{t: t, fs: fs, ui: ui, store: store, logBuf: logBuf, deps: deps, namespace: testSecretNamespace}
}

// newEngine creates an engine and seeds the persisted state the deploy and
// github_app steps would have produced.
func (h *secretsHarness) newEngine(t *testing.T, answers config.Answers) *Engine {
	t.Helper()
	eng, err := New(h.deps)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	st := eng.State()
	st.Config["answers"] = answersConfigMap(t, answers)
	st.Resources.GitHubAppID = 424242
	st.Resources.GitHubAppSlug = "my-app"
	st.Resources.BotLogin = "my-app[bot]"
	st.Resources.TriggerKeyword = "@my-app"
	st.Resources.DeploymentName = testDeployment
	st.Resources.DeploymentID = testDeploymentID
	st.Resources.DeploymentWorkspaceID = testWorkspaceID
	st.WorkspaceID = testWorkspaceID
	if h.namespace != "" {
		st.Config[mistralapi.WorkspaceSecretNamespaceConfigKey] = h.namespace
	}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	return eng
}

// runSecretsStep runs the method through runStep, the way the integrating
// stepSecrets will call it.
func (h *secretsHarness) runSecretsStep(t *testing.T, eng *Engine) error {
	t.Helper()
	return eng.runStep(context.Background(), StepSecrets, func(ctx context.Context) error {
		return eng.provisionWorkspaceSecrets(ctx, testWorkspaceID)
	})
}

// resetSecretsStep simulates an update-style rerun: the step record goes back
// to pending so runStep executes the method again.
func (h *secretsHarness) resetSecretsStep(t *testing.T) {
	t.Helper()
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Steps[StepSecrets] = &state.StepRecord{Status: state.StatusPending, UpdatedAt: time.Now()}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
}

func (h *secretsHarness) setAnswers(t *testing.T, answers config.Answers) {
	t.Helper()
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Config["answers"] = answersConfigMap(t, answers)
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
}

func loadOpsFromStore(t *testing.T, store *state.Store) map[string]WorkspaceSecretOperation {
	t.Helper()
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	raw, ok := st.Config[secretOpsConfigKey]
	if !ok {
		return nil
	}
	data, _ := json.Marshal(raw)
	var ops map[string]WorkspaceSecretOperation
	if err := json.Unmarshal(data, &ops); err != nil {
		t.Fatalf("decode ops metadata: %v", err)
	}
	return ops
}

func loadBindingRecFromStore(t *testing.T, store *state.Store) *WorkspaceSecretBindingRecord {
	t.Helper()
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	raw, ok := st.Config[secretBindingConfigKey]
	if !ok {
		return nil
	}
	data, _ := json.Marshal(raw)
	var rec WorkspaceSecretBindingRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("decode binding metadata: %v", err)
	}
	return &rec
}

func loadSecretsMetadataFromStore(t *testing.T, store *state.Store) WorkspaceSecretMetadata {
	t.Helper()
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := ReadWorkspaceSecretMetadata(st.Config)
	if err != nil {
		t.Fatalf("decode secrets metadata: %v", err)
	}
	return metadata
}

// assertNoSecretLeaks checks state.json, the log and every UI surface for
// credential values. The GitHub App ID is deliberately NOT checked: it is
// persisted in plaintext in state.json by design (Resources.GitHubAppID).
func (h *secretsHarness) assertNoSecretLeaks(t *testing.T, secrets ...string) {
	t.Helper()
	stateData, err := readStateFile(h.store)
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]string{
		"state.json": stateData,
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
	if strings.Contains(stateData, "PRIVATE KEY") {
		t.Error("state.json contains PEM material")
	}
}

func readStateFile(store *state.Store) (string, error) {
	st, err := store.Load()
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// expectedSecretNames is the deterministic write order of RequiredBindings
// for defaultSecretsAnswers with bot login my-app[bot] / keyword @my-app.
var expectedSecretNames = []string{
	"mistral-review-" + testSecretNamespace + "-github-app-id",
	"mistral-review-" + testSecretNamespace + "-github-app-private-key",
	"mistral-review-" + testSecretNamespace + "-allowed-repositories",
	"mistral-review-" + testSecretNamespace + "-allowed-trigger-authors",
	"mistral-review-" + testSecretNamespace + "-github-app-bot-login",
	"mistral-review-" + testSecretNamespace + "-trigger-keyword",
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestProvisionWorkspaceSecretsHappyPath(t *testing.T) {
	h := newSecretsHarness(t, true)
	eng := h.newEngine(t, defaultSecretsAnswers())
	if err := h.runSecretsStep(t, eng); err != nil {
		t.Fatalf("provision: %v", err)
	}

	// One PUT per required secret, in deterministic order, exact paths and
	// values (multiline PEM byte-faithful).
	puts := h.fs.puts()
	if len(puts) != len(expectedSecretNames) {
		t.Fatalf("expected %d PUTs, got %d: %v", len(expectedSecretNames), len(puts), puts)
	}
	for i, name := range expectedSecretNames {
		if puts[i].name != name || puts[i].ws != testWorkspaceID {
			t.Errorf("put %d = %s/%s, want %s/%s", i, puts[i].ws, puts[i].name, testWorkspaceID, name)
		}
	}
	if puts[1].value != testSecretsPEM {
		t.Errorf("PEM value not byte-faithful: %q", puts[1].value)
	}
	if puts[0].value != "424242" {
		t.Errorf("app id value = %q", puts[0].value)
	}
	// No forbidden value is ever written (provisioning key, webhook secret,
	// client secret).
	for _, p := range puts {
		for _, forbidden := range []string{testSecretsAPIKey, "wh-secret", "cs-secret"} {
			if p.value == forbidden {
				t.Errorf("forbidden value written as secret %s", p.name)
			}
		}
	}

	// Both confirmation gates fired.
	joined := strings.Join(h.ui.confirmCalls, "\n")
	if !strings.Contains(joined, "Automatic provisioning will write") {
		t.Error("the first-write confirmation gate did not fire")
	}
	if !strings.Contains(joined, "Bind these environment variables on deployment") {
		t.Error("the binding confirmation gate did not fire")
	}

	// Exactly one PATCH, preserving the two unrelated bindings (unknown
	// fields included) and adding the six required ones.
	patches := h.fs.patches()
	if len(patches) != 1 {
		t.Fatalf("expected 1 PATCH, got %d", len(patches))
	}
	spec := patches[0]["spec"].(map[string]any)
	secrets := spec["secrets"].([]any)
	byEnv := map[string]map[string]any{}
	for _, s := range secrets {
		e := s.(map[string]any)
		byEnv[e["env_var_name"].(string)] = e
	}
	if len(byEnv) != 8 {
		t.Errorf("expected 8 bindings after merge, got %d", len(byEnv))
	}
	if byEnv["EXISTING_VAR"]["extra"] != "keep-me" || byEnv["EXISTING_VAR"]["reference"] != "secret:workspace:existing-secret" {
		t.Errorf("unrelated binding not preserved byte-faithfully: %v", byEnv["EXISTING_VAR"])
	}
	if _, ok := byEnv["ANOTHER_VAR"]; !ok {
		t.Error("second unrelated binding lost")
	}
	for _, want := range []string{"GITHUB_APP_ID", "GITHUB_APP_PRIVATE_KEY", "ALLOWED_REPOSITORIES", "ALLOWED_TRIGGER_AUTHORS", "GITHUB_APP_BOT_LOGIN", "TRIGGER_KEYWORD"} {
		b, ok := byEnv[want]
		if !ok {
			t.Errorf("required binding %s missing", want)
			continue
		}
		wantName, err := mistralapi.WorkspaceSecretName(testSecretNamespace, want)
		if err != nil {
			t.Fatal(err)
		}
		wantReference := "secret:workspace:" + wantName
		if b["reference"].(string) != wantReference {
			t.Errorf("binding %s has reference %v, want %q", want, b["reference"], wantReference)
		}
	}

	// Read-back verification ran (initial target read, fresh pre-PATCH read,
	// and post-PATCH verification) and passed.
	if h.fs.gets() != 3 {
		t.Errorf("expected 3 GETs (initial target, fresh pre-PATCH, and verification), got %d", h.fs.gets())
	}
	rec := loadBindingRecFromStore(t, h.store)
	if rec == nil {
		t.Fatal("no binding record persisted")
	}
	if !rec.Verified || rec.Deployment != testDeployment || rec.WorkspaceID != testWorkspaceID || rec.Namespace != testSecretNamespace || rec.MergedSHA256 == "" {
		t.Errorf("bad binding record: %+v", rec)
	}
	if len(rec.EnvVars) != 6 {
		t.Errorf("binding record env vars = %v", rec.EnvVars)
	}

	// Per-operation metadata persisted for each write, with fingerprints and
	// no values.
	ops := loadOpsFromStore(t, h.store)
	if len(ops) != 6 {
		t.Fatalf("expected 6 operation records, got %d", len(ops))
	}
	for _, name := range expectedSecretNames {
		op, ok := ops[name]
		if !ok {
			t.Errorf("no operation record for %s", name)
			continue
		}
		if op.Kind != SecretOpCreated || op.WorkspaceID != testWorkspaceID || op.Namespace != testSecretNamespace || op.ValueSHA256 == "" || op.At.IsZero() {
			t.Errorf("bad operation record for %s: %+v", name, op)
		}
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if metadata.Namespace != testSecretNamespace || len(metadata.WriteIntents) != 0 || metadata.BindingIntent != nil {
		t.Errorf("successful run left ambiguous metadata: %+v", metadata)
	}
	if ops[expectedSecretNames[1]].ValueSHA256 != secretValueFingerprint(testSecretsPEM) {
		t.Error("PEM fingerprint mismatch")
	}

	// The documented restart semantics were surfaced, not automated.
	if out := h.ui.allOutput(); !strings.Contains(out, "restart the deployment in Studio") {
		t.Error("the restart notice was not shown after writing values")
	}

	// No secret value anywhere.
	h.assertNoSecretLeaks(t, testSecretsPEM, testSecretsAPIKey, "wh-secret", "cs-secret")
}

func TestProvisionWorkspaceSecretsResumeIsNoOp(t *testing.T) {
	h := newSecretsHarness(t, true)
	eng := h.newEngine(t, defaultSecretsAnswers())
	if err := h.runSecretsStep(t, eng); err != nil {
		t.Fatalf("first run: %v", err)
	}
	putsBefore, getsBefore, patchesBefore := len(h.fs.puts()), h.fs.gets(), len(h.fs.patches())

	// (a) Step-level resume: runStep skips a done step entirely.
	eng2 := h.newEngine(t, defaultSecretsAnswers())
	if err := h.runSecretsStep(t, eng2); err != nil {
		t.Fatalf("step-level resume: %v", err)
	}
	if len(h.fs.puts()) != putsBefore || h.fs.gets() != getsBefore || len(h.fs.patches()) != patchesBefore {
		t.Error("a done step must not trigger any remote call on resume")
	}

	// (b) Method-level resume (update-style reset): unchanged values need no
	// PUT or PATCH, but fresh read-only target checks must prove identity and
	// required bindings are still present before the method reports no-op.
	h.resetSecretsStep(t)
	eng3 := h.newEngine(t, defaultSecretsAnswers())
	if err := h.runSecretsStep(t, eng3); err != nil {
		t.Fatalf("method-level resume: %v", err)
	}
	if len(h.fs.puts()) != putsBefore || h.fs.gets() != getsBefore+2 || len(h.fs.patches()) != patchesBefore {
		t.Errorf("unchanged resume must be read-only: puts %d->%d gets %d->%d patches %d->%d",
			putsBefore, len(h.fs.puts()), getsBefore, h.fs.gets(), patchesBefore, len(h.fs.patches()))
	}
	if out := h.ui.allOutput(); !strings.Contains(out, "already provisioned and present in the fresh target read-back") {
		t.Error("the read-back-confirmed no-op resume was not reported")
	}
}

func TestProvisionWorkspaceSecretsCollisionRefused(t *testing.T) {
	h := newSecretsHarness(t, true)
	// The user refuses the first-write gate: a name may collide with an
	// existing secret and the installer will not write blindly.
	h.ui.confirmAnswers["Automatic provisioning will write"] = false
	eng := h.newEngine(t, defaultSecretsAnswers())
	err := h.runSecretsStep(t, eng)
	if err == nil || !strings.Contains(err.Error(), "provisioning refused") {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if !strings.Contains(err.Error(), "Studio > Secrets Manager") {
		t.Errorf("the refusal must carry a concrete remedy: %v", err)
	}
	if len(h.fs.puts()) != 0 {
		t.Errorf("no value may be written after a refusal, got %d PUTs", len(h.fs.puts()))
	}
	if len(h.fs.patches()) != 0 {
		t.Error("no PATCH may be sent after a refusal")
	}
	if ops := loadOpsFromStore(t, h.store); len(ops) != 0 {
		t.Errorf("no operation may be recorded after a refusal: %v", ops)
	}
	// Only the read-only target GET happened.
	if h.fs.gets() != 1 {
		t.Errorf("expected exactly the read-only target GET, got %d GETs", h.fs.gets())
	}
}

func TestProvisionWorkspaceSecretsUpdateGate(t *testing.T) {
	h := newSecretsHarness(t, true)
	eng := h.newEngine(t, defaultSecretsAnswers())
	if err := h.runSecretsStep(t, eng); err != nil {
		t.Fatalf("first run: %v", err)
	}
	putsBefore := len(h.fs.puts())

	// The desired value of one secret changes (new repository selected).
	changed := defaultSecretsAnswers()
	changed.AllowedRepositories = []string{"octocat/hello", "octocat/world"}
	h.setAnswers(t, changed)
	h.resetSecretsStep(t)

	// Refusing the update gate writes nothing.
	h.ui.confirmAnswers["previously written by this installer"] = false
	eng2 := h.newEngine(t, changed)
	err := h.runSecretsStep(t, eng2)
	if err == nil || !strings.Contains(err.Error(), "update refused") {
		t.Fatalf("expected an update refusal, got %v", err)
	}
	if len(h.fs.puts()) != putsBefore {
		t.Errorf("no value may be written after an update refusal, got %d new PUTs", len(h.fs.puts())-putsBefore)
	}

	// Accepting writes ONLY the changed secret, as an update of a name this
	// installer owns; the binding list is unchanged so no PATCH is sent.
	delete(h.ui.confirmAnswers, "previously written by this installer")
	h.resetSecretsStep(t)
	eng3 := h.newEngine(t, changed)
	if err := h.runSecretsStep(t, eng3); err != nil {
		t.Fatalf("update run: %v", err)
	}
	puts := h.fs.puts()
	if len(puts) != putsBefore+1 {
		t.Fatalf("expected exactly one new PUT, got %d", len(puts)-putsBefore)
	}
	last := puts[len(puts)-1]
	if last.name != expectedSecretNames[2] || last.value != "octocat/hello,octocat/world" {
		t.Errorf("unexpected updated write: %+v", last)
	}
	if len(h.fs.patches()) != 1 {
		t.Errorf("the binding list is unchanged: no new PATCH expected, got %d", len(h.fs.patches()))
	}
	ops := loadOpsFromStore(t, h.store)
	if ops[expectedSecretNames[2]].Kind != SecretOpUpdated {
		t.Errorf("expected an updated operation record, got %+v", ops[expectedSecretNames[2]])
	}
	if out := h.ui.allOutput(); !strings.Contains(out, "restart the deployment in Studio") {
		t.Error("the restart notice must be shown after a value change")
	}
	h.assertNoSecretLeaks(t, testSecretsPEM, testSecretsAPIKey, "wh-secret", "cs-secret")
}

// TestProvisionWorkspaceSecretsAmbiguousResume proves a 500 after three
// successful writes leaves an uncertain intent. Resume cannot retry silently:
// refusal sends nothing, while explicit reconciliation permits only the
// remaining writes and never rewrites the three recorded successes.
func TestProvisionWorkspaceSecretsAmbiguousResume(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.putStatus[expectedSecretNames[3]] = http.StatusInternalServerError
	eng := h.newEngine(t, defaultSecretsAnswers())
	if err := h.runSecretsStep(t, eng); err == nil {
		t.Fatal("expected the first run to fail")
	}
	if len(h.fs.puts()) != 4 {
		t.Fatalf("expected 4 PUT attempts, got %d", len(h.fs.puts()))
	}
	if ops := loadOpsFromStore(t, h.store); len(ops) != 3 {
		t.Fatalf("expected 3 recorded operations, got %d", len(ops))
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if intent := metadata.WriteIntents[expectedSecretNames[3]]; intent.Status != SecretIntentUncertain {
		t.Fatalf("failed write intent = %+v, want uncertain", intent)
	}

	delete(h.fs.putStatus, expectedSecretNames[3])
	h.ui.confirmAnswers["Reconciliation required for workspace secret"] = false
	eng2 := h.newEngine(t, defaultSecretsAnswers())
	if err := h.runSecretsStep(t, eng2); err == nil || !strings.Contains(err.Error(), "reconciliation refused") {
		t.Fatalf("expected reconciliation refusal, got %v", err)
	}
	if len(h.fs.puts()) != 4 {
		t.Fatalf("refused reconciliation silently retried a PUT: %d", len(h.fs.puts()))
	}
	if ops := loadOpsFromStore(t, h.store); len(ops) != 3 {
		t.Fatalf("refused reconciliation marked ownership: %+v", ops)
	}

	h.ui.confirmAnswers["Reconciliation required for workspace secret"] = true
	eng3 := h.newEngine(t, defaultSecretsAnswers())
	if err := h.runSecretsStep(t, eng3); err != nil {
		t.Fatalf("explicitly reconciled resume: %v", err)
	}
	if out := h.ui.allOutput(); !strings.Contains(out, "ended ambiguously") {
		t.Error("the ambiguity notice was not shown on resume")
	}
	puts := h.fs.puts()
	if len(puts) != 7 {
		t.Fatalf("expected 7 total PUTs (4 + 3), got %d", len(puts))
	}
	rewritten := map[string]int{}
	for _, p := range puts[4:] {
		rewritten[p.name]++
	}
	for _, skipped := range []string{expectedSecretNames[0], expectedSecretNames[1], expectedSecretNames[2]} {
		if rewritten[skipped] != 0 {
			t.Errorf("recorded secret %s was re-written on resume", skipped)
		}
	}
	for _, written := range []string{expectedSecretNames[3], expectedSecretNames[4], expectedSecretNames[5]} {
		if rewritten[written] != 1 {
			t.Errorf("unrecorded secret %s should be written exactly once on resume", written)
		}
	}
	if len(h.fs.patches()) != 1 {
		t.Errorf("expected the binding PATCH on resume, got %d", len(h.fs.patches()))
	}
	if rec := loadBindingRecFromStore(t, h.store); rec == nil || !rec.Verified {
		t.Errorf("binding record missing or unverified after resume: %+v", rec)
	}
	metadata = loadSecretsMetadataFromStore(t, h.store)
	if len(metadata.Operations) != 6 || len(metadata.WriteIntents) != 0 {
		t.Errorf("unexpected metadata after reconciled resume: %+v", metadata)
	}
	h.assertNoSecretLeaks(t, testSecretsPEM, testSecretsAPIKey, "wh-secret", "cs-secret")
}

// TestProvisionWorkspaceSecretsPermissionFailure proves a 403 (missing
// Developer workspace role) stops the run, writes nothing further, records no
// ownership, and leaks nothing even when the upstream echoes the value.
func TestProvisionWorkspaceSecretsPermissionFailure(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.putDefault = http.StatusForbidden
	h.fs.putEchoLeak = true
	eng := h.newEngine(t, defaultSecretsAnswers())
	err := h.runSecretsStep(t, eng)
	if err == nil {
		t.Fatal("expected a permission failure")
	}
	if !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "Developer workspace role") {
		t.Errorf("the error must name the status and the remedy: %v", err)
	}
	if len(h.fs.puts()) != 1 {
		t.Errorf("no further secret may be written after a failure, got %d PUTs", len(h.fs.puts()))
	}
	if len(h.fs.patches()) != 0 {
		t.Error("no PATCH may be sent after a value failure")
	}
	if ops := loadOpsFromStore(t, h.store); len(ops) != 0 {
		t.Errorf("a failed write must not be recorded as owned: %v", ops)
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if intent := metadata.WriteIntents[expectedSecretNames[0]]; intent.Status != SecretIntentRejected {
		t.Errorf("a definite 403 rejection should be recorded as rejected, got %+v", intent)
	}
	// The echoed value must not leak through the error, the UI, the log or
	// the state file.
	if strings.Contains(err.Error(), testSecretsPEM) || strings.Contains(err.Error(), "MIIBFakeKeyMaterial") {
		t.Errorf("the returned error leaks the value: %v", err)
	}
	h.assertNoSecretLeaks(t, testSecretsPEM, testSecretsAPIKey, "wh-secret", "cs-secret", "MIIBFakeKeyMaterial")
}

func TestProvisionWorkspaceSecretsNoPatchWhenGetFails(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.getStatus = http.StatusInternalServerError
	eng := h.newEngine(t, defaultSecretsAnswers())
	err := h.runSecretsStep(t, eng)
	if err == nil || !strings.Contains(err.Error(), "could not be verified") {
		t.Fatalf("provision passed without fresh manual binding verification: %v", err)
	}
	// Values are workspace-scoped and were provisioned; only the binding is
	// blocked, so it falls back to the manual Studio checklist and then fails
	// closed while that resource remains unreadable.
	if len(h.fs.puts()) != 6 {
		t.Errorf("expected the 6 value writes, got %d", len(h.fs.puts()))
	}
	if len(h.fs.patches()) != 0 {
		t.Error("no replacing PATCH may be sent when the existing bindings cannot be read")
	}
	joined := strings.Join(h.ui.manuals, " | ")
	if !strings.Contains(joined, "manually in Mistral Studio") {
		t.Errorf("the manual fallback for the blocked binding was not surfaced: %v", h.ui.manuals)
	}
	if rec := loadBindingRecFromStore(t, h.store); rec != nil {
		t.Errorf("no binding record may be persisted when no PATCH was sent: %+v", rec)
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if metadata.BindingIntent != nil {
		t.Errorf("no PATCH intent may exist when the initial GET blocks the binding: %+v", metadata.BindingIntent)
	}
	if !strings.Contains(joined, testSecretNamespace) {
		t.Error("the manual fallback must use the per-install namespace")
	}
	if strings.Contains(h.ui.allOutput(), "complete binding list was verified") {
		t.Error("a failed GET must not be claimed as verified")
	}
}

func TestProvisionWorkspaceSecretsRefusesIncoherentTarget(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.getBody = `{"id": "dep-1", "name": "someone-elses-deployment", "is_active": true, "worker_count": 1, "active_worker_count": 1, "managed": {"service_id": "svc-1", "name": "someone-elses-deployment", "spec": {"type": "workflows_worker", "secrets": []}, "status": {"phase": "active"}, "stopped": false}, "workers": []}`
	eng := h.newEngine(t, defaultSecretsAnswers())
	err := h.runSecretsStep(t, eng)
	if err == nil || !strings.Contains(err.Error(), "incoherent target") {
		t.Fatalf("expected an incoherent-target refusal, got %v", err)
	}
	if len(h.fs.puts()) != 0 || len(h.fs.patches()) != 0 {
		t.Errorf("no mutation may happen on an incoherent target: %d PUTs, %d PATCHes", len(h.fs.puts()), len(h.fs.patches()))
	}
}

func TestProvisionWorkspaceSecretsVerificationFailure(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.dropOnReadBack = true // the post-PATCH read-back drops a required binding
	eng := h.newEngine(t, defaultSecretsAnswers())
	err := h.runSecretsStep(t, eng)
	if err == nil || !strings.Contains(err.Error(), "read-back verification failed") {
		t.Fatalf("expected a verification failure, got %v", err)
	}
	if len(h.fs.patches()) != 1 {
		t.Fatalf("expected the PATCH to have been sent, got %d", len(h.fs.patches()))
	}
	if rec := loadBindingRecFromStore(t, h.store); rec != nil {
		t.Errorf("an unverified binding must not be recorded as applied: %+v", rec)
	}
	metadata := loadSecretsMetadataFromStore(t, h.store)
	if metadata.BindingIntent == nil || metadata.BindingIntent.Status != SecretIntentUncertain {
		t.Errorf("unreadable verification must leave an uncertain binding intent: %+v", metadata.BindingIntent)
	}
	if strings.Contains(h.ui.allOutput(), "complete binding list was verified") {
		t.Error("an unreadable read-back must not be claimed as verified")
	}
}

// TestProvisionWorkspaceSecretsFailFast proves every local problem is
// refused BEFORE any remote call or prompt.
func TestProvisionWorkspaceSecretsFailFast(t *testing.T) {
	setup := func(t *testing.T, mutate func(h *secretsHarness, eng *Engine)) (*secretsHarness, *Engine) {
		h := newSecretsHarness(t, true)
		eng := h.newEngine(t, defaultSecretsAnswers())
		if mutate != nil {
			mutate(h, eng)
		}
		return h, eng
	}
	assertNoRemote := func(t *testing.T, h *secretsHarness) {
		t.Helper()
		if len(h.fs.puts()) != 0 || h.fs.gets() != 0 || len(h.fs.patches()) != 0 {
			t.Errorf("no remote call may happen on a fail-fast refusal: %d PUTs, %d GETs, %d PATCHes",
				len(h.fs.puts()), h.fs.gets(), len(h.fs.patches()))
		}
		if len(h.ui.confirmCalls) != 0 {
			t.Errorf("no confirmation gate may fire on a fail-fast refusal: %v", h.ui.confirmCalls)
		}
	}

	t.Run("empty workspace id", func(t *testing.T) {
		h, eng := setup(t, nil)
		err := eng.provisionWorkspaceSecrets(context.Background(), "")
		if err == nil {
			t.Fatal("expected an error")
		}
		assertNoRemote(t, h)
	})
	t.Run("unsafe workspace id", func(t *testing.T) {
		h, eng := setup(t, nil)
		err := eng.provisionWorkspaceSecrets(context.Background(), "ws/1")
		if err == nil {
			t.Fatal("expected an error")
		}
		assertNoRemote(t, h)
	})
	t.Run("no deployment name", func(t *testing.T) {
		h, eng := setup(t, func(h *secretsHarness, eng *Engine) {
			eng.State().Resources.DeploymentName = ""
		})
		err := eng.provisionWorkspaceSecrets(context.Background(), testWorkspaceID)
		if err == nil || !strings.Contains(err.Error(), "no deployment name recorded") {
			t.Fatalf("expected a target refusal, got %v", err)
		}
		assertNoRemote(t, h)
	})
	t.Run("no credentials", func(t *testing.T) {
		h := newSecretsHarness(t, false)
		eng := h.newEngine(t, defaultSecretsAnswers())
		err := eng.provisionWorkspaceSecrets(context.Background(), testWorkspaceID)
		if err == nil || !strings.Contains(err.Error(), "no GitHub App credentials") {
			t.Fatalf("expected a credentials refusal, got %v", err)
		}
		assertNoRemote(t, h)
	})
	t.Run("invalid answers", func(t *testing.T) {
		bad := defaultSecretsAnswers()
		bad.AllowedRepositories = nil // fail-closed worker: empty allowlist
		h := newSecretsHarness(t, true)
		eng := h.newEngine(t, bad)
		err := eng.provisionWorkspaceSecrets(context.Background(), testWorkspaceID)
		if err == nil || !strings.Contains(err.Error(), "configuration is invalid") {
			t.Fatalf("expected a config refusal, got %v", err)
		}
		assertNoRemote(t, h)
	})
	t.Run("provisioning key as value", func(t *testing.T) {
		// MISTRAL_MODEL differs from the worker default, so it is emitted —
		// with a value equal to the temporary provisioning key, which must
		// never be stored as a workspace secret.
		bad := defaultSecretsAnswers()
		bad.Model = testSecretsAPIKey
		h := newSecretsHarness(t, true)
		eng := h.newEngine(t, bad)
		err := eng.provisionWorkspaceSecrets(context.Background(), testWorkspaceID)
		if err == nil || !strings.Contains(err.Error(), "must never be stored as a workspace secret") {
			t.Fatalf("expected a forbidden-value refusal, got %v", err)
		}
		assertNoRemote(t, h)
	})
	t.Run("corrupted metadata", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		eng := h.newEngine(t, defaultSecretsAnswers())
		eng.State().Config[secretOpsConfigKey] = "garbage"
		if err := h.store.Save(eng.State()); err != nil {
			t.Fatal(err)
		}
		eng2 := h.newEngine(t, defaultSecretsAnswers())
		err := eng2.provisionWorkspaceSecrets(context.Background(), testWorkspaceID)
		if err == nil || !strings.Contains(err.Error(), "corrupted") {
			t.Fatalf("expected a corrupted-metadata refusal, got %v", err)
		}
		assertNoRemote(t, h)
	})
}

func TestProvisionWorkspaceSecretsMissingAPIKey(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.deps.Mistral.APIKey = ""
	eng := h.newEngine(t, defaultSecretsAnswers())
	err := eng.provisionWorkspaceSecrets(context.Background(), testWorkspaceID)
	if err == nil || !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
		t.Fatalf("expected a missing-key refusal, got %v", err)
	}
	if len(h.fs.puts()) != 0 || h.fs.gets() != 0 {
		t.Error("no remote call may happen without an API key")
	}
}

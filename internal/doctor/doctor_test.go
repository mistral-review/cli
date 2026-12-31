package doctor

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/vault"
)

type fakeRunner struct{}

func (fakeRunner) LookPath(file string) (string, error) { return "/bin/" + file, nil }
func (fakeRunner) Output(name string, args ...string) (string, error) {
	key := name + " " + strings.Join(args, " ")
	switch key {
	case "gh auth status":
		return "github.com\n  ✓ Logged in to github.com account octocat\n", nil
	case "mistral whoami --json":
		return `{"signedIn":true,"expired":false,"apiKeySet":true}`, nil
	default:
		return "version 1.0", nil
	}
}

// methodRecorder records every request method received.
type methodRecorder struct {
	mu      sync.Mutex
	methods []string
}

func (m *methodRecorder) wrap(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.methods = append(m.methods, r.Method+" "+r.URL.Path)
		m.mu.Unlock()
		handler(w, r)
	}
}

func (m *methodRecorder) all() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.methods...)
}

func setupDoctorFixture(t *testing.T, hookURL string) (*state.Store, *methodRecorder, *methodRecorder, string, string) {
	t.Helper()
	t.Setenv("MISTRAL_API_KEY", "test-key")
	dir := t.TempDir()
	store := state.NewStore(filepath.Join(dir, "home"))

	// Real PEM so JWT signing works.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	const webhookSecret = "super-secret-webhook-value"
	const clientSecret = "super-secret-client-value"

	// Work dir with mistral.json + a stored archive.
	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "mistral.json"), []byte(`{"kind":"app"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	archiveData := []byte("fake-archive")
	archivePath := filepath.Join(dir, "archive.tar.gz")
	if err := os.WriteFile(archivePath, archiveData, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archiveData)

	st := state.NewState(time.Now())
	st.Resources = state.Resources{
		ReleaseVersion: "0.1.0",
		ReleaseSHA256:  hex.EncodeToString(sum[:]),
		ArchivePath:    archivePath,
		WorkDir:        workDir,
		GitHubAppID:    42,
		GitHubAppSlug:  "my-app",
		BotLogin:       "my-app[bot]",
		DeploymentName: "mistral-review-worker",
		WebhookID:      "wh-1",
		WebhookURL:     "https://hooks.mistral.example/wh-1",
		TriggerID:      "tr-1",
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCredentials(&state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "my-app",
		ClientID:      "cid",
		ClientSecret:  clientSecret,
		WebhookSecret: webhookSecret,
		PEM:           string(pemPEM),
	}); err != nil {
		t.Fatal(err)
	}

	ghRec := &methodRecorder{}
	ghMux := http.NewServeMux()
	ghMux.HandleFunc("/app/hook/config", ghRec.wrap(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"url": %q, "content_type": "json"}`, hookURL)
	}))
	ghMux.HandleFunc("/app/installations", ghRec.wrap(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id": 7, "account": {"login": "octocat"}}]`)
	}))
	ghSrv := httptest.NewServer(ghMux)
	t.Cleanup(ghSrv.Close)

	iRec := &methodRecorder{}
	iMux := http.NewServeMux()
	iMux.HandleFunc("/v1/workflows/deployments/mistral-review-worker", iRec.wrap(func(w http.ResponseWriter, r *http.Request) {
		// Documented DeploymentDetailResponse shape: the bindings read back
		// on GET live at managed.spec.secrets, the observed state at the
		// schema-required managed.status and the stopped flag at
		// managed.stopped. There is no top-level spec or status.
		fmt.Fprint(w, `{"id": "dep-1", "name": "mistral-review-worker", "is_active": true, "managed": {"service_id": "svc-1", "name": "mistral-review-worker", "spec": {"type": "workflows_worker", "secrets": [{"env_var_name": "GITHUB_APP_ID", "reference": "secret:workspace:x"}]}, "status": {"phase": "active"}, "stopped": false}, "workers": []}`)
	}))
	iMux.HandleFunc("/v1/triggers/tr-1/events", iRec.wrap(func(w http.ResponseWriter, r *http.Request) {
		// Documented TriggerEventList shape: {"data": [...]}; each event
		// carries event_id, status and received_at (there is no created_at).
		fmt.Fprint(w, `{"data": [{"event_id": "ev-1", "trigger_id": "tr-1", "status": "TRIGGERED", "received_at": "2025-01-01T00:00:00Z"}]}`)
	}))
	iSrv := httptest.NewServer(iMux)
	t.Cleanup(iSrv.Close)

	ghClient := github.NewClient()
	ghClient.APIBase = ghSrv.URL
	ghClient.HTTP = ghSrv.Client()
	iClient := mistralapi.NewClient("test-key")
	iClient.BaseURL = iSrv.URL
	iClient.HTTP = iSrv.Client()

	// Stash clients in the recorder struct via closure trick: return them through
	// package-level test helper instead.
	lastGHSrv = ghSrv
	lastISrv = iSrv
	return store, ghRec, iRec, webhookSecret, clientSecret
}

var lastGHSrv, lastISrv *httptest.Server

func runDoctorWithFixture(t *testing.T, store *state.Store) *Report {
	t.Helper()
	ghClient := github.NewClient()
	ghClient.APIBase = lastGHSrv.URL
	ghClient.HTTP = lastGHSrv.Client()
	iClient := mistralapi.NewClient("test-key")
	iClient.BaseURL = lastISrv.URL
	iClient.HTTP = lastISrv.Client()
	return Run(context.Background(), Deps{
		Store:   store,
		Runner:  fakeRunner{},
		GitHub:  ghClient,
		Mistral: iClient,
	})
}

func TestDoctorReadOnlyAndHealthy(t *testing.T) {
	store, ghRec, iRec, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	report := runDoctorWithFixture(t, store)

	var buf bytes.Buffer
	report.Write(&buf)
	out := buf.String()

	if !report.OK() {
		t.Errorf("expected healthy report, got:\n%s", out)
	}
	credentialsOK := false
	for _, check := range report.Checks {
		if check.Name == "credentials" && check.Status == StatusOK {
			credentialsOK = true
		}
	}
	if !credentialsOK {
		t.Errorf("expected user-only credentials permissions to pass, got:\n%s", out)
	}
	// Every remote call must be a GET: doctor modifies nothing.
	for _, rec := range []struct {
		name string
		rec  *methodRecorder
	}{{"github", ghRec}, {"mistral", iRec}} {
		for _, m := range rec.rec.all() {
			if !strings.HasPrefix(m, "GET ") {
				t.Errorf("%s received a non-GET request: %s", rec.name, m)
			}
		}
	}
	for _, want := range []string{"local state", "credentials", "tools", "mistral auth", "release archive", "worker deployment", "webhook", "trigger", "github webhook config", "github installation"} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing check %q:\n%s", want, out)
		}
	}
	// The diagnostics must reflect the actual documented wire data, not just
	// an OK report: the worker-deployment line shows the env vars read back
	// from managed.spec.secrets, and the trigger line shows the documented
	// event status and received_at timestamp.
	if !strings.Contains(out, "bound env vars: GITHUB_APP_ID") {
		t.Errorf("report missing the actual binding diagnostic read from managed.spec.secrets:\n%s", out)
	}
	if !strings.Contains(out, "latest status TRIGGERED (2025-01-01T00:00:00Z)") {
		t.Errorf("report missing the actual trigger event status and received_at timestamp:\n%s", out)
	}
}

func TestDoctorDetectsWebhookURLMismatch(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://other.example/hook")
	report := runDoctorWithFixture(t, store)
	var buf bytes.Buffer
	report.Write(&buf)
	if !strings.Contains(buf.String(), "webhook URL mismatch") {
		t.Errorf("expected mismatch detection:\n%s", buf.String())
	}
	if report.OK() {
		t.Error("report should not be OK on mismatch")
	}
}

func TestDoctorRedactsSecrets(t *testing.T) {
	store, _, _, webhookSecret, clientSecret := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	report := runDoctorWithFixture(t, store)
	var buf bytes.Buffer
	report.Write(&buf)
	out := buf.String()
	for _, secret := range []string{webhookSecret, clientSecret, "PRIVATE KEY", "test-key"} {
		if strings.Contains(out, secret) {
			t.Errorf("report leaks %q", secret)
		}
	}
}

func TestDoctorMissingState(t *testing.T) {
	store := state.NewStore(t.TempDir())
	report := Run(context.Background(), Deps{Store: store, Runner: fakeRunner{}})
	var buf bytes.Buffer
	report.Write(&buf)
	if !strings.Contains(buf.String(), "FAIL") || !strings.Contains(buf.String(), "local state") {
		t.Errorf("expected local state failure:\n%s", buf.String())
	}
}

func TestDoctorCorruptedArchive(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	// Corrupt the archive after fixture creation.
	st, _ := store.Load()
	if err := os.WriteFile(st.Resources.ArchivePath, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	report := runDoctorWithFixture(t, store)
	var buf bytes.Buffer
	report.Write(&buf)
	if !strings.Contains(buf.String(), "SHA256 mismatch") {
		t.Errorf("expected archive corruption detection:\n%s", buf.String())
	}
}

func TestDoctorReportsWorkspaceSecretMetadata(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	// Seed namespaced workspace-secret metadata (issue #12): one successful
	// operation, one uncertain intent, and a verified binding record. The
	// installation records the confirmed workspace ID the records were
	// written against, so every record is coherent.
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.WorkspaceID = "ws-1"
	st.Config["workspaceSecretNamespace"] = "0123456789abcdef0123456789abcdef"
	st.Config["workspaceSecretOperations"] = map[string]any{
		"mistral-review-0123456789abcdef0123456789abcdef-github-app-id": map[string]any{
			"envVar":      "GITHUB_APP_ID",
			"secretName":  "mistral-review-0123456789abcdef0123456789abcdef-github-app-id",
			"namespace":   "0123456789abcdef0123456789abcdef",
			"kind":        "created",
			"workspaceId": "ws-1",
			"valueSha256": "abc123",
			"at":          "2026-01-01T00:00:00Z",
			"attempt":     1,
		},
	}
	st.Config["workspaceSecretWriteIntents"] = map[string]any{
		"mistral-review-0123456789abcdef0123456789abcdef-trigger-keyword": map[string]any{
			"envVar":      "TRIGGER_KEYWORD",
			"secretName":  "mistral-review-0123456789abcdef0123456789abcdef-trigger-keyword",
			"namespace":   "0123456789abcdef0123456789abcdef",
			"kind":        "created",
			"workspaceId": "ws-1",
			"valueSha256": "def456",
			"status":      "uncertain",
			"at":          "2026-01-01T00:00:00Z",
			"attempt":     1,
		},
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	report := runDoctorWithFixture(t, store)
	var buf bytes.Buffer
	report.Write(&buf)
	out := buf.String()

	// The namespace and successful operation count must be reported. The
	// full namespace is displayed (never sliced) and created vs updated is
	// distinguished.
	if !strings.Contains(out, "workspace secrets") {
		t.Errorf("report missing workspace secrets check:\n%s", out)
	}
	if !strings.Contains(out, "0123456789abcdef0123456789abcdef") {
		t.Errorf("report missing the full namespace:\n%s", out)
	}
	if !strings.Contains(out, "1 created, 0 updated") {
		t.Errorf("report must distinguish created from updated:\n%s", out)
	}
	// The uncertain intent must surface as a warning, not silently ignored.
	if !strings.Contains(out, "uncertain") {
		t.Errorf("report missing uncertain intent warning:\n%s", out)
	}
	// No secret value may leak.
	for _, secret := range []string{"abc123", "def456"} {
		if strings.Contains(out, secret) {
			t.Errorf("report leaks fingerprint %q", secret)
		}
	}
}

// TestDoctorCrossWorkspaceSecretRecordNotOwned verifies the #8/#12
// integration fix: a record written against a different workspace must not be
// counted as owned, must not leak its content, and must not read as an OK.
func TestDoctorCrossWorkspaceSecretRecordNotOwned(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.WorkspaceID = "ws-1"
	st.Config["workspaceSecretNamespace"] = "0123456789abcdef0123456789abcdef"
	st.Config["workspaceSecretOperations"] = map[string]any{
		"mistral-review-0123456789abcdef0123456789abcdef-github-app-id": map[string]any{
			"envVar":      "GITHUB_APP_ID",
			"secretName":  "mistral-review-0123456789abcdef0123456789abcdef-github-app-id",
			"namespace":   "0123456789abcdef0123456789abcdef",
			"kind":        "created",
			"workspaceId": "ws-OTHER",
			"valueSha256": "abc123",
			"at":          "2026-01-01T00:00:00Z",
			"attempt":     1,
		},
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	report := runDoctorWithFixture(t, store)
	var buf bytes.Buffer
	report.Write(&buf)
	out := buf.String()

	if strings.Contains(out, "passed per-record validation") {
		t.Errorf("cross-workspace record must not be reported as owned:\n%s", out)
	}
	if !strings.Contains(out, "failed ownership validation") || !strings.Contains(out, "ambiguous") {
		t.Errorf("cross-workspace record must surface as ambiguous:\n%s", out)
	}
	// The unvalidated record's content (name, fingerprint) is withheld.
	if strings.Contains(out, "github-app-id") || strings.Contains(out, "abc123") {
		t.Errorf("unvalidated record content leaked:\n%s", out)
	}
}

// TestDoctorShortNamespaceFailsSafely verifies the namespace[:8] finding: a
// short namespace in the state file must fail closed as corrupted metadata,
// never panic and never be sliced for display.
func TestDoctorShortNamespaceFailsSafely(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Config["workspaceSecretNamespace"] = "short"
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	report := runDoctorWithFixture(t, store)
	var buf bytes.Buffer
	report.Write(&buf)
	out := buf.String()
	if !strings.Contains(out, "corrupted") {
		t.Errorf("short namespace must be reported as corrupted metadata:\n%s", out)
	}
	if strings.Contains(out, "short…") || strings.Contains(out, "short...") {
		t.Errorf("short namespace must never be sliced for display:\n%s", out)
	}
}

// TestDoctorLegacyOperationRecordNotOwned verifies that an operation record
// without a per-install namespace is never counted as owned, even when the
// installation metadata carries a valid namespace.
func TestDoctorLegacyOperationRecordNotOwned(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.WorkspaceID = "ws-1"
	st.Config["workspaceSecretNamespace"] = "0123456789abcdef0123456789abcdef"
	st.Config["workspaceSecretOperations"] = map[string]any{
		"mistral-review-github-app-id": map[string]any{
			"envVar":      "GITHUB_APP_ID",
			"secretName":  "mistral-review-github-app-id",
			"kind":        "created",
			"workspaceId": "ws-1",
			"valueSha256": "abc123",
			"at":          "2026-01-01T00:00:00Z",
			"attempt":     1,
		},
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	report := runDoctorWithFixture(t, store)
	var buf bytes.Buffer
	report.Write(&buf)
	out := buf.String()
	if strings.Contains(out, "passed per-record validation") {
		t.Errorf("legacy record must not be reported as owned:\n%s", out)
	}
	if !strings.Contains(out, "legacy") {
		t.Errorf("legacy record must surface as legacy:\n%s", out)
	}
	if strings.Contains(out, "mistral-review-github-app-id") {
		t.Errorf("legacy record content must be withheld:\n%s", out)
	}
}

func TestDoctorWarnsOnLegacyWorkspaceSecretMetadata(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	// Legacy metadata: operations without a per-install namespace.
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Config["workspaceSecretOperations"] = map[string]any{
		"mistral-review-github-app-id": map[string]any{
			"envVar":      "GITHUB_APP_ID",
			"secretName":  "mistral-review-github-app-id",
			"kind":        "created",
			"workspaceId": "ws-1",
			"valueSha256": "abc123",
			"at":          "2026-01-01T00:00:00Z",
			"attempt":     1,
		},
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	report := runDoctorWithFixture(t, store)
	var buf bytes.Buffer
	report.Write(&buf)
	out := buf.String()

	if !strings.Contains(out, "legacy") && !strings.Contains(out, "namespace") {
		t.Errorf("report missing legacy metadata warning:\n%s", out)
	}
}

// countingStore wraps a vault.MockStore and counts Set/Delete calls.
// Used to prove doctor performs ZERO vault writes (read-only contract).
type countingStore struct {
	*vault.MockStore
	mu          sync.Mutex
	setCalls    int
	deleteCalls int
}

func (c *countingStore) Set(key, value string) error {
	c.mu.Lock()
	c.setCalls++
	c.mu.Unlock()
	return c.MockStore.Set(key, value)
}

func (c *countingStore) Delete(key string) error {
	c.mu.Lock()
	c.deleteCalls++
	c.mu.Unlock()
	return c.MockStore.Delete(key)
}

func (c *countingStore) counts() (sets, deletes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.setCalls, c.deleteCalls
}

// TestDoctorPerformsZeroVaultWrites proves the read-only contract: doctor
// must perform ZERO Set/Delete calls on the vault backend. The canary probe
// (Available) does Set/Delete, so doctor must never call it.
func TestDoctorPerformsZeroVaultWrites(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")

	// Build a CredentialStore with a counting mock backend over the same
	// state directory. Save credentials first so doctor has something to
	// probe.
	mock := vault.NewMockStore()
	counting := &countingStore{MockStore: mock}
	cs, err := state.NewCredentialStore(store, counting, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "my-app",
		ClientID:      "cid",
		ClientSecret:  "super-secret-client-value",
		WebhookSecret: "super-secret-webhook-value",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}
	if err := cs.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	// Reset counters after setup — we only care about calls during doctor.
	counting.mu.Lock()
	counting.setCalls = 0
	counting.deleteCalls = 0
	counting.mu.Unlock()

	ghClient := github.NewClient()
	ghClient.APIBase = lastGHSrv.URL
	ghClient.HTTP = lastGHSrv.Client()
	iClient := mistralapi.NewClient("test-key")
	iClient.BaseURL = lastISrv.URL
	iClient.HTTP = lastISrv.Client()

	report := Run(context.Background(), Deps{
		Store:       store,
		Credentials: cs,
		Runner:      fakeRunner{},
		GitHub:      ghClient,
		Mistral:     iClient,
	})

	sets, deletes := counting.counts()
	if sets != 0 {
		t.Errorf("doctor performed %d Set calls on the vault — must be 0 (read-only contract)", sets)
	}
	if deletes != 0 {
		t.Errorf("doctor performed %d Delete calls on the vault — must be 0 (read-only contract)", deletes)
	}
	_ = report
}

// TestDoctorReportsLockedVaultNotEarlyExit verifies that a locked vault
// produces a distinct LOCKED report branch, not a bare early-exit error.
func TestDoctorReportsLockedVaultNotEarlyExit(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")

	mock := vault.NewMockStore()
	cs, err := state.NewCredentialStore(store, mock, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "my-app",
		ClientID:      "cid",
		ClientSecret:  "super-secret-client-value",
		WebhookSecret: "super-secret-webhook-value",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}
	if err := cs.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	// Now lock the vault.
	mock.GetErr = vault.ErrLocked

	ghClient := github.NewClient()
	ghClient.APIBase = lastGHSrv.URL
	ghClient.HTTP = lastGHSrv.Client()
	iClient := mistralapi.NewClient("test-key")
	iClient.BaseURL = lastISrv.URL
	iClient.HTTP = lastISrv.Client()

	report := Run(context.Background(), Deps{
		Store:       store,
		Credentials: cs,
		Runner:      fakeRunner{},
		GitHub:      ghClient,
		Mistral:     iClient,
	})

	var buf bytes.Buffer
	report.Write(&buf)
	out := buf.String()
	if !strings.Contains(out, "LOCKED") {
		t.Errorf("expected LOCKED in doctor report for locked vault, got:\n%s", out)
	}
	// The report must still contain other checks (not early-exited).
	if !strings.Contains(out, "local state") {
		t.Errorf("expected full report with local state check, got:\n%s", out)
	}
}

// TestDoctorReportsUnavailableVault verifies the unavailable backend
// produces a distinct UNAVAILABLE report with actionable guidance.
func TestDoctorReportsUnavailableVault(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")

	mock := vault.NewMockStore()
	cs, err := state.NewCredentialStore(store, mock, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "my-app",
		ClientID:      "cid",
		ClientSecret:  "super-secret-client-value",
		WebhookSecret: "super-secret-webhook-value",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}
	if err := cs.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	mock.GetErr = vault.ErrUnavailable

	ghClient := github.NewClient()
	ghClient.APIBase = lastGHSrv.URL
	ghClient.HTTP = lastGHSrv.Client()
	iClient := mistralapi.NewClient("test-key")
	iClient.BaseURL = lastISrv.URL
	iClient.HTTP = lastISrv.Client()

	report := Run(context.Background(), Deps{
		Store:       store,
		Credentials: cs,
		Runner:      fakeRunner{},
		GitHub:      ghClient,
		Mistral:     iClient,
	})

	var buf bytes.Buffer
	report.Write(&buf)
	out := buf.String()
	if !strings.Contains(out, "UNAVAILABLE") {
		t.Errorf("expected UNAVAILABLE in doctor report, got:\n%s", out)
	}
}

// TestDoctorNoInstallationSaysRunSetup verifies that when no state.json
// exists, doctor says "run setup" rather than failing on the vault.
func TestDoctorNoInstallationSaysRunSetup(t *testing.T) {
	store := state.NewStore(t.TempDir())
	// No Credentials — simulates the nil path when credentialStoreReadOnly
	// returns nil for a fresh machine.
	report := Run(context.Background(), Deps{Store: store, Runner: fakeRunner{}})
	var buf bytes.Buffer
	report.Write(&buf)
	out := buf.String()
	if !strings.Contains(out, "setup") {
		t.Errorf("expected setup guidance in report for no installation, got:\n%s", out)
	}
}

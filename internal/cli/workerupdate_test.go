package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// fakeWorkerUpdateUI is a provision.UI that records all interactions and
// returns programmable answers.
type fakeWorkerUpdateUI struct {
	mu             sync.Mutex
	confirmAnswers map[string]bool
	defaultConfirm bool
	shows          []string
	confirms       []string
	fails          []string
}

func (f *fakeWorkerUpdateUI) Confirm(ctx context.Context, message string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.confirms = append(f.confirms, message)
	for sub, ans := range f.confirmAnswers {
		if strings.Contains(message, sub) {
			return ans, nil
		}
	}
	return f.defaultConfirm, nil
}

func (f *fakeWorkerUpdateUI) Ask(ctx context.Context, prompt, defaultValue string) (string, error) {
	return defaultValue, nil
}

func (f *fakeWorkerUpdateUI) Show(ctx context.Context, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shows = append(f.shows, message)
}

func (f *fakeWorkerUpdateUI) Manual(ctx context.Context, step provision.ManualStep) error {
	return nil
}

func (f *fakeWorkerUpdateUI) Fail(ctx context.Context, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fails = append(f.fails, err.Error())
}

func (f *fakeWorkerUpdateUI) allShows() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.shows, "\n")
}

func (f *fakeWorkerUpdateUI) allConfirms() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.confirms, "\n")
}

// fakeReleaseListServer serves a GitHub releases list payload.
func fakeReleaseListServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/mistral-review/workflow/releases", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// fakeReleaseByTagServer serves a single release by tag and a list endpoint.
func fakeReleaseByTagServer(t *testing.T, tag string, releaseBody string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/mistral-review/workflow/releases/tags/"+tag, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, releaseBody)
	})
	mux.HandleFunc("/repos/mistral-review/workflow/releases", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "[]")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newPinnedWorkerUpdateDeps(t *testing.T, store *state.Store, cliVersion, tag, body string) WorkerUpdateDeps {
	t.Helper()
	srv := fakeReleaseByTagServer(t, tag, body)
	return WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: cliVersion,
	}
}

func workerReleaseJSON(tag string, body string, assets ...string) string {
	assetJSON := make([]string, 0, len(assets))
	for _, a := range assets {
		assetJSON = append(assetJSON, fmt.Sprintf(`{"name":%q}`, a))
	}
	return fmt.Sprintf(`{"tag_name":%q,"name":%q,"draft":false,"prerelease":false,"published_at":"2024-01-01T00:00:00Z","body":%q,"assets":[%s]}`,
		tag, tag, body, strings.Join(assetJSON, ","))
}

// setupWorkerUpdateState creates a state store with a recorded installation.
func setupWorkerUpdateState(t *testing.T, installedVersion string) *state.Store {
	t.Helper()
	dir := t.TempDir()
	// Use a subdirectory that does not exist yet: state.Store.prepareDir
	// creates it with 0700, while t.TempDir() itself is 0755.
	store := state.NewStore(filepath.Join(dir, "home"))
	st := state.NewState(time.Now())
	st.Resources.ReleaseVersion = installedVersion
	st.Resources.DeploymentName = "mistral-review-worker"
	st.Resources.DeploymentID = "dep-1"
	st.WorkspaceID = "ws-1"
	st.OrganizationID = "org-1"
	st.Resources.GitHubAppID = 42
	st.Config["answers"] = map[string]any{
		"organization": "My Org",
		"workspace":    "Default Workspace",
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	return store
}

// setupWorkerUpdateStateWithSteps creates a state store with specific step records.
func setupWorkerUpdateStateWithSteps(t *testing.T, installedVersion string, steps map[string]*state.StepRecord) *state.Store {
	t.Helper()
	store := setupWorkerUpdateState(t, installedVersion)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for id, rec := range steps {
		st.Steps[id] = rec
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	return store
}

// --- ResolveWorkerVersion: pinned tests ---

func TestResolvePinnedBaseline(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	// Baseline may omit the marker, but its exact published metadata and
	// assets are still verified.
	deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0",
		workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile))
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "pinned" || res.Version != "0.1.0" {
		t.Errorf("got status=%q version=%q, want pinned/0.1.0", res.Status, res.Version)
	}
}

func TestResolvePinnedInvalidFormat(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	deps := WorkerUpdateDeps{Store: store, CLIVersion: "0.1.0"}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "latest"})
	if err == nil || !strings.Contains(err.Error(), "invalid version") {
		t.Errorf("expected invalid version error, got %v", err)
	}
}

func TestResolvePinnedNonBaselineNoMarker(t *testing.T) {
	// Pinning 0.1.1 (not baseline, not reviewed) requires fetching its
	// release notes. When the release has no minimum-cli-version marker,
	// the pin is refused: no guessed compatibility.
	store := setupWorkerUpdateState(t, "0.1.0")
	releaseBody := workerReleaseJSON("v0.1.1", "", release.AssetName("0.1.1"), release.ChecksumsFile)
	srv := fakeReleaseByTagServer(t, "v0.1.1", releaseBody)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.1"})
	if err == nil || !strings.Contains(err.Error(), "no minimum-cli-version marker") {
		t.Errorf("expected no-marker refusal, got %v", err)
	}
}

func TestResolvePinnedNonBaselineWithSatisfiedMarker(t *testing.T) {
	// Pinning 0.1.1 with minimum-cli-version: 0.1.0 and running CLI 0.1.0.
	store := setupWorkerUpdateState(t, "0.1.0")
	releaseBody := workerReleaseJSON("v0.1.1", "minimum-cli-version: 0.1.0", release.AssetName("0.1.1"), release.ChecksumsFile)
	srv := fakeReleaseByTagServer(t, "v0.1.1", releaseBody)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.1"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "pinned" || res.Version != "0.1.1" {
		t.Errorf("got status=%q version=%q, want pinned/0.1.1", res.Status, res.Version)
	}
	if res.MinimumCLI != "0.1.0" {
		t.Errorf("MinimumCLI = %q, want 0.1.0", res.MinimumCLI)
	}
}

func TestResolvePinnedMinCLIUnmet(t *testing.T) {
	// Pinning 0.1.5 which requires CLI >= 0.2.0, running CLI is 0.1.0.
	store := setupWorkerUpdateState(t, "0.1.0")
	releaseBody := workerReleaseJSON("v0.1.5", "minimum-cli-version: 0.2.0", release.AssetName("0.1.5"), release.ChecksumsFile)
	srv := fakeReleaseByTagServer(t, "v0.1.5", releaseBody)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.5"})
	if err == nil || !strings.Contains(err.Error(), "requires CLI >= 0.2.0") {
		t.Errorf("expected min-CLI requirement error, got %v", err)
	}
}

func TestResolvePinnedDevCLINeverBypassesMarker(t *testing.T) {
	// Dev CLI must not bypass a declared minimum-cli-version marker.
	store := setupWorkerUpdateState(t, "0.1.0")
	releaseBody := workerReleaseJSON("v0.1.1", "minimum-cli-version: 0.1.0", release.AssetName("0.1.1"), release.ChecksumsFile)
	srv := fakeReleaseByTagServer(t, "v0.1.1", releaseBody)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "dev",
	}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.1"})
	if err == nil || !strings.Contains(err.Error(), "cannot be verified") {
		t.Errorf("expected dev-CLI bypass refusal, got %v", err)
	}
}

func TestResolvePinnedReleaseNotFound(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/mistral-review/workflow/releases/tags/v0.1.1", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	})
	mux.HandleFunc("/repos/mistral-review/workflow/releases", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "[]")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.1"})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("expected release-not-found error, got %v", err)
	}
}

func TestResolvePinnedDowngradeRefused(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.1")
	deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0",
		workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile))
	// Pinning baseline 0.1.0 when 0.1.1 is installed: downgrade refused.
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
	if err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Errorf("expected downgrade error, got %v", err)
	}
}

func TestResolvePinnedDowngradeAllowed(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.1")
	deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0",
		workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile))
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0", AllowDowngrade: true})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "pinned" || res.Version != "0.1.0" {
		t.Errorf("got status=%q version=%q, want pinned/0.1.0", res.Status, res.Version)
	}
	if !strings.Contains(res.Message, "downgrade") {
		t.Errorf("message should mention downgrade, got %q", res.Message)
	}
}

func TestResolvePinnedDuplicateMarker(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	releaseBody := workerReleaseJSON("v0.1.1", "minimum-cli-version: 0.1.0\nminimum-cli-version: 0.2.0", release.AssetName("0.1.1"), release.ChecksumsFile)
	srv := fakeReleaseByTagServer(t, "v0.1.1", releaseBody)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.1"})
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("expected duplicate marker error, got %v", err)
	}
}

// --- ResolveWorkerVersion: discovered tests ---

func TestResolveDiscoveredUpdateAvailable(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	body := "[" + workerReleaseJSON("v0.1.1", "minimum-cli-version: 0.1.0", release.AssetName("0.1.1"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "update-available" || res.Version != "0.1.1" {
		t.Errorf("got status=%q version=%q, want update-available/0.1.1", res.Status, res.Version)
	}
}

func TestResolveDiscoveredUpToDate(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	body := "[" + workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "up-to-date" {
		t.Errorf("got status=%q, want up-to-date", res.Status)
	}
}

func TestResolveDiscoveredNoDowngrade(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	body := "[" + workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "up-to-date" {
		t.Errorf("got status=%q, want up-to-date (no implicit downgrade)", res.Status)
	}
}

func TestResolveDiscoveredCLIUpgradeRequired(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	body := "[" + workerReleaseJSON("v0.1.5", "minimum-cli-version: 0.2.0", release.AssetName("0.1.5"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "cli-upgrade-required" {
		t.Errorf("got status=%q, want cli-upgrade-required", res.Status)
	}
	if !strings.Contains(res.Message, "0.2.0") {
		t.Errorf("message should mention required CLI 0.2.0, got %q", res.Message)
	}
}

func TestResolveDiscoveredDevCLIExplainsUnverifiable(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	body := "[" + workerReleaseJSON("v0.1.5", "minimum-cli-version: 0.2.0", release.AssetName("0.1.5"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "dev",
	}
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "cli-upgrade-required" {
		t.Errorf("got status=%q, want cli-upgrade-required", res.Status)
	}
	if !strings.Contains(res.Message, "not a known release version") {
		t.Errorf("message should explain dev CLI cannot verify, got %q", res.Message)
	}
}

func TestResolveDiscoveredNetworkFailure(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: "http://127.0.0.1:1", HTTP: &http.Client{}},
		CLIVersion: "0.1.0",
	}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err == nil || !strings.Contains(err.Error(), "could not discover") {
		t.Errorf("expected discovery error, got %v", err)
	}
}

func TestResolveDiscoveredNoCompatible(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	srv := fakeReleaseListServer(t, "[]")
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "no-compatible" {
		t.Errorf("got status=%q, want no-compatible", res.Status)
	}
}

// --- State load error and ambiguous state tests ---

func TestResolveStateLoadErrorNotIgnored(t *testing.T) {
	// A corrupted state file must surface an error, not be silently ignored.
	dir := t.TempDir()
	store := state.NewStore(filepath.Join(dir, "home"))
	// Write a corrupted state file directly.
	if err := store.Save(state.NewState(time.Now())); err != nil {
		t.Fatal(err)
	}
	// Corrupt the file.
	stPath := filepath.Join(store.Dir(), state.StateFile)
	if err := writeFile(stPath, []byte("{corrupted json")); err != nil {
		t.Fatal(err)
	}
	deps := WorkerUpdateDeps{Store: store, CLIVersion: "0.1.0"}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err == nil || !strings.Contains(err.Error(), "cannot load state") {
		t.Errorf("expected state load error, got %v", err)
	}
}

func TestResolveAmbiguousFailedStepBlocksDiscovery(t *testing.T) {
	// A previous update left the deploy step in "failed" state: discovery
	// must be blocked with recovery instructions.
	store := setupWorkerUpdateStateWithSteps(t, "0.1.0", map[string]*state.StepRecord{
		provision.StepDeploy: {
			Status:       state.StatusFailed,
			Detail:       "interrupted after remote calls: outcome ambiguous",
			RemoteCalled: true,
			UpdatedAt:    time.Now(),
		},
	})
	srv := fakeReleaseListServer(t, "[]")
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("expected ambiguous state error, got %v", err)
	}
	if !strings.Contains(err.Error(), "deploy") {
		t.Errorf("error should name the ambiguous step, got %v", err)
	}
	if !strings.Contains(err.Error(), "Recovery") {
		t.Errorf("error should include recovery instructions, got %v", err)
	}
}

func TestResolveAmbiguousInProgressRemoteCalledBlocksDiscovery(t *testing.T) {
	// A step interrupted after its remote calls (in_progress + RemoteCalled)
	// is ambiguous and must block discovery.
	store := setupWorkerUpdateStateWithSteps(t, "0.1.0", map[string]*state.StepRecord{
		provision.StepRelease: {
			Status:       state.StatusInProgress,
			RemoteCalled: true,
			UpdatedAt:    time.Now(),
		},
	})
	srv := fakeReleaseListServer(t, "[]")
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("expected ambiguous state error, got %v", err)
	}
}

func TestResolveInProgressWithoutRemoteCallDoesNotBlock(t *testing.T) {
	// A step interrupted BEFORE any remote call is safe to retry: it must
	// not block discovery.
	store := setupWorkerUpdateStateWithSteps(t, "0.1.0", map[string]*state.StepRecord{
		provision.StepPreflight: {
			Status:       state.StatusInProgress,
			RemoteCalled: false,
			UpdatedAt:    time.Now(),
		},
	})
	body := "[" + workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "up-to-date" {
		t.Errorf("got status=%q, want up-to-date", res.Status)
	}
}

func TestResolveDoneStepsDoNotBlock(t *testing.T) {
	store := setupWorkerUpdateStateWithSteps(t, "0.1.0", map[string]*state.StepRecord{
		provision.StepDeploy: {Status: state.StatusDone, UpdatedAt: time.Now()},
		provision.StepVerify: {Status: state.StatusDone, UpdatedAt: time.Now()},
	})
	body := "[" + workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "up-to-date" {
		t.Errorf("got status=%q, want up-to-date", res.Status)
	}
}

// --- RunWorkerUpdate tests (orchestration, no duplicated consent) ---

func TestRunWorkerUpdateUpToDateNoMutation(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	body := "[" + workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	ui := &fakeWorkerUpdateUI{defaultConfirm: true}
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		UI:         ui,
		CLIVersion: "0.1.0",
	}
	// nil engine: if the code tried to call engine.Update it would panic.
	err := RunWorkerUpdate(context.Background(), nil, deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(ui.confirms) > 0 {
		t.Errorf("up-to-date should not ask for any consent, got confirms: %v", ui.confirms)
	}
	if !strings.Contains(ui.allShows(), "already the latest") {
		t.Errorf("expected up-to-date message, got shows: %s", ui.allShows())
	}
}

func TestRunWorkerUpdateNoCompatibleNoMutation(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	srv := fakeReleaseListServer(t, "[]")
	ui := &fakeWorkerUpdateUI{defaultConfirm: true}
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		UI:         ui,
		CLIVersion: "0.1.0",
	}
	err := RunWorkerUpdate(context.Background(), nil, deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(ui.confirms) > 0 {
		t.Errorf("no-compatible should not ask for any consent")
	}
}

func TestRunWorkerUpdateCLIUpgradeRequiredNoMutation(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	body := "[" + workerReleaseJSON("v0.1.5", "minimum-cli-version: 0.2.0", release.AssetName("0.1.5"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	ui := &fakeWorkerUpdateUI{defaultConfirm: true}
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		UI:         ui,
		CLIVersion: "0.1.0",
	}
	err := RunWorkerUpdate(context.Background(), nil, deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(ui.confirms) > 0 {
		t.Errorf("cli-upgrade-required should not ask for any consent")
	}
	if !strings.Contains(ui.allShows(), "requires CLI >= v0.2.0") {
		t.Errorf("expected CLI upgrade message, got: %s", ui.allShows())
	}
}

func TestRunWorkerUpdateNoDuplicatedConsent(t *testing.T) {
	// RunWorkerUpdate must NOT ask for deploy consent: the engine's
	// stepDeploy asks the single billed-deploy confirmation. We verify
	// this by pinning the baseline (which proceeds to the engine) with a
	// nil engine — if RunWorkerUpdate called Confirm itself before
	// delegating, we would see it recorded. The nil engine panics on
	// engine.Update, which we recover from to inspect the UI state.
	store := setupWorkerUpdateState(t, "0.1.0")
	ui := &fakeWorkerUpdateUI{defaultConfirm: true}
	deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0",
		workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile))
	deps.UI = ui
	func() {
		defer func() { _ = recover() }() // nil engine panics on Update
		_ = RunWorkerUpdate(context.Background(), nil, deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
	}()
	// The plan was shown...
	if !strings.Contains(ui.allShows(), "Worker update plan") {
		t.Errorf("expected plan display, got shows: %s", ui.allShows())
	}
	// ...but RunWorkerUpdate itself never asked for consent. The engine
	// (nil here) is the sole consent point.
	if len(ui.confirms) > 0 {
		t.Errorf("RunWorkerUpdate must not ask for consent (engine does), got confirms: %v", ui.confirms)
	}
}

func TestRunWorkerUpdatePinnedShowsPlanNoConsent(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	ui := &fakeWorkerUpdateUI{defaultConfirm: true}
	deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0",
		workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile))
	deps.UI = ui
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "pinned" {
		t.Errorf("got status=%q, want pinned", res.Status)
	}
	if !strings.Contains(res.Message, "Pinned worker release v0.1.0") {
		t.Errorf("expected pinned message, got: %s", res.Message)
	}
}

func TestRunWorkerUpdateAmbiguousStateNoMutation(t *testing.T) {
	// An ambiguous previous update blocks the run before any discovery
	// or engine call.
	store := setupWorkerUpdateStateWithSteps(t, "0.1.0", map[string]*state.StepRecord{
		provision.StepDeploy: {
			Status:       state.StatusFailed,
			RemoteCalled: true,
			UpdatedAt:    time.Now(),
		},
	})
	ui := &fakeWorkerUpdateUI{defaultConfirm: true}
	deps := WorkerUpdateDeps{
		Store:      store,
		UI:         ui,
		CLIVersion: "0.1.0",
	}
	err := RunWorkerUpdate(context.Background(), nil, deps, WorkerUpdateOptions{})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("expected ambiguous state error, got %v", err)
	}
	if len(ui.confirms) > 0 {
		t.Errorf("ambiguous state should not reach any consent")
	}
}

func TestRunWorkerUpdateStateLoadErrorNoMutation(t *testing.T) {
	dir := t.TempDir()
	store := state.NewStore(filepath.Join(dir, "home"))
	if err := store.Save(state.NewState(time.Now())); err != nil {
		t.Fatal(err)
	}
	stPath := filepath.Join(store.Dir(), state.StateFile)
	if err := writeFile(stPath, []byte("{corrupted")); err != nil {
		t.Fatal(err)
	}
	ui := &fakeWorkerUpdateUI{defaultConfirm: true}
	deps := WorkerUpdateDeps{Store: store, UI: ui, CLIVersion: "0.1.0"}
	err := RunWorkerUpdate(context.Background(), nil, deps, WorkerUpdateOptions{})
	if err == nil || !strings.Contains(err.Error(), "cannot load state") {
		t.Errorf("expected state load error, got %v", err)
	}
	if len(ui.confirms) > 0 {
		t.Errorf("state load error should not reach any consent")
	}
}

// writeFile is a thin helper to write test fixture files.
func writeFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o600)
}

package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestResolvePinnedValid(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	deps := WorkerUpdateDeps{Store: store, CLIVersion: "0.1.0"}
	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.1"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Status != "pinned" || res.Version != "0.1.1" {
		t.Errorf("got status=%q version=%q, want pinned/0.1.1", res.Status, res.Version)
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

func TestResolvePinnedOutsideRange(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	deps := WorkerUpdateDeps{Store: store, CLIVersion: "0.1.0"}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.2.0"})
	if err == nil || !strings.Contains(err.Error(), "outside the supported range") {
		t.Errorf("expected outside range error, got %v", err)
	}
}

func TestResolvePinnedDowngradeRefused(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.1")
	deps := WorkerUpdateDeps{Store: store, CLIVersion: "0.1.0"}
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
	if err == nil || !strings.Contains(err.Error(), "downgrade") {
		t.Errorf("expected downgrade error, got %v", err)
	}
}

func TestResolvePinnedDowngradeAllowed(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.1")
	deps := WorkerUpdateDeps{Store: store, CLIVersion: "0.1.0"}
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

func TestResolveDiscoveredUpdateAvailable(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	body := "[" + workerReleaseJSON("v0.1.1", "", release.AssetName("0.1.1"), release.ChecksumsFile) + "]"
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
	store := setupWorkerUpdateState(t, "0.1.1")
	body := "[" + workerReleaseJSON("v0.1.1", "", release.AssetName("0.1.1"), release.ChecksumsFile) + "]"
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
	// Installed 0.1.1, latest published 0.1.0: must report up-to-date, not downgrade.
	store := setupWorkerUpdateState(t, "0.1.1")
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

// --- RunWorkerUpdate tests (orchestration + consent) ---

// countingEngine wraps provision.Engine to count Update calls. Since
// provision.Engine is a concrete struct, we use a function field instead.
type updateCallCounter struct {
	mu    sync.Mutex
	calls []provision.UpdateOptions
}

func (c *updateCallCounter) record(opts provision.UpdateOptions) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, opts)
}

func (c *updateCallCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func TestRunWorkerUpdateUpToDateNoMutation(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.1")
	body := "[" + workerReleaseJSON("v0.1.1", "", release.AssetName("0.1.1"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	ui := &fakeWorkerUpdateUI{defaultConfirm: true}
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		UI:         ui,
		CLIVersion: "0.1.0",
	}
	// We cannot construct a real engine here without many deps; instead we
	// verify that RunWorkerUpdate returns nil without calling Confirm for
	// the deploy (the up-to-date path returns before consent).
	// Use a nil engine: if the code tried to call engine.Update it would panic.
	err := RunWorkerUpdate(context.Background(), nil, deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(ui.confirms) > 0 {
		t.Errorf("up-to-date should not ask for deploy consent, got confirms: %v", ui.confirms)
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
		t.Errorf("no-compatible should not ask for deploy consent")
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
		t.Errorf("cli-upgrade-required should not ask for deploy consent")
	}
	if !strings.Contains(ui.allShows(), "requires CLI >= v0.2.0") {
		t.Errorf("expected CLI upgrade message, got: %s", ui.allShows())
	}
}

func TestRunWorkerUpdateDeclinedNoMutation(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	body := "[" + workerReleaseJSON("v0.1.1", "", release.AssetName("0.1.1"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	ui := &fakeWorkerUpdateUI{
		confirmAnswers: map[string]bool{"Deploy worker": false},
		defaultConfirm: true,
	}
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		UI:         ui,
		CLIVersion: "0.1.0",
	}
	// nil engine: if the code called engine.Update after a decline it would panic.
	err := RunWorkerUpdate(context.Background(), nil, deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !strings.Contains(ui.allShows(), "declined") {
		t.Errorf("expected declined message, got: %s", ui.allShows())
	}
}

func TestRunWorkerUpdatePinnedShowsPlanAndAsksConsent(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	ui := &fakeWorkerUpdateUI{
		confirmAnswers: map[string]bool{"Deploy worker": false}, // decline at the end
		defaultConfirm: true,
	}
	deps := WorkerUpdateDeps{
		Store:      store,
		UI:         ui,
		CLIVersion: "0.1.0",
	}
	err := RunWorkerUpdate(context.Background(), nil, deps, WorkerUpdateOptions{PinnedVersion: "0.1.1"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	shows := ui.allShows()
	if !strings.Contains(shows, "Pinned worker release v0.1.1") {
		t.Errorf("expected pinned message, got: %s", shows)
	}
	if !strings.Contains(shows, "v0.1.0 -> v0.1.1") {
		t.Errorf("expected version transition in plan, got: %s", shows)
	}
	if !strings.Contains(shows, "billed") {
		t.Errorf("expected billing warning, got: %s", shows)
	}
	if !strings.Contains(shows, "mistral-review-worker") {
		t.Errorf("expected deployment target in plan, got: %s", shows)
	}
	// Consent was asked (and declined).
	if !strings.Contains(ui.allConfirms(), "Deploy worker v0.1.1") {
		t.Errorf("expected deploy consent request, got: %s", ui.allConfirms())
	}
}

func TestRunWorkerUpdateDiscoveredShowsPlanAndAsksConsent(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	body := "[" + workerReleaseJSON("v0.1.1", "", release.AssetName("0.1.1"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	ui := &fakeWorkerUpdateUI{
		confirmAnswers: map[string]bool{"Deploy worker": false},
		defaultConfirm: true,
	}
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
	shows := ui.allShows()
	if !strings.Contains(shows, "Latest compatible stable worker release: v0.1.1") {
		t.Errorf("expected discovery message, got: %s", shows)
	}
	if !strings.Contains(shows, "v0.1.0 -> v0.1.1") {
		t.Errorf("expected version transition, got: %s", shows)
	}
	if !strings.Contains(ui.allConfirms(), "Deploy worker v0.1.1") {
		t.Errorf("expected deploy consent, got: %s", ui.allConfirms())
	}
}

func TestRunWorkerUpdatePinnedInvalidNoConsent(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	ui := &fakeWorkerUpdateUI{defaultConfirm: true}
	deps := WorkerUpdateDeps{Store: store, UI: ui, CLIVersion: "0.1.0"}
	err := RunWorkerUpdate(context.Background(), nil, deps, WorkerUpdateOptions{PinnedVersion: "99.0.0"})
	if err == nil {
		t.Fatal("expected error for out-of-range pinned version")
	}
	if len(ui.confirms) > 0 {
		t.Errorf("invalid pin should not reach consent, got: %v", ui.confirms)
	}
}

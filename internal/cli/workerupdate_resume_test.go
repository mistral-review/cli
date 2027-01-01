package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

func setPendingWorkerVersion(t *testing.T, store *state.Store, version string) {
	t.Helper()
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Resources.PendingReleaseVersion = version
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
}

func TestResolveSafeFailedStepDoesNotBlockDiscovery(t *testing.T) {
	store := setupWorkerUpdateStateWithSteps(t, "0.1.0", map[string]*state.StepRecord{
		provision.StepDeploy: {
			Status:       state.StatusFailed,
			Detail:       "deployment refused by user",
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
	resolution, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("safe failed step blocked resolution: %v", err)
	}
	if resolution.Status != "up-to-date" {
		t.Errorf("status = %q, want up-to-date", resolution.Status)
	}
}

func TestResolveInterruptedTargetResumesWithoutDiscovery(t *testing.T) {
	store := setupWorkerUpdateStateWithSteps(t, "0.1.0", map[string]*state.StepRecord{
		provision.StepDeploy: {
			Status:       state.StatusFailed,
			RemoteCalled: true,
			UpdatedAt:    time.Now(),
		},
	})
	setPendingWorkerVersion(t, store, "0.1.1")

	var listCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/mistral-review/workflow/releases/tags/v0.1.1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, workerReleaseJSON("v0.1.1", "minimum-cli-version: 0.1.0", release.AssetName("0.1.1"), release.ChecksumsFile))
	})
	mux.HandleFunc("/repos/mistral-review/workflow/releases", func(w http.ResponseWriter, r *http.Request) {
		listCalls.Add(1)
		fmt.Fprint(w, "[]")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}

	resolution, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("pinned resume was blocked: %v", err)
	}
	if resolution.Status != "pinned" || resolution.Version != "0.1.1" {
		t.Errorf("resume resolution = %+v, want pinned 0.1.1", resolution)
	}
	if !strings.Contains(resolution.Message, "Resuming interrupted") {
		t.Errorf("resume message = %q", resolution.Message)
	}
	if got := listCalls.Load(); got != 0 {
		t.Errorf("resume performed discovery list calls = %d, want zero", got)
	}

	if _, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"}); err == nil || !strings.Contains(err.Error(), "refusing to switch") {
		t.Errorf("different pin was not refused: %v", err)
	}
}

// TestResolveInterruptedPrereleaseTargetResumesFullVersion proves an
// interrupted update to a prerelease target resumes with the FULL RC string
// preserved: the by-tag metadata is re-validated (prerelease flag, contract
// assets, lockstep marker equal to the pending version), no discovery list
// call happens, a different pin is refused, and the recorded pending string
// is left untouched.
func TestResolveInterruptedPrereleaseTargetResumesFullVersion(t *testing.T) {
	store := setupWorkerUpdateStateWithSteps(t, "0.1.0", map[string]*state.StepRecord{
		provision.StepDeploy: {
			Status:       state.StatusFailed,
			RemoteCalled: true,
			UpdatedAt:    time.Now(),
		},
	})
	setPendingWorkerVersion(t, store, "0.3.0-rc.1")

	var listCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/mistral-review/workflow/releases/tags/v0.3.0-rc.1", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, workerPrereleaseJSON("v0.3.0-rc.1", true, "minimum-cli-version: 0.3.0-rc.1", release.AssetName("0.3.0-rc.1"), release.ChecksumsFile))
	})
	mux.HandleFunc("/repos/mistral-review/workflow/releases", func(w http.ResponseWriter, r *http.Request) {
		listCalls.Add(1)
		fmt.Fprint(w, "[]")
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.3.0-rc.1",
	}

	resolution, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("prerelease resume was blocked: %v", err)
	}
	if resolution.Status != "pinned" || resolution.Version != "0.3.0-rc.1" {
		t.Errorf("resume resolution = %+v, want pinned 0.3.0-rc.1", resolution)
	}
	if !strings.Contains(resolution.Message, "Resuming interrupted worker update v0.3.0-rc.1") {
		t.Errorf("resume message = %q, want the full RC string", resolution.Message)
	}
	if got := listCalls.Load(); got != 0 {
		t.Errorf("resume performed discovery list calls = %d, want zero", got)
	}

	if _, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"}); err == nil || !strings.Contains(err.Error(), "refusing to switch") {
		t.Errorf("different pin was not refused: %v", err)
	}
	st, err := store.Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if st.Resources.PendingReleaseVersion != "0.3.0-rc.1" {
		t.Errorf("PendingReleaseVersion = %q, want the full 0.3.0-rc.1 preserved", st.Resources.PendingReleaseVersion)
	}
}

func TestRunWorkerUpdateOutcomeDistinguishesUpToDate(t *testing.T) {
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
	outcome, err := RunWorkerUpdateWithOutcome(context.Background(), nil, deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if outcome == nil || outcome.Status != "up-to-date" {
		t.Fatalf("outcome = %+v, want up-to-date", outcome)
	}
	if len(ui.confirms) != 0 {
		t.Errorf("up-to-date asked for consent: %v", ui.confirms)
	}
}

func TestResolveDiscoveredReportsInstalledNewerThanBest(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.2.0")
	body := "[" + workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile) + "]"
	srv := fakeReleaseListServer(t, body)
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	resolution, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if resolution.Status != "up-to-date" {
		t.Fatalf("status = %q, want up-to-date", resolution.Status)
	}
	if !strings.Contains(resolution.Message, "newer than the best compatible published release v0.1.0") {
		t.Fatalf("newer-than-best outcome is inaccurate: %q", resolution.Message)
	}
}

func TestResolveLegacyAmbiguousStateAllowsExplicitPin(t *testing.T) {
	store := setupWorkerUpdateStateWithSteps(t, "0.1.0", map[string]*state.StepRecord{
		provision.StepDeploy: {
			Status:       state.StatusFailed,
			RemoteCalled: true,
			UpdatedAt:    time.Now(),
		},
	})
	srv := fakeReleaseByTagServer(t, "v0.1.1", workerReleaseJSON("v0.1.1", "minimum-cli-version: 0.1.0", release.AssetName("0.1.1"), release.ChecksumsFile))
	deps := WorkerUpdateDeps{
		Store:      store,
		Discoverer: release.Discoverer{APIBase: srv.URL, HTTP: srv.Client()},
		CLIVersion: "0.1.0",
	}
	resolution, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.1"})
	if err != nil {
		t.Fatalf("explicit legacy resume pin was blocked: %v", err)
	}
	if resolution.Status != "pinned" || resolution.Version != "0.1.1" || !strings.Contains(resolution.Message, "reconciliation") {
		t.Errorf("legacy resolution = %+v, want explicit pinned reconciliation path", resolution)
	}
}

package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// setupPinServer serves by-tag worker release metadata for exactly one tag
// and counts every request, so tests can prove refusals happen before any
// network call.
func setupPinServer(t *testing.T, tag, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/mistral-review/workflow/releases/tags/"+tag, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, body)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"not found"}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &hits
}

// withCLIVersion sets the package Version var for the duration of a test.
func withCLIVersion(t *testing.T, version string) {
	t.Helper()
	original := Version
	Version = version
	t.Cleanup(func() { Version = original })
}

// recordedSetupStore builds a state store whose recorded installation
// carries the given release version ("" for a fresh installation).
func recordedSetupStore(t *testing.T, recordedVersion string) *state.Store {
	t.Helper()
	store := state.NewStore(filepath.Join(t.TempDir(), "home"))
	if recordedVersion == "" {
		return store
	}
	st := state.NewState(time.Now())
	st.Resources.ReleaseVersion = recordedVersion
	if err := store.Save(st); err != nil {
		t.Fatalf("save state: %v", err)
	}
	return store
}

const rc11LockstepBody = "minimum-cli-version: 0.3.0-rc.1"

// TestValidateSetupPinFreshInstallAcceptsValidatedRC proves condition:
// the fresh-install path performs the same official tag, draft, channel,
// asset, marker and policy validation as an update pin — an exact RC pin is
// accepted only when every check passes.
func TestValidateSetupPinFreshInstallAcceptsValidatedRC(t *testing.T) {
	withCLIVersion(t, "0.3.0-rc.1")
	srv, hits := setupPinServer(t, "v0.3.0-rc.1",
		workerPrereleaseJSON("v0.3.0-rc.1", true, rc11LockstepBody, release.AssetName("0.3.0-rc.1"), release.ChecksumsFile))
	common := &commonFlags{githubAPIURL: srv.URL}
	store := recordedSetupStore(t, "")

	if err := validateSetupPin(context.Background(), common, store, "0.3.0-rc.1"); err != nil {
		t.Fatalf("validated RC pin refused on a fresh install: %v", err)
	}
	if hits.Load() == 0 {
		t.Error("expected the official tag metadata to be fetched for validation")
	}
}

// TestValidateSetupPinFreshInstallRefusals proves the fresh-install path
// refuses an RC pin whose official metadata fails any check: prerelease flag
// mismatch (both directions), draft, missing or mismatched lockstep marker,
// unmet CLI requirement, and malformed grammar — the last with zero network
// calls.
func TestValidateSetupPinFreshInstallRefusals(t *testing.T) {
	withCLIVersion(t, "0.3.0-rc.1")
	rcAssets := []string{release.AssetName("0.3.0-rc.1"), release.ChecksumsFile}

	cases := []struct {
		name     string
		pin      string
		tag      string
		body     string
		want     string
		wantHits bool
	}{
		{
			name: "RC pin on stable-flagged metadata",
			pin:  "0.3.0-rc.1", tag: "v0.3.0-rc.1",
			body: workerPrereleaseJSON("v0.3.0-rc.1", false, rc11LockstepBody, rcAssets...),
			want: "not marked as a prerelease", wantHits: true,
		},
		{
			name: "stable pin on prerelease-flagged metadata",
			pin:  "0.3.0", tag: "v0.3.0",
			body: workerPrereleaseJSON("v0.3.0", true, "minimum-cli-version: 0.1.0", release.AssetName("0.3.0"), release.ChecksumsFile),
			want: "marked as a prerelease", wantHits: true,
		},
		{
			name: "draft release",
			pin:  "0.3.0-rc.1", tag: "v0.3.0-rc.1",
			body: fmt.Sprintf(`{"tag_name":"v0.3.0-rc.1","name":"v0.3.0-rc.1","draft":true,"prerelease":true,"published_at":"2024-01-01T00:00:00Z","body":%q,"assets":[{"name":%q},{"name":%q}]}`,
				rc11LockstepBody, release.AssetName("0.3.0-rc.1"), release.ChecksumsFile),
			want: "draft", wantHits: true,
		},
		{
			name: "missing lockstep marker",
			pin:  "0.3.0-rc.1", tag: "v0.3.0-rc.1",
			body: workerPrereleaseJSON("v0.3.0-rc.1", true, "", rcAssets...),
			want: "requires exactly one minimum-cli-version marker equal to the pinned version", wantHits: true,
		},
		{
			name: "lockstep marker different from pin",
			pin:  "0.3.0-rc.1", tag: "v0.3.0-rc.1",
			body: workerPrereleaseJSON("v0.3.0-rc.1", true, "minimum-cli-version: 0.2.0", rcAssets...),
			want: "requires exactly one minimum-cli-version marker equal to the pinned version", wantHits: true,
		},
		{
			name: "tag does not exist",
			pin:  "0.3.0-rc.1", tag: "v9.9.9",
			body: workerPrereleaseJSON("v9.9.9", true, rc11LockstepBody, rcAssets...),
			want: "does not exist", wantHits: true,
		},
		{
			name: "missing contract assets",
			pin:  "0.3.0-rc.1", tag: "v0.3.0-rc.1",
			body: workerPrereleaseJSON("v0.3.0-rc.1", true, rc11LockstepBody),
			want: "missing required contract assets", wantHits: true,
		},
		{
			name: "malformed strict-core pin",
			pin:  "01.2.3", tag: "v01.2.3",
			body: workerPrereleaseJSON("v01.2.3", false, "", release.AssetName("01.2.3"), release.ChecksumsFile),
			want: "invalid version", wantHits: false,
		},
		{
			name: "build metadata pin",
			pin:  "0.3.0-rc.1+build", tag: "v0.3.0-rc.1+build",
			body: workerPrereleaseJSON("v0.3.0-rc.1+build", true, rc11LockstepBody, rcAssets...),
			want: "invalid version", wantHits: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, hits := setupPinServer(t, c.tag, c.body)
			common := &commonFlags{githubAPIURL: srv.URL}
			store := recordedSetupStore(t, "")
			err := validateSetupPin(context.Background(), common, store, c.pin)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("expected a refusal containing %q, got %v", c.want, err)
			}
			if c.wantHits && hits.Load() == 0 {
				t.Error("expected the official tag metadata to be fetched before the refusal")
			}
			if !c.wantHits && hits.Load() != 0 {
				t.Errorf("grammar refusal must happen before any network call, got %d hits", hits.Load())
			}
		})
	}
}

// TestValidateSetupPinRefusesDowngradeBeforeNetwork proves the setup
// downgrade guard: a requested version older than the recorded one (stable
// or prerelease) is refused with the deliberate-update remedy BEFORE any
// network call, and the recorded state is preserved.
func TestValidateSetupPinRefusesDowngradeBeforeNetwork(t *testing.T) {
	withCLIVersion(t, "0.3.0-rc.1")
	cases := []struct {
		name     string
		recorded string
		pin      string
	}{
		{"recorded prerelease vs requested stable", "0.3.0-rc.1", "0.1.0"},
		{"recorded stable vs requested older stable", "0.1.1", "0.1.0"},
		{"recorded rc.2 vs requested rc.1", "0.3.0-rc.2", "0.3.0-rc.1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, hits := setupPinServer(t, "v"+c.pin, workerPrereleaseJSON("v"+c.pin, false, "", release.AssetName(c.pin), release.ChecksumsFile))
			common := &commonFlags{githubAPIURL: srv.URL}
			store := recordedSetupStore(t, c.recorded)
			err := validateSetupPin(context.Background(), common, store, c.pin)
			if err == nil || !strings.Contains(err.Error(), "refusing to downgrade through setup") {
				t.Fatalf("expected a downgrade refusal, got %v", err)
			}
			if !strings.Contains(err.Error(), "mistral-review update --release-version "+c.pin+" --allow-downgrade") {
				t.Errorf("refusal should point at the deliberate update path: %v", err)
			}
			if hits.Load() != 0 {
				t.Errorf("downgrade refusal must happen before any network call, got %d hits", hits.Load())
			}
			st, loadErr := store.Load()
			if loadErr != nil {
				t.Fatalf("load state: %v", loadErr)
			}
			if st.Resources.ReleaseVersion != c.recorded {
				t.Errorf("recorded version changed despite the refusal: %q", st.Resources.ReleaseVersion)
			}
		})
	}
}

// TestValidateSetupPinRecordedOlderAcceptsUpgrade proves a recorded older
// installation can move to an exact RC pin through setup when the official
// metadata validates (the CLI prerelease released first or alongside).
func TestValidateSetupPinRecordedOlderAcceptsUpgrade(t *testing.T) {
	withCLIVersion(t, "0.3.0-rc.1")
	srv, _ := setupPinServer(t, "v0.3.0-rc.1",
		workerPrereleaseJSON("v0.3.0-rc.1", true, rc11LockstepBody, release.AssetName("0.3.0-rc.1"), release.ChecksumsFile))
	common := &commonFlags{githubAPIURL: srv.URL}
	store := recordedSetupStore(t, "0.1.0")

	if err := validateSetupPin(context.Background(), common, store, "0.3.0-rc.1"); err != nil {
		t.Fatalf("valid RC upgrade pin refused: %v", err)
	}
}

// TestValidateSetupPinUnreadableStateRefuses proves a state load failure
// (other than a fresh installation) refuses the pin instead of validating
// against an unverified record.
func TestValidateSetupPinUnreadableStateRefuses(t *testing.T) {
	withCLIVersion(t, "0.3.0-rc.1")
	srv, hits := setupPinServer(t, "v0.3.0-rc.1",
		workerPrereleaseJSON("v0.3.0-rc.1", true, rc11LockstepBody, release.AssetName("0.3.0-rc.1"), release.ChecksumsFile))
	common := &commonFlags{githubAPIURL: srv.URL}

	// A directory at the state file path makes Load fail with a non-NotExist
	// error on every platform.
	dir := t.TempDir()
	store := state.NewStore(filepath.Join(dir, "home"))
	if err := os.MkdirAll(filepath.Join(store.Dir(), state.StateFile), 0o755); err != nil {
		t.Fatalf("mkdir state file path: %v", err)
	}

	err := validateSetupPin(context.Background(), common, store, "0.3.0-rc.1")
	if err == nil || !strings.Contains(err.Error(), "cannot load state") {
		t.Fatalf("expected a state-load refusal, got %v", err)
	}
	if hits.Load() != 0 {
		t.Errorf("state-load refusal must happen before any network call, got %d hits", hits.Load())
	}
}

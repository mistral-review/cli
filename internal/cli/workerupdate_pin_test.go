package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/release"
)

func TestResolvePinnedBaselineEnforcesDeclaredMinimum(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0",
		workerReleaseJSON("v0.1.0", "minimum-cli-version: 0.2.0", release.AssetName("0.1.0"), release.ChecksumsFile))

	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
	if err == nil || !strings.Contains(err.Error(), "requires CLI >= 0.2.0") {
		t.Fatalf("baseline declared minimum was not enforced: %v", err)
	}
}

func TestResolvePinnedRejectsMismatchedExactTag(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	// The endpoint for the requested baseline deliberately returns another
	// tag. Policy approval must never make this metadata acceptable.
	deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0",
		workerReleaseJSON("v0.1.1", "minimum-cli-version: 0.1.0", release.AssetName("0.1.1"), release.ChecksumsFile))

	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
	if err == nil || !strings.Contains(err.Error(), "tag mismatch") || !strings.Contains(err.Error(), "v0.1.1") {
		t.Fatalf("mismatched exact tag was not refused: %v", err)
	}
}

func TestResolvePinnedRequiresContractAssets(t *testing.T) {
	tests := []struct {
		name   string
		assets []string
		want   string
	}{
		{name: "archive", assets: []string{release.ChecksumsFile}, want: release.AssetName("0.1.0")},
		{name: "checksums", assets: []string{release.AssetName("0.1.0")}, want: release.ChecksumsFile},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := setupWorkerUpdateState(t, "0.1.0")
			deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0",
				workerReleaseJSON("v0.1.0", "", tt.assets...))

			_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
			if err == nil || !strings.Contains(err.Error(), "missing required contract assets") || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("missing %s was not refused with an actionable error: %v", tt.name, err)
			}
		})
	}
}

func TestResolvePinnedBaselineRejectsUnstableMetadata(t *testing.T) {
	for _, tt := range []struct {
		name string
		old  string
		new  string
		want string
	}{
		{name: "draft", old: `"draft":false`, new: `"draft":true`, want: "draft"},
		{name: "prerelease", old: `"prerelease":false`, new: `"prerelease":true`, want: "marked as a prerelease"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := setupWorkerUpdateState(t, "0.1.0")
			body := strings.Replace(workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile), tt.old, tt.new, 1)
			deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0", body)

			_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("unstable baseline metadata was not refused: %v", err)
			}
		})
	}
}

func TestResolvePinnedBaselineRejectsInvalidMarkers(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		want string
	}{
		{name: "malformed", body: "minimum-cli-version: nope", want: "malformed"},
		{name: "duplicate", body: "minimum-cli-version: 0.1.0\nminimum-cli-version: 0.1.0", want: "duplicate"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := setupWorkerUpdateState(t, "0.1.0")
			deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0",
				workerReleaseJSON("v0.1.0", tt.body, release.AssetName("0.1.0"), release.ChecksumsFile))

			_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("invalid baseline marker was not refused: %v", err)
			}
		})
	}
}

// workerPrereleaseJSON builds release metadata for a prerelease tag with an
// explicit prerelease flag, mirroring workerReleaseJSON.
func workerPrereleaseJSON(tag string, prerelease bool, body string, assets ...string) string {
	assetJSON := make([]string, 0, len(assets))
	for _, a := range assets {
		assetJSON = append(assetJSON, fmt.Sprintf(`{"name":%q}`, a))
	}
	return fmt.Sprintf(`{"tag_name":%q,"name":%q,"draft":false,"prerelease":%t,"published_at":"2024-01-01T00:00:00Z","body":%q,"assets":[%s]}`,
		tag, tag, prerelease, body, strings.Join(assetJSON, ","))
}

// TestResolvePinnedPrereleaseAccepted proves an explicit exact prerelease
// worker pin is accepted when the release metadata is marked prerelease, the
// contract assets match the prerelease version and the lockstep
// minimum-cli-version marker equals the pinned version, satisfied by the
// running CLI (the CLI prerelease is released first or alongside).
func TestResolvePinnedPrereleaseAccepted(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.1.0")
	deps := newPinnedWorkerUpdateDeps(t, store, "0.3.0-rc.1", "v0.3.0-rc.1",
		workerPrereleaseJSON("v0.3.0-rc.1", true, "minimum-cli-version: 0.3.0-rc.1", release.AssetName("0.3.0-rc.1"), release.ChecksumsFile))

	res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.3.0-rc.1"})
	if err != nil {
		t.Fatalf("prerelease pin refused: %v", err)
	}
	if res.Status != "pinned" || res.Version != "0.3.0-rc.1" {
		t.Errorf("resolution = %+v, want pinned 0.3.0-rc.1", res)
	}
	if res.MinimumCLI != "0.3.0-rc.1" {
		t.Errorf("MinimumCLI = %q, want 0.3.0-rc.1", res.MinimumCLI)
	}
}

// TestResolvePinnedPrereleaseMetadataMismatch proves a prerelease pin is
// refused when the release metadata is not marked prerelease, and a stable
// pin is refused when the metadata is marked prerelease.
func TestResolvePinnedPrereleaseMetadataMismatch(t *testing.T) {
	t.Run("prerelease pin on stable-flagged metadata", func(t *testing.T) {
		store := setupWorkerUpdateState(t, "0.1.0")
		deps := newPinnedWorkerUpdateDeps(t, store, "0.2.0", "v0.3.0-rc.1",
			workerPrereleaseJSON("v0.3.0-rc.1", false, "minimum-cli-version: 0.2.0", release.AssetName("0.3.0-rc.1"), release.ChecksumsFile))
		_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.3.0-rc.1"})
		if err == nil || !strings.Contains(err.Error(), "not marked as a prerelease") {
			t.Fatalf("mismatched prerelease metadata was not refused: %v", err)
		}
	})
	t.Run("stable pin on prerelease-flagged metadata", func(t *testing.T) {
		store := setupWorkerUpdateState(t, "0.1.0")
		deps := newPinnedWorkerUpdateDeps(t, store, "0.2.0", "v0.3.0",
			workerPrereleaseJSON("v0.3.0", true, "minimum-cli-version: 0.2.0", release.AssetName("0.3.0"), release.ChecksumsFile))
		_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.3.0"})
		if err == nil || !strings.Contains(err.Error(), "marked as a prerelease") {
			t.Fatalf("stable pin on a prerelease release was not refused: %v", err)
		}
	})
}

// TestResolvePinnedPrereleaseRequiresLockstepMarker proves a prerelease
// worker pin gets no implicit compatibility: it is authorized only by a
// single minimum-cli-version marker EQUAL to the pinned version. A missing
// marker or a marker naming a different version is refused — the marker is
// never read from CompatibilityPolicy and never used for stable selection.
func TestResolvePinnedPrereleaseRequiresLockstepMarker(t *testing.T) {
	t.Run("no marker", func(t *testing.T) {
		store := setupWorkerUpdateState(t, "0.1.0")
		deps := newPinnedWorkerUpdateDeps(t, store, "0.3.0-rc.1", "v0.3.0-rc.1",
			workerPrereleaseJSON("v0.3.0-rc.1", true, "", release.AssetName("0.3.0-rc.1"), release.ChecksumsFile))
		_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.3.0-rc.1"})
		if err == nil || !strings.Contains(err.Error(), "requires exactly one minimum-cli-version marker equal to the pinned version") {
			t.Fatalf("prerelease pin without the lockstep marker was not refused: %v", err)
		}
	})
	t.Run("marker different from pin", func(t *testing.T) {
		store := setupWorkerUpdateState(t, "0.1.0")
		deps := newPinnedWorkerUpdateDeps(t, store, "0.3.0-rc.1", "v0.3.0-rc.1",
			workerPrereleaseJSON("v0.3.0-rc.1", true, "minimum-cli-version: 0.2.0", release.AssetName("0.3.0-rc.1"), release.ChecksumsFile))
		_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.3.0-rc.1"})
		if err == nil || !strings.Contains(err.Error(), "requires exactly one minimum-cli-version marker equal to the pinned version") {
			t.Fatalf("prerelease pin with a mismatched marker was not refused: %v", err)
		}
	})
}

// TestResolvePinnedPrereleaseDowngradeSemantics pins the semver downgrade
// policy for worker pins: a prerelease ranks below its own stable release.
func TestResolvePinnedPrereleaseDowngradeSemantics(t *testing.T) {
	body := workerPrereleaseJSON("v0.3.0-rc.1", true, "minimum-cli-version: 0.3.0-rc.1", release.AssetName("0.3.0-rc.1"), release.ChecksumsFile)
	t.Run("prerelease pin over installed stable is a downgrade", func(t *testing.T) {
		store := setupWorkerUpdateState(t, "0.3.0")
		deps := newPinnedWorkerUpdateDeps(t, store, "0.3.0", "v0.3.0-rc.1", body)
		_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.3.0-rc.1"})
		if err == nil || !strings.Contains(err.Error(), "refusing an implicit downgrade") {
			t.Fatalf("prerelease downgrade was not refused: %v", err)
		}
	})
	t.Run("prerelease downgrade allowed explicitly", func(t *testing.T) {
		store := setupWorkerUpdateState(t, "0.3.0")
		deps := newPinnedWorkerUpdateDeps(t, store, "0.3.0", "v0.3.0-rc.1", body)
		res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.3.0-rc.1", AllowDowngrade: true})
		if err != nil {
			t.Fatalf("explicit prerelease downgrade refused: %v", err)
		}
		if res.Version != "0.3.0-rc.1" {
			t.Errorf("resolution version = %q", res.Version)
		}
	})
	t.Run("stable pin over installed prerelease is an upgrade", func(t *testing.T) {
		store := setupWorkerUpdateState(t, "0.3.0-rc.1")
		deps := newPinnedWorkerUpdateDeps(t, store, "0.3.0", "v0.3.0",
			workerReleaseJSON("v0.3.0", "minimum-cli-version: 0.1.0", release.AssetName("0.3.0"), release.ChecksumsFile))
		res, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.3.0"})
		if err != nil {
			t.Fatalf("stable pin over an installed prerelease refused: %v", err)
		}
		if res.Version != "0.3.0" {
			t.Errorf("resolution version = %q", res.Version)
		}
	})
}

// TestResolvePinnedPrereleaseCLIUnmetLockstep proves the lockstep
// consequence of the marker rule: worker 0.3.0-rc.2 requires CLI >=
// 0.3.0-rc.2, so a CLI still on 0.3.0-rc.1 cannot use it — the requirement
// is enforced fail-closed under semver precedence (rc.1 < rc.2).
func TestResolvePinnedPrereleaseCLIUnmetLockstep(t *testing.T) {
	store := setupWorkerUpdateState(t, "0.3.0-rc.1")
	deps := newPinnedWorkerUpdateDeps(t, store, "0.3.0-rc.1", "v0.3.0-rc.2",
		workerPrereleaseJSON("v0.3.0-rc.2", true, "minimum-cli-version: 0.3.0-rc.2", release.AssetName("0.3.0-rc.2"), release.ChecksumsFile))
	_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.3.0-rc.2"})
	if err == nil || !strings.Contains(err.Error(), "requires CLI >= 0.3.0-rc.2") {
		t.Fatalf("unmet lockstep minimum was not enforced: %v", err)
	}
}

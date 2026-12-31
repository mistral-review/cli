package cli

import (
	"context"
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
	}{
		{name: "draft", old: `"draft":false`, new: `"draft":true`},
		{name: "prerelease", old: `"prerelease":false`, new: `"prerelease":true`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := setupWorkerUpdateState(t, "0.1.0")
			body := strings.Replace(workerReleaseJSON("v0.1.0", "", release.AssetName("0.1.0"), release.ChecksumsFile), tt.old, tt.new, 1)
			deps := newPinnedWorkerUpdateDeps(t, store, "0.1.0", "v0.1.0", body)

			_, err := ResolveWorkerVersion(context.Background(), deps, WorkerUpdateOptions{PinnedVersion: "0.1.0"})
			if err == nil || !strings.Contains(err.Error(), "draft or prerelease") {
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

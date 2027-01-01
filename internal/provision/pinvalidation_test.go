package provision

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// byTagPath is the exact official metadata path requested for a pin.
func byTagPath(version string) string {
	return "/repos/mistral-review/workflow/releases/tags/v" + version
}

// countLog counts ordered log entries with the given prefix.
func countLog(log []string, prefix string) int {
	n := 0
	for _, entry := range log {
		if strings.HasPrefix(entry, prefix) {
			n++
		}
	}
	return n
}

// indexLog returns the first index of an exact log entry, or -1.
func indexLog(log []string, entry string) int {
	for i, e := range log {
		if e == entry {
			return i
		}
	}
	return -1
}

// metaJSON builds by-tag release metadata with full control over draft,
// prerelease flag, body and assets for the refusal matrix.
func metaJSON(version string, draft, prerelease bool, body string, assets ...string) string {
	assetJSON := make([]string, 0, len(assets))
	for _, a := range assets {
		assetJSON = append(assetJSON, fmt.Sprintf(`{"name":%q}`, a))
	}
	return fmt.Sprintf(`{"tag_name":%q,"name":%q,"draft":%t,"prerelease":%t,"published_at":"2024-01-01T00:00:00Z","body":%q,"assets":[%s]}`,
		"v"+version, "v"+version, draft, prerelease, body, strings.Join(assetJSON, ","))
}

// rcAssets returns the contract asset names for an RC version.
func rcAssets(version string) []string {
	return []string{release.AssetName(version), release.ChecksumsFile}
}

// TestStepReleaseValidatesExplicitStablePinBeforeDownload proves the CI
// run 53149764575 fix at the engine level: a fresh install with an explicit
// pin performs exactly ONE official metadata request — the exact by-tag GET —
// inside the release step, ordered BEFORE the archive download, and the
// journey then completes normally.
func TestStepReleaseValidatesExplicitStablePinBeforeDownload(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true, ExplicitPin: true}); err != nil {
		t.Fatalf("explicit-pin setup failed: %v", err)
	}
	log := h.fs.requestLog()
	byTag := "github GET " + byTagPath("0.1.0")
	if n := countLog(log, byTag); n != 1 {
		t.Errorf("by-tag metadata requests = %d, want exactly 1; log: %v", n, log)
	}
	checksums := "release GET /v0.1.0/" + release.ChecksumsFile
	archive := "release GET /v0.1.0/" + release.AssetName("0.1.0")
	iTag, iSum, iArc := indexLog(log, byTag), indexLog(log, checksums), indexLog(log, archive)
	if iTag < 0 || iSum < 0 || iArc < 0 {
		t.Fatalf("missing expected requests (byTag=%d checksums=%d archive=%d); log: %v", iTag, iSum, iArc, log)
	}
	if iTag >= iSum || iSum >= iArc {
		t.Errorf("metadata validation must precede the download: byTag=%d checksums=%d archive=%d; log: %v", iTag, iSum, iArc, log)
	}
	if len(h.fs.deployCalls) != 1 {
		t.Errorf("deploy calls = %d, want 1", len(h.fs.deployCalls))
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if st.Resources.ReleaseVersion != "0.1.0" {
		t.Errorf("recorded version = %q, want 0.1.0", st.Resources.ReleaseVersion)
	}
}

// TestStepReleaseValidatesExplicitRCPinBeforeDownload proves a fresh explicit
// RC install verifies the exact RC tag, channel, assets and lockstep marker
// before downloading the RC archive — never falling back to the stable
// default — and records the full RC string.
func TestStepReleaseValidatesExplicitRCPinBeforeDownload(t *testing.T) {
	h := newHarness(t)
	h.fs.pinMetadata["0.3.0-rc.1"] = metaJSON("0.3.0-rc.1", false, true, "minimum-cli-version: 0.3.0-rc.1", rcAssets("0.3.0-rc.1")...)
	h.deps.CLIVersion = "0.3.0-rc.1"
	engine := h.newEngine(t)
	if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.3.0-rc.1", FromDisk: true, ExplicitPin: true}); err != nil {
		t.Fatalf("explicit RC pin setup failed: %v", err)
	}
	log := h.fs.requestLog()
	byTag := "github GET " + byTagPath("0.3.0-rc.1")
	if n := countLog(log, byTag); n != 1 {
		t.Errorf("RC by-tag metadata requests = %d, want exactly 1; log: %v", n, log)
	}
	checksums := "release GET /v0.3.0-rc.1/" + release.ChecksumsFile
	archive := "release GET /v0.3.0-rc.1/" + release.AssetName("0.3.0-rc.1")
	iTag, iSum, iArc := indexLog(log, byTag), indexLog(log, checksums), indexLog(log, archive)
	if iTag < 0 || iSum < 0 || iArc < 0 {
		t.Fatalf("missing expected RC requests (byTag=%d checksums=%d archive=%d); log: %v", iTag, iSum, iArc, log)
	}
	if iTag >= iSum || iSum >= iArc {
		t.Errorf("RC validation must precede the RC download: byTag=%d checksums=%d archive=%d; log: %v", iTag, iSum, iArc, log)
	}
	if countLog(log, "release GET /v0.1.0/") != 0 {
		t.Errorf("RC pin fell back to the stable default download; log: %v", log)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if st.Resources.ReleaseVersion != "0.3.0-rc.1" {
		t.Errorf("recorded version = %q, want the full 0.3.0-rc.1", st.Resources.ReleaseVersion)
	}
	if len(h.fs.deployCalls) != 1 || !strings.Contains(h.fs.deployCalls[0].workDir, "0.3.0-rc.1") {
		t.Errorf("deploy calls = %+v, want exactly one deploying the RC work directory", h.fs.deployCalls)
	}
}

// TestStepReleaseExplicitPinRefusalsBeforeDownload proves every official
// metadata refusal fires inside the release step BEFORE any archive download:
// zero release-service requests, zero deploys, and the fresh recorded state
// untouched.
func TestStepReleaseExplicitPinRefusalsBeforeDownload(t *testing.T) {
	const rc = "0.3.0-rc.1"
	cases := []struct {
		name       string
		pin        string
		metadata   map[string]string // overrides applied to h.fs.pinMetadata
		cliVersion string
		want       string
	}{
		{
			name: "draft release", pin: rc,
			metadata: map[string]string{rc: metaJSON(rc, true, true, "minimum-cli-version: "+rc, rcAssets(rc)...)},
			want:     "is a draft",
		},
		{
			name: "RC pin on stable-flagged metadata", pin: rc,
			metadata: map[string]string{rc: metaJSON(rc, false, false, "minimum-cli-version: "+rc, rcAssets(rc)...)},
			want:     "not marked as a prerelease",
		},
		{
			name: "stable pin on prerelease-flagged metadata", pin: "0.1.0",
			metadata: map[string]string{"0.1.0": metaJSON("0.1.0", false, true, "", release.AssetName("0.1.0"), release.ChecksumsFile)},
			want:     "marked as a prerelease; a stable pin cannot consume",
		},
		{
			name: "missing lockstep marker", pin: rc,
			metadata: map[string]string{rc: metaJSON(rc, false, true, "", rcAssets(rc)...)},
			want:     "requires exactly one minimum-cli-version marker equal to the pinned version",
		},
		{
			name: "lockstep marker different from pin", pin: rc,
			metadata: map[string]string{rc: metaJSON(rc, false, true, "minimum-cli-version: 0.2.0", rcAssets(rc)...)},
			want:     "requires exactly one minimum-cli-version marker equal to the pinned version",
		},
		{
			name: "tag does not exist", pin: "0.9.9-rc.1",
			metadata: map[string]string{},
			want:     "does not exist",
		},
		{
			name: "missing contract assets", pin: rc,
			metadata: map[string]string{rc: metaJSON(rc, false, true, "minimum-cli-version: "+rc)},
			want:     "missing required contract assets",
		},
		{
			name: "unmet CLI marker", pin: rc,
			metadata:   map[string]string{rc: metaJSON(rc, false, true, "minimum-cli-version: "+rc, rcAssets(rc)...)},
			cliVersion: "0.2.0",
			want:       "requires CLI >= 0.3.0-rc.1",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			for version, body := range c.metadata {
				h.fs.pinMetadata[version] = body
			}
			if c.cliVersion != "" {
				h.deps.CLIVersion = c.cliVersion
			}
			engine := h.newEngine(t)
			err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: c.pin, FromDisk: true, ExplicitPin: true})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("expected a refusal containing %q, got %v", c.want, err)
			}
			log := h.fs.requestLog()
			if n := countLog(log, "release "); n != 0 {
				t.Errorf("refusal performed %d release-service requests, want 0 (validation must refuse before any download); log: %v", n, log)
			}
			if n := countLog(log, "github GET "+byTagPath(c.pin)); n != 1 {
				t.Errorf("by-tag metadata requests = %d, want exactly 1 (validation ran and refused); log: %v", n, log)
			}
			if len(h.fs.deployCalls) != 0 {
				t.Errorf("deploy calls = %d, want 0", len(h.fs.deployCalls))
			}
			st, loadErr := h.store.Load()
			if loadErr != nil {
				t.Fatalf("load state: %v", loadErr)
			}
			if st.Resources.ReleaseVersion != "" {
				t.Errorf("recorded version = %q, want the fresh state untouched", st.Resources.ReleaseVersion)
			}
		})
	}
}

// TestSetupCompletedResumeAddsNoRequests proves completed stages skip both
// the explicit-pin metadata validation and the fetch: a rerun — with the
// explicit pin equal to the recorded version (the CI failure-1 scenario) or
// with no flag — performs ZERO new requests and preserves the recorded
// version.
func TestSetupCompletedResumeAddsNoRequests(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		name := "no flag"
		if explicit {
			name = "explicit pin equal to recorded"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			engine := h.newEngine(t)
			if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true, ExplicitPin: explicit}); err != nil {
				t.Fatalf("initial setup: %v", err)
			}
			mark := len(h.fs.requestLog())
			deployMark := len(h.fs.deployCalls)

			engine2 := h.newEngine(t)
			opts := SetupOptions{FromDisk: true, ExplicitPin: explicit}
			if explicit {
				opts.ReleaseVersion = "0.1.0"
			}
			if err := engine2.Setup(context.Background(), opts); err != nil {
				t.Fatalf("completed resume refused or failed: %v", err)
			}
			if n := len(h.fs.requestLog()) - mark; n != 0 {
				t.Errorf("completed resume performed %d new requests, want 0; new entries: %v", n, h.fs.requestLog()[mark:])
			}
			if len(h.fs.deployCalls) != deployMark {
				t.Errorf("completed resume re-deployed: deploy calls %d -> %d", deployMark, len(h.fs.deployCalls))
			}
			st, err := h.store.Load()
			if err != nil {
				t.Fatalf("load state: %v", err)
			}
			if st.Resources.ReleaseVersion != "0.1.0" {
				t.Errorf("recorded version = %q, want 0.1.0 preserved", st.Resources.ReleaseVersion)
			}
		})
	}
}

// TestSetupExplicitOlderPinRefusedWithoutRequests preserves S1: an explicit
// pin older than the recorded version is refused by the local Setup-top
// backstop with zero requests of any kind.
func TestSetupExplicitOlderPinRefusedWithoutRequests(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.1", FromDisk: true}); err != nil {
		t.Fatalf("setup 0.1.1: %v", err)
	}
	mark := len(h.fs.requestLog())

	engine2 := h.newEngine(t)
	err := engine2.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true, ExplicitPin: true})
	if err == nil || !strings.Contains(err.Error(), "refusing to downgrade through setup") {
		t.Fatalf("expected a downgrade refusal, got %v", err)
	}
	if n := len(h.fs.requestLog()) - mark; n != 0 {
		t.Errorf("downgrade refusal performed %d requests, want 0 (local backstop); new entries: %v", n, h.fs.requestLog()[mark:])
	}
	st, loadErr := h.store.Load()
	if loadErr != nil {
		t.Fatalf("load state: %v", loadErr)
	}
	if st.Resources.ReleaseVersion != "0.1.1" {
		t.Errorf("recorded version = %q, want 0.1.1 preserved", st.Resources.ReleaseVersion)
	}
}

// TestStepReleaseExplicitPinFailsClosedWithoutMetadataSource proves an
// explicit pin with no configured metadata source is refused BEFORE any
// network — the discoverer would otherwise fall back to the public default
// endpoint.
func TestStepReleaseExplicitPinFailsClosedWithoutMetadataSource(t *testing.T) {
	h := newHarness(t)
	h.deps.WorkerReleases = release.Discoverer{}
	engine := h.newEngine(t)
	err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true, ExplicitPin: true})
	if err == nil || !strings.Contains(err.Error(), "no release metadata source is configured") {
		t.Fatalf("expected a fail-closed refusal, got %v", err)
	}
	log := h.fs.requestLog()
	if n := countLog(log, "github "); n != 0 {
		t.Errorf("fail-closed refusal performed %d github requests, want 0; log: %v", n, log)
	}
	if n := countLog(log, "release "); n != 0 {
		t.Errorf("fail-closed refusal performed %d release requests, want 0; log: %v", n, log)
	}
	if len(h.fs.deployCalls) != 0 {
		t.Errorf("deploy calls = %d, want 0", len(h.fs.deployCalls))
	}
}

// TestSetupExplicitDifferentPinRefusedWhenReleaseDone is the review T1
// regression: once the release step has completed, an explicit pin that
// differs from the recorded version must be refused LOCALLY at the top of
// Engine.Setup — zero requests, zero deploys — instead of being silently
// ignored while the recorded worker deploys and the command reports success.
func TestSetupExplicitDifferentPinRefusedWhenReleaseDone(t *testing.T) {
	t.Run("completed install", func(t *testing.T) {
		h := newHarness(t)
		engine := h.newEngine(t)
		if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true}); err != nil {
			t.Fatalf("initial setup: %v", err)
		}
		mark := len(h.fs.requestLog())
		deployMark := len(h.fs.deployCalls)
		// 0.3.0-rc.1 is a newer prerelease pin; 9.9.9 does not exist at all.
		// Both must be refused locally with zero requests — the old upfront
		// validation exited 1 only after a metadata GET.
		for _, pin := range []string{"0.3.0-rc.1", "9.9.9"} {
			engine2 := h.newEngine(t)
			err := engine2.Setup(context.Background(), SetupOptions{ReleaseVersion: pin, FromDisk: true, ExplicitPin: true})
			if err == nil || !strings.Contains(err.Error(), "differs from the recorded v0.1.0") {
				t.Fatalf("pin %s: expected a local refusal naming the recorded version, got %v", pin, err)
			}
			// A completed install has an active deployment, so the remedy
			// points at update — the command update would actually accept.
			if !strings.Contains(err.Error(), "use `mistral-review update --release-version "+pin+"`") {
				t.Errorf("pin %s: remedy should point at update on the existing installation, got: %v", pin, err)
			}
		}
		if n := len(h.fs.requestLog()) - mark; n != 0 {
			t.Errorf("refusals performed %d requests, want 0; new entries: %v", n, h.fs.requestLog()[mark:])
		}
		if len(h.fs.deployCalls) != deployMark {
			t.Errorf("refusals deployed: deploy calls %d -> %d", deployMark, len(h.fs.deployCalls))
		}
		st, err := h.store.Load()
		if err != nil {
			t.Fatalf("load state: %v", err)
		}
		if st.Resources.ReleaseVersion != "0.1.0" {
			t.Errorf("recorded version = %q, want 0.1.0 preserved", st.Resources.ReleaseVersion)
		}
	})

	t.Run("failed deploy", func(t *testing.T) {
		h := newHarness(t)
		realDeploy := h.deps.Deploy
		deployAttempts := 0
		h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
			deployAttempts++
			return "", fmt.Errorf("deploy boom")
		}
		engine := h.newEngine(t)
		if err := engine.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true}); err == nil {
			t.Fatal("expected the setup to fail at the deploy step")
		}
		// The release step completed and recorded 0.1.0 before the deploy
		// failed; no deployment was ever recorded.
		st, err := h.store.Load()
		if err != nil {
			t.Fatalf("load state: %v", err)
		}
		if st.Resources.ReleaseVersion != "0.1.0" {
			t.Fatalf("recorded version = %q, want 0.1.0 staged before the failed deploy", st.Resources.ReleaseVersion)
		}
		if rec := st.Steps[StepRelease]; rec == nil || rec.Status != state.StatusDone {
			t.Fatalf("release step record = %+v, want done", rec)
		}
		if st.Resources.DeploymentName != "" {
			t.Fatalf("deployment name = %q, want none recorded after a failed deploy", st.Resources.DeploymentName)
		}

		mark := len(h.fs.requestLog())
		engine2 := h.newEngine(t)
		err = engine2.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.3.0-rc.1", FromDisk: true, ExplicitPin: true})
		if err == nil || !strings.Contains(err.Error(), "differs from the recorded v0.1.0") {
			t.Fatalf("expected a local refusal naming the recorded version, got %v", err)
		}
		// No active deployment is recorded, so update would refuse: the
		// remedy must be to finish with plain setup first, not a bare
		// update command that cannot work.
		if !strings.Contains(err.Error(), "plain `mistral-review setup`") {
			t.Errorf("remedy should tell the user to finish with plain setup first, got: %v", err)
		}
		if strings.Contains(err.Error(), "use `mistral-review update") {
			t.Errorf("remedy must not lead with an update command when no deployment is recorded, got: %v", err)
		}
		if n := len(h.fs.requestLog()) - mark; n != 0 {
			t.Errorf("refusal performed %d requests, want 0; new entries: %v", n, h.fs.requestLog()[mark:])
		}
		if deployAttempts != 1 {
			t.Errorf("deploy attempts = %d, want 1 (the refusal must not deploy)", deployAttempts)
		}

		// Equal explicit pin still resumes the failed deploy (S1
		// retention): the new check must not over-fire on equal pins.
		h.deps.Deploy = realDeploy
		engine3 := h.newEngine(t)
		if err := engine3.Setup(context.Background(), SetupOptions{ReleaseVersion: "0.1.0", FromDisk: true, ExplicitPin: true}); err != nil {
			t.Fatalf("equal-pin resume refused or failed: %v", err)
		}
		if len(h.fs.deployCalls) != 1 {
			t.Errorf("equal-pin resume deploy calls = %d, want exactly 1 (the retry)", len(h.fs.deployCalls))
		}
		st2, err := h.store.Load()
		if err != nil {
			t.Fatalf("load state: %v", err)
		}
		if st2.Resources.ReleaseVersion != "0.1.0" {
			t.Errorf("recorded version after the equal-pin resume = %q, want 0.1.0 preserved", st2.Resources.ReleaseVersion)
		}
	})
}

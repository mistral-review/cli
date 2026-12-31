// Package cli worker update orchestration (issue #17, worker part).
//
// This file implements the discovery-and-consent layer that sits BETWEEN the
// command dispatch (runUpdate in cli.go, owned by the integrator) and the
// existing provisioning engine (provision.Engine.Update). It resolves the
// target worker version — explicit pin or discovered latest compatible
// stable release — presents the plan (installed version, target version,
// billing target) for explicit consent, and only then delegates to the
// engine. It adds no remote mutation of its own: every deploy, secret and
// verification side effect stays inside the engine's existing guards.
//
// Compatibility contract (docs/release-contract.md):
//   - CLI and worker versions are independent.
//   - Only published, stable, official GitHub releases are discovered.
//   - Versions outside release.SupportedWorkerRange are never guessed
//     compatible; they are skipped during discovery and refused when pinned.
//   - A release may declare "minimum-cli-version: X.Y.Z" in its notes; when
//     the running CLI is older, the required CLI upgrade is explained instead
//     of silently deploying an incompatible release.
//   - Discovery never downgrades: a candidate older than or equal to the
//     installed version is reported as "already up to date".
package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// WorkerUpdateDeps groups the dependencies of the worker update
// orchestration layer. The provisioning engine is constructed by the caller
// (runUpdate) and passed to RunWorkerUpdate separately.
type WorkerUpdateDeps struct {
	Store      *state.Store
	Discoverer release.Discoverer
	UI         provision.UI
	// CLIVersion is the running CLI version (cli.Version), used for the
	// minimum-CLI compatibility check. "dev" and other non-semver values
	// disable the minimum-CLI enforcement (the check is skipped, never
	// guessed).
	CLIVersion string
}

// WorkerUpdateOptions configures a worker update run.
type WorkerUpdateOptions struct {
	// PinnedVersion is the explicit --release-version value. When empty,
	// the latest compatible stable release is discovered.
	PinnedVersion string
	FromDisk      bool
	// AllowDowngrade explicitly permits pinning a version older than the
	// installed one. Discovery never downgrades regardless of this flag.
	AllowDowngrade bool
}

// WorkerVersionResolution is the outcome of resolving the target version.
type WorkerVersionResolution struct {
	// Status is one of:
	//   "pinned"               — explicit --release-version validated
	//   "update-available"     — discovery found a newer compatible release
	//   "up-to-date"           — installed version is already the latest compatible
	//   "no-compatible"        — no published stable release is compatible
	//   "cli-upgrade-required" — a newer release exists but needs a newer CLI
	Status string
	// Version is the resolved target version (empty when no update proceeds).
	Version string
	// InstalledVersion is the currently recorded worker version.
	InstalledVersion string
	// MinimumCLI is the declared minimum CLI version of the candidate, when any.
	MinimumCLI string
	// Message is the human-readable explanation of the outcome.
	Message string
	// Discovery is the raw discovery result when status came from discovery.
	Discovery *release.DiscoveryResult
}

// ResolveWorkerVersion determines the target worker version without any
// mutation. It loads the recorded state, then either validates the pinned
// version or discovers the latest compatible stable release.
func ResolveWorkerVersion(ctx context.Context, deps WorkerUpdateDeps, opts WorkerUpdateOptions) (*WorkerVersionResolution, error) {
	st, err := deps.Store.Load()
	installed := ""
	if err == nil {
		installed = st.Resources.ReleaseVersion
	}

	if opts.PinnedVersion != "" {
		return resolvePinned(installed, opts)
	}
	return resolveDiscovered(ctx, deps, installed)
}

// resolvePinned validates an explicit --release-version against the
// compatibility contract.
func resolvePinned(installed string, opts WorkerUpdateOptions) (*WorkerVersionResolution, error) {
	pinned := opts.PinnedVersion
	if !release.VersionPattern.MatchString(pinned) {
		return nil, fmt.Errorf("update: invalid version %q (expected X.Y.Z)", pinned)
	}
	if !release.SupportedWorkerRange.Contains(pinned) {
		return nil, fmt.Errorf("update: worker version %s is outside the supported range [%s, %s) for this CLI; compatibility is not validated — refusing to guess. Upgrade the CLI or pick a supported version (see docs/release-contract.md)",
			pinned, release.SupportedWorkerRange.Min, release.SupportedWorkerRange.Max)
	}
	if installed != "" && release.CompareVersions(pinned, installed) < 0 && !opts.AllowDowngrade {
		return nil, fmt.Errorf("update: pinned version %s is older than the installed %s; refusing an implicit downgrade — pass --allow-downgrade explicitly if this is intended", pinned, installed)
	}
	msg := fmt.Sprintf("Pinned worker release v%s (installed: %s).", pinned, displayVersion(installed))
	if installed != "" && release.CompareVersions(pinned, installed) < 0 {
		msg = fmt.Sprintf("Pinned worker release v%s (installed: %s) — explicit downgrade allowed by --allow-downgrade.", pinned, displayVersion(installed))
	}
	return &WorkerVersionResolution{
		Status:           "pinned",
		Version:          pinned,
		InstalledVersion: installed,
		Message:          msg,
	}, nil
}

// resolveDiscovered queries the official GitHub releases and classifies the
// outcome against the installed version and the running CLI version.
func resolveDiscovered(ctx context.Context, deps WorkerUpdateDeps, installed string) (*WorkerVersionResolution, error) {
	res, err := deps.Discoverer.ResolveDiscovery(ctx, installed, deps.CLIVersion)
	if err != nil {
		return nil, fmt.Errorf("update: could not discover worker releases: %w", err)
	}
	resolution := &WorkerVersionResolution{
		Status:           res.Status,
		InstalledVersion: installed,
		Discovery:        res,
	}
	switch res.Status {
	case "update-available":
		resolution.Version = res.CandidateVersion
		resolution.MinimumCLI = res.MinimumCLI
		resolution.Message = fmt.Sprintf("Latest compatible stable worker release: v%s (installed: %s).",
			res.CandidateVersion, displayVersion(installed))
	case "up-to-date":
		resolution.Version = res.CandidateVersion
		resolution.Message = fmt.Sprintf("Worker v%s is already the latest compatible stable release (installed: %s). Nothing to do.",
			res.CandidateVersion, displayVersion(installed))
	case "cli-upgrade-required":
		resolution.Version = res.CandidateVersion
		resolution.MinimumCLI = res.MinimumCLI
		resolution.Message = fmt.Sprintf("Worker v%s is published but requires CLI >= v%s (running: %s). Upgrade the CLI first, then rerun `mistral-review update`.",
			res.CandidateVersion, res.MinimumCLI, displayVersion(deps.CLIVersion))
	case "no-compatible":
		resolution.Message = "No published stable worker release is compatible with this CLI. " + describeSkipped(res.Skipped)
	default:
		resolution.Message = fmt.Sprintf("Unknown discovery status %q.", res.Status)
	}
	return resolution, nil
}

// RunWorkerUpdate orchestrates a full worker update: resolve the target
// version, present the plan for explicit consent, and delegate to the
// provisioning engine only when the user confirms. It performs no remote
// mutation of its own.
//
// Outcomes that proceed to the engine: "pinned" and "update-available".
// Outcomes that stop without any mutation: "up-to-date", "no-compatible",
// "cli-upgrade-required", and an explicit user refusal.
func RunWorkerUpdate(ctx context.Context, engine *provision.Engine, deps WorkerUpdateDeps, opts WorkerUpdateOptions) error {
	resolution, err := ResolveWorkerVersion(ctx, deps, opts)
	if err != nil {
		return err
	}

	deps.UI.Show(ctx, resolution.Message)

	// Show skipped releases for honest diagnostics when discovery ran.
	if resolution.Discovery != nil && len(resolution.Discovery.Skipped) > 0 {
		deps.UI.Show(ctx, describeSkipped(resolution.Discovery.Skipped))
	}

	switch resolution.Status {
	case "up-to-date", "no-compatible", "cli-upgrade-required":
		// No mutation: nothing to deploy, or deploying would require a
		// newer CLI / guess compatibility.
		return nil
	case "pinned", "update-available":
		// Proceed to explicit consent below.
	default:
		return fmt.Errorf("update: unknown resolution status %q", resolution.Status)
	}

	// Load the recorded target for the consent message. The engine
	// re-validates it independently (revalidateTarget) before any billed
	// deploy; this display is informational only.
	st, err := deps.Store.Load()
	if err != nil {
		return fmt.Errorf("update: cannot load state: %w", err)
	}
	target := describeTarget(st)

	deps.UI.Show(ctx, fmt.Sprintf("Worker update plan: %s -> v%s", displayVersion(resolution.InstalledVersion), resolution.Version))
	deps.UI.Show(ctx, "Update preserves the GitHub App, configuration, secrets, webhook and trigger. Only the worker release is replaced.")
	if target != "" {
		deps.UI.Show(ctx, target)
	}
	deps.UI.Show(ctx, "The target workspace will be billed for the redeploy.")

	ok, err := deps.UI.Confirm(ctx, fmt.Sprintf("Deploy worker v%s to the recorded target?", resolution.Version))
	if err != nil {
		return err
	}
	if !ok {
		deps.UI.Show(ctx, "Update declined; no remote resource was modified. Rerun `mistral-review update` to retry.")
		return nil
	}

	return engine.Update(ctx, provision.UpdateOptions{
		ReleaseVersion: resolution.Version,
		FromDisk:       opts.FromDisk,
	})
}

// displayVersion renders a version for display, with a placeholder for the
// empty (not installed) case.
func displayVersion(v string) string {
	if v == "" {
		return "(none recorded)"
	}
	return "v" + v
}

// describeTarget renders the recorded deployment target for the consent
// message. It reads only non-sensitive identifiers from state.
func describeTarget(st *state.State) string {
	parts := []string{}
	if st.Resources.DeploymentName != "" {
		parts = append(parts, fmt.Sprintf("deployment %q", st.Resources.DeploymentName))
	}
	if st.WorkspaceID != "" {
		parts = append(parts, fmt.Sprintf("workspace id %s", st.WorkspaceID))
	} else if ws := answerString(st, "workspace"); ws != "" {
		parts = append(parts, fmt.Sprintf("workspace %q (name only, no stable id recorded)", ws))
	}
	if st.OrganizationID != "" {
		parts = append(parts, fmt.Sprintf("organization id %s", st.OrganizationID))
	} else if org := answerString(st, "organization"); org != "" {
		parts = append(parts, fmt.Sprintf("organization %q", org))
	}
	if len(parts) == 0 {
		return ""
	}
	return "Recorded target: " + strings.Join(parts, " | ") + "."
}

// answerString reads one string answer from the persisted config
// defensively. It mirrors the helper in the doctor package.
func answerString(st *state.State, key string) string {
	answers, ok := st.Config["answers"].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := answers[key].(string)
	return s
}

// describeSkipped renders the skipped-release list for diagnostics.
func describeSkipped(skipped []release.SkippedRelease) string {
	if len(skipped) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Published stable releases not selected:")
	for _, s := range skipped {
		fmt.Fprintf(&b, "\n  - v%s: %s", s.Version, s.Reason)
	}
	return b.String()
}

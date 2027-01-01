// Package cli worker update orchestration (issue #17, worker part).
//
// This file implements the discovery-and-plan layer that sits BETWEEN the
// command dispatch (runUpdate in cli.go, owned by the integrator) and the
// existing provisioning engine (provision.Engine.Update). It resolves the
// target worker version — explicit pin or discovered latest compatible
// stable release — and presents the plan (installed version, target version,
// billing target). It adds no remote mutation of its own and asks no
// consent of its own: the engine's stepDeploy asks the single billed-deploy
// confirmation and revalidateTarget re-verifies the recorded target before
// any billed deploy, so consent is never duplicated and targets stay
// verified. Every deploy, secret and verification side effect stays inside
// the engine's existing guards.
//
// Compatibility contract (docs/release-contract.md), enforced through the
// centralized release.CompatibilityPolicy:
//   - CLI and worker versions are independent.
//   - Only published, stable, official GitHub releases are discovered.
//   - An explicit pin may name a strict semver prerelease (X.Y.Z-suffix,
//     for example 0.3.0-rc.1) only when the release metadata is marked
//     prerelease and the compatibility policy supports the version;
//     discovery never selects a prerelease, and a stable pin can never
//     consume a prerelease release.
//   - Baseline and reviewed versions may omit the minimum-CLI marker; every
//     other version needs a valid marker that the running CLI satisfies.
//     Every declared marker is enforced for discovery and pins, including
//     baseline/reviewed versions. Missing markers never imply compatibility;
//     0.1.x blanket compatibility is not assumed.
//   - A dev/unknown (non-semver) running CLI version never bypasses a
//     declared minimum-CLI requirement, for discovered or pinned versions.
//   - Discovery never downgrades: a candidate older than or equal to the
//     installed version is reported as "already up to date". When the
//     installed version is already the best compatible release but a newer
//     published release requires a newer CLI, the required upgrade is
//     explained.
//   - State load errors are never ignored. A recorded interrupted target is
//     reused instead of running discovery; safe failures (no remote-call
//     marker) retry, while ambiguous remote outcomes require explicit
//     reconciliation before the engine retries them.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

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
	// minimum-CLI compatibility check. "dev" and other non-semver values do
	// NOT disable the minimum-CLI enforcement: a declared requirement that
	// cannot be verified against an unknown CLI version is treated as unmet
	// (fail-closed), never bypassed.
	CLIVersion string
}

// WorkerUpdateOptions configures a worker update run.
type WorkerUpdateOptions struct {
	// PinnedVersion is the explicit --release-version value. When empty,
	// the latest compatible stable release is discovered, unless an
	// interrupted update has already recorded its target version.
	PinnedVersion string
	FromDisk      bool
	// AllowDowngrade explicitly permits pinning a version older than the
	// installed one. Discovery never downgrades regardless of this flag.
	AllowDowngrade bool
	// OnResolved is called after target resolution and before any engine
	// work. The CLI uses it to put the resolved version in web/terminal
	// resume instructions, including when discovery selected the version.
	OnResolved func(*WorkerVersionResolution)
}

// WorkerUpdateOutcome describes a completed orchestration result separately
// from an error. In particular, up-to-date and an explicit deploy refusal are
// not reported as a successful redeployment.
type WorkerUpdateOutcome struct {
	Status           string
	Version          string
	InstalledVersion string
	Message          string
}

// WorkerUpdateDeclinedError reports an explicit refusal of the billed deploy.
// It carries the honest outcome while retaining a non-zero CLI exit status.
type WorkerUpdateDeclinedError struct {
	Reason string
}

func (e *WorkerUpdateDeclinedError) Error() string { return e.Reason }
func (e *WorkerUpdateDeclinedError) Unwrap() error { return provision.ErrDeploymentDeclined }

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

// updateStepIDs mirrors provision.UpdateSteps for the CLI's state inspection.
var updateStepIDs = append([]string(nil), provision.UpdateSteps...)

// findAmbiguousUpdateSteps returns only steps whose previous attempt reached
// a remote side effect and did not complete. A failed download or a declined
// deploy has RemoteCalled=false and is a legitimate safe retry, not an
// ambiguity. Done steps are known outcomes and never block a new update.
func findAmbiguousUpdateSteps(st *state.State) []string {
	var ambiguous []string
	for _, id := range updateStepIDs {
		rec, ok := st.Steps[id]
		if !ok || rec == nil || rec.Status == state.StatusDone || !rec.RemoteCalled {
			continue
		}
		ambiguous = append(ambiguous, id)
	}
	return ambiguous
}

// ResolveWorkerVersion determines the target worker version without any
// mutation. It loads the recorded state (never ignoring load errors), reuses
// the recorded target of an interrupted update, and otherwise validates an
// explicit pin or discovers the latest compatible stable release.
func ResolveWorkerVersion(ctx context.Context, deps WorkerUpdateDeps, opts WorkerUpdateOptions) (*WorkerVersionResolution, error) {
	st, err := deps.Store.Load()
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("update: cannot load state: %w — refusing to proceed without a verified record of the current installation", err)
		}
		// No state file: fresh installation, nothing recorded.
		st = state.NewState(time.Now())
	}
	if st.Resources.GitHubAppID == 0 {
		// Refuse before discovery or plan rendering. Apart from being more
		// actionable, this prevents a missing installation from causing
		// unrelated release-metadata network calls.
		return nil, fmt.Errorf("update: no existing installation found (run setup first)")
	}

	installed := st.Resources.ReleaseVersion
	pending := st.Resources.PendingReleaseVersion
	ambiguous := findAmbiguousUpdateSteps(st)
	if pending != "" {
		if opts.PinnedVersion != "" && opts.PinnedVersion != pending {
			return nil, fmt.Errorf("update: an interrupted update targets worker v%s; refusing to switch to v%s on retry. Rerun `%s` to resume the recorded target, or reconcile the interrupted state before starting a different update", pending, opts.PinnedVersion, updateResumeCommandWithFlags(pending, opts.FromDisk, opts.AllowDowngrade))
		}
		// A resume never runs discovery: a newer release must not replace the
		// target of an unresolved attempt, even when the user omits the pin.
		opts.PinnedVersion = pending
		resolution, resolveErr := resolvePinned(ctx, deps, installed, opts)
		if resolveErr != nil {
			return nil, resolveErr
		}
		resolution.Message = fmt.Sprintf("Resuming interrupted worker update v%s (installed: %s). %s", pending, displayVersion(installed), resolution.Message)
		return resolution, nil
	}
	legacyAmbiguous := len(ambiguous) > 0
	if legacyAmbiguous && opts.PinnedVersion == "" {
		// Older state may not carry PendingReleaseVersion. Never guess the
		// target through discovery; an explicit pin is required so the user
		// declares the resume target before the engine asks for reconciliation.
		return nil, fmt.Errorf("update: a previous update left ambiguous step(s): %s, but no interrupted target version was recorded. No discovery or deploy was attempted. Recovery: inspect Mistral Studio > Deployments/Secrets, reconcile the remote outcome, then rerun with an explicit `mistral-review update --release-version <version>` so the target is declared rather than guessed", strings.Join(ambiguous, ", "))
	}

	if opts.PinnedVersion != "" {
		resolution, resolveErr := resolvePinned(ctx, deps, installed, opts)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if legacyAmbiguous {
			resolution.Message = fmt.Sprintf("Explicit resume target v%s for ambiguous step(s) %s; no interrupted version was recorded by the older CLI. The engine will require explicit reconciliation before any retry. %s", resolution.Version, strings.Join(ambiguous, ", "), resolution.Message)
		}
		return resolution, nil
	}
	return resolveDiscovered(ctx, deps, installed)
}

// validatePinnedWorkerRelease performs the full official validation of an
// explicit worker pin against the published release metadata and the
// centralized compatibility policy: strict grammar, exact tag existence and
// match, draft refusal, prerelease-channel consistency in both directions,
// contract assets, release-notes marker and policy (including the
// prerelease lockstep marker rule). It is shared by the update pin path
// (resolvePinned) and the setup pin path (runSetup via validateSetupPin) so
// a fresh install performs the same official tag, draft, channel, asset,
// marker and policy validation as an update pin — an RC can never be
// installed without checking its marker and prerelease flag. It returns the
// declared minimum CLI version ("" when the release notes carry no marker).
// Errors are returned unprefixed; callers add their command prefix.
func validatePinnedWorkerRelease(ctx context.Context, d release.Discoverer, pinned, installed, cliVersion string, allowDowngrade bool) (string, error) {
	if !release.ValidReleaseVersion(pinned) {
		return "", fmt.Errorf("invalid version %q (expected strict X.Y.Z or a strict semver prerelease such as X.Y.Z-rc.1)", pinned)
	}

	rel, err := d.GetReleaseByTag(ctx, release.Tag(pinned))
	if err != nil {
		return "", fmt.Errorf("cannot verify worker release v%s against the compatibility policy: %w", pinned, err)
	}
	if rel == nil {
		return "", fmt.Errorf("worker release v%s does not exist on %s; refusing to pin an unverifiable version", pinned, release.DefaultWorkerRepo)
	}
	if rel.TagName != release.Tag(pinned) {
		return "", fmt.Errorf("worker release tag mismatch for pin v%s: exact tag %s returned metadata for %q; refusing to pin unverifiable release metadata", pinned, release.Tag(pinned), rel.TagName)
	}
	if rel.Draft {
		return "", fmt.Errorf("worker release v%s is a draft; drafts can never be pinned", pinned)
	}
	if rel.Prerelease != release.IsPrerelease(pinned) {
		if release.IsPrerelease(pinned) {
			return "", fmt.Errorf("worker release v%s is not marked as a prerelease; a prerelease pin requires release metadata marked prerelease — refusing mismatched metadata", pinned)
		}
		return "", fmt.Errorf("worker release v%s is marked as a prerelease; a stable pin cannot consume a prerelease release — pin the exact prerelease version explicitly instead", pinned)
	}
	if !rel.HasWorkerAssetsFor(pinned) {
		return "", fmt.Errorf("worker release v%s is missing required contract assets (expected %s and %s); refusing to pin an unverifiable release", pinned, release.AssetName(pinned), release.ChecksumsFile)
	}

	minCLI, minCLIDeclared, mErr := rel.MinimumCLIVersion()
	if mErr != nil {
		return "", mErr
	}
	if err := release.ValidatePinnedVersion(pinned, installed, cliVersion, minCLI, minCLIDeclared, allowDowngrade); err != nil {
		return "", err
	}
	return minCLI, nil
}

// resolvePinned validates an explicit --release-version through
// validatePinnedWorkerRelease and builds the pinned resolution. Every pin
// fetches and validates the exact published tag: tag equality, draft
// refusal, prerelease-channel consistency, contract assets, and
// release-notes metadata are all required. Only baseline/reviewed stable
// versions may omit the minimum-CLI marker; any declared marker is enforced
// fail-closed, and a prerelease pin requires the lockstep marker equal to
// the pinned version.
func resolvePinned(ctx context.Context, deps WorkerUpdateDeps, installed string, opts WorkerUpdateOptions) (*WorkerVersionResolution, error) {
	pinned := opts.PinnedVersion
	minCLI, err := validatePinnedWorkerRelease(ctx, deps.Discoverer, pinned, installed, deps.CLIVersion, opts.AllowDowngrade)
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}

	msg := fmt.Sprintf("Pinned worker release v%s (installed: %s).", pinned, displayVersion(installed))
	if installed != "" && release.CompareVersions(pinned, installed) < 0 {
		msg = fmt.Sprintf("Pinned worker release v%s (installed: %s) — explicit downgrade allowed by --allow-downgrade.", pinned, displayVersion(installed))
	}
	if minCLI != "" {
		msg += fmt.Sprintf(" Requires CLI >= v%s (running: %s).", minCLI, displayVersion(deps.CLIVersion))
	}
	return &WorkerVersionResolution{
		Status:           "pinned",
		Version:          pinned,
		InstalledVersion: installed,
		MinimumCLI:       minCLI,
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
		if installed != "" && res.CandidateVersion != "" && release.CompareVersions(installed, res.CandidateVersion) > 0 {
			resolution.Message = fmt.Sprintf("Installed worker v%s is newer than the best compatible published release v%s. Nothing to do; discovery never downgrades.", installed, res.CandidateVersion)
		} else {
			resolution.Message = fmt.Sprintf("Worker v%s is already the latest compatible stable release (installed: %s). Nothing to do.",
				res.CandidateVersion, displayVersion(installed))
		}
	case "cli-upgrade-required":
		resolution.Version = res.CandidateVersion
		resolution.MinimumCLI = res.MinimumCLI
		if res.CLIVersionKnown {
			resolution.Message = fmt.Sprintf("Worker v%s is published but requires CLI >= v%s (running: %s). Upgrade the CLI first, then rerun `mistral-review update`.",
				res.CandidateVersion, res.MinimumCLI, displayVersion(deps.CLIVersion))
		} else {
			resolution.Message = fmt.Sprintf("Worker v%s is published and declares minimum-cli-version: %s, but the running CLI version %q is not a known release version, so the requirement cannot be verified. Use a released CLI build (not a dev build) or upgrade the CLI, then rerun `mistral-review update`.",
				res.CandidateVersion, res.MinimumCLI, deps.CLIVersion)
		}
	case "no-compatible":
		resolution.Message = "No published stable worker release is compatible with this CLI. " + describeSkipped(res.Skipped)
	default:
		resolution.Message = fmt.Sprintf("Unknown discovery status %q.", res.Status)
	}
	return resolution, nil
}

// RunWorkerUpdate orchestrates a full worker update: resolve the target
// version, present the plan, and delegate to the provisioning engine. It
// performs no remote mutation of its own and asks no consent of its own:
// the engine's stepDeploy asks the single billed-deploy confirmation and
// revalidateTarget re-verifies the recorded target, so consent is never
// duplicated and targets remain verified.
//
// Outcomes that proceed to the engine: "pinned" and "update-available".
// Outcomes that stop without any mutation: "up-to-date", "no-compatible",
// "cli-upgrade-required".
func RunWorkerUpdate(ctx context.Context, engine *provision.Engine, deps WorkerUpdateDeps, opts WorkerUpdateOptions) error {
	_, err := RunWorkerUpdateWithOutcome(ctx, engine, deps, opts)
	return err
}

func workerUpdateResumeCommand(version string) string {
	if version == "" {
		return "mistral-review update"
	}
	return "mistral-review update --release-version " + version
}

// workerUpdateDeclinedMessage distinguishes a clean pre-mutation refusal from
// a refusal on a preserved ambiguous or post-write resume. The engine has
// already decided whether rollback is safe when this message is built.
func workerUpdateDeclinedMessage(store *state.Store, resolution *WorkerVersionResolution, opts WorkerUpdateOptions) string {
	st, err := store.Load()
	if err != nil {
		return fmt.Sprintf("Update declined for worker v%s; no new deployment was made, but the local target state could not be re-read. Inspect the state before rediscovery or choosing a different pin.", resolution.Version)
	}
	pending := st.Resources.PendingReleaseVersion
	if pending == "" {
		return fmt.Sprintf("Update declined for worker v%s; no deployment was made and no update target remains pinned. Rerun `mistral-review update` to discover a release again, or pass `--release-version X.Y.Z` to choose a different version.", resolution.Version)
	}
	resume := updateResumeCommandWithFlags(pending, opts.FromDisk, opts.AllowDowngrade)
	if len(findAmbiguousUpdateSteps(st)) > 0 {
		return fmt.Sprintf("Update declined for worker v%s; no new deployment was made. The recorded target v%s remains pending and its earlier remote outcome is ambiguous. Inspect Mistral Studio > Deployments/Secrets, reconcile the outcome, then rerun `%s` and explicitly confirm reconciliation; do not switch versions until it is resolved.", resolution.Version, pending, resume)
	}
	return fmt.Sprintf("Update declined for worker v%s; no new deployment was made. The recorded target v%s remains pending because earlier update work may have completed. Rerun `%s` to resume that target; reconcile it before choosing a different version.", resolution.Version, pending, resume)
}

// RunWorkerUpdateWithOutcome is the CLI-facing form of RunWorkerUpdate. It
// retains the resolved version on both success and failure so resume commands
// never contain an empty or newly rediscovered target.
func RunWorkerUpdateWithOutcome(ctx context.Context, engine *provision.Engine, deps WorkerUpdateDeps, opts WorkerUpdateOptions) (*WorkerUpdateOutcome, error) {
	resolution, err := ResolveWorkerVersion(ctx, deps, opts)
	if err != nil {
		return nil, err
	}
	outcome := &WorkerUpdateOutcome{
		Status:           resolution.Status,
		Version:          resolution.Version,
		InstalledVersion: resolution.InstalledVersion,
		Message:          resolution.Message,
	}
	if opts.OnResolved != nil {
		opts.OnResolved(resolution)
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
		return outcome, nil
	case "pinned", "update-available":
		// Proceed to the engine below. The engine asks the single
		// billed-deploy confirmation and re-verifies the target.
	default:
		return outcome, fmt.Errorf("update: unknown resolution status %q", resolution.Status)
	}

	// Load the recorded target for the plan display. The engine
	// re-validates it independently (revalidateTarget) before any billed
	// deploy; this display is informational only. State load errors were
	// already surfaced by ResolveWorkerVersion; this second load is
	// defensive.
	st, err := deps.Store.Load()
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return outcome, fmt.Errorf("update: cannot load state: %w", err)
		}
		// Resolution already treated a missing file as a fresh installation;
		// let the engine return its actionable "run setup first" error rather
		// than masking it with a second, less useful state-read failure.
		st = state.NewState(time.Now())
	}
	target := describeTarget(st)

	deps.UI.Show(ctx, fmt.Sprintf("Worker update plan: %s -> v%s", displayVersion(resolution.InstalledVersion), resolution.Version))
	deps.UI.Show(ctx, "Update preserves the GitHub App, configuration, secrets, webhook and trigger. Only the worker release is replaced.")
	if target != "" {
		deps.UI.Show(ctx, target)
	}
	deps.UI.Show(ctx, "The target workspace will be billed for the redeploy; the engine will ask for explicit confirmation before deploying.")

	err = engine.Update(ctx, provision.UpdateOptions{
		ReleaseVersion: resolution.Version,
		FromDisk:       opts.FromDisk,
	})
	if err != nil {
		if errors.Is(err, provision.ErrDeploymentDeclined) {
			outcome.Status = "declined"
			outcome.Message = workerUpdateDeclinedMessage(deps.Store, resolution, opts)
			deps.UI.Show(ctx, outcome.Message)
			return outcome, &WorkerUpdateDeclinedError{Reason: outcome.Message}
		}
		outcome.Status = "failed"
		outcome.Message = err.Error()
		return outcome, err
	}
	outcome.Status = "updated"
	outcome.Message = fmt.Sprintf("Worker update to v%s finished on the recorded target.", resolution.Version)
	return outcome, nil
}

// displayVersion renders a version for display, with a placeholder for the
// empty (not installed) case.
func displayVersion(v string) string {
	if v == "" {
		return "(none recorded)"
	}
	return "v" + v
}

// describeTarget renders the recorded deployment target for the plan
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

// Package provision implements the provisioning state machine shared by the
// setup and update commands. Every step is resumable: progress is persisted
// after each step, completed steps are skipped on rerun, and resource
// creation is guarded against duplicates. All persisted details and log lines
// are redacted against known credential values.
//
// The provisioning order follows the procedure documented in
// docs/provisioning.md (validated prototype order):
//
//	preflight -> config -> release -> github_app -> deploy -> secrets
//	-> webhook -> trigger -> hook_url -> install -> verify
package provision

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/netutil"
	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// Step identifiers, in execution order.
const (
	StepPreflight = "preflight"
	StepConfig    = "config"
	StepRelease   = "release"
	StepGitHubApp = "github_app"
	StepDeploy    = "deploy"
	StepSecrets   = "secrets"
	StepWebhook   = "webhook"
	StepTrigger   = "trigger"
	StepHookURL   = "hook_url"
	StepInstall   = "install"
	StepVerify    = "verify"
)

// SetupSteps is the full setup order.
var SetupSteps = []string{
	StepPreflight, StepConfig, StepRelease, StepGitHubApp, StepDeploy,
	StepSecrets, StepWebhook, StepTrigger, StepHookURL, StepInstall, StepVerify,
}

// UpdateSteps is the step order of a worker update. It is exported so the
// CLI's terminal and web status views cannot drift from the engine's resume
// logic.
var UpdateSteps = []string{
	StepPreflight, StepRelease, StepDeploy, StepSecrets, StepVerify,
}

// ErrDeploymentDeclined reports an explicit refusal at the billed deploy
// confirmation. It is distinct from a transport or remote deployment failure:
// no deploy remote call was made when this error is returned.
var ErrDeploymentDeclined = errors.New("deployment refused by user")

// secretsContinuationDownstreamSteps are the steps that run after secrets and
// act on its verified continuation contract. Fresh verification of a skipped
// secrets step is gated on at least one of them still needing to run.
var secretsContinuationDownstreamSteps = []string{
	StepWebhook, StepTrigger, StepHookURL, StepInstall, StepVerify,
}

// brandLogoURL is the verified Mistral Review logo asset offered for the
// optional manual App-logo upload (GitHub has no logo-upload API).
const brandLogoURL = "https://raw.githubusercontent.com/mistral-review/.github/main/profile/assets/logo.png"

// DefaultReleaseVersion is the first planned worker release.
const DefaultReleaseVersion = "0.1.0"

// Link is a labeled URL shown to the user.
type Link struct {
	Label string
	URL   string
}

// ManualStep describes a step that cannot be automated (browser or Studio
// confirmation). The UI displays it and waits for an explicit confirmation.
type ManualStep struct {
	Title        string
	Instructions []string
	Links        []Link
	ConfirmLabel string
}

// ErrManualReopen is returned by a UI's Manual implementation when the user
// explicitly asks to re-open the step's link instead of confirming (terminal:
// typing "o" + Enter). The engine re-opens the link and presents the step
// again; the step is NOT marked done. UIs without a reopen gesture (the web
// assistant) never return it.
var ErrManualReopen = errors.New("manual step: user asked to reopen the link")

// UI is the interaction surface of the engine. The embedded loopback web
// assistant and the terminal fallback both implement it.
type UI interface {
	Confirm(ctx context.Context, message string) (bool, error)
	Ask(ctx context.Context, prompt, defaultValue string) (string, error)
	Show(ctx context.Context, message string)
	Manual(ctx context.Context, step ManualStep) error
	Fail(ctx context.Context, err error)
}

// Optional typed widgets the engine may type-assert on deps.UI. They use
// primitive-only signatures so the engine never imports the concrete UI
// package (avoiding an import cycle) and the web assistant can adopt them
// incrementally. When the active UI does not implement a widget, the engine
// falls back to the base UI.Ask/Confirm with the same safe defaults.
//
//   - selector:    pick exactly one of a finite option set (default pre-selected)
//   - multiSelector: pick any subset of a finite option set (defaults pre-checked)
//
// Confirm stays the gate for every allow-all or cost-incurring choice: those
// must remain explicit, fail-closed decisions, never implicit defaults.
type selector interface {
	Select(ctx context.Context, title string, options []string, defaultValue string) (string, error)
}

type multiSelector interface {
	MultiSelect(ctx context.Context, title string, options []string, defaults []string) ([]string, error)
}

// routineConfirmer is an optional typed widget (not part of provision.UI):
// ConfirmRoutine asks a ROUTINE yes/no question whose displayed default is
// Yes, so Enter confirms it. It exists for the happy-path setup
// confirmations (keep previous answers, confirm derived values, create the
// webhook/trigger, point the hook URL) that otherwise force typing "y" at
// every step.
//
// Safety gates must NEVER use it: destructive, billable, scope-expansion,
// ownership and reconciliation decisions keep Confirm, whose default is No,
// so Enter never accepts a permissive or cost-incurring choice implicitly.
// When the active UI does not implement the widget, confirmRoutine falls
// back to Confirm — the safe direction.
type routineConfirmer interface {
	ConfirmRoutine(ctx context.Context, message string) (bool, error)
}

// Browser abstracts the loopback web assistant features the GitHub manifest
// flow needs.
type Browser interface {
	Open(url string) error
	CallbackURL() string
	RegisterManifestState(state string, expiresAt time.Time) error
	WaitForManifestCode(ctx context.Context, state string) (string, error)
	RegistrationURL(manifest github.Manifest, state, creationURL string) (string, error)
}

// DeployFunc runs the worker deployment in workDir and returns the real
// deployment name. It wraps `mistral apps deploy`.
type DeployFunc func(ctx context.Context, workDir, organization, workspace string, fromDisk bool, log io.Writer) (string, error)

// OverlayCarrier carries the recorded active custom prompt overlays
// (cli issue #26) into a verified release extraction and records the new
// upstream base after a successful deploy. The implementation lives in the
// prompts package; the engine only depends on this interface so the
// provisioning core stays decoupled. A nil carrier disables overlay handling.
//
// Carry runs after the deploy consent and immediately before the deploy
// operation: it writes every recorded active overlay into the verified
// extraction at workDir, revalidating each against that release's own
// manifest. A failure aborts the deploy BEFORE any remote call; the last
// confirmed active set and all drafts are preserved. Drafts are never
// carried. Committed runs after a successful deploy and refreshes the
// recorded base version/default SHA256 of the active overlays; it mutates st
// in memory and the engine persists it.
type OverlayCarrier interface {
	Carry(st *state.State, workDir, version string) error
	Committed(st *state.State, workDir, version string) error
}

// Deps groups every external dependency of the engine.
type Deps struct {
	Store *state.Store
	// Credentials is the installation-scoped credential store (vault backend
	// for secrets, state.json for non-sensitive metadata). When nil, the
	// engine falls back to the legacy credentials.json file — only for
	// backward compatibility with existing tests; production callers must
	// always provide it.
	Credentials *state.CredentialStore
	Runner      preflight.Runner
	Release     release.Fetcher
	GitHub      *github.Client
	Mistral     *mistralapi.Client
	Deploy      DeployFunc
	// PromptOverlays carries recorded active custom prompt overlays into
	// the verified extraction immediately before a deploy and records the
	// new upstream base after a successful deploy (cli issue #26). Nil
	// disables overlay handling.
	PromptOverlays OverlayCarrier
	// WorkerReleases is the official release-metadata source used to
	// validate an explicit setup pin inside the release step (exact tag,
	// draft, channel, assets, marker, policy) before any download. An empty
	// APIBase fails closed: an explicit pin is refused rather than validated
	// against an implicit default endpoint.
	WorkerReleases release.Discoverer
	// CLIVersion is the running binary version, used for compatibility
	// marker satisfaction checks during explicit-pin validation.
	CLIVersion string
	UI         UI
	Browser    Browser
	Now        func() time.Time
	Log        io.Writer // redacted progress log (terminal)
}

// SetupOptions configures a setup run.
type SetupOptions struct {
	ReleaseVersion string
	FromDisk       bool // deploy the extracted archive with --from-disk (experimental)
	// ExplicitPin reports that the user passed --release-version explicitly.
	// The release step then validates the pin against the official release
	// metadata (release.ValidatePinnedRelease) before any download — only
	// when the step actually runs, so completed stages and early refusals
	// perform no metadata request. Update runs never set it: update pins
	// are validated upstream in the CLI resolution layer.
	ExplicitPin bool
}

// UpdateOptions configures an update run.
type UpdateOptions struct {
	ReleaseVersion string
	FromDisk       bool
}

// Engine drives the provisioning steps.
type Engine struct {
	deps         Deps
	st           *state.State
	creds        *state.Credentials
	answersCache *config.Answers
	// prev records the status and remote-call marker a step had before
	// runStep marked it in_progress, so steps can detect a retry after an
	// ambiguous failure or crash.
	prev map[string]prevAttempt
	// updateRun is true while Update drives the engine: the fetched release
	// is staged and only becomes the active one after a successful deploy.
	updateRun      bool
	pendingRelease *release.Artifact
	// updateRemoteCalled records a successfully persisted remote-call marker
	// during the current update. A clean refusal may roll back only when this
	// is false and the prior pending target has no remote evidence.
	updateRemoteCalled bool
	// updateReconciled records explicit, per-process authorization to retry
	// an ambiguous update step once. It is never persisted: a crash or a new
	// process must ask for reconciliation again before another remote call.
	updateReconciled map[string]bool
	// pollInterval is the wait between two trigger-event polls in
	// stepVerify (10s in production; overridden in tests).
	pollInterval time.Duration
	// fromDisk records the deploy mode of the current run so the preflight
	// can verify the required CLI flag before any resource is created.
	fromDisk bool
}

// prevAttempt captures what a step looked like before the current attempt.
type prevAttempt struct {
	status       string
	remoteCalled bool
}

// New loads the persisted state (or starts a fresh one) and the stored
// credentials when present. When a CredentialStore is configured, it first
// attempts a safe migration of any legacy credentials.json into the vault
// backend. A migration failure is logged but NOT fatal: the legacy file is
// always preserved on failure, the migration is resumable on the next run,
// and the setup flow can still create fresh credentials through the vault.
// The migration itself never silently falls back to plaintext — it either
// completes fully (secrets verified in vault, metadata persisted, legacy
// file removed) or leaves everything untouched.
func New(deps Deps) (*Engine, error) {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	st, err := deps.Store.LoadOrNew()
	if err != nil {
		return nil, err
	}
	e := &Engine{deps: deps, st: st, pollInterval: 10 * time.Second}
	if deps.Credentials != nil {
		// Attempt migration of a legacy credentials.json before loading.
		// ANY legacy file that exists but cannot be read, parsed, validated
		// or migrated is FATAL — it must never be treated as absent.
		// Continuing with nil credentials could create a second GitHub App
		// or deploy before failing on secrets. The only non-fatal case is
		// when no legacy file exists at all (fresh install).
		migrated, migErr := deps.Credentials.MigrateLegacyCredentials()
		if migErr != nil {
			if deps.Credentials.LegacyCredentialsPresent() {
				return nil, fmt.Errorf("credential migration failed and a legacy credentials.json exists: %w — resolve the vault backend issue, fix or remove the legacy file manually, then retry", migErr)
			}
			// Migration failed but no legacy file exists — this can happen
			// when the file was removed between the existence check and the
			// read. Log and continue; the next run will see a clean state.
			e.log("credential migration failed but no legacy file present: %v", migErr)
		}
		if migrated {
			e.log("migrated legacy credentials.json into vault backend %q (installation %s)", deps.Credentials.BackendName(), deps.Credentials.InstallationID())
			st, err = deps.Store.LoadOrNew()
			if err != nil {
				return nil, err
			}
			e.st = st
		}
		// Probe credentials with full error distinction. Only genuine
		// not-found (reachable backend, absent entries) continues with nil
		// credentials. Locked/unavailable/corrupted/denied are FATAL.
		status := deps.Credentials.ProbeCredentials()
		if status.Error != nil && !status.NotFound {
			return nil, fmt.Errorf("credential vault backend %q is not usable: %w — resolve the backend issue before continuing; refusing to proceed with nil credentials", status.Backend, status.Error)
		}
		if status.Present {
			creds, err := deps.Credentials.LoadCredentials()
			if err != nil {
				return nil, err
			}
			e.creds = creds
		}
		return e, nil
	}
	// Legacy path (no CredentialStore configured): read credentials.json
	// directly. Production callers always provide a CredentialStore.
	if deps.Store.HasCredentials() {
		creds, err := deps.Store.LoadCredentials()
		if err != nil {
			return nil, err
		}
		e.creds = creds
	}
	return e, nil
}

// State returns the current persisted state (read-only use).
func (e *Engine) State() *state.State { return e.st }

// redact replaces every known credential value with a placeholder.
func (e *Engine) redact(s string) string {
	secrets := e.creds.SecretValues()
	if key := e.deps.Mistral.APIKey; key != "" {
		secrets = append(secrets, key)
	}
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	return s
}

func (e *Engine) log(format string, args ...any) {
	if e.deps.Log == nil {
		return
	}
	fmt.Fprintf(e.deps.Log, format+"\n", args...)
}

// save persists the state. A save error MUST stop the run: resource
// identifiers that exist only in memory are lost on the next start, and
// replaying a creation step then risks duplicates.
func (e *Engine) save() error {
	if err := e.deps.Store.Save(e.st); err != nil {
		e.log("error: could not persist state: %v", err)
		return fmt.Errorf("could not persist state: %w", err)
	}
	return nil
}

// markRemoteCall records that the step is about to perform a remote side
// effect, and persists the marker immediately. After this point, an
// interruption or a crash leaves the outcome ambiguous and the step's
// duplicate guard must fire on resume. A persistence failure stops the step
// BEFORE the remote call happens.
func (e *Engine) markRemoteCall(id string) error {
	rec := e.deps.Store.Step(e.st, id)
	if rec.RemoteCalled {
		return nil
	}
	rec.RemoteCalled = true
	if err := e.deps.Store.Save(e.st); err != nil {
		rec.RemoteCalled = false
		return fmt.Errorf("step %s: cannot persist the remote-call marker, refusing to call remotely: %w", id, err)
	}
	if e.updateRun {
		e.updateRemoteCalled = true
	}
	return nil
}

// ambiguous reports whether a previous attempt of the step may have produced
// a remote side effect the installer cannot detect: a failed attempt, or an
// attempt that had reached its remote calls (failed, interrupted, or crashed
// while in_progress).
func (e *Engine) ambiguous(id string) bool {
	p, ok := e.prev[id]
	if !ok {
		return false
	}
	return p.status == state.StatusFailed || p.remoteCalled
}

// updateRecordAmbiguous reports whether an interrupted update step may have
// performed a remote mutation. Unlike setup's deliberately conservative
// failed-step guard, a failed download or a declined deploy (RemoteCalled
// false) is a legitimate safe retry.
func updateRecordAmbiguous(rec *state.StepRecord) bool {
	return rec != nil && rec.Status != state.StatusDone && rec.RemoteCalled
}

// updateAmbiguous is the update-specific previous-attempt guard. The marker
// is captured before MarkStep starts a new attempt and clears the current
// attempt's marker.
func (e *Engine) updateAmbiguous(id string) bool {
	p, ok := e.prev[id]
	return ok && p.status != state.StatusDone && p.remoteCalled
}

// runStep executes fn unless the step is already done. Interruption before
// any remote call leaves the step pending for a clean resume; interruption
// AFTER the step reached its remote calls marks it failed so the duplicate
// guard fires on resume (the remote resource may exist). Save errors stop
// the run. Persisted details are redacted.
func (e *Engine) runStep(ctx context.Context, id string, fn func(ctx context.Context) error) error {
	rec := e.deps.Store.Step(e.st, id)
	if rec.Status == state.StatusDone {
		// The existing stage API consumes this log event and renders the
		// skip/aggregate summary itself. Do not emit a second engine message.
		e.log("step %s: already done, skipping", id)
		return nil
	}
	// A cancellation that landed between steps is observed here, before any
	// new work starts: no attempt is marked, no remote call is made, the
	// step keeps its previous record, and the returned error wraps ctx.Err()
	// so callers classify the run as interrupted rather than failed.
	if err := ctx.Err(); err != nil {
		e.log("step %s: interrupted before starting", id)
		return fmt.Errorf("step %s interrupted before starting: %w", id, err)
	}
	if e.prev == nil {
		e.prev = map[string]prevAttempt{}
	}
	// Capture the previous attempt BEFORE MarkStep clears its marker.
	e.prev[id] = prevAttempt{status: rec.Status, remoteCalled: rec.RemoteCalled}
	wasAmbiguous := e.ambiguous(id)
	if e.updateRun {
		wasAmbiguous = e.updateAmbiguous(id)
	}
	if err := e.deps.Store.MarkStep(e.st, id, state.StatusInProgress, ""); err != nil {
		return fmt.Errorf("step %s: cannot persist its start, stopping before any action: %w", id, err)
	}
	e.log("step %s: started (attempt %d)", id, rec.Attempts)
	err := fn(ctx)
	if err == nil {
		if mErr := e.deps.Store.MarkStep(e.st, id, state.StatusDone, ""); mErr != nil {
			// MarkStep mutates the in-memory record before Save. Do not leave
			// the only ambiguity marker in memory: recover the persisted record
			// explicitly, and distinguish a remote attempt from read-only work.
			if wasAmbiguous || rec.RemoteCalled {
				rec.RemoteCalled = true
				detail := "completion could not be persisted after a remote attempt; outcome remains ambiguous"
				if recoveryErr := e.deps.Store.MarkStep(e.st, id, state.StatusFailed, detail); recoveryErr != nil {
					return fmt.Errorf("step %s succeeded but its completion could not be persisted: %w — the remote outcome is ambiguous and the warning could not be persisted: %w; reconcile the remote state before retrying", id, mErr, recoveryErr)
				}
				return fmt.Errorf("step %s succeeded but its completion could not be persisted: %w — the remote outcome remains ambiguous; reconcile the remote state before retrying", id, mErr)
			}
			detail := "completion could not be persisted; no remote call was recorded"
			if recoveryErr := e.deps.Store.MarkStep(e.st, id, state.StatusPending, detail); recoveryErr != nil {
				return fmt.Errorf("step %s succeeded but its completion could not be persisted: %w — no remote call was recorded, but the clean retry state could not be persisted: %w; inspect the step and state before retrying", id, mErr, recoveryErr)
			}
			return fmt.Errorf("step %s succeeded but its completion could not be persisted: %w — no remote call was recorded; the step was reset for a clean retry of read-only/local work", id, mErr)
		}
		e.log("step %s: done", id)
		return nil
	}
	if ctx.Err() != nil {
		currentRemoteCall := rec.RemoteCalled
		if currentRemoteCall || wasAmbiguous {
			// Preserve an earlier ambiguous marker when an explicitly
			// authorized retry stops before making a new remote call. Otherwise
			// a second process could mistake that retry for a safe failure.
			rec.RemoteCalled = true
			detail := "interrupted after remote calls: outcome ambiguous"
			if !currentRemoteCall && wasAmbiguous {
				detail = "interrupted while retrying an earlier ambiguous remote attempt; outcome remains ambiguous"
			}
			mErr := e.deps.Store.MarkStep(e.st, id, state.StatusFailed, detail)
			if mErr != nil {
				return fmt.Errorf("step %s interrupted after remote calls (outcome ambiguous) and the failure could not be persisted: %w — reconcile the remote state before retrying", id, mErr)
			}
			e.deps.UI.Fail(ctx, errors.New(e.redact(fmt.Sprintf("step %s interrupted after remote calls; outcome ambiguous — reconcile before retrying", id))))
			e.log("step %s: interrupted after remote calls (ambiguous)", id)
			return fmt.Errorf("step %s interrupted after remote calls (outcome ambiguous — reconcile before retrying): %w", id, ctx.Err())
		}
		// Interrupted before any remote call: safe to retry cleanly.
		_ = e.deps.Store.MarkStep(e.st, id, state.StatusPending, "interrupted")
		e.log("step %s: interrupted", id)
		return fmt.Errorf("step %s interrupted: %w", id, ctx.Err())
	}
	detail := e.redact(err.Error())
	if wasAmbiguous && !rec.RemoteCalled {
		// The retry was explicitly authorized but did not reach a new remote
		// call (for example, the user declined the normal deploy prompt).
		// Keep the old ambiguity visible to the next process.
		rec.RemoteCalled = true
		detail = "previous remote outcome remains ambiguous; retry stopped before a new remote call: " + detail
	}
	mErr := e.deps.Store.MarkStep(e.st, id, state.StatusFailed, detail)
	if mErr != nil {
		return fmt.Errorf("step %s failed (%s) and persisting the failure also failed: %w — reconcile the remote state before retrying", id, e.redact(err.Error()), mErr)
	}
	e.deps.UI.Fail(ctx, errors.New(e.redact(err.Error())))
	e.log("step %s: failed: %s", id, e.redact(err.Error()))
	// Preserve the sentinel for the CLI's honest declined-outcome reporting;
	// all other returned errors retain the historic redacted text.
	if errors.Is(err, ErrDeploymentDeclined) {
		return fmt.Errorf("step %s: %w", id, err)
	}
	// The returned error is redacted as well: it reaches the terminal.
	return fmt.Errorf("step %s: %s", id, e.redact(err.Error()))
}

// narrateDNSRetries installs a one-line narration on the API clients' DNS
// retry policies, so a transient resolver glitch is visible while it is
// retried instead of looking like a hang. Persistent failures still surface
// as the concise network error after the bounded budget is exhausted.
func (e *Engine) narrateDNSRetries(ctx context.Context) {
	note := func(policyMax int) func(int, error) {
		return func(attempt int, _ error) {
			// Do not format the transport error here. In particular, a
			// url.Error for manifest conversion contains the temporary code in
			// its URL; retry narration must never echo request URLs or codes.
			e.deps.UI.Show(ctx, fmt.Sprintf("Network: temporary DNS failure — retrying (attempt %d/%d)...", attempt+1, policyMax))
		}
	}
	if e.deps.Mistral != nil && e.deps.Mistral.DNSRetry.MaxAttempts > 1 {
		e.deps.Mistral.DNSRetry.OnRetry = note(e.deps.Mistral.DNSRetry.MaxAttempts)
	}
	if e.deps.GitHub != nil && e.deps.GitHub.DNSRetry.MaxAttempts > 1 {
		e.deps.GitHub.DNSRetry.OnRetry = note(e.deps.GitHub.DNSRetry.MaxAttempts)
	}
}

// Setup runs the full provisioning sequence, resuming from persisted state.
func (e *Engine) Setup(ctx context.Context, opts SetupOptions) error {
	// An empty requested version means no explicit pin: resume the recorded
	// installation when one exists, otherwise install the default release.
	// A plain `mistral-review setup` rerun therefore resumes the exact
	// recorded version — stable or prerelease, full string preserved —
	// instead of requesting the default and either tripping the downgrade
	// guard below or silently redeploying an older worker. The guard still
	// refuses an EXPLICIT pin older than the recorded version: an absent
	// pin always resolves to the recorded version, never below it.
	if opts.ReleaseVersion == "" {
		opts.ReleaseVersion = e.st.Resources.ReleaseVersion
		if opts.ReleaseVersion == "" {
			opts.ReleaseVersion = DefaultReleaseVersion
		}
	}
	// The grammar gate accepts strict stable and prerelease versions. An
	// explicit setup --release-version pin is validated against the official
	// release metadata and the compatibility policy inside the engine's
	// release step (release.ValidatePinnedRelease, shared with the update pin
	// path) — after the key, target and config refusals, only when that step
	// actually runs, and before any download. The backstops here refuse an
	// explicit downgrade below the recorded version and an explicit pin that
	// differs from the recorded version once the release step has completed,
	// stable or prerelease, with full version strings preserved.
	if !release.ValidReleaseVersion(opts.ReleaseVersion) {
		return fmt.Errorf("setup: invalid worker release version %q (expected strict X.Y.Z or a strict semver prerelease such as X.Y.Z-rc.1)", opts.ReleaseVersion)
	}
	if recorded := e.st.Resources.ReleaseVersion; recorded != "" && release.CompareVersions(opts.ReleaseVersion, recorded) < 0 {
		return fmt.Errorf("setup: requested worker v%s is older than the recorded v%s; refusing to downgrade through setup — use `mistral-review update --release-version %s --allow-downgrade` to change versions deliberately", opts.ReleaseVersion, recorded, opts.ReleaseVersion)
	}
	// An explicit pin that differs from the recorded version is refused once
	// the release step has already completed: that step staged and verified
	// the recorded version, and skipping it would silently deploy the recorded
	// worker while the user asked for a different one. Equal pins still resume
	// with zero requests. The remedy mirrors Engine.Update's own refusal gates
	// so it never prints a command that would refuse.
	if opts.ExplicitPin {
		if rec, ok := e.st.Steps[StepRelease]; ok && rec != nil && rec.Status == state.StatusDone && opts.ReleaseVersion != e.st.Resources.ReleaseVersion {
			return fmt.Errorf("setup: requested worker v%s differs from the recorded v%s and the release step already completed; refusing to switch versions through setup — %s", opts.ReleaseVersion, e.st.Resources.ReleaseVersion, e.setupVersionChangeRemedy(opts.ReleaseVersion))
		}
	}
	e.fromDisk = opts.FromDisk
	e.narrateDNSRetries(ctx)
	steps := map[string]func(ctx context.Context) error{
		StepPreflight: e.stepPreflight,
		StepConfig:    e.stepConfig,
		StepRelease:   func(ctx context.Context) error { return e.stepRelease(ctx, opts) },
		StepGitHubApp: e.stepGitHubApp,
		StepDeploy:    func(ctx context.Context) error { return e.stepDeploy(ctx, opts) },
		StepSecrets:   e.stepSecrets,
		StepWebhook:   e.stepWebhook,
		StepTrigger:   e.stepTrigger,
		StepHookURL:   e.stepHookURL,
		StepInstall:   e.stepInstall,
		StepVerify:    e.stepVerify,
	}
	// secretsDoneBeforeRun records whether runStep will skip the secrets step
	// as already done. Only a SKIPPED secrets step needs its continuation
	// contract reverified before downstream work runs: a step that runs fresh
	// in this call verifies the worker and bindings itself, so it is never
	// double-checked by the continuation guard.
	secretsDoneBeforeRun := false
	if rec, ok := e.st.Steps[StepSecrets]; ok && rec != nil {
		secretsDoneBeforeRun = rec.Status == state.StatusDone
	}
	for _, id := range SetupSteps {
		if id == StepWebhook && secretsDoneBeforeRun {
			// A done secrets step is normally skipped by runStep. Reverify its
			// continuation contract here so state produced by an older/vulnerable
			// run cannot bypass the worker and binding checks on resume.
			if err := e.verifyCompletedSecretsContinuation(ctx); err != nil {
				wrapped := fmt.Errorf("step %s: %s", StepSecrets, e.redact(err.Error()))
				e.deps.UI.Fail(ctx, errors.New(wrapped.Error()))
				e.log("step %s: continuation blocked: %s", StepSecrets, wrapped.Error())
				return wrapped
			}
		}
		if err := e.runStep(ctx, id, steps[id]); err != nil {
			return err
		}
	}
	return nil
}

// setupVersionChangeRemedy returns the actionable remedy for refusing an
// explicit version change through setup. It mirrors Engine.Update's refusal
// gates exactly: the update command is only printed when the recorded state
// would let update proceed; otherwise the user must finish the installation
// with a plain setup first.
func (e *Engine) setupVersionChangeRemedy(version string) string {
	if e.st.Resources.GitHubAppID != 0 && e.st.Resources.DeploymentName != "" && len(e.st.Resources.DeploymentBlock) > 0 && release.ValidateDeploymentBlock(e.st.Resources.DeploymentBlock) == nil {
		return fmt.Sprintf("use `mistral-review update --release-version %s` to change the worker version on the existing installation", version)
	}
	return fmt.Sprintf("no active deployment is recorded yet and update would refuse — finish the installation with plain `mistral-review setup` first, then run `mistral-review update --release-version %s`", version)
}

// resetUpdateStep makes a step eligible for a new attempt while retaining its
// attempt counter for diagnostics. Callers must already have checked that the
// previous attempt is not ambiguous; resetting is never a reconciliation.
func (e *Engine) resetUpdateStep(id string) {
	attempts := 0
	if rec := e.st.Steps[id]; rec != nil {
		attempts = rec.Attempts
	}
	e.st.Steps[id] = &state.StepRecord{Status: state.StatusPending, Attempts: attempts, UpdatedAt: e.deps.Now()}
}

func updateResumeCommand(version string) string {
	return "mistral-review update --release-version " + version
}

// confirmUpdateReconciliation authorizes one retry of an ambiguous update
// step in this process only. Refusal returns before runStep changes the
// persisted record, so the original evidence remains intact for the next run.
func (e *Engine) confirmUpdateReconciliation(ctx context.Context, id, version string) error {
	ok, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Reconciliation required for update step %s (worker v%s). A previous attempt may have completed a remote mutation, and no retry has been sent. Verify the outcome in Mistral Studio > Deployments/Secrets and reconcile it. Confirm only to authorize ONE retry on the same recorded target and version; this is separate from the normal billed-deploy confirmation.", id, version))
	if err != nil {
		return fmt.Errorf("update: reconciliation prompt for step %s failed: %w", id, err)
	}
	if !ok {
		return fmt.Errorf("update: reconciliation for step %s refused; no retry was sent. Reconcile the remote outcome, then rerun `%s`", id, updateResumeCommand(version))
	}
	if e.updateReconciled == nil {
		e.updateReconciled = map[string]bool{}
	}
	e.updateReconciled[id] = true
	return nil
}

// snapshotUpdateState returns a deep copy of the persisted, non-sensitive
// state before an update resets any step records. JSON round-tripping also
// copies the configuration maps and raw deployment block without aliasing.
func snapshotUpdateState(st *state.State) (*state.State, error) {
	data, err := json.Marshal(st)
	if err != nil {
		return nil, fmt.Errorf("snapshot state: %w", err)
	}
	var snapshot state.State
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, fmt.Errorf("snapshot state: %w", err)
	}
	return &snapshot, nil
}

// pendingUpdateHasRemoteEvidence reports whether a pending target may belong
// to a remote write or an unresolved remote attempt. Baseline setup records
// are irrelevant when no target is pending; once a target is pending, any
// remote-called update record is conserved rather than rolled back.
func pendingUpdateHasRemoteEvidence(st *state.State) bool {
	if st.Resources.PendingReleaseVersion == "" {
		return false
	}
	for _, id := range UpdateSteps {
		if rec := st.Steps[id]; rec != nil && rec.RemoteCalled {
			return true
		}
	}
	return false
}

// Update downloads a new worker release and redeploys it on the same target.
// It preserves the GitHub App, configuration, secrets, webhook and trigger.
// The fetched release is STAGED: the recorded active release only changes
// after a successful deploy, so a failed update leaves the previous active
// state untouched. PendingReleaseVersion makes the target of an interrupted
// update durable and prevents a retry from silently selecting another version.
func (e *Engine) Update(ctx context.Context, opts UpdateOptions) (retErr error) {
	if e.st.Resources.GitHubAppID == 0 {
		return fmt.Errorf("update: no existing installation found (run setup first)")
	}
	if e.st.Resources.DeploymentName == "" {
		return fmt.Errorf("update: no deployment name recorded; refusing to guess the target — rerun setup or redeploy manually")
	}
	if len(e.st.Resources.DeploymentBlock) == 0 {
		return fmt.Errorf("update: no deployment target block recorded from the previous deploy; refusing to guess it — redeploy manually or rerun setup")
	}
	if err := release.ValidateDeploymentBlock(e.st.Resources.DeploymentBlock); err != nil {
		return fmt.Errorf("update: the recorded deployment target is incoherent (%w); refusing to guess — redeploy manually or rerun setup", err)
	}

	// A refusal before any remote write is a cancelled transaction, not an
	// interrupted deployment. Keep a snapshot so it can restore the prior
	// completed steps instead of leaving setup with a reset deploy record.
	e.updateRun = false
	e.updateRemoteCalled = false
	e.prev = nil
	snapshot, snapshotErr := snapshotUpdateState(e.st)
	if snapshotErr != nil {
		return fmt.Errorf("update: cannot snapshot state before starting: %w", snapshotErr)
	}
	preservePending := pendingUpdateHasRemoteEvidence(snapshot)
	defer func() {
		if !errors.Is(retErr, ErrDeploymentDeclined) || e.updateRemoteCalled || preservePending {
			return
		}
		// No remote evidence exists in either the current attempt or the
		// prior pending target. Abandon the target and restore the exact
		// pre-update state; real ambiguous/post-write resumes never enter
		// this branch.
		snapshot.Resources.PendingReleaseVersion = ""
		e.st = snapshot
		e.pendingRelease = nil
		e.updateRun = false
		e.prev = nil
		if err := e.save(); err != nil {
			retErr = fmt.Errorf("%w; clean refusal could not restore the pre-update state: %w — no deployment call was made, but inspect the local state before retrying", retErr, err)
		}
	}()

	pendingVersion := e.st.Resources.PendingReleaseVersion
	resuming := pendingVersion != ""
	if resuming {
		if opts.ReleaseVersion != "" && opts.ReleaseVersion != pendingVersion {
			return fmt.Errorf("update: an interrupted update targets worker v%s; refusing to switch to v%s on retry. Rerun `%s` to resume the recorded target, or reconcile the interrupted state before starting a different update", pendingVersion, opts.ReleaseVersion, updateResumeCommand(pendingVersion))
		}
		opts.ReleaseVersion = pendingVersion
	}
	if opts.ReleaseVersion == "" {
		return fmt.Errorf("update: a target release version is required (e.g. --release-version 0.1.1)")
	}
	if !release.ValidReleaseVersion(opts.ReleaseVersion) {
		return fmt.Errorf("update: invalid target release version %q (expected X.Y.Z or a strict semver prerelease such as X.Y.Z-rc.1)", opts.ReleaseVersion)
	}

	e.updateRun = true
	e.updateReconciled = map[string]bool{}
	// Check every ambiguous record before resetting any step or doing any
	// work. For legacy state without a pending version, the explicit pin is
	// the user-declared resume target; it is accepted only after the same
	// reconciliation gate, never selected implicitly through discovery.
	legacyResume := false
	for _, id := range UpdateSteps {
		rec := e.st.Steps[id]
		if !updateRecordAmbiguous(rec) {
			continue
		}
		if !resuming {
			legacyResume = true
		}
		if err := e.confirmUpdateReconciliation(ctx, id, opts.ReleaseVersion); err != nil {
			return err
		}
	}
	if legacyResume {
		e.st.Resources.PendingReleaseVersion = opts.ReleaseVersion
		resuming = true
	}

	if !resuming {
		// A genuinely new update starts all release-dependent stages over.
		// Persist the target and resets before preflight or any network call.
		e.st.Resources.PendingReleaseVersion = opts.ReleaseVersion
		for _, id := range []string{StepRelease, StepDeploy, StepSecrets, StepVerify} {
			e.resetUpdateStep(id)
		}
		if err := e.save(); err != nil {
			return fmt.Errorf("update: cannot record the target version before starting: %w", err)
		}
	} else {
		deployDone := false
		if rec := e.st.Steps[StepDeploy]; rec != nil {
			deployDone = rec.Status == state.StatusDone
		}
		if !deployDone {
			// The staged artifact is intentionally in-memory. If the release
			// had completed but deploy did not, fetch and verify it again;
			// downloading is safe and avoids deploying a nil/stale artifact.
			if rec := e.st.Steps[StepRelease]; rec != nil && rec.Status == state.StatusDone {
				e.resetUpdateStep(StepRelease)
			}
			// Done downstream records belong to an earlier deploy when the
			// current deploy has not completed. Reset only known-safe records;
			// ambiguous records retain their evidence and reconciliation gate.
			for _, id := range []string{StepSecrets, StepVerify} {
				if rec := e.st.Steps[id]; rec != nil && rec.Status == state.StatusDone && !updateRecordAmbiguous(rec) {
					e.resetUpdateStep(id)
				}
			}
		} else {
			// A completed deploy must not be replayed merely because a later
			// stage failed. A missing/incomplete release record is incoherent
			// and needs explicit reconciliation rather than a guessed artifact.
			if rec := e.st.Steps[StepRelease]; rec == nil || rec.Status != state.StatusDone {
				return fmt.Errorf("update: deploy is recorded done but the staged release is not recorded done; refusing to reconstruct or redeploy implicitly — reconcile the interrupted update state")
			}
			if rec := e.st.Steps[StepSecrets]; rec == nil || rec.Status != state.StatusDone {
				if verify := e.st.Steps[StepVerify]; verify != nil && verify.Status == state.StatusDone && !updateRecordAmbiguous(verify) {
					e.resetUpdateStep(StepVerify)
				}
			}
		}
		if err := e.save(); err != nil {
			return fmt.Errorf("update: cannot persist the resume plan before retrying: %w", err)
		}
	}

	e.fromDisk = opts.FromDisk
	e.pendingRelease = nil
	e.narrateDNSRetries(ctx)
	e.deps.UI.Show(ctx, "Update preserves the GitHub App, configuration, secrets, webhook and trigger. Only the worker release is replaced.")
	steps := []struct {
		id string
		fn func(ctx context.Context) error
	}{
		{StepPreflight, e.stepPreflightLight},
		{StepRelease, func(ctx context.Context) error {
			return e.stepRelease(ctx, SetupOptions{ReleaseVersion: opts.ReleaseVersion, FromDisk: opts.FromDisk})
		}},
		{StepDeploy, func(ctx context.Context) error {
			return e.stepDeploy(ctx, SetupOptions{FromDisk: opts.FromDisk})
		}},
		{StepSecrets, func(ctx context.Context) error {
			// Re-applying the same binding list is idempotent and keeps secrets.
			return e.stepSecrets(ctx)
		}},
		{StepVerify, func(ctx context.Context) error {
			return e.stepVerify(ctx)
		}},
	}
	for _, s := range steps {
		if err := e.runStep(ctx, s.id, s.fn); err != nil {
			return err
		}
	}
	// Clear the resume marker only after every stage is done. If this save
	// fails, the persisted marker remains and a retry skips completed work
	// instead of repeating a deploy.
	e.st.Resources.PendingReleaseVersion = ""
	if err := e.save(); err != nil {
		return fmt.Errorf("update: all steps completed but the interrupted-target marker could not be cleared: %w — rerun the same pinned command to finish recording the resume state", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Steps
// ---------------------------------------------------------------------------

func (e *Engine) stepPreflight(ctx context.Context) error {
	e.deps.UI.Show(ctx, "Checking required tools and authenticated sessions (read-only).")
	missing := false
	for _, check := range preflight.Tools(e.deps.Runner) {
		if check.OK {
			e.deps.UI.Show(ctx, fmt.Sprintf("tool %s: OK (%s)", check.Name, check.Detail))
		} else {
			missing = true
			e.deps.UI.Show(ctx, fmt.Sprintf("tool %s: MISSING — %s", check.Name, check.Hint))
		}
	}
	if missing {
		return fmt.Errorf("required tools are missing; install them and rerun setup")
	}
	// Verify the deploy flags the installer relies on, read-only, BEFORE
	// any resource (GitHub App included) is created. An unreadable help
	// output is "unverified", not "missing".
	caps := preflight.DeployCapabilitiesOf(e.deps.Runner)
	if err := caps.Require(e.fromDisk); err != nil {
		return err
	}
	if !caps.Verified {
		e.deps.UI.Show(ctx, "Could not verify the `mistral apps deploy` flags from the CLI help output; the deploy step will surface any missing flag directly.")
	}
	// GitHub steps (manifest flow, App settings, installation) run in the
	// user's browser and the API calls use the App JWT: no gh session is
	// required by the installer.
	e.deps.UI.Show(ctx, "GitHub interaction runs in your browser (manifest flow, App settings); the installer itself only needs the Mistral CLI and MISTRAL_API_KEY.")

	mCheck, whoami := preflight.MistralAuth(e.deps.Runner)
	if !mCheck.OK {
		e.deps.UI.Show(ctx, "Mistral authentication: "+mCheck.Hint)
		return fmt.Errorf("mistral CLI is not authenticated")
	}
	e.deps.UI.Show(ctx, "Mistral authentication: OK ("+mCheck.Detail+")")
	if whoami != nil && !whoami.APIKeySet && !preflight.MistralAPIKeyPresent() {
		e.deps.UI.Show(ctx, "MISTRAL_API_KEY is not set. The documented Mistral API calls (webhook, trigger, secret bindings) need it as a Bearer token; a `mistral login` session alone may not provide it. Create a key in Mistral Console and export MISTRAL_API_KEY, then rerun setup.")
		return fmt.Errorf("MISTRAL_API_KEY is required for the Mistral API calls")
	}

	// Resolve the target through both identity spaces (CLI session and API
	// key) and stop on a verified mismatch before anything is created.
	s := e.resolveTargetSnapshot(ctx)
	if s.cliErr != nil {
		return s.cliErr
	}
	if err := e.noteKeyVerification(ctx, s, "preflight"); err != nil {
		return err
	}
	org, workspace := s.cli.OrganizationName, s.cli.WorkspaceName
	if s.cli.HasIDs() {
		e.deps.UI.Show(ctx, fmt.Sprintf("Resolved stable target IDs: organization id %s, workspace id %s (display names can change on rename; the IDs are authoritative).", s.cli.OrganizationID, s.cli.WorkspaceID))
	}
	if err := e.confirmCoherence(ctx, s, "preflight"); err != nil {
		return err
	}
	e.deps.UI.Show(ctx, "Two Mistral credentials are involved: the CLI login session selects the organization/workspace `mistral apps deploy` targets, and MISTRAL_API_KEY (a temporary provisioning key that belongs to one workspace) authorizes the API calls. Both must point at the same workspace — the installer verified this above when live IDs were available.")
	e.deps.UI.Show(ctx, fmt.Sprintf("Mistral target before any creation — Organization: %s | Workspace: %s (this workspace will be billed).", org, workspace))
	for _, line := range preflight.MissingRights() {
		e.deps.UI.Show(ctx, "Rights note: "+line)
	}
	ok, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Confirm the deployment target: organization %q, workspace %q.", org, workspace))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("target refused by user; no resource was created")
	}
	e.answers().Organization = org
	e.answers().Workspace = workspace
	if e.recordConfirmedIDs(s) {
		if err := e.save(); err != nil {
			return err
		}
	}
	return e.saveConfig()
}

// stepPreflightLight is the read-only preflight used by update.
func (e *Engine) stepPreflightLight(ctx context.Context) error {
	for _, check := range preflight.Tools(e.deps.Runner) {
		if !check.OK {
			return fmt.Errorf("required tool %s is missing: %s", check.Name, check.Hint)
		}
	}
	if check, _ := preflight.MistralAuth(e.deps.Runner); !check.OK {
		return fmt.Errorf("mistral CLI is not authenticated: %s", check.Hint)
	}
	if !preflight.MistralAPIKeyPresent() {
		return fmt.Errorf("MISTRAL_API_KEY is not set")
	}
	// Revalidate the recorded target before any billed redeploy: a renamed
	// or switched workspace must be re-confirmed explicitly, never silently
	// substituted.
	if err := e.revalidateTarget(ctx, "update"); err != nil {
		return err
	}
	return nil
}

// confirmRoutine asks a routine yes/no question through the optional
// routineConfirmer widget when the active UI implements it (Enter confirms
// the displayed Yes default), falling back to the base Confirm — whose
// default is No — otherwise. Only happy-path confirmations may use it; see
// routineConfirmer for the safety gates that must keep Confirm.
func (e *Engine) confirmRoutine(ctx context.Context, message string) (bool, error) {
	if rc, ok := e.deps.UI.(routineConfirmer); ok {
		return rc.ConfirmRoutine(ctx, message)
	}
	return e.deps.UI.Confirm(ctx, message)
}

// openBrowser asks the assistant to open url in the user's browser. The
// failure is logged, never fatal: with --no-browser no opener is registered
// and Open is a no-op, so the copyable links in the manual step remain the
// way in either way.
func (e *Engine) openBrowser(url string) {
	if err := e.deps.Browser.Open(url); err != nil {
		e.log("could not open browser automatically: %v", err)
	}
}

// manualWithReopen presents a manual step and re-opens its first link when
// the UI reports an explicit reopen request (ErrManualReopen — terminal:
// "o" + Enter), without marking the step done. Enter still confirms and
// abort still stops; unrelated text is rejected by the UI, never silently
// confirmed.
func (e *Engine) manualWithReopen(ctx context.Context, step ManualStep) error {
	for {
		err := e.deps.UI.Manual(ctx, step)
		if !errors.Is(err, ErrManualReopen) {
			return err
		}
		if len(step.Links) == 0 {
			// No link to reopen: the UI should never have offered it.
			return err
		}
		e.openBrowser(step.Links[0].URL)
	}
}

// askSelect asks one finite choice through the optional selector widget when
// the active UI implements it, falling back to a free-text Ask with the same
// safe default otherwise. The result is always validated against options:
// an out-of-set answer is refused rather than silently accepted.
func (e *Engine) askSelect(ctx context.Context, title string, options []string, defaultValue string) (string, error) {
	if sel, ok := e.deps.UI.(selector); ok {
		value, err := sel.Select(ctx, title, options, defaultValue)
		if err != nil {
			return "", err
		}
		for _, o := range options {
			if value == o {
				return value, nil
			}
		}
		return "", fmt.Errorf("invalid choice %q for %s (allowed: %s)", value, title, strings.Join(options, ", "))
	}
	value, err := e.deps.UI.Ask(ctx, title+" ("+strings.Join(options, "|")+")", defaultValue)
	if err != nil {
		return "", err
	}
	value = strings.TrimSpace(value)
	for _, o := range options {
		if value == o {
			return value, nil
		}
	}
	return "", fmt.Errorf("invalid choice %q for %s (allowed: %s)", value, title, strings.Join(options, ", "))
}

// askMultiSelect asks a finite subset through the optional multiSelector
// widget when the active UI implements it, falling back to a comma-separated
// Ask otherwise. Every returned value is validated against options; an empty
// selection is refused by the caller when at least one choice is required.
func (e *Engine) askMultiSelect(ctx context.Context, title string, options []string, defaults []string) ([]string, error) {
	var picked []string
	if ms, ok := e.deps.UI.(multiSelector); ok {
		value, err := ms.MultiSelect(ctx, title, options, defaults)
		if err != nil {
			return nil, err
		}
		picked = value
	} else {
		value, err := e.deps.UI.Ask(ctx, title+" (comma-separated: "+strings.Join(options, ",")+")", strings.Join(defaults, ","))
		if err != nil {
			return nil, err
		}
		picked = splitList(value)
	}
	for _, p := range picked {
		found := false
		for _, o := range options {
			if p == o {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("invalid choice %q for %s (allowed: %s)", p, title, strings.Join(options, ", "))
		}
	}
	return picked, nil
}

func (e *Engine) stepConfig(ctx context.Context) error {
	a := e.answers()
	if a.OwnerLogin != "" && a.Organization != "" {
		ok, err := e.confirmRoutine(ctx, fmt.Sprintf("Previous answers found (owner %s, app %s, model %s). Keep them?", a.OwnerLogin, a.AppName, a.Model))
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}

	def := config.DefaultAnswers()
	ownerType, err := e.askSelect(ctx, "GitHub owner type", []string{"user", "org"}, def.OwnerType)
	if err != nil {
		return err
	}
	a.OwnerType = strings.TrimSpace(ownerType)
	ownerLogin, err := e.deps.UI.Ask(ctx, "GitHub owner login (user or organization name)", a.OwnerLogin)
	if err != nil {
		return err
	}
	a.OwnerLogin = strings.TrimSpace(ownerLogin)
	repos, err := e.deps.UI.Ask(ctx, "Repositories to review, comma-separated owner/repo (these become the explicit ALLOWED_REPOSITORIES list; the worker refuses every event while it is empty)", strings.Join(a.Repositories, ","))
	if err != nil {
		return err
	}
	a.Repositories = splitList(repos)
	if len(a.Repositories) == 0 {
		allowAllRepos, err := e.deps.UI.Confirm(ctx, "No repository selected. Allow ALL repositories where the App is installed (ALLOWED_REPOSITORIES='*')? Global authorization covers installed repositories only — the App cannot see others.")
		if err != nil {
			return err
		}
		a.AllowAllRepositories = allowAllRepos
	}
	appName, err := e.deps.UI.Ask(ctx, "GitHub App name", def.AppName)
	if err != nil {
		return err
	}
	a.AppName = strings.TrimSpace(appName)
	appURL, err := e.deps.UI.Ask(ctx, "GitHub App home page URL", "https://github.com/"+a.OwnerLogin)
	if err != nil {
		return err
	}
	a.AppURL = strings.TrimSpace(appURL)

	e.deps.UI.Show(ctx, "Trigger configuration. Default: reviews only happen when an authorized author mentions the bot in a pull request comment (issue_comment created). The worker fails closed: empty repository/author allowlists refuse every event, so the installer always transmits explicit lists (or '*' only via an explicit global-authorization choice).")
	auto, err := e.deps.UI.Confirm(ctx, "Enable automatic reviews on pull request opened/reopened/synchronize? "+config.CostWarning())
	if err != nil {
		return err
	}
	if auto {
		a.PullRequestAutoReviewAck = true
		a.TriggerEvents = []string{config.EventIssueComment, config.EventPullRequest}
		prActions, err := e.askMultiSelect(ctx, "Which pull_request actions? (synchronize reviews EVERY push and costs the most)", []string{config.ActionOpened, config.ActionReopened, config.ActionSynchronize}, []string{config.ActionOpened})
		if err != nil {
			return err
		}
		if len(prActions) == 0 {
			return fmt.Errorf("at least one pull_request action is required when automatic reviews are enabled")
		}
		a.TriggerActions = append([]string{config.ActionCreated}, prActions...)
	} else {
		a.PullRequestAutoReviewAck = false
		a.TriggerEvents = []string{config.EventIssueComment}
		a.TriggerActions = []string{config.ActionCreated}
	}

	authors, err := e.deps.UI.Ask(ctx, "Allowed trigger authors, comma-separated GitHub logins (default: you; the worker refuses every event while ALLOWED_TRIGGER_AUTHORS is empty)", strings.Join(a.AllowedTriggerAuthors, ","))
	if err != nil {
		return err
	}
	a.AllowedTriggerAuthors = splitList(authors)
	if len(a.AllowedTriggerAuthors) == 0 {
		allowAll, err := e.deps.UI.Confirm(ctx, "No author allowlist. Allow ALL authors (ALLOWED_TRIGGER_AUTHORS='*')? Any GitHub user who mentions the bot could then trigger paid model calls.")
		if err != nil {
			return err
		}
		a.AllowAllAuthors = allowAll
	}

	model, err := e.deps.UI.Ask(ctx, "Mistral model", def.Model)
	if err != nil {
		return err
	}
	a.Model = strings.TrimSpace(model)
	effort, err := e.askSelect(ctx, "Reasoning effort (higher effort increases latency and cost)", config.ReasoningEfforts, def.ReasoningEffort)
	if err != nil {
		return err
	}
	a.ReasoningEffort = strings.TrimSpace(effort)

	advanced, err := e.deps.UI.Confirm(ctx, "Customize review budgets (max changed files, context files, file chars, diff chars, findings)? Defaults match the worker code.")
	if err != nil {
		return err
	}
	if advanced {
		if err := e.askBudgets(ctx, a, def); err != nil {
			return err
		}
	}

	a.Normalize()
	if problems := a.Validate(); len(problems) > 0 {
		for _, p := range problems {
			e.deps.UI.Show(ctx, "Configuration problem: "+p)
		}
		return fmt.Errorf("invalid configuration (%d problems); rerun setup to fix them", len(problems))
	}
	if err := e.saveConfig(); err != nil {
		return err
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Configuration saved: events=%s actions=%s authors=%q repos=%q model=%s effort=%s",
		strings.Join(a.TriggerEvents, ","), strings.Join(a.TriggerActions, ","),
		envSummary(a.AllowedTriggerAuthors, a.AllowAllAuthors), envSummary(a.AllowedRepositories, a.AllowAllRepositories), a.Model, a.ReasoningEffort))
	e.deps.UI.Show(ctx, "The allowlists above are transmitted to the worker as mandatory bindings: the worker refuses every event while ALLOWED_REPOSITORIES or ALLOWED_TRIGGER_AUTHORS is empty. '*' means global authorization (repositories: installed repositories only) and is only used when you explicitly chose it.")
	return nil
}

// envSummary renders an allowlist for display: the explicit list or "*".
func envSummary(list []string, allowAll bool) string {
	if allowAll {
		return config.Wildcard
	}
	return strings.Join(list, ",")
}

func (e *Engine) askBudgets(ctx context.Context, a *config.Answers, def config.Answers) error {
	askInt := func(prompt string, current int) (int, error) {
		raw, err := e.deps.UI.Ask(ctx, prompt, fmt.Sprint(current))
		if err != nil {
			return 0, err
		}
		var v int
		if _, err := fmt.Sscanf(strings.TrimSpace(raw), "%d", &v); err != nil {
			return 0, fmt.Errorf("invalid number %q for %s", raw, prompt)
		}
		return v, nil
	}
	var err error
	if a.MaxChangedFiles, err = askInt("MAX_CHANGED_FILES (1-300)", def.MaxChangedFiles); err != nil {
		return err
	}
	if a.MaxContextFiles, err = askInt("MAX_CONTEXT_FILES (0-100)", def.MaxContextFiles); err != nil {
		return err
	}
	if a.MaxFileChars, err = askInt("MAX_FILE_CHARS (1000-200000)", def.MaxFileChars); err != nil {
		return err
	}
	if a.MaxDiffChars, err = askInt("MAX_DIFF_CHARS (4000-1000000)", def.MaxDiffChars); err != nil {
		return err
	}
	if a.MaxFindings, err = askInt("MAX_FINDINGS (1-100)", def.MaxFindings); err != nil {
		return err
	}
	return nil
}

func (e *Engine) stepRelease(ctx context.Context, opts SetupOptions) error {
	version := opts.ReleaseVersion
	if version == "" {
		version = DefaultReleaseVersion
	}
	if e.updateRun {
		// Update mode: stage the fetched release. The recorded active
		// release is only replaced after a successful deploy, so a failed
		// update leaves the previous active state untouched.
		if e.st.Resources.ReleaseVersion == version && e.st.Resources.WorkDir != "" {
			// Review findings 2 and 6: never redeploy from a reused work
			// directory — a failed prompts apply may have left unconfirmed
			// overlay files there. Re-verify the recorded archive and
			// extract fresh; re-fetch when it is missing or corrupt (which
			// also heals the recorded paths after a state-directory move).
			artifact, refetched, err := e.refreshSameVersionRelease(ctx, version)
			if err != nil {
				return err
			}
			e.pendingRelease = artifact
			if refetched {
				e.deps.UI.Show(ctx, fmt.Sprintf("Release v%s: the recorded archive failed re-verification; fetched and verified a fresh copy (SHA256 %s...). Staged for deploy; the active release changes only after a successful deploy.", version, artifact.SHA256[:12]))
			} else {
				e.deps.UI.Show(ctx, fmt.Sprintf("Release %s re-verified against its recorded SHA256 and extracted fresh; redeploying it.", version))
			}
			return nil
		}
		e.deps.UI.Show(ctx, fmt.Sprintf("Downloading worker release v%s from mistral-review/workflow and verifying its SHA256 against checksums.txt...", version))
		artifact, err := e.deps.Release.Fetch(ctx, version, e.deps.Store.Dir()+"/releases")
		if err != nil {
			return err
		}
		e.pendingRelease = artifact
		e.deps.UI.Show(ctx, fmt.Sprintf("Release v%s verified (SHA256 %s...). Staged for deploy; the active release changes only after a successful deploy.", artifact.Version, artifact.SHA256[:12]))
		return nil
	}
	// An explicit setup pin is validated against the official release
	// metadata HERE — inside the step that actually downloads, after the
	// established key, target and input refusals (runSetup key check,
	// preflight, config) and only when this step executes. Completed stages
	// skip both this validation and the fetch, and early refusals never
	// reach it, so those paths perform no metadata request. Update pins are
	// validated upstream in the CLI resolution layer and never set
	// ExplicitPin. The Setup-top backstop remains the downgrade authority,
	// hence allowDowngrade=true here (same delegation as the update path's
	// callers); a missing metadata source fails closed before any network.
	if opts.ExplicitPin && !e.updateRun {
		if e.deps.WorkerReleases.APIBase == "" {
			return fmt.Errorf("release: explicit pin v%s requires official release metadata validation but no release metadata source is configured; refusing to download an unverified worker", version)
		}
		if _, err := release.ValidatePinnedRelease(ctx, e.deps.WorkerReleases, version, e.st.Resources.ReleaseVersion, e.deps.CLIVersion, true); err != nil {
			return err
		}
		e.deps.UI.Show(ctx, fmt.Sprintf("Worker release v%s verified against the official release metadata (exact tag, channel, assets, compatibility marker) before download.", version))
	}
	if e.st.Resources.ReleaseVersion == version && e.st.Resources.WorkDir != "" {
		// Same-version setup rerun: re-verify and extract fresh (review
		// findings 2 and 6), healing the recorded paths when the archive
		// had to be fetched again.
		artifact, refetched, err := e.refreshSameVersionRelease(ctx, version)
		if err != nil {
			return err
		}
		// Review follow-up B: the fresh extraction wipes the deployment
		// block from mistral.json. Reinject the recorded block so the
		// redeploy updates the SAME deployment instead of creating a new
		// one — matching the update path's reinjection in stepDeploy. When
		// no block is recorded there is nothing to reinject; never
		// fabricate one.
		if len(e.st.Resources.DeploymentBlock) > 0 {
			if err := release.ReinjectDeploymentBlock(artifact.WorkDir, e.st.Resources.DeploymentBlock); err != nil {
				return fmt.Errorf("release: refusing to redeploy: %w", err)
			}
			e.deps.UI.Show(ctx, "The recorded deployment target block was reinjected into the fresh extraction; the redeploy updates the same deployment.")
		}
		e.st.Resources.ReleaseVersion = artifact.Version
		e.st.Resources.ReleaseSHA256 = artifact.SHA256
		e.st.Resources.ArchivePath = artifact.ArchivePath
		e.st.Resources.WorkDir = artifact.WorkDir
		if err := e.save(); err != nil {
			return err
		}
		if refetched {
			e.deps.UI.Show(ctx, fmt.Sprintf("Release v%s: the recorded archive failed re-verification; fetched and verified a fresh copy (SHA256 %s...).", version, artifact.SHA256[:12]))
		} else {
			e.deps.UI.Show(ctx, fmt.Sprintf("Release %s re-verified against its recorded SHA256 and extracted fresh.", version))
		}
		return nil
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Downloading worker release v%s from mistral-review/workflow and verifying its SHA256 against checksums.txt...", version))
	artifact, err := e.deps.Release.Fetch(ctx, version, e.deps.Store.Dir()+"/releases")
	if err != nil {
		return err
	}
	e.st.Resources.ReleaseVersion = artifact.Version
	e.st.Resources.ReleaseSHA256 = artifact.SHA256
	e.st.Resources.ArchivePath = artifact.ArchivePath
	e.st.Resources.WorkDir = artifact.WorkDir
	if err := e.save(); err != nil {
		return err
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Release v%s verified (SHA256 %s...). Extracted to %s", artifact.Version, artifact.SHA256[:12], artifact.WorkDir))
	e.deps.UI.Show(ctx, "The directory sent to Mistral is isolated: credentials live in "+e.deps.Store.Dir()+" and are never copied into the release directory.")
	return nil
}

// refreshSameVersionRelease re-verifies the recorded release archive against
// its recorded SHA256 and extracts it FRESH into the canonical work directory
// of the current state directory (review findings 2 and 6). A same-version
// update or setup rerun must never deploy from a reused work directory: a
// failed prompts apply may have left unconfirmed overlay files there, and a
// moved state directory leaves stale recorded paths behind. When the recorded
// archive is missing or corrupt, the release is fetched again — Fetch
// re-downloads, verifies against checksums.txt and extracts fresh, which
// heals the recorded archive. It returns the artifact to deploy and whether a
// re-fetch happened; no remote deploy call is made here.
func (e *Engine) refreshSameVersionRelease(ctx context.Context, version string) (*release.Artifact, bool, error) {
	workDir := filepath.Join(e.deps.Store.Dir(), "releases", "work", version)
	archivePath := e.st.Resources.ArchivePath
	sha := e.st.Resources.ReleaseSHA256
	if archivePath != "" && sha != "" {
		if err := release.ExtractVerified(archivePath, sha, workDir); err == nil {
			return &release.Artifact{
				Version:     version,
				Tag:         release.Tag(version),
				AssetName:   release.AssetName(version),
				ArchivePath: archivePath,
				SHA256:      sha,
				WorkDir:     workDir,
			}, false, nil
		}
	}
	artifact, err := e.deps.Release.Fetch(ctx, version, e.deps.Store.Dir()+"/releases")
	if err != nil {
		return nil, false, fmt.Errorf("release: the recorded archive of v%s failed re-verification and the re-fetch failed: %w — no deploy will run; restore network access or repair the recorded archive, then rerun", version, err)
	}
	return artifact, true, nil
}

func (e *Engine) stepGitHubApp(ctx context.Context) error {
	// Resume safety: revalidate the billed target BEFORE any further
	// provisioning, even when the preflight step itself was completed in a
	// previous run (issue #11: a workspace renamed between runs must be
	// re-confirmed, never silently substituted).
	if err := e.revalidateTarget(ctx, "github_app"); err != nil {
		return err
	}
	if e.creds != nil && e.creds.GitHubAppID != 0 {
		e.st.Resources.GitHubAppID = e.creds.GitHubAppID
		e.st.Resources.GitHubAppSlug = e.creds.GitHubAppSlug
		e.st.Resources.BotLogin = config.BotLogin(e.creds.GitHubAppSlug)
		e.st.Resources.TriggerKeyword = config.TriggerKeyword(e.creds.GitHubAppSlug)
		if err := e.save(); err != nil {
			return err
		}
		e.deps.UI.Show(ctx, fmt.Sprintf("Reusing existing GitHub App %q (id %d) from local credentials — no new App is created.", e.creds.GitHubAppSlug, e.creds.GitHubAppID))
		return nil
	}
	a := e.answers()
	// Duplicate awareness on retry: a previous attempt may already have
	// created an App on GitHub that the installer cannot detect. This fires
	// on failed attempts AND on attempts that had reached the manifest flow
	// (interrupted or crashed) — the browser creation is not observable.
	if e.ambiguous(StepGitHubApp) {
		ok, err := e.deps.UI.Confirm(ctx, "A previous GitHub App creation attempt ended ambiguously. If it reached GitHub, an App may already exist that the installer cannot detect. Starting a new manifest flow would create a SECOND App. Do you want to start a new manifest flow anyway? (Answer no to stop and clean up or reuse the existing App manually.)")
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("github_app: stopped to avoid a duplicate App; reuse or delete the existing App manually, then rerun setup")
		}
	}
	manifest := github.BuildManifest(a.AppName, a.AppURL, github.TemporaryHookURL, e.deps.Browser.CallbackURL(), a.TriggerEvents)
	callbackState, err := randomState()
	if err != nil {
		return err
	}
	expiresAt := e.deps.Now().Add(time.Hour)
	if err := e.deps.Browser.RegisterManifestState(callbackState, expiresAt); err != nil {
		return err
	}
	creationURL, err := e.deps.GitHub.AppCreationURL(a.OwnerType, a.OwnerLogin)
	if err != nil {
		return err
	}
	registerURL, err := e.deps.Browser.RegistrationURL(manifest, callbackState, creationURL)
	if err != nil {
		return err
	}
	e.deps.UI.Show(ctx, "The GitHub App is created through GitHub's manifest flow in your browser. The App starts with a temporary webhook URL and is NOT installed yet; the installer updates the webhook URL later.")
	e.deps.UI.Show(ctx, "Instructions:\n  1. Open the registration page: "+registerURL+"\n  2. Review the manifest (private App; permissions contents:read, issues:write, pull_requests:write) and click \"Create GitHub App\". GitHub asks for a browser confirmation — this cannot be automated.\n  3. GitHub redirects back to the loopback callback with a single-use state; the installer validates it and exchanges the code within one hour.\n  4. To refuse, use the Abort button on the assistant page or Ctrl-C: the step stays resumable and a fresh single-use state is generated on rerun.")
	// The App is created by the user's browser action from this point on;
	// the installer cannot observe it. Mark the remote call so an
	// interruption or crash afterwards is treated as ambiguous on resume.
	if err := e.markRemoteCall(StepGitHubApp); err != nil {
		return err
	}
	if err := e.deps.Browser.Open(registerURL); err != nil {
		e.log("could not open browser automatically: %v", err)
	}
	code, err := e.deps.Browser.WaitForManifestCode(ctx, callbackState)
	if err != nil {
		return fmt.Errorf("manifest callback: %w", err)
	}
	creds, err := e.deps.GitHub.ConvertManifestCode(ctx, code)
	if err != nil {
		return err
	}
	newCreds := &state.Credentials{
		GitHubAppID:   creds.ID,
		GitHubAppSlug: creds.Slug,
		ClientID:      creds.ClientID,
		ClientSecret:  creds.ClientSecret,
		WebhookSecret: creds.WebhookSecret,
		PEM:           creds.PEM,
	}
	if e.deps.Credentials != nil {
		if err := e.deps.Credentials.SaveCredentials(newCreds); err != nil {
			// SaveCredentials persizes the installation ID, intended backend,
			// and state directory in state.json BEFORE the first vault write.
			// Reload the engine state so a later e.save() (on resume or error
			// handling) does not overwrite that durable metadata with the
			// stale in-memory copy — otherwise orphaned vault entries would
			// lose their only record.
			if fresh, loadErr := e.deps.Store.Load(); loadErr == nil {
				e.st = fresh
			}
			return fmt.Errorf("github_app: persist credentials to vault backend %q: %w", e.deps.Credentials.BackendName(), err)
		}
		// SaveCredentials persisted credential metadata (backend name,
		// installation ID) in state.json. Reload the engine state so the
		// next e.save() does not overwrite that metadata with the stale
		// in-memory copy.
		fresh, err := e.deps.Store.Load()
		if err != nil {
			return fmt.Errorf("github_app: reload state after credential save: %w", err)
		}
		e.st = fresh
	} else if err := e.deps.Store.SaveCredentials(newCreds); err != nil {
		return err
	}
	e.creds = newCreds
	botLogin := config.BotLogin(creds.Slug)
	keyword := config.TriggerKeyword(creds.Slug)
	ok, err := e.confirmRoutine(ctx, fmt.Sprintf("GitHub created the App with slug %q. The bot login will be %q and the mention keyword %q. Confirm these derived values (the real slug can differ from the requested name).", creds.Slug, botLogin, keyword))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("derived bot login/keyword refused; rerun setup to adjust")
	}
	e.st.Resources.GitHubAppID = creds.ID
	e.st.Resources.GitHubAppSlug = creds.Slug
	e.st.Resources.BotLogin = botLogin
	e.st.Resources.TriggerKeyword = keyword
	e.st.Resources.GitHubAppPreexisting = false
	if err := e.save(); err != nil {
		return err
	}
	if e.deps.Credentials != nil {
		e.deps.UI.Show(ctx, fmt.Sprintf("GitHub App %q created (id %d). Credentials are stored in the %q credential backend (installation %s) and never displayed.", creds.Slug, creds.ID, e.deps.Credentials.BackendName(), e.deps.Credentials.InstallationID()))
	} else {
		e.deps.UI.Show(ctx, fmt.Sprintf("GitHub App %q created (id %d). Credentials are stored locally in %s with user-only permissions and never displayed.", creds.Slug, creds.ID, e.deps.Store.Dir()))
	}
	// Optional branding, mentioned once right after creation: GitHub's
	// manifest flow and REST API have no supported logo upload, so this
	// stays a concise manual pointer — no extra confirmation, no auto-open,
	// no new permission. The settings URL uses the REAL slug and the
	// confirmed owner (org Apps live under /organizations/<org>/...).
	e.deps.UI.Show(ctx, "Optional branding: GitHub has no logo-upload API, so upload the logo manually in the App settings: "+
		e.deps.GitHub.AppSettingsURL(a.OwnerType, a.OwnerLogin, creds.Slug)+
		" — verified logo file: "+brandLogoURL)
	return nil
}

func (e *Engine) stepDeploy(ctx context.Context, opts SetupOptions) error {
	// Refuse to deploy without GitHub App credentials. A nil creds here
	// means the vault backend was unavailable, entries are missing, or a
	// legacy file couldn't be migrated — deploying without credentials
	// would create a worker that can never authenticate to GitHub.
	// Recovery: uninstall (wipes local state and attempts vault cleanup),
	// manually remove old remote resources per the uninstall instructions,
	// then fresh setup. Hand-editing individual step statuses is NOT
	// sufficient: App-dependent steps (webhook, hook_url, install, secrets,
	// deploy, trigger, verify) would remain marked done from the old App.
	if e.creds == nil {
		return fmt.Errorf("deploy: refusing to proceed without GitHub App credentials — the credential vault backend may be unavailable or entries may be missing. To recover: (1) resolve the vault backend issue (unlock keychain, start Secret Service, or use --credentials-backend file); (2) run `mistral-review uninstall` to clean local state and vault entries; (3) manually remove old remote resources (GitHub App, Mistral webhook, deployment) per the uninstall instructions; (4) run `mistral-review setup` for a fresh installation. Do NOT hand-edit state.json step statuses — App-dependent steps would remain stale from the old App")
	}
	if e.creds.PEM == "" || e.creds.GitHubAppID == 0 {
		return fmt.Errorf("deploy: refusing to proceed with incomplete GitHub App credentials (missing PEM or App ID) — the stored credentials are corrupted or incomplete. To recover: (1) run `mistral-review uninstall` to clean local state and vault entries; (2) manually remove old remote resources per the uninstall instructions; (3) run `mistral-review setup` for a fresh installation. Do NOT hand-edit state.json step statuses — App-dependent steps would remain stale from the old App")
	}
	a := e.answers()
	if a.Organization == "" || a.Workspace == "" {
		return fmt.Errorf("deployment target is not configured")
	}
	// Revalidate the billed target immediately before the deploy: a renamed
	// or switched workspace must be re-confirmed explicitly (issue #11).
	if err := e.revalidateTarget(ctx, "deploy"); err != nil {
		return err
	}
	workDir := e.st.Resources.WorkDir
	if e.updateRun {
		if e.pendingRelease == nil {
			return fmt.Errorf("deploy: no staged release (run the release step first)")
		}
		workDir = e.pendingRelease.WorkDir
		// Reinject exclusively the persisted deployment block into the
		// clean, verified extraction, so the redeploy targets the SAME
		// deployment instead of creating a new one.
		if err := release.ReinjectDeploymentBlock(workDir, e.st.Resources.DeploymentBlock); err != nil {
			return fmt.Errorf("deploy: refusing to redeploy: %w", err)
		}
		e.deps.UI.Show(ctx, "The recorded deployment target block was reinjected into the clean extraction; the redeploy updates the same deployment.")
	}
	if workDir == "" {
		return fmt.Errorf("deploy: no release work directory available")
	}
	fromDisk := opts.FromDisk
	if fromDisk {
		e.deps.UI.Show(ctx, "Deploy mode: --from-disk (the extracted release has no git remote). This flag is EXPERIMENTAL in the Mistral CLI; if it fails, push the extracted release to your own repository and deploy from the pushed commit instead (see docs/provisioning.md).")
	}

	// Snapshot the deployments visible to the API key BEFORE deploying
	// (issue #13): same-name pre-existing resources become verified
	// candidates instead of being blindly redeployed onto, and the
	// before/after diff determines the created/updated origin automatically.
	pre := e.snapshotDeployments(ctx)
	firstDeploy := e.st.Resources.DeploymentName == ""

	// Update retries have a separate explicit reconciliation gate. The
	// update preflight asks it before any stage is reset; this fallback also
	// protects direct step callers. Setup retains its original duplicate-App
	// and first-deploy guards below.
	if e.updateRun && e.updateAmbiguous(StepDeploy) && !e.updateReconciled[StepDeploy] {
		if err := e.confirmUpdateReconciliation(ctx, StepDeploy, e.st.Resources.PendingReleaseVersion); err != nil {
			return err
		}
	}
	// Ambiguous previous attempt: reconcile against the live list instead
	// of blindly retrying a billable deploy (issue #11).
	if !e.updateRun && e.ambiguous(StepDeploy) && firstDeploy {
		if pre.ok {
			candidates := matchingDeployments(pre, expectedDeployNames(a, "", workDir))
			switch len(candidates) {
			case 0:
				e.deps.UI.Show(ctx, "A previous deploy attempt ended ambiguously, but no deployment matching this installation is visible in the confirmed workspace; the redeploy proceeds behind the normal confirmation below.")
			case 1:
				e.deps.UI.Show(ctx, "A previous deploy attempt ended ambiguously. Verified matching deployment in the confirmed workspace:"+describeCandidates(candidates))
				reuse, err := e.deps.UI.Confirm(ctx, "Reuse this existing deployment (skip the redeploy and record it as pre-existing)? Answer No to deploy again instead.")
				if err != nil {
					return err
				}
				if reuse {
					return e.recordReusedDeployment(ctx, candidates[0], pre.workspaceID)
				}
			default:
				e.deps.UI.Show(ctx, "A previous deploy attempt ended ambiguously, and several deployments match this installation in the confirmed workspace:"+describeCandidates(candidates))
				d, chosen, err := e.pickVerifiedCandidate(ctx, candidates)
				if err != nil {
					return err
				}
				if !chosen {
					return fmt.Errorf("deploy: stopped to avoid a duplicate deployment; reconcile the candidates in Mistral Studio > Deployments, then rerun")
				}
				return e.recordReusedDeployment(ctx, d, pre.workspaceID)
			}
		} else {
			// Degraded path (deployments API unreachable): keep the explicit
			// duplicate guard.
			ok, err := e.deps.UI.Confirm(ctx, "A previous deploy attempt ended ambiguously: a worker deployment may already exist in Studio > Deployments. Redeploying could create a SECOND deployment. Do you confirm that no worker deployment exists yet and that you want to deploy now?")
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("deploy: stopped to avoid a duplicate deployment; record the existing deployment name or remove it in Studio, then rerun")
			}
		}
	}
	if e.st.Resources.DeploymentName != "" {
		e.deps.UI.Show(ctx, fmt.Sprintf("Deployment %q already exists from a previous run.", e.st.Resources.DeploymentName))
	}

	// First deploy with a live snapshot: a same-name deployment that already
	// exists would be UPDATED by the deploy — surface it as a verified
	// candidate instead of overwriting it blindly (issue #13).
	if firstDeploy && pre.ok && e.st.Resources.DeploymentID == "" {
		candidates := matchingDeployments(pre, expectedDeployNames(a, "", workDir))
		if len(candidates) > 0 {
			e.deps.UI.Show(ctx, "A deployment matching this installation already exists in the confirmed workspace; deploying now would UPDATE it:"+describeCandidates(candidates))
			ok, err := e.deps.UI.Confirm(ctx, "Deploy onto the existing deployment shown above (it will be recorded as pre-existing and preserved at uninstall)? Answer No to stop without deploying.")
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("deploy: stopped to avoid overwriting an existing deployment; remove it in Mistral Studio or choose a different app name, then rerun")
			}
		}
	}

	// Deploy by stable IDs when they were confirmed, so a renamed workspace
	// cannot stale the target (issue #11); otherwise by the confirmed names.
	orgArg, wsArg := a.Organization, a.Workspace
	if e.st.OrganizationID != "" && e.st.WorkspaceID != "" {
		orgArg, wsArg = e.st.OrganizationID, e.st.WorkspaceID
		e.deps.UI.Show(ctx, fmt.Sprintf("Deploying by stable target IDs (organization id %s, workspace id %s) — display-name renames cannot stale this target.", orgArg, wsArg))
	}
	ok, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Deploy the worker to organization %q / workspace %q? The workspace will be billed.", orgArg, wsArg))
	if err != nil {
		return err
	}
	if !ok {
		return ErrDeploymentDeclined
	}
	// Carry the recorded active custom prompt overlays (cli issue #26) into
	// the verified extraction IMMEDIATELY before the deploy operation, after
	// consent. A revalidation failure aborts before any remote call; the
	// last confirmed active set and all drafts are preserved. Drafts are
	// never carried.
	if e.deps.PromptOverlays != nil {
		deployVersion := e.st.Resources.ReleaseVersion
		if e.updateRun && e.pendingRelease != nil {
			deployVersion = e.pendingRelease.Version
		}
		if err := e.deps.PromptOverlays.Carry(e.st, workDir, deployVersion); err != nil {
			return fmt.Errorf("deploy: refusing to deploy: %w — the last confirmed active set and all drafts are preserved; fix the overlay and rerun, or reset it with `mistral-review prompts reset <mode>`", err)
		}
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Running: mistral apps deploy --organization %s --workspace %s%s (this can take up to 15 minutes)...", orgArg, wsArg, map[bool]string{true: " --from-disk", false: ""}[fromDisk]))
	if err := e.markRemoteCall(StepDeploy); err != nil {
		return err
	}
	name, err := e.deps.Deploy(ctx, workDir, orgArg, wsArg, fromDisk, e.deps.Log)
	if err != nil {
		var depErr *DeployError
		if errors.As(err, &depErr) {
			return fmt.Errorf("deploy: %w — recovery: %s", err, depErr.Recovery())
		}
		return fmt.Errorf("deploy: %w", err)
	}

	// Discover the deployment identity automatically from the after-snapshot
	// (issue #13). When the API cooperates, the routine "paste the name" and
	// "created or pre-existing?" prompts are replaced by verified
	// reconciliation; when it does not, the identity is genuinely ambiguous
	// and the explicit fallback below asks.
	post := e.snapshotDeployments(ctx)
	ident := reconcileDeployedDeployment(pre, post, name, e.st.Resources.DeploymentName, e.st.Resources.DeploymentID)
	switch {
	case ident.ok:
		e.recordReconciledIdentity(ctx, ident, firstDeploy)
	case len(ident.ambiguous) > 0:
		e.deps.UI.Show(ctx, "The deploy succeeded but the deployment identity is ambiguous. Verified candidates in the confirmed workspace:"+describeCandidates(ident.ambiguous))
		d, chosen, pickErr := e.pickVerifiedCandidate(ctx, ident.ambiguous)
		if pickErr != nil {
			return pickErr
		}
		if !chosen {
			return fmt.Errorf("deploy: identity ambiguous and no verified candidate was chosen; stopping WITHOUT recording a guess — reconcile in Mistral Studio > Deployments, then rerun setup (the deploy itself succeeded; completed steps are preserved)")
		}
		e.st.Resources.DeploymentName = d.Name
		if d.ID != "" {
			e.st.Resources.DeploymentID = d.ID
		}
		// An adopted deployment is never recorded as created by the installer.
		e.st.Resources.DeploymentPreexisting = true
		e.deps.UI.Show(ctx, fmt.Sprintf("Recorded the chosen deployment %q (id %s) as pre-existing.", d.Name, d.ID))
	default:
		// Degraded path: the identity could not be verified automatically.
		// Never guess the deployment name: take it from the deploy output,
		// or ask the user for the real name from Studio.
		if name == "" {
			if !firstDeploy {
				// Redeploy: the recorded name remains the target.
				name = e.st.Resources.DeploymentName
			} else {
				answer, askErr := e.deps.UI.Ask(ctx, "The deploy output did not include a deployment name. Paste the real deployment name from Mistral Studio > Deployments (it is never guessed):", "")
				if askErr != nil {
					return askErr
				}
				name = strings.TrimSpace(answer)
				if name == "" {
					return fmt.Errorf("deploy: no deployment name available; refusing to guess one")
				}
			}
		} else if !firstDeploy && name != e.st.Resources.DeploymentName {
			e.deps.UI.Show(ctx, fmt.Sprintf("Warning: the deploy output reports name %q but the recorded deployment is %q; keeping the recorded name for further API calls — verify the target in Studio.", name, e.st.Resources.DeploymentName))
			name = e.st.Resources.DeploymentName
		}
		if firstDeploy {
			// A pre-existing deployment must never be recorded as created by
			// the installer: ask which case this deploy was (genuinely
			// ambiguous without the API).
			created, confirmErr := e.deps.UI.Confirm(ctx, fmt.Sprintf("Did this deploy CREATE a new deployment %q, or did it update one that already existed in Studio? (Yes = created new; No = pre-existing, preserved at uninstall.)", name))
			if confirmErr != nil {
				return confirmErr
			}
			e.st.Resources.DeploymentName = name
			e.st.Resources.DeploymentPreexisting = !created
		} else {
			// Redeploy: preserve the recorded name and origin flag.
			e.st.Resources.DeploymentName = name
		}
	}

	// Persist the complete real deployment block written by the deploy tool
	// into mistral.json — here in the state store, outside the work
	// directory that a future update replaces.
	block, blockErr := release.ReadDeploymentBlock(workDir)
	switch {
	case blockErr != nil:
		e.deps.UI.Show(ctx, "Warning: could not read back the deployment block from mistral.json: "+blockErr.Error())
	case len(block) == 0:
		e.deps.UI.Show(ctx, "Warning: the deploy did not write a deployment block into mistral.json. A future update will REFUSE to guess the target; note the deployment name and target manually.")
	case release.ValidateDeploymentBlock(block) != nil:
		e.deps.UI.Show(ctx, "Warning: the deployment block written by the deploy tool is incoherent; it was not persisted. A future update will refuse to guess the target.")
	default:
		e.st.Resources.DeploymentBlock = block
		// The block carries the authoritative stable IDs of where the worker
		// actually went; confirm them against the API key workspace and
		// record the confirmed workspace for the secrets step (issue #12).
		var ref release.DeploymentRef
		if err := json.Unmarshal(block, &ref); err == nil {
			if err := e.confirmPostDeployWorkspace(ctx, ref.WorkspaceID, ref.OrganizationID); err != nil {
				return err
			}
		}
	}
	// Commit the staged release as the active one — only now, after a
	// successful deploy. A failed update never changes the active state.
	if e.updateRun && e.pendingRelease != nil {
		e.st.Resources.ReleaseVersion = e.pendingRelease.Version
		e.st.Resources.ReleaseSHA256 = e.pendingRelease.SHA256
		e.st.Resources.ArchivePath = e.pendingRelease.ArchivePath
		e.st.Resources.WorkDir = e.pendingRelease.WorkDir
		e.pendingRelease = nil
	}
	// Record the new upstream base of the carried active prompt overlays
	// (cli issue #26). A bookkeeping failure here is non-fatal: the deploy
	// succeeded and the overlays remain active; the next apply or update
	// refreshes the record. The warning is shown, never silent.
	if e.deps.PromptOverlays != nil {
		if err := e.deps.PromptOverlays.Committed(e.st, workDir, e.st.Resources.ReleaseVersion); err != nil {
			e.deps.UI.Show(ctx, "Warning: the deploy succeeded but the prompt overlay base metadata could not be refreshed: "+err.Error()+" — the overlays remain active; the next apply or update refreshes the record.")
		}
	}
	if err := e.save(); err != nil {
		return err
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Worker deployed as %q.", e.st.Resources.DeploymentName))
	return nil
}

func (e *Engine) stepSecrets(ctx context.Context) error {
	// Recovery is deliberately part of this step, not preflight or deploy:
	// both of those steps may already be done and skipped on a legacy resume.
	// It performs read-only identity reconciliation, asks before adopting a
	// newly recovered target, and persists that target before any mutation.
	workspaceID, err := e.ensureAutomaticSecretTarget(ctx)
	if err != nil {
		return err
	}
	return e.provisionWorkspaceSecrets(ctx, workspaceID)
}

// verifyCompletedSecretsContinuation is a read-only guard for a secrets step
// that runStep skipped as done when this run started. Fresh verification is
// gated on unfinished downstream work: when every step after secrets is
// already done, the resume is a pure no-op with no downstream action left to
// guard, so it returns without any external call, whatever the persisted
// state. Any unfinished downstream step fails closed through the full
// verification below — there is no exception for empty or synthetic state.
func (e *Engine) verifyCompletedSecretsContinuation(ctx context.Context) error {
	rec := e.deps.Store.Step(e.st, StepSecrets)
	if rec.Status != state.StatusDone {
		return nil
	}
	if e.secretsDownstreamDone() {
		return nil
	}
	metadata, err := ReadWorkspaceSecretMetadata(e.st.Config)
	if err != nil {
		return fmt.Errorf("secrets: completed state cannot be reverified: %w; reconcile the metadata and rerun `mistral-review setup`", err)
	}
	if metadata.Binding == nil || !metadata.Binding.Verified || metadata.BindingIntent != nil {
		return fmt.Errorf("secrets: completed state has no unambiguous verified binding record; refusing webhook/trigger creation. Reconcile the bindings and metadata in Studio, then rerun `mistral-review setup`")
	}
	workspaceID := e.st.WorkspaceID
	if workspaceID == "" {
		return fmt.Errorf("secrets: completed state has no confirmed workspace ID; refusing webhook/trigger creation. Restore the confirmed target and rerun `mistral-review setup`")
	}
	desired, err := e.desiredWorkspaceSecretsInNamespace(workspaceID, metadata.Namespace)
	if err != nil {
		return fmt.Errorf("secrets: cannot reconstruct the required bindings for completed-state verification: %w", err)
	}
	required := make([]config.Binding, 0, len(desired))
	for _, item := range desired {
		required = append(required, item.binding)
	}
	depName := e.st.Resources.DeploymentName
	record := metadata.Binding
	if record.Deployment != depName || record.DeploymentID != e.st.Resources.DeploymentID ||
		record.WorkspaceID != workspaceID || record.Namespace != metadata.Namespace ||
		record.BindingsSHA256 != bindingsFingerprint(required) {
		return fmt.Errorf("secrets: the completed binding record does not match the current target or required references; refusing webhook/trigger creation. Reconcile the target and bindings, then rerun `mistral-review setup`")
	}

	dep, summary, err := e.readAutomaticSecretDeployment(ctx, workspaceID)
	if err != nil {
		return fmt.Errorf("secrets: setup cannot continue because the completed target could not be freshly reverified: %w; restore read access and rerun `mistral-review setup`", err)
	}
	if err := verifyAutomaticSecretContinuation(dep, summary, required); err != nil {
		return err
	}
	if !record.Manual {
		freshFP, fingerprintErr := bindingsSnapshotFingerprint(dep.Secrets)
		if fingerprintErr != nil {
			return fmt.Errorf("secrets: completed binding read-back is malformed: %w", fingerprintErr)
		}
		if freshFP != record.MergedSHA256 {
			return fmt.Errorf("secrets: the complete binding list changed after the verified record; refusing webhook/trigger creation until the secrets step is reconciled. Rerun `mistral-review setup` after restoring the recorded bindings or explicitly reconciling the change")
		}
	}
	return nil
}

// secretsDownstreamDone reports whether every step that runs after secrets is
// already done. A fully completed resume has no downstream action left that
// could rely on the skipped secrets step, so no fresh verification — and zero
// external calls — is needed.
func (e *Engine) secretsDownstreamDone() bool {
	for _, id := range secretsContinuationDownstreamSteps {
		rec, ok := e.st.Steps[id]
		if !ok || rec == nil || rec.Status != state.StatusDone {
			return false
		}
	}
	return true
}

func (e *Engine) manualSecretsInWorkspace(ctx context.Context, workspaceID, depName string, bindings []config.Binding, reason string) error {
	lines := []string{
		"Automatic binding was NOT attempted: " + reason + ".",
		"A replacing PATCH could erase unrelated bindings, so this step falls back to Mistral Studio:",
		"",
		"1. Open Mistral Studio > Deployments > " + depName + " and confirm this is the right deployment.",
		"2. Open its environment/secret bindings and compare them with the required list below.",
		"3. Add only the missing bindings manually; keep every existing binding untouched.",
		"",
		"Required bindings:",
	}
	for _, b := range bindings {
		lines = append(lines, fmt.Sprintf("- %s = %s", b.EnvVar, b.Reference()))
	}
	lines = append(lines, "", "Confirm only after verifying the target deployment name in Studio. The CLI will then re-read the target, required references and worker registration; Enter alone is not verification.")
	if err := e.manualWithReopen(ctx, ManualStep{
		Title:        "Bind the workspace secrets manually in Mistral Studio",
		Instructions: lines,
		ConfirmLabel: "I verified the deployment target and bound the missing secrets manually in Studio",
	}); err != nil {
		return err
	}

	if strings.TrimSpace(workspaceID) == "" || workspaceID != e.st.WorkspaceID {
		return fmt.Errorf("secrets: manual binding confirmation for %q cannot be verified without the confirmed workspace ID; restore the confirmed target and rerun `mistral-review setup`", depName)
	}
	if depName != e.st.Resources.DeploymentName {
		return fmt.Errorf("secrets: manual binding confirmation target %q does not match the recorded deployment %q; refusing to continue", depName, e.st.Resources.DeploymentName)
	}
	metadata, err := ReadWorkspaceSecretMetadata(e.st.Config)
	if err != nil {
		return err
	}
	if metadata.Namespace == "" {
		return fmt.Errorf("secrets: manual binding confirmation for %q has no per-install namespace; refusing to claim or adopt bindings", depName)
	}
	if metadata.Binding != nil && !metadata.Binding.Verified {
		return fmt.Errorf("secrets: the existing binding record for %q is unverified; reconcile it explicitly before continuing", depName)
	}
	if metadata.BindingIntent != nil && metadata.BindingIntent.Status != SecretIntentRejected {
		return fmt.Errorf("secrets: an ambiguous binding intent exists for %q; reconcile it explicitly before using manual confirmation", depName)
	}

	// This read happens AFTER the manual callback. It revalidates stable
	// identity and activity through the list, then reads the complete detail
	// binding resource. No value or PEM is requested or copied through the UI.
	freshDep, freshTarget, freshErr := e.readAutomaticSecretDeployment(ctx, workspaceID)
	if freshErr != nil {
		return fmt.Errorf("secrets: manual binding confirmation for %q could not be verified: %w; restore read access or reconcile the target in Studio, then rerun `mistral-review setup`", depName, freshErr)
	}
	if err := verifyAutomaticSecretBindings(freshDep, bindings); err != nil {
		return err
	}

	if metadata.Binding == nil {
		mergedFP, fingerprintErr := bindingsSnapshotFingerprint(freshDep.Secrets)
		if fingerprintErr != nil {
			return fmt.Errorf("secrets: manual binding read-back for %q is malformed: %w", depName, fingerprintErr)
		}
		record := WorkspaceSecretBindingRecord{
			Deployment:     depName,
			DeploymentID:   e.st.Resources.DeploymentID,
			WorkspaceID:    workspaceID,
			Namespace:      metadata.Namespace,
			BindingsSHA256: bindingsFingerprint(bindings),
			MergedSHA256:   mergedFP,
			EnvVars:        envVarNames(bindings),
			At:             e.deps.Now(),
			Verified:       true,
			Manual:         true,
			Note:           "required references verified by fresh read-back after manual Studio confirmation; manual origin, no ownership claimed",
		}
		// This record remembers verification only, including when the worker
		// is still pending, so resume does not repeat value writes or mistake
		// the manual references for silent adoption. It authorizes no PATCH.
		if err := e.saveSecretBindingRecord(record); err != nil {
			return fmt.Errorf("secrets: manual bindings on %q were read back but their verification could not be persisted: %w; no ownership was claimed and explicit reconciliation is required before retry", depName, err)
		}
	}
	if err := verifyAutomaticSecretWorkerContinuation(freshDep, freshTarget); err != nil {
		return err
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Manual binding confirmation for deployment %q was verified by a fresh read-back; the worker is active and registered. No new ownership was claimed.", depName))
	return nil
}

func (e *Engine) stepWebhook(ctx context.Context) error {
	if e.st.Resources.WebhookID != "" {
		e.deps.UI.Show(ctx, fmt.Sprintf("Webhook %q already created (id %s) — skipping creation.", e.st.Resources.WebhookURL, e.st.Resources.WebhookID))
		return nil
	}
	if e.creds == nil || e.creds.WebhookSecret == "" {
		return fmt.Errorf("no GitHub App credentials available for the webhook secret")
	}
	// Duplicate guard on retry after an ambiguous attempt (failed, or
	// interrupted/crashed after the creation POST may have succeeded).
	ambiguousAttempt := e.ambiguous(StepWebhook)
	if ambiguousAttempt {
		existing, err := e.deps.UI.Ask(ctx, "A previous webhook creation attempt ended ambiguously. If Studio > Webhooks already shows a webhook with this name, paste its ID here to reuse it; leave empty to create a new one.", "")
		if err != nil {
			return err
		}
		if id := strings.TrimSpace(existing); id != "" {
			webhookURL, err := e.deps.UI.Ask(ctx, "Paste the URL of that existing webhook (Studio > Webhooks); the hook_url step needs it", "")
			if err != nil {
				return err
			}
			e.st.Resources.WebhookID = id
			e.st.Resources.WebhookURL = strings.TrimSpace(webhookURL)
			e.st.Resources.WebhookPreexisting = true
			if err := e.save(); err != nil {
				return err
			}
			e.deps.UI.Show(ctx, "Reusing the existing webhook id "+id+". Verify its URL and secret in Studio: the secret must match the GitHub App webhook secret.")
			return nil
		}
	}
	a := e.answers()
	creationPrompt := fmt.Sprintf("Create the Mistral webhook %q with the GitHub-generated signing secret? The secret is sent directly to the Mistral API over HTTPS and is never displayed.", a.WebhookName)
	confirmCreation := e.confirmRoutine
	if ambiguousAttempt {
		// A blank ID does not prove that the previous POST failed. Keep the
		// creation gate at the safe default-No Confirm instead of allowing
		// Enter on ConfirmRoutine to authorize a duplicate POST.
		creationPrompt = "No existing webhook ID was supplied after an ambiguous creation attempt; creating a new webhook may duplicate the remote resource. Reconcile Studio > Webhooks first. " + creationPrompt
		confirmCreation = e.deps.UI.Confirm
	}
	ok, err := confirmCreation(ctx, creationPrompt)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("webhook creation refused by user")
	}
	if err := e.markRemoteCall(StepWebhook); err != nil {
		return err
	}
	wh, err := e.deps.Mistral.CreateWebhook(ctx, a.WebhookName, e.creds.WebhookSecret)
	if err != nil {
		return err
	}
	e.st.Resources.WebhookID = wh.ID
	e.st.Resources.WebhookURL = wh.URL
	e.st.Resources.WebhookPreexisting = false
	if err := e.save(); err != nil {
		return err
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Mistral webhook created: id %s, url %s", wh.ID, wh.URL))
	if wh.URL == "" {
		e.deps.UI.Show(ctx, "Warning: the creation response did not include a URL (unverified response schema). Copy the webhook URL from Studio > Webhooks; the next step needs it.")
		raw, askErr := e.deps.UI.Ask(ctx, "Paste the Mistral webhook URL from Studio > Webhooks", "")
		if askErr != nil {
			return askErr
		}
		e.st.Resources.WebhookURL = strings.TrimSpace(raw)
		if err := e.save(); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) stepTrigger(ctx context.Context) error {
	if e.st.Resources.TriggerID != "" {
		e.deps.UI.Show(ctx, fmt.Sprintf("Trigger already created (id %s) — skipping creation.", e.st.Resources.TriggerID))
		return nil
	}
	if e.st.Resources.WebhookID == "" {
		return fmt.Errorf("no webhook id available; run the webhook step first")
	}
	ambiguousAttempt := e.ambiguous(StepTrigger)
	if ambiguousAttempt {
		existing, err := e.deps.UI.Ask(ctx, "A previous trigger creation attempt ended ambiguously. If Studio > Triggers already shows this trigger, paste its ID here to reuse it; leave empty to create a new one.", "")
		if err != nil {
			return err
		}
		if id := strings.TrimSpace(existing); id != "" {
			e.st.Resources.TriggerID = id
			e.st.Resources.TriggerPreexisting = true
			if err := e.save(); err != nil {
				return err
			}
			return nil
		}
	}
	a := e.answers()
	creationPrompt := fmt.Sprintf("Create the trigger %q targeting workflow %q (not the deployment name) from webhook %s?", a.TriggerTitle, a.WorkflowName, e.st.Resources.WebhookID)
	confirmCreation := e.confirmRoutine
	if ambiguousAttempt {
		// As with webhooks, a blank reuse ID is not proof that the previous
		// POST failed. Enter must not turn that uncertainty into a duplicate
		// trigger creation.
		creationPrompt = "No existing trigger ID was supplied after an ambiguous creation attempt; creating a new trigger may duplicate the remote resource. Reconcile Studio > Triggers first. " + creationPrompt
		confirmCreation = e.deps.UI.Confirm
	}
	ok, err := confirmCreation(ctx, creationPrompt)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("trigger creation refused by user")
	}
	if err := e.markRemoteCall(StepTrigger); err != nil {
		return err
	}
	tr, err := e.deps.Mistral.CreateTrigger(ctx, a.TriggerTitle, e.st.Resources.WebhookID, a.WorkflowName)
	if err != nil {
		return err
	}
	e.st.Resources.TriggerID = tr.ID
	e.st.Resources.TriggerPreexisting = false
	if err := e.save(); err != nil {
		return err
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Trigger created: id %s. Event filtering stays in the worker activity (allowlists, anti-loop); no Mistral-side filters were added.", tr.ID))
	return nil
}

func (e *Engine) stepHookURL(ctx context.Context) error {
	if e.st.Resources.WebhookURL == "" {
		return fmt.Errorf("no Mistral webhook URL available")
	}
	if e.creds == nil {
		return fmt.Errorf("no GitHub App credentials available")
	}
	jwt, err := github.SignAppJWT([]byte(e.creds.PEM), e.creds.GitHubAppID, e.deps.Now())
	if err != nil {
		return err
	}
	if previous, ok := e.prev[StepHookURL]; ok && (previous.remoteCalled || previous.status == state.StatusInProgress) {
		// An in_progress record is also fail-closed: a crash can happen after
		// MarkStep cleared the old marker but before reconciliation restored it.
		return e.reconcileAmbiguousHookURL(ctx, jwt)
	}
	ok, err := e.confirmRoutine(ctx, fmt.Sprintf("Point the GitHub App webhook to %s (content type json, same signing secret) via PATCH /app/hook/config with the App JWT?", e.st.Resources.WebhookURL))
	if err != nil {
		return err
	}
	if !ok {
		return e.manualHookURL(ctx, "Webhook URL update refused; falling back to the manual path.")
	}
	return e.updateHookURL(ctx, jwt)
}

// reconcileAmbiguousHookURL resolves a previous PATCH whose outcome may have
// reached GitHub. The read-back is read-only and the confirmation uses the
// safe default-No Confirm gate: Enter never authorizes a replay. A matching
// read-back can be recorded without a PATCH; otherwise the explicit confirmation
// authorizes exactly one fresh PATCH.
func (e *Engine) reconcileAmbiguousHookURL(ctx context.Context, jwt string) error {
	// MarkStep cleared the current attempt's marker before this function.
	// Restore it before any possible refusal or read-back error so a later
	// resume cannot forget that the earlier PATCH was ambiguous.
	if err := e.markRemoteCall(StepHookURL); err != nil {
		return err
	}
	current, err := e.deps.GitHub.GetHookConfig(ctx, jwt)
	if err != nil {
		return fmt.Errorf("hook_url: previous PATCH outcome is ambiguous and its current configuration could not be read back; no retry was sent. Restore read access and reconcile the GitHub App webhook settings before rerunning")
	}
	matches := current.URL == e.st.Resources.WebhookURL &&
		current.ContentType == "json" &&
		(current.InsecureSSL == "" || current.InsecureSSL == "0")
	stateDescription := "the read-back DIFFERS from the desired URL, content type or SSL setting; one fresh PATCH will be required"
	if matches {
		stateDescription = "the read-back matches the desired URL, JSON content type and SSL setting; no new PATCH is needed"
	}
	ok, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Reconciliation required for the GitHub App webhook URL. A previous PATCH ended ambiguously. %s. Verify the URL, JSON content type and signing secret in GitHub App settings. Confirm only after reconciling and authorizing either recording the matching read-back or ONE fresh PATCH; Enter refuses and sends no PATCH.", stateDescription))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("hook_url: reconciliation refused; no PATCH was sent")
	}
	if matches {
		e.deps.UI.Show(ctx, "GitHub App webhook configuration reconciled by read-back and explicit confirmation; no PATCH was replayed.")
		return nil
	}
	return e.updateHookURL(ctx, jwt)
}

// updateHookURL performs the marked PATCH. A DNS error is provably pre-send,
// so its remote-call marker is cleared before the existing failed-state save;
// this preserves the safe DNS resume without weakening the ambiguous-write
// guard for every other transport error.
func (e *Engine) updateHookURL(ctx context.Context, jwt string) error {
	if err := e.markRemoteCall(StepHookURL); err != nil {
		return err
	}
	err := e.deps.GitHub.UpdateHookConfig(ctx, jwt, github.HookConfig{
		URL:         e.st.Resources.WebhookURL,
		ContentType: "json",
		Secret:      e.creds.WebhookSecret,
		InsecureSSL: "0",
	})
	if err != nil {
		if netutil.IsDNSError(err) {
			rec := e.deps.Store.Step(e.st, StepHookURL)
			rec.RemoteCalled = false
			if saveErr := e.deps.Store.Save(e.st); saveErr != nil {
				return fmt.Errorf("hook_url: pre-send DNS failure could not be recorded safely: %w; reconcile before retrying", saveErr)
			}
			// Stop with the concise network error instead of blaming the API
			// key or demanding a manual URL confirmation. The next run can
			// retry because no byte reached GitHub.
			return err
		}
		e.deps.UI.Show(ctx, "API update failed: "+e.redact(err.Error()))
		return e.manualHookURL(ctx, "Falling back to the manual path.")
	}
	e.deps.UI.Show(ctx, "GitHub App webhook now points to the Mistral webhook URL.")
	return nil
}

func (e *Engine) manualHookURL(ctx context.Context, reason string) error {
	e.deps.UI.Show(ctx, reason)
	a := e.answers()
	return e.manualWithReopen(ctx, ManualStep{
		Title: "Update the GitHub App webhook URL manually",
		Instructions: []string{
			"Open the GitHub App settings page linked below.",
			"Set the webhook URL to the Mistral webhook URL shown in the setup summary.",
			"Keep the content type JSON and exactly the same secret.",
			"Warning: if this App previously sent its only webhook to another worker, that worker stops receiving events when the URL changes.",
		},
		Links:        []Link{{Label: "Open GitHub App settings", URL: e.deps.GitHub.AppSettingsURL(a.OwnerType, a.OwnerLogin, e.st.Resources.GitHubAppSlug)}},
		ConfirmLabel: "I updated the webhook URL in the GitHub App settings",
	})
}

func (e *Engine) stepInstall(ctx context.Context) error {
	if e.st.Resources.InstallationID != 0 {
		e.deps.UI.Show(ctx, fmt.Sprintf("App installation already recorded (id %d).", e.st.Resources.InstallationID))
		return nil
	}
	slug := e.st.Resources.GitHubAppSlug
	installURL := e.deps.GitHub.InstallURL(slug)
	// Open the installation page BEFORE waiting for the user, exactly once:
	// the historic order opened it only after the confirmation, when the
	// user had already finished installing. --no-browser registers no
	// opener, so Open is a no-op and the copyable link below remains the
	// way in; the terminal prompt also offers "o" + Enter to reopen.
	e.openBrowser(installURL)
	err := e.manualWithReopen(ctx, ManualStep{
		Title: "Install the GitHub App on your repositories",
		Instructions: []string{
			"Open the installation page with the link below — the installer also tried to open it in your browser.",
			"Choose the account and select ONLY the repositories you want to review.",
			"Confirm the installation in the browser — this cannot be automated.",
			"The installer then verifies the installation via GET /app/installations with the App JWT; a query-string installation_id is never trusted as proof.",
		},
		Links:        []Link{{Label: "Install the GitHub App", URL: installURL}},
		ConfirmLabel: "I installed the App on the selected repositories",
	})
	if err != nil {
		return err
	}
	jwt, err := github.SignAppJWT([]byte(e.creds.PEM), e.creds.GitHubAppID, e.deps.Now())
	if err != nil {
		return err
	}
	installations, err := e.deps.GitHub.ListInstallations(ctx, jwt)
	if err != nil {
		e.deps.UI.Show(ctx, "Could not list installations automatically: "+e.redact(err.Error()))
		return e.manualWithReopen(ctx, ManualStep{
			Title:        "Verify the installation manually",
			Instructions: []string{"Open GitHub > Settings > Applications > GitHub Apps and confirm the App is installed on the selected repositories."},
			Links:        []Link{{Label: "Open GitHub installations", URL: e.deps.GitHub.InstallationsURL()}},
			ConfirmLabel: "I verified the installation in GitHub",
		})
	}
	owner := e.answers().OwnerLogin
	for _, inst := range installations {
		if strings.EqualFold(inst.Account.Login, owner) {
			e.st.Resources.InstallationID = inst.ID
			if err := e.save(); err != nil {
				return err
			}
			e.deps.UI.Show(ctx, fmt.Sprintf("Installation verified: id %d on account %s (%s).", inst.ID, inst.Account.Login, inst.RepositorySelection))
			return nil
		}
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("No installation found for account %q yet. It can take a moment to propagate.", owner))
	ok, err := e.deps.UI.Confirm(ctx, "Do you confirm the installation is visible in GitHub (Settings > Applications)?")
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("installation not confirmed; rerun setup to retry this step")
	}
	return nil
}

func (e *Engine) stepVerify(ctx context.Context) error {
	slug := e.st.Resources.GitHubAppSlug
	keyword := e.st.Resources.TriggerKeyword
	if keyword == "" && slug != "" {
		keyword = config.TriggerKeyword(slug)
	}
	var b strings.Builder
	// writef appends a formatted line to the summary. A strings.Builder write
	// never fails, so the error return is discarded explicitly here, once,
	// instead of at every call site.
	writef := func(format string, args ...any) {
		_, _ = fmt.Fprintf(&b, format, args...)
	}
	b.WriteString("Setup summary\n")
	b.WriteString("=============\n")
	for _, id := range SetupSteps {
		rec := e.deps.Store.Step(e.st, id)
		writef("- %s: %s\n", id, rec.Status)
	}
	b.WriteString("\nLinks\n")
	a := e.answers()
	writef("- GitHub App settings: %s\n", e.deps.GitHub.AppSettingsURL(a.OwnerType, a.OwnerLogin, slug))
	writef("- GitHub App installation: %s\n", e.deps.GitHub.InstallURL(slug))
	b.WriteString("- Mistral Studio: open the Webhooks, Triggers, Secrets Manager and deployment pages of your workspace (section names, not deep links).\n")
	writef("- Worker release: mistral-review/workflow %s (SHA256 %s)\n", e.st.Resources.ReleaseVersion, e.st.Resources.ReleaseSHA256)
	b.WriteString("\nMentions\n")
	writef("- Normal review: comment `%s review` on a pull request.\n", keyword)
	writef("- Security review: comment `%s security` on a pull request.\n", keyword)
	writef("- Bot login: %s\n", e.st.Resources.BotLogin)
	e.deps.UI.Show(ctx, b.String())

	// Baseline BEFORE the user triggers anything: only events that appear
	// AFTER this point can count as evidence of a first review. An old
	// event — or one that cannot be tied to this test — proves nothing.
	baselineIDs := map[string]bool{}
	baselineCount := 0
	baselineOK := false
	if e.st.Resources.TriggerID != "" {
		if events, err := e.deps.Mistral.TriggerEvents(ctx, e.st.Resources.TriggerID); err == nil {
			baselineOK = true
			baselineCount = len(events)
			for _, ev := range events {
				if ev.ID != "" {
					baselineIDs[ev.ID] = true
				}
			}
		}
	}
	tested, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Test a first review now? Comment `%s review` on a test pull request, then confirm here. The installer will read the trigger event history (GET /v1/triggers/<id>/events) and only count events that appear AFTER this test started.", keyword))
	if err != nil {
		return err
	}
	if !tested {
		e.st.Resources.FirstReviewTested = false
		e.st.Resources.FirstReviewDetail = "not tested"
		if err := e.save(); err != nil {
			return err
		}
		e.deps.UI.Show(ctx, "First review NOT tested. Do not consider the chain proven until a mention produces a review comment. The machine can be turned off once the test passes: the worker runs on Mistral.")
		return nil
	}
	if e.st.Resources.TriggerID == "" {
		return fmt.Errorf("no trigger id available to check events")
	}
	prURL, err := e.deps.UI.Ask(ctx, "URL of the test pull request where you commented", "")
	if err != nil {
		return err
	}
	e.deps.UI.Show(ctx, "Waiting for a NEW delivery to appear in the trigger event history (pre-existing events do not count)...")
	// isNew reports whether an event postdates the baseline.
	isNew := func(ev mistralapi.TriggerEvent, index int) bool {
		if ev.ID != "" {
			return !baselineIDs[ev.ID]
		}
		// No usable ID: fall back to the append-only history position.
		return index >= baselineCount
	}
	var newEvents []mistralapi.TriggerEvent
	for i := 0; i < 6; i++ {
		events, err := e.deps.Mistral.TriggerEvents(ctx, e.st.Resources.TriggerID)
		if err != nil {
			e.deps.UI.Show(ctx, "Could not read trigger events: "+e.redact(err.Error()))
			break
		}
		newEvents = newEvents[:0]
		for idx, ev := range events {
			if isNew(ev, idx) {
				newEvents = append(newEvents, ev)
			}
		}
		if len(newEvents) > 0 {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(e.pollInterval):
		}
	}
	switch {
	case !baselineOK:
		// Without a baseline, an observed event cannot be distinguished
		// from an old one: never declare the review tested.
		e.st.Resources.FirstReviewTested = false
		e.st.Resources.FirstReviewDetail = "no baseline: the event history could not be read before the test; old events cannot be excluded — verify the review manually on the pull request"
	case len(newEvents) == 0:
		e.st.Resources.FirstReviewTested = false
		e.st.Resources.FirstReviewDetail = "no NEW trigger event since the test started (pre-existing events do not count)"
	default:
		last := newEvents[len(newEvents)-1]
		e.st.Resources.FirstReviewTested = true
		// The event cannot be tied to the pull request URL (unverified
		// schema): say so instead of claiming the review happened there.
		e.st.Resources.FirstReviewDetail = fmt.Sprintf("%d new trigger event(s) since the test started; latest status: %s (%s). This does NOT prove a review comment appeared on %s — check the pull request.", len(newEvents), last.Status, last.CreatedAt, prURL)
	}
	if err := e.save(); err != nil {
		return err
	}
	if !e.st.Resources.FirstReviewTested {
		e.deps.UI.Show(ctx, fmt.Sprintf("First review NOT proven: %s. Check Studio > Triggers > event history and the worker logs (mistral apps logs worker). The setup is NOT proven end-to-end.", e.st.Resources.FirstReviewDetail))
	} else {
		e.deps.UI.Show(ctx, "Trigger event history: "+e.st.Resources.FirstReviewDetail)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// answers returns the persisted configuration answers, decoded once from
// state and cached so mutations made by steps are preserved until saveConfig.
func (e *Engine) answers() *config.Answers {
	if e.answersCache != nil {
		return e.answersCache
	}
	a := config.DefaultAnswers()
	raw, ok := e.st.Config["answers"]
	if ok {
		if data, err := json.Marshal(raw); err == nil {
			var decoded config.Answers
			if err := json.Unmarshal(data, &decoded); err == nil {
				a = decoded
			}
		}
	}
	e.answersCache = &a
	return e.answersCache
}

func (e *Engine) saveConfig() error {
	e.st.Config["answers"] = e.answers()
	return e.save()
}

func randomState() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("provision: generate state: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// mergeBindings overlays the required bindings on the existing raw list,
// preserving unrelated existing bindings byte-faithfully (unknown fields
// included). Required bindings win on conflict.
func mergeBindings(existing []json.RawMessage, required []config.Binding) []json.RawMessage {
	merged := map[string]json.RawMessage{}
	order := []string{}
	for i, b := range existing {
		key := mistralapi.BindingEnvVar(b)
		if key == "" {
			// Defensive: GetDeployment validated the list, so this should
			// not happen. Keep the entry untouched rather than dropping it.
			key = fmt.Sprintf("\x00unparsed-%d", i)
		}
		if _, seen := merged[key]; !seen {
			order = append(order, key)
		}
		merged[key] = b
	}
	for _, b := range required {
		if _, seen := merged[b.EnvVar]; !seen {
			order = append(order, b.EnvVar)
		}
		merged[b.EnvVar] = mistralapi.NewBinding(b.EnvVar, b.Reference())
	}
	out := make([]json.RawMessage, 0, len(order))
	for _, name := range order {
		out = append(out, merged[name])
	}
	return out
}

// IsInterrupt reports whether err wraps a context cancellation.
func IsInterrupt(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

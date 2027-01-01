// Package cli wires the commands: setup, update, doctor, uninstall, version.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/mistral-review/cli/internal/doctor"
	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/prompts"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/terminalui"
	"github.com/mistral-review/cli/internal/uninstall"
	"github.com/mistral-review/cli/internal/vault"
	"github.com/mistral-review/cli/internal/webui"
)

// Version is the CLI version, overridable at build time via -ldflags.
var Version = "dev"

// Test seams: package-level factories overridable by tests. Production uses
// the real implementations.
var (
	newRunner       = func() preflight.Runner { return preflight.ExecRunner{} }
	deployFunc      = provision.ExecDeploy
	openBrowserFunc = provision.OpenBrowser
	stdinIsTerminal = terminalui.StdinIsTerminal
	newAssistant    = func() (*webui.Server, error) { return webui.New() }
	// newWorkerDiscoverer is separate from the GitHub App client: release
	// discovery is unauthenticated and uses the same injectable API base in
	// production and in fake-service tests.
	newWorkerDiscoverer = func(apiBase string) release.Discoverer {
		d := release.NewDiscoverer()
		d.APIBase = apiBase
		return d
	}
)

const usage = `mistral-review — local installer for the Mistral Review worker

Usage:
  mistral-review setup     [flags]   guided provisioning (local web assistant)
  mistral-review update    [flags]   fetch a new worker release and redeploy
  mistral-review self-update [--version X.Y.Z|X.Y.Z-suffix]  update the local CLI binary without reading worker state or credentials
  mistral-review doctor    [flags]   read-only diagnostics
  mistral-review uninstall [flags]   inventory + guided removal
  mistral-review prompts   <subcommand> [flags]  customized worker prompt lifecycle (show/init/validate/diff/apply/reset)
  mistral-review version [--worker]  print the CLI version; --worker also shows the recorded worker version

Common flags:
  --home DIR                 state directory (default $MISTRAL_REVIEW_HOME or ~/.mistral-review)
  --release-base-url URL     worker release download base (default github.com/mistral-review/workflow)
  --github-api-url URL       GitHub API base (default https://api.github.com)
  --mistral-api-url URL      Mistral API base (default https://api.mistral.ai)
  --theme auto|light|dark   terminal color theme (default auto: detect the terminal
                             background; primary text always uses the native terminal
                             foreground, accents stay readable on light and dark)

Environment:
  MISTRAL_API_KEY            temporary provisioning key for the Mistral management API calls
                             (webhook, trigger, secret bindings). Never stored, never displayed.
                             If absent, setup/update ask once on the local terminal with hidden
                             input — before the web or terminal UI starts, never in a browser
                             form. Automation: provide it via the environment.
  MISTRAL_REVIEW_HOME        state directory override
  NO_COLOR                   disable colored output (also CLICOLOR=0)
  MISTRAL_REVIEW_ACCESSIBLE  set to 1 for line-based, screen-reader-friendly prompts on a TTY
  TERM=dumb                  force plain line-based output

setup flags:
  --release-version VERSION  worker release to install (default: the recorded version, or 0.1.0 on a fresh install; strict X.Y.Z or an exact prerelease X.Y.Z-suffix, validated against the official release metadata)
  --from-disk                deploy the extracted archive with ` + "`mistral apps deploy --from-disk`" + ` (experimental; default true)
  --ui web|terminal          interaction surface (default web):
                               web      guided wizard in the browser (loopback assistant, 127.0.0.1 only)
                               terminal prompts here; the browser is used only for GitHub/Studio
                                        steps, which print copyable URLs
                             The loopback assistant always runs for the GitHub manifest callback.
  --no-browser               do not auto-open URLs; browser-only steps print copyable links
  --verbose                  show full narration, key help and raw engine diagnostics on stderr

update flags:
  --release-version VERSION  target worker release, X.Y.Z or an exact prerelease X.Y.Z-suffix (default: discover the latest compatible stable release)
  --allow-downgrade          allow an explicitly pinned older worker release (never implicit)
  --ui web|terminal          interaction surface (default terminal)
  --no-browser               do not auto-open URLs; browser-only steps print copyable links
  --verbose                  show full narration, key help and raw engine diagnostics on stderr

version flags:
  --home DIR                 state directory used by --worker
  --worker                   also print the recorded worker version and any interrupted target;
                             the actual remote deployment version remains unverified

Notes:
  - Non-terminal stdin/stdout (pipes, CI, files) always gets plain output without ANSI sequences.
  - Over SSH, use --ui terminal --no-browser (copyable URLs) or forward the loopback port for --ui web.
  - Ctrl-C cancels the current prompt; the run stays resumable — rerun the same command.
  - In web mode the loopback assistant stays available briefly after the run ends ONLY when a
    browser actually loaded the assistant page, so the final outcome stays visible; runs no
    browser connected to (automation, terminal mode) exit immediately.

uninstall flags:
  --yes                      skip the typed confirmation
  --keep-local               keep the local state directory
`

// reportedError marks an error whose concise outcome and resume command were
// already printed by runSetup/runUpdate. Run must not print it a second time.
type reportedError struct{ err error }

func (e *reportedError) Error() string         { return e.err.Error() }
func (e *reportedError) Unwrap() error         { return e.err }
func (e *reportedError) AlreadyReported() bool { return true }

type alreadyReported interface{ AlreadyReported() bool }

// Run executes the CLI and returns the process exit code.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch args[0] {
	case "setup":
		err = runSetup(ctx, args[1:], stdin, stdout, stderr)
	case "update":
		err = runUpdate(ctx, args[1:], stdin, stdout, stderr)
	case "self-update":
		err = runSelfUpdate(ctx, args[1:], stdout, stderr)
	case "doctor":
		err = runDoctor(ctx, args[1:], stdout, stderr)
	case "uninstall":
		err = runUninstall(ctx, args[1:], stdin, stdout, stderr)
	case "prompts":
		err = runPrompts(ctx, args[1:], stdin, stdout, stderr)
	case "version", "--version", "-v":
		err = runVersion(args[1:], stdout, stderr)
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", args[0])
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		var reported alreadyReported
		if errors.As(err, &reported) && reported.AlreadyReported() {
			return 1
		}
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

// runVersion preserves the original machine-readable default output exactly.
// Worker information is opt-in because installers and release checks parse the
// default line; it is read from local state only and never claims to verify the
// remote deployment version.
func runVersion(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home := fs.String("home", os.Getenv("MISTRAL_REVIEW_HOME"), "state directory used by --worker")
	worker := fs.Bool("worker", false, "also show the recorded worker version")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("version: unexpected argument %q", fs.Arg(0))
	}
	fmt.Fprintf(stdout, "mistral-review %s\n", Version)
	if !*worker {
		return nil
	}
	dir := *home
	if dir == "" {
		var err error
		dir, err = state.DefaultDir()
		if err != nil {
			return err
		}
	}
	st, err := state.NewStore(dir).Load()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stdout, "worker: no recorded version (local state only; remote version unverified)")
			return nil
		}
		return fmt.Errorf("version: cannot load worker state: %w", err)
	}
	if st.Resources.ReleaseVersion == "" {
		fmt.Fprintln(stdout, "worker: no recorded version (local state only; remote version unverified)")
	} else {
		fmt.Fprintf(stdout, "worker: %s (recorded locally; actual remote deployment version unverified)\n", displayVersion(st.Resources.ReleaseVersion))
	}
	if st.Resources.PendingReleaseVersion != "" {
		fmt.Fprintf(stdout, "worker update: interrupted target %s; resume with `%s`\n", displayVersion(st.Resources.PendingReleaseVersion), workerUpdateResumeCommand(st.Resources.PendingReleaseVersion))
	}
	return nil
}

// commonFlags holds the flags shared by every command.
type commonFlags struct {
	home               string
	releaseBaseURL     string
	githubAPIURL       string
	mistralAPIURL      string
	credentialsBackend string
	adoptStateDir      bool
}

func addCommonFlags(fs *flag.FlagSet) *commonFlags {
	c := &commonFlags{}
	fs.StringVar(&c.home, "home", os.Getenv("MISTRAL_REVIEW_HOME"), "state directory")
	fs.StringVar(&c.releaseBaseURL, "release-base-url", envOr("MISTRAL_REVIEW_RELEASE_BASE_URL", release.DefaultBaseURL), "worker release download base URL")
	fs.StringVar(&c.githubAPIURL, "github-api-url", envOr("MISTRAL_REVIEW_GITHUB_API_URL", github.DefaultAPIBase), "GitHub API base URL")
	fs.StringVar(&c.mistralAPIURL, "mistral-api-url", envOr("MISTRAL_REVIEW_MISTRAL_API_URL", mistralapi.DefaultBaseURL), "Mistral API base URL")
	fs.StringVar(&c.credentialsBackend, "credentials-backend", envOr("MISTRAL_REVIEW_CREDENTIALS_BACKEND", "auto"), "credential storage backend: auto (prefer native OS vault; FAILS with guidance when unavailable — never silent plaintext) or file (explicit restricted-file opt-in for headless/CI)")
	fs.BoolVar(&c.adoptStateDir, "adopt-state-dir", false, "explicitly adopt the current state directory after a legitimate move (updates recorded path only; never touches vault entries)")
	return c
}

// addThemeFlag registers the --theme flag on commands that render a terminal
// UI.
func addThemeFlag(fs *flag.FlagSet) *string {
	return fs.String("theme", "auto", "terminal color theme: auto, light or dark")
}

func (c *commonFlags) store() (*state.Store, error) {
	dir := c.home
	if dir == "" {
		var err error
		dir, err = state.DefaultDir()
		if err != nil {
			return nil, err
		}
	}
	return state.NewStore(dir), nil
}

// newVaultBackend is a test seam over the vault backend factory. Production
// uses newVaultBackendDefault; tests inject mock backends.
var newVaultBackend = newVaultBackendDefault

// newVaultBackendDefault returns the vault backend selected by name.
// "auto" probes the native OS vault (macOS Keychain, Windows Credential
// Manager, Linux Secret Service) with a real canary round-trip. When the
// native vault is usable it is selected. When it is NOT usable, "auto"
// FAILS with actionable guidance — it never silently selects the plaintext
// file backend. The file backend requires explicit opt-in via
// --credentials-backend file. A backend recorded in state.json from a
// previous run always wins over the flag: no hidden downgrade. Users who
// initially chose file and later want native vault storage can migrate by
// running setup again with --credentials-backend auto after making the
// native vault available; the overwrite guard requires explicit confirmation
// via SaveCredentialsOverwrite.
func newVaultBackendDefault(name, stateDir string, st *state.State) (vault.Store, error) {
	// Save the explicit flag value before any override.
	explicitFlag := name

	// If state.json already records a backend, honor it: never silently
	// switch backends underneath an existing installation.
	// P2b: EXCEPTION — when the user EXPLICITLY requests "file" and the
	// recorded backend is a native one, check whether the native backend
	// is confirmed empty (no entries). If empty, honor the explicit file
	// opt-in (e.g. recovering from a failed native setup). If entries
	// remain or emptiness cannot be verified, the recorded backend still
	// wins — no silent fallback.
	recordedBackend := ""
	if st != nil {
		if r, ok := st.Config[state.ConfigKeyCredentialsBackend].(string); ok && r != "" {
			recordedBackend = r
			name = r
		}
	}
	// P2b: explicit file flag overrides recorded native backend ONLY when
	// the native backend is confirmed empty. Check the EXPLICIT flag value,
	// not the overridden name.
	if explicitFlag == "file" && recordedBackend != "" && recordedBackend != "file" {
		// User explicitly requested file, but a native backend is recorded.
		// Check if the native backend has any entries for this installation.
		nativeStore := vault.NewKeyringStore()
		installationID := ""
		if st != nil {
			if id, ok := st.Config[state.ConfigKeyCredentialsInstallationID].(string); ok {
				installationID = id
			}
		}
		if installationID != "" {
			ns, nsErr := vault.NewNamespaced(nativeStore, installationID)
			if nsErr == nil {
				hasEntries := false
				canVerify := true
				for _, field := range vault.Fields {
					_, getErr := ns.Get(field)
					if getErr == nil {
						hasEntries = true
						break
					}
					if !errors.Is(getErr, vault.ErrNotFound) {
						// Can't verify emptiness (locked, unavailable, etc.)
						canVerify = false
						break
					}
				}
				if hasEntries {
					return nil, fmt.Errorf("state: recorded backend %q still holds credential entries for this installation — refusing to switch to file backend; refusing to orphan existing secrets. Migrate or delete the native entries first", recordedBackend)
				}
				if !canVerify {
					return nil, fmt.Errorf("state: cannot verify whether recorded backend %q is empty (locked/unavailable) — refusing to switch to file backend; refusing to risk orphaning secrets. Resolve the backend issue first", recordedBackend)
				}
				// Native backend confirmed empty — honor the explicit file
				// opt-in and persist the switch in state.json BEFORE the
				// engine is built, so ProbeCredentials sees a consistent
				// record. This is the ONLY path that switches a recorded
				// native backend to file: remaining entries or an
				// unverifiable (locked/unavailable) backend refuse above,
				// and no other branch persists anything.
				name = "file"
				if st.Config == nil {
					st.Config = map[string]any{}
				}
				st.Config[state.ConfigKeyCredentialsBackend] = vault.FileStoreName
				if saveErr := state.NewStore(stateDir).Save(st); saveErr != nil {
					return nil, fmt.Errorf("state: persist backend switch to file: %w", saveErr)
				}
			}
		}
	}
	switch name {
	case "auto", "":
		// Probe the native OS vault with a real canary Set/Get/Delete cycle.
		native := vault.NewKeyringStore()
		if err := native.Available(); err == nil {
			return native, nil
		} else {
			// Native vault is not usable. Fail with actionable guidance
			// rather than silently selecting plaintext.
			return nil, fmt.Errorf("no usable native credential vault detected: %w\n\nTo proceed, either:\n  1. Make the native vault available (macOS: unlock Keychain; Windows: ensure Credential Manager is running; Linux: start gnome-keyring-daemon or a Secret Service provider), or\n  2. Explicitly opt into the restricted-file fallback: --credentials-backend file\n\nThe file backend stores secrets in vault-credentials.json with user-only permissions. This is an explicit, informed choice — it is never selected silently", err)
		}
	case "file":
		// Explicit opt-in to the restricted-file fallback.
		return vault.NewFileStore(filepath.Join(stateDir, state.VaultFile)), nil
	case vault.KeyringBackendMacOS, vault.KeyringBackendWindows, vault.KeyringBackendLinux, "keyring":
		// Explicit native backend request.
		native := vault.NewKeyringStore()
		if err := native.Available(); err != nil {
			return nil, fmt.Errorf("native vault backend %q is not usable: %w", name, err)
		}
		return native, nil
	default:
		return nil, fmt.Errorf("unknown credentials backend %q (supported: auto, file, keychain, wincred, secret-service)", name)
	}
}

// newVaultBackendReadOnly is the seam for constructing a vault backend
// without probing. Tests override it to inject mock backends. Production
// uses newVaultBackendReadOnlyDefault.
var newVaultBackendReadOnly = newVaultBackendReadOnlyDefault

// newVaultBackendReadOnlyDefault constructs a vault backend by name WITHOUT
// calling Available() (no canary probe). Used by doctor and uninstall.
func newVaultBackendReadOnlyDefault(name, stateDir string) vault.Store {
	switch name {
	case "file":
		return vault.NewFileStore(filepath.Join(stateDir, state.VaultFile))
	default:
		// "auto", "", and explicit native backend names all map to the
		// keyring store. Availability is determined by read-only Get calls
		// in ProbeCredentials, not by a Set/Delete canary.
		return vault.NewKeyringStore()
	}
}

// credentialStoreReadOnly builds the credential store WITHOUT probing the
// vault backend. Used by doctor and uninstall, which must not trigger the
// canary Set/Delete probe. Returns (nil, nil) when no credential backend is
// recorded in state.json and no vault file exists — there is nothing in any
// vault to read or delete, and callers (doctor, uninstall) handle a nil
// store by falling back to legacy-file reporting/cleanup.
func (c *commonFlags) credentialStoreReadOnly() (*state.CredentialStore, error) {
	store, err := c.store()
	if err != nil {
		return nil, err
	}
	st, err := store.LoadOrNew()
	if err != nil {
		// Corrupt state.json: return the error so the caller can report it
		// through its own reporting path (doctor's full report, uninstall's
		// error message) rather than early-exiting with a bare error.
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("state: cannot load state.json: %w", err)
		}
		st = state.NewState(time.Now())
	}
	// Determine the backend name without probing.
	name := c.credentialsBackend
	recorded := false
	if r, ok := st.Config[state.ConfigKeyCredentialsBackend].(string); ok && r != "" {
		name = r
		recorded = true
	}
	// Headless legacy recovery: when no backend was ever recorded, no
	// installation ID exists, and no vault file exists, there are no vault
	// entries to read or delete. Return nil so uninstall can proceed with
	// local-state wipe (which removes any legacy credentials.json) without
	// requiring a native vault probe that would fail on a headless machine.
	//
	// IMPORTANT: if an installation ID IS recorded (even without a backend
	// name), we must NOT return nil — a failed setup may have left orphaned
	// vault entries under that installation ID, and uninstall must attempt
	// to clean them up rather than silently wiping state.
	if !recorded && (name == "auto" || name == "") {
		hasInstallationID := false
		if id, ok := st.Config[state.ConfigKeyCredentialsInstallationID].(string); ok && id != "" {
			hasInstallationID = true
		}
		vaultPath := filepath.Join(store.Dir(), state.VaultFile)
		_, statErr := os.Stat(vaultPath)
		vaultFileExists := statErr == nil
		if !hasInstallationID && !vaultFileExists {
			return nil, nil
		}
		// Installation ID or vault file exists but no backend recorded.
		// Default to the file backend for cleanup: the vault file lives in
		// the state directory, so a file backend can always reach it. For
		// native backends the entries would have been written under the
		// recorded installation ID; the file backend is the safe default
		// because it can at least remove the local vault file.
		if !vaultFileExists && hasInstallationID {
			// No local vault file but an installation ID is recorded —
			// entries may exist in a native backend. Create a keyring store
			// so uninstall attempts scoped deletion there.
			name = "auto"
		}
	}
	backend := newVaultBackendReadOnly(name, store.Dir())
	cs, err := state.NewCredentialStore(store, backend, "")
	if err != nil {
		return nil, err
	}
	// P1: Explicit adoption path for legitimate state directory moves.
	if c.adoptStateDir {
		if mismatchErr := cs.CheckStateDirectoryMismatch(); mismatchErr != nil {
			if err := cs.AdoptStateDirectory(); err != nil {
				return nil, fmt.Errorf("state: adoption failed: %w", err)
			}
		}
	}
	return cs, nil
}

// credentialStore builds the installation-scoped credential store for this
// command. It loads the persisted state to honor any previously recorded
// backend (no hidden downgrade), then constructs the vault backend and the
// CredentialStore.
func (c *commonFlags) credentialStore() (*state.CredentialStore, error) {
	store, err := c.store()
	if err != nil {
		return nil, err
	}
	// Load existing state to check for a previously recorded backend.
	st, err := store.LoadOrNew()
	if err != nil {
		return nil, err
	}
	backend, err := newVaultBackend(c.credentialsBackend, store.Dir(), st)
	if err != nil {
		return nil, err
	}
	cs, err := state.NewCredentialStore(store, backend, "")
	if err != nil {
		return nil, err
	}
	// P1: Explicit adoption path for legitimate state directory moves.
	// When --adopt-state-dir is set and a mismatch is detected, update the
	// recorded directory after verifying installation identity. Never
	// touches vault entries.
	if c.adoptStateDir {
		if mismatchErr := cs.CheckStateDirectoryMismatch(); mismatchErr != nil {
			if err := cs.AdoptStateDirectory(); err != nil {
				return nil, fmt.Errorf("state: adoption failed: %w", err)
			}
		}
	}
	return cs, nil
}

func (c *commonFlags) githubClient() *github.Client {
	client := github.NewClient()
	client.APIBase = c.githubAPIURL
	return client
}

func (c *commonFlags) mistralClient() *mistralapi.Client {
	client := mistralapi.NewClient(os.Getenv("MISTRAL_API_KEY"))
	client.BaseURL = c.mistralAPIURL
	return client
}

func (c *commonFlags) releaseFetcher() release.Fetcher {
	f := release.NewFetcher()
	f.BaseURL = c.releaseBaseURL
	return f
}

// printCommandOutcome keeps recovery to two short lines. Terminal engine
// failures have already been rendered by UI.Fail; web and early failures still
// include their error text here. The complete key reminder is verbose-only.
func printCommandOutcome(stdout, stderr io.Writer, ui *terminalui.UI, command, resume string, err error, verbose bool) {
	if err != nil {
		fmt.Fprintf(stderr, "\n%s stopped", command)
		if !ui.ErrorShown(err) {
			fmt.Fprintf(stderr, ": %v", err)
		}
		fmt.Fprintln(stderr)
		fmt.Fprintf(stderr, "Rerun `%s` to resume; completed stages skip, ambiguous steps ask first.\n", resume)
	} else {
		fmt.Fprintf(stdout, "\n%s finished. Diagnostics: `mistral-review doctor`.\n", command)
	}
	printKeyFootnotesWithUI(ui, verbose)
}

// setupResumeCommand builds the rerun command printed on interruption and
// rendered on the web assistant's final page. An explicit pin is carried
// verbatim — full prerelease string included: without it a plain rerun
// resolves to the recorded version, or to the stable default on an install
// interrupted before any release was recorded, which can silently switch an
// interrupted prerelease setup to the wrong worker.
func setupResumeCommand(pinExplicit bool, version string) string {
	resume := "mistral-review setup"
	if pinExplicit && version != "" {
		resume += " --release-version " + version
	}
	return resume
}

// validateSetupPin validates an explicitly requested setup --release-version
// against the official release metadata and the compatibility policy before
// any credential, vault or deployment interaction — the same validation the
// update pin path performs (validatePinnedWorkerRelease), so a fresh install
// can never consume an unverified tag, draft, mismatched channel, missing
// assets or an unsatisfied marker. The recorded version additionally guards
// against downgrading through setup; the engine re-checks the same rule and
// resolves an absent flag to the recorded version (or the default on a fresh
// install). AllowDowngrade is passed through to the shared validator because
// the downgrade refusal above carries the setup-appropriate message and
// remedy.
func validateSetupPin(ctx context.Context, common *commonFlags, store *state.Store, pinned string) error {
	installed := ""
	st, err := store.Load()
	switch {
	case err == nil:
		installed = st.Resources.ReleaseVersion
	case errors.Is(err, os.ErrNotExist):
		// Fresh installation: nothing recorded.
	default:
		return fmt.Errorf("setup: cannot load state: %w — refusing to validate the requested worker release without a verified record of the current installation", err)
	}
	if installed != "" && release.CompareVersions(pinned, installed) < 0 {
		return fmt.Errorf("setup: requested worker v%s is older than the recorded v%s; refusing to downgrade through setup — use `mistral-review update --release-version %s --allow-downgrade` to change versions deliberately", pinned, installed, pinned)
	}
	if _, err := validatePinnedWorkerRelease(ctx, newWorkerDiscoverer(common.githubAPIURL), pinned, installed, Version, true); err != nil {
		return fmt.Errorf("setup: %w", err)
	}
	return nil
}

func runSetup(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	common := addCommonFlags(fs)
	version := fs.String("release-version", "", "worker release version (strict X.Y.Z or an exact prerelease X.Y.Z-suffix; default: the recorded version, or 0.1.0 on a fresh install)")
	fromDisk := fs.Bool("from-disk", true, "deploy the extracted archive with --from-disk (experimental)")
	uiMode := fs.String("ui", "web", "interaction surface: web or terminal")
	noBrowser := fs.Bool("no-browser", false, "do not auto-open URLs; browser-only steps print copyable links")
	verbose := fs.Bool("verbose", false, "show raw engine diagnostics on stderr")
	themeFlag := addThemeFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *uiMode != "web" && *uiMode != "terminal" {
		return fmt.Errorf("unknown --ui value %q (web or terminal)", *uiMode)
	}
	theme, err := terminalui.ParseTheme(*themeFlag)
	if err != nil {
		return err
	}
	store, err := common.store()
	if err != nil {
		return err
	}

	// An explicitly pinned worker release is validated against the official
	// release metadata and the compatibility policy BEFORE any credential,
	// vault or deployment interaction — the same validation the update pin
	// path performs, so a fresh install can never consume an unverified tag,
	// draft, mismatched channel, missing assets or an unsatisfied marker.
	// Without the flag the engine resolves the recorded version (or the
	// default on a fresh install), so a plain rerun resumes the pinned
	// installation instead of requesting the default.
	pinExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "release-version" {
			pinExplicit = true
		}
	})
	if pinExplicit {
		if err := validateSetupPin(ctx, common, store, *version); err != nil {
			return err
		}
	}
	setupResume := setupResumeCommand(pinExplicit, *version)
	credStore, err := common.credentialStore()
	if err != nil {
		return err
	}

	// One terminal UI up front: it asks for the provisioning key (hidden)
	// before either interaction mode starts, and drives the terminal mode.
	termUI := terminalui.NewWithTheme(stdin, stdout, theme)
	termUI.SetVerbose(*verbose)
	defer termUI.Flush()

	termUI.SetupBriefing(*uiMode, keyCreationURL)
	if *uiMode == "web" && !stdinIsTerminal(stdin) {
		termUI.PrintMuted("Note: stdin is not a terminal; use --ui terminal --no-browser for a fully terminal-driven install.")
	}
	if *noBrowser {
		termUI.PrintMuted("Browser auto-open is disabled; browser-only steps print copyable URLs.")
	}
	cleanup, err := ensureProvisioningKey(ctx, termUI, stdout, stderr)
	if err != nil {
		return err
	}
	defer cleanup()

	// Explicit refusal paths (assistant Abort button, Ctrl-C in a terminal
	// prompt) cancel the setup context; the current step stays resumable.
	setupCtx, cancelSetup := context.WithCancel(ctx)
	defer cancelSetup()
	termUI.SetOnCancel(cancelSetup)

	// The loopback web assistant always runs: it hosts the GitHub manifest
	// callback even when prompts happen on the terminal.
	assistant, err := newAssistant()
	if err != nil {
		return err
	}
	defer assistant.Close()
	if !*noBrowser {
		assistant.SetOpenFunc(openBrowserFunc())
	}

	var ui provision.UI
	switch *uiMode {
	case "web":
		ui = assistant
	case "terminal":
		ui = termUI
	}

	logOutput := io.Writer(stderr)
	if *uiMode == "terminal" {
		// Render engine progress as numbered stages on the terminal.
		logOutput = termUI.LogWriter(stderr)
	}
	deps := provision.Deps{
		Store:       store,
		Credentials: credStore,
		Runner:      newRunner(),
		Release:     common.releaseFetcher(),
		GitHub:      common.githubClient(),
		Mistral:     common.mistralClient(),
		Deploy:      deployFunc,
		// Carry recorded active custom prompt overlays across the deploy
		// (cli issue #26); a no-op when none are recorded.
		PromptOverlays: prompts.NewCarrier(prompts.NewStore(store)),
		UI:             ui,
		Browser:        assistant,
		Log:            logOutput,
	}
	engine, err := provision.New(deps)
	if err != nil {
		return err
	}
	assistant.SetStatusFunc(stepStatusFunc(store, provision.SetupSteps))
	assistant.SetAbortFunc(cancelSetup)
	// The web final page renders the same (possibly pinned) resume command
	// the terminal prints, so an interrupted explicit pin reruns with the
	// full version string in both interaction paths.
	assistant.SetRunInfo("setup", setupResume)
	assistant.Start()
	if *uiMode == "web" {
		fmt.Fprintf(stdout, "Local web assistant listening on %s (loopback only).\n", assistant.URL())
		fmt.Fprintf(stdout, "Open %s in your browser to follow the setup.\n", assistant.URL())
		if err := assistant.Open(assistant.URL()); err != nil {
			fmt.Fprintf(stderr, "could not open the browser automatically: %v\n", err)
		}
	} else if *verbose {
		// Terminal mode needs the loopback callback for GitHub, but its
		// internal listener is not part of the default presentation.
		termUI.PrintMuted("Loopback callback: " + assistant.URL())
	}

	err = engine.Setup(setupCtx, provision.SetupOptions{
		ReleaseVersion: *version,
		FromDisk:       *fromDisk,
	})
	termUI.Flush()
	printCommandOutcome(stdout, stderr, termUI, "Setup", setupResume, err, *verbose)
	// Issue #7 lifecycle: an interactive web run keeps the loopback
	// assistant alive in a bounded way after the engine returns, so the
	// browser user sees the final page — the completion screen, or the
	// error with resume instructions — instead of a dead connection.
	// The window is entered only when a browser actually loaded the
	// assistant home page (assistant.Visited): terminal mode, automation
	// without a browser and already-interrupted runs close immediately,
	// so they never wait — even on a terminal stdin with no browser, and
	// even when stdin is piped while a browser is actively connected.
	if keepAssistantForFinalPage(*uiMode, assistant.Visited(), ctx) {
		fmt.Fprintln(stdout, "The local assistant stays available briefly so the browser can show the final page; it then closes itself (or use its Close button).")
		assistant.Finish(err)
		assistant.WaitClosed(ctx)
	}
	if err != nil {
		return &reportedError{err: err}
	}
	return nil
}

// keepAssistantForFinalPage reports whether the run should keep the loopback
// assistant alive in a bounded way after the engine returns, so the browser
// user sees the final page (issue #7). Only a web run where a browser actually
// loaded the assistant home page qualifies: terminal mode uses the assistant
// solely for the GitHub manifest callback, and automation — or any run no
// browser connected to — must exit without extra delay. stdin being a
// terminal is deliberately NOT the signal: a piped stdin with an active
// browser still gets the final page, and a terminal stdin without any
// browser never waits.
func keepAssistantForFinalPage(uiMode string, visited bool, ctx context.Context) bool {
	return uiMode == "web" && visited && ctx.Err() == nil
}

// updateSteps is the step order of `mistral-review update`: a subset of the
// setup stages. It mirrors provision.Engine.Update; the terminal step list
// and the web assistant status provider both read it.
var updateSteps = append([]string(nil), provision.UpdateSteps...)

// stepStatusFunc returns the assistant status provider over the given step
// IDs. It reads the PERSISTED state instead of the engine's in-memory state:
// the HTTP handlers run on their own goroutines while the engine mutates its
// state concurrently. state.json is written atomically (temp file + rename),
// so concurrent reads are safe and never observe a partial file.
func stepStatusFunc(store *state.Store, ids []string) func() []webui.StepView {
	return func() []webui.StepView {
		views := make([]webui.StepView, 0, len(ids))
		st, err := store.Load()
		for _, id := range ids {
			status := state.StatusPending
			if err == nil {
				if rec := st.Steps[id]; rec != nil {
					status = rec.Status
				}
			}
			views = append(views, webui.StepView{ID: id, Status: status})
		}
		return views
	}
}

func updateResumeCommandWithFlags(version string, fromDisk, allowDowngrade bool) string {
	resume := workerUpdateResumeCommand(version)
	if !fromDisk {
		resume += " --from-disk=false"
	}
	if allowDowngrade {
		resume += " --allow-downgrade"
	}
	return resume
}

func printWorkerUpdateOutcome(stdout io.Writer, outcome *WorkerUpdateOutcome) {
	if outcome == nil {
		return
	}
	fmt.Fprintf(stdout, "\n%s\n", outcome.Message)
	fmt.Fprintln(stdout, "Diagnostics: `mistral-review doctor`.")
}

func isInformationalWorkerUpdateOutcome(outcome *WorkerUpdateOutcome) bool {
	if outcome == nil {
		return false
	}
	switch outcome.Status {
	case "up-to-date", "no-compatible", "cli-upgrade-required", "declined":
		return true
	default:
		return false
	}
}

func runUpdate(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	common := addCommonFlags(fs)
	version := fs.String("release-version", "", "target worker release version (X.Y.Z or an exact prerelease X.Y.Z-suffix); default discovers the latest compatible stable release")
	allowDowngrade := fs.Bool("allow-downgrade", false, "allow an explicitly pinned older worker release")
	fromDisk := fs.Bool("from-disk", true, "deploy with --from-disk (experimental)")
	uiMode := fs.String("ui", "terminal", "interaction surface: web or terminal")
	noBrowser := fs.Bool("no-browser", false, "do not auto-open URLs; browser-only steps print copyable links")
	verbose := fs.Bool("verbose", false, "show raw engine diagnostics on stderr")
	themeFlag := addThemeFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("update: unexpected argument %q", fs.Arg(0))
	}
	if *uiMode != "web" && *uiMode != "terminal" {
		return fmt.Errorf("unknown --ui value %q (web or terminal)", *uiMode)
	}
	theme, err := terminalui.ParseTheme(*themeFlag)
	if err != nil {
		return err
	}
	store, err := common.store()
	if err != nil {
		return err
	}
	credStore, err := common.credentialStore()
	if err != nil {
		return err
	}
	termUI := terminalui.NewWithTheme(stdin, stdout, theme)
	termUI.SetVerbose(*verbose)
	defer termUI.Flush()
	termUI.UpdateBriefing(*uiMode, keyCreationURL)
	// Update runs a subset of the setup stages, in this order.
	termUI.SetSteps(updateSteps)
	cleanup, err := ensureProvisioningKey(ctx, termUI, stdout, stderr)
	if err != nil {
		return err
	}
	defer cleanup()
	updateCtx, cancelUpdate := context.WithCancel(ctx)
	defer cancelUpdate()
	termUI.SetOnCancel(cancelUpdate)

	resume := updateResumeCommandWithFlags(*version, *fromDisk, *allowDowngrade)
	var ui provision.UI = termUI
	logOutput := io.Writer(termUI.LogWriter(stderr))
	var assistant *webui.Server
	if *uiMode == "web" {
		assistant, err = newAssistant()
		if err != nil {
			return err
		}
		defer assistant.Close()
		// The Abort button cancels the update context: the current step
		// stops and stays resumable — the same contract as setup. Without
		// this handler the button was a no-op.
		assistant.SetAbortFunc(cancelUpdate)
		assistant.SetStatusFunc(stepStatusFunc(store, updateSteps))
		assistant.SetRunInfo("update", resume)
		if !*noBrowser {
			assistant.SetOpenFunc(openBrowserFunc())
		}
		assistant.Start()
		fmt.Fprintf(stdout, "Local web assistant listening on %s (loopback only).\n", assistant.URL())
		fmt.Fprintf(stdout, "Open %s in your browser to follow the update.\n", assistant.URL())
		if err := assistant.Open(assistant.URL()); err != nil {
			fmt.Fprintf(stderr, "could not open the browser automatically: %v\n", err)
		}
		ui = assistant
		logOutput = stderr
	}
	deps := provision.Deps{
		Store:       store,
		Credentials: credStore,
		Runner:      newRunner(),
		Release:     common.releaseFetcher(),
		GitHub:      common.githubClient(),
		Mistral:     common.mistralClient(),
		Deploy:      deployFunc,
		// Carry recorded active custom prompt overlays across the worker
		// update (cli issue #26); a no-op when none are recorded. Drafts are
		// never carried.
		PromptOverlays: prompts.NewCarrier(prompts.NewStore(store)),
		UI:             ui,
		Log:            logOutput,
	}
	engine, err := provision.New(deps)
	if err != nil {
		return err
	}
	workerOpts := WorkerUpdateOptions{
		PinnedVersion:  *version,
		FromDisk:       *fromDisk,
		AllowDowngrade: *allowDowngrade,
	}
	workerOpts.OnResolved = func(resolution *WorkerVersionResolution) {
		// Only a target that will actually be deployed belongs in a resume
		// command. Incompatible/up-to-date candidates must not become pins.
		if resolution.Status != "pinned" && resolution.Status != "update-available" {
			return
		}
		resume = updateResumeCommandWithFlags(resolution.Version, *fromDisk, *allowDowngrade)
		if assistant != nil {
			assistant.SetRunInfo("update", resume)
		}
	}
	outcome, err := RunWorkerUpdateWithOutcome(updateCtx, engine, WorkerUpdateDeps{
		Store:      store,
		Discoverer: newWorkerDiscoverer(common.githubAPIURL),
		UI:         ui,
		CLIVersion: Version,
	}, workerOpts)
	if outcome != nil && (outcome.Status == "updated" || outcome.Status == "failed") && outcome.Version != "" {
		// Also cover errors returned before OnResolved could be used by a
		// caller, and keep the web final page on the exact attempted target.
		resume = updateResumeCommandWithFlags(outcome.Version, *fromDisk, *allowDowngrade)
		if assistant != nil {
			assistant.SetRunInfo("update", resume)
		}
	}
	if outcome != nil && outcome.Status == "declined" {
		// A clean refusal has no pinned resume target. If an ambiguous or
		// post-write target was preserved, the persisted-state check below
		// replaces this bare rediscovery command with the exact resume.
		resume = workerUpdateResumeCommand("")
		if assistant != nil {
			assistant.SetRunInfo("update", resume)
		}
	}
	// Resolution can fail before it returns an outcome (for example, when a
	// different pin is rejected). The persisted interrupted target is the
	// authoritative resume command in that case; never print the rejected
	// pin as though it were safe to retry.
	if resumeState, loadErr := store.Load(); loadErr == nil {
		if resumeState.Resources.PendingReleaseVersion != "" {
			resume = updateResumeCommandWithFlags(resumeState.Resources.PendingReleaseVersion, *fromDisk, *allowDowngrade)
			if assistant != nil {
				assistant.SetRunInfo("update", resume)
			}
		} else if *version == "" && len(findAmbiguousUpdateSteps(resumeState)) > 0 {
			// Legacy ambiguous state has no recorded target. Discovery is
			// deliberately refused for it, so do not print a bare update
			// command that would fail again; require the user to declare the
			// resume version explicitly.
			resume = workerUpdateResumeCommand("<version>")
			if assistant != nil {
				assistant.SetRunInfo("update", resume)
			}
		}
	}
	termUI.Flush()
	webOutcomeErr := err
	var declined *WorkerUpdateDeclinedError
	switch {
	case errors.As(err, &declined) && outcome != nil:
		// A refusal is an honest non-zero outcome, not a generic engine
		// failure and never a successful redeployment.
		printWorkerUpdateOutcome(stdout, outcome)
		printKeyFootnotesWithUI(termUI, *verbose)
	case err != nil:
		printCommandOutcome(stdout, stderr, termUI, "Update", resume, err, *verbose)
	case outcome != nil && outcome.Status != "updated":
		// Do not print the generic "Update finished" for up-to-date or
		// incompatible runs. The web page receives the same explicit notice
		// through FinishInformational rather than a false completion/error.
		printWorkerUpdateOutcome(stdout, outcome)
		printKeyFootnotesWithUI(termUI, *verbose)
	default:
		printCommandOutcome(stdout, stderr, termUI, "Update", resume, nil, *verbose)
	}
	// Issue #7 lifecycle, same as setup: only when a browser actually
	// loaded the assistant does the run keep it alive in a bounded way for
	// the final page; automation without a browser exits immediately.
	if assistant != nil && keepAssistantForFinalPage(*uiMode, assistant.Visited(), ctx) {
		fmt.Fprintln(stdout, "The local assistant stays available briefly so the browser can show the final page; it then closes itself (or use its Close button).")
		if isInformationalWorkerUpdateOutcome(outcome) {
			assistant.FinishInformational(outcome.Message)
		} else {
			assistant.Finish(webOutcomeErr)
		}
		assistant.WaitClosed(ctx)
	}
	if err != nil {
		return &reportedError{err: err}
	}
	return nil
}

func runDoctor(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	common := addCommonFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := common.store()
	if err != nil {
		return err
	}
	// Build the credential store without probing. If it fails (e.g. corrupt
	// state.json), pass nil to doctor.Run — doctor loads state itself and
	// reports the failure in its own full report format, rather than us
	// early-exiting with a bare error that skips every other check.
	credStore, credErr := common.credentialStoreReadOnly()
	if credErr != nil {
		credStore = nil
	}
	report := doctor.Run(ctx, doctor.Deps{
		Store:       store,
		Credentials: credStore,
		Runner:      newRunner(),
		GitHub:      common.githubClient(),
		Mistral:     common.mistralClient(),
	})
	fmt.Fprintf(stdout, "CLI version: %s (local binary; independent from the worker release)\n", Version)
	report.Write(stdout)
	if !report.OK() {
		return fmt.Errorf("doctor found failing checks (nothing was modified)")
	}
	return nil
}

func runUninstall(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	common := addCommonFlags(fs)
	yes := fs.Bool("yes", false, "skip the typed confirmation")
	keepLocal := fs.Bool("keep-local", false, "keep the local state directory")
	themeFlag := addThemeFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	theme, err := terminalui.ParseTheme(*themeFlag)
	if err != nil {
		return err
	}
	store, err := common.store()
	if err != nil {
		return err
	}
	// Use the read-only (no-probe) credential store for uninstall. A native
	// vault probe does Set/Delete canary writes, which would fail on a
	// headless machine and block uninstall entirely — even when the recorded
	// backend is "file" and no probe is needed. When no backend was recorded
	// and no vault file exists, credentialStoreReadOnly returns nil and
	// uninstall proceeds with local-state wipe only (handling any legacy
	// credentials.json via Store.Wipe). When the store cannot be built at
	// all (e.g. corrupt state.json), pass nil so uninstall.Run can report
	// the state failure through its own path.
	credStore, credErr := common.credentialStoreReadOnly()
	if credErr != nil {
		credStore = nil
	}
	ui := terminalui.NewWithTheme(stdin, stdout, theme)
	return uninstall.Run(ctx, uninstall.Deps{
		Store:       store,
		Credentials: credStore,
		GitHub:      common.githubClient(),
		UI:          ui,
	}, uninstall.Options{Yes: *yes, KeepLocal: *keepLocal}, stdout)
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

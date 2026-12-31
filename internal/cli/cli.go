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
	"syscall"

	"github.com/mistral-review/cli/internal/doctor"
	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/terminalui"
	"github.com/mistral-review/cli/internal/uninstall"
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
)

const usage = `mistral-review — local installer for the Mistral Review worker

Usage:
  mistral-review setup     [flags]   guided provisioning (local web assistant)
  mistral-review update    [flags]   fetch a new worker release and redeploy
  mistral-review doctor    [flags]   read-only diagnostics
  mistral-review uninstall [flags]   inventory + guided removal
  mistral-review version             print the CLI version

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
  --release-version X.Y.Z    worker release to install (default 0.1.0)
  --from-disk                deploy the extracted archive with ` + "`mistral apps deploy --from-disk`" + ` (experimental; default true)
  --ui web|terminal          interaction surface (default web):
                               web      guided wizard in the browser (loopback assistant, 127.0.0.1 only)
                               terminal prompts here; the browser is used only for GitHub/Studio
                                        steps, which print copyable URLs
                             The loopback assistant always runs for the GitHub manifest callback.
  --no-browser               do not auto-open URLs; browser-only steps print copyable links
  --verbose                  show full narration, key help and raw engine diagnostics on stderr

update flags:
  --release-version X.Y.Z    target worker release (required)
  --ui web|terminal          interaction surface (default terminal)
  --no-browser               do not auto-open URLs; browser-only steps print copyable links
  --verbose                  show full narration, key help and raw engine diagnostics on stderr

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
	case "doctor":
		err = runDoctor(ctx, args[1:], stdout, stderr)
	case "uninstall":
		err = runUninstall(ctx, args[1:], stdin, stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "mistral-review %s\n", Version)
		return 0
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

// commonFlags holds the flags shared by every command.
type commonFlags struct {
	home           string
	releaseBaseURL string
	githubAPIURL   string
	mistralAPIURL  string
}

func addCommonFlags(fs *flag.FlagSet) *commonFlags {
	c := &commonFlags{}
	fs.StringVar(&c.home, "home", os.Getenv("MISTRAL_REVIEW_HOME"), "state directory")
	fs.StringVar(&c.releaseBaseURL, "release-base-url", envOr("MISTRAL_REVIEW_RELEASE_BASE_URL", release.DefaultBaseURL), "worker release download base URL")
	fs.StringVar(&c.githubAPIURL, "github-api-url", envOr("MISTRAL_REVIEW_GITHUB_API_URL", github.DefaultAPIBase), "GitHub API base URL")
	fs.StringVar(&c.mistralAPIURL, "mistral-api-url", envOr("MISTRAL_REVIEW_MISTRAL_API_URL", mistralapi.DefaultBaseURL), "Mistral API base URL")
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

func runSetup(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	common := addCommonFlags(fs)
	version := fs.String("release-version", provision.DefaultReleaseVersion, "worker release version (X.Y.Z)")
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
		Store:   store,
		Runner:  newRunner(),
		Release: common.releaseFetcher(),
		GitHub:  common.githubClient(),
		Mistral: common.mistralClient(),
		Deploy:  deployFunc,
		UI:      ui,
		Browser: assistant,
		Log:     logOutput,
	}
	engine, err := provision.New(deps)
	if err != nil {
		return err
	}
	assistant.SetStatusFunc(stepStatusFunc(store, provision.SetupSteps))
	assistant.SetAbortFunc(cancelSetup)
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
	printCommandOutcome(stdout, stderr, termUI, "Setup", "mistral-review setup", err, *verbose)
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
var updateSteps = []string{
	provision.StepPreflight, provision.StepRelease, provision.StepDeploy,
	provision.StepSecrets, provision.StepVerify,
}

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

func runUpdate(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	common := addCommonFlags(fs)
	version := fs.String("release-version", "", "target worker release version (X.Y.Z), required")
	fromDisk := fs.Bool("from-disk", true, "deploy with --from-disk (experimental)")
	uiMode := fs.String("ui", "terminal", "interaction surface: web or terminal")
	noBrowser := fs.Bool("no-browser", false, "do not auto-open URLs; browser-only steps print copyable links")
	verbose := fs.Bool("verbose", false, "show raw engine diagnostics on stderr")
	themeFlag := addThemeFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *version == "" {
		return fmt.Errorf("update requires --release-version X.Y.Z")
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
		// The final pages and the abort button must name the update
		// command and its resume instructions, not setup's.
		assistant.SetRunInfo("update", "mistral-review update --release-version "+*version)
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
		Store:   store,
		Runner:  newRunner(),
		Release: common.releaseFetcher(),
		GitHub:  common.githubClient(),
		Mistral: common.mistralClient(),
		Deploy:  deployFunc,
		UI:      ui,
		Log:     logOutput,
	}
	engine, err := provision.New(deps)
	if err != nil {
		return err
	}
	err = engine.Update(updateCtx, provision.UpdateOptions{ReleaseVersion: *version, FromDisk: *fromDisk})
	termUI.Flush()
	resume := "mistral-review update --release-version " + *version
	printCommandOutcome(stdout, stderr, termUI, "Update", resume, err, *verbose)
	// Issue #7 lifecycle, same as setup: only when a browser actually
	// loaded the assistant does the run keep it alive in a bounded way for
	// the final page; automation without a browser exits immediately.
	if assistant != nil && keepAssistantForFinalPage(*uiMode, assistant.Visited(), ctx) {
		fmt.Fprintln(stdout, "The local assistant stays available briefly so the browser can show the final page; it then closes itself (or use its Close button).")
		assistant.Finish(err)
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
	report := doctor.Run(ctx, doctor.Deps{
		Store:   store,
		Runner:  newRunner(),
		GitHub:  common.githubClient(),
		Mistral: common.mistralClient(),
	})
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
	ui := terminalui.NewWithTheme(stdin, stdout, theme)
	return uninstall.Run(ctx, uninstall.Deps{
		Store:  store,
		GitHub: common.githubClient(),
		UI:     ui,
	}, uninstall.Options{Yes: *yes, KeepLocal: *keepLocal}, stdout)
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

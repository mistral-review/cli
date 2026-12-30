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

Environment:
  MISTRAL_API_KEY            required for the Mistral API calls (never stored, never displayed)
  MISTRAL_REVIEW_HOME        state directory override

setup flags:
  --release-version X.Y.Z    worker release to install (default 0.1.0)
  --from-disk                deploy the extracted archive with ` + "`mistral apps deploy --from-disk`" + ` (experimental; default true)
  --ui web|terminal          interaction surface (default web; the loopback assistant always runs for the GitHub callback)
  --no-browser               do not auto-open the browser

update flags:
  --release-version X.Y.Z    target worker release (required)

uninstall flags:
  --yes                      skip the typed confirmation
  --keep-local               keep the local state directory
`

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

func runSetup(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	common := addCommonFlags(fs)
	version := fs.String("release-version", provision.DefaultReleaseVersion, "worker release version (X.Y.Z)")
	fromDisk := fs.Bool("from-disk", true, "deploy the extracted archive with --from-disk (experimental)")
	uiMode := fs.String("ui", "web", "interaction surface: web or terminal")
	noBrowser := fs.Bool("no-browser", false, "do not auto-open the browser")
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := common.store()
	if err != nil {
		return err
	}

	// The loopback web assistant always runs: it hosts the GitHub manifest
	// callback even when prompts happen on the terminal.
	assistant, err := webui.New()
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
		ui = terminalui.New(stdin, stdout)
	default:
		return fmt.Errorf("unknown --ui value %q (web or terminal)", *uiMode)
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
		Log:     stderr,
	}
	engine, err := provision.New(deps)
	if err != nil {
		return err
	}
	assistant.SetStatusFunc(func() []webui.StepView {
		// Read the PERSISTED state instead of the engine's in-memory
		// state: the HTTP handlers run on their own goroutines while the
		// engine mutates its state concurrently. state.json is written
		// atomically (temp file + rename), so concurrent reads are safe
		// and never observe a partial file.
		views := make([]webui.StepView, 0, len(provision.SetupSteps))
		st, err := store.Load()
		for _, id := range provision.SetupSteps {
			status := state.StatusPending
			if err == nil {
				if rec := st.Steps[id]; rec != nil {
					status = rec.Status
				}
			}
			views = append(views, webui.StepView{ID: id, Status: status})
		}
		return views
	})
	// Explicit refusal path from the assistant page: cancel the setup
	// context; the current step stays resumable.
	setupCtx, cancelSetup := context.WithCancel(ctx)
	defer cancelSetup()
	assistant.SetAbortFunc(cancelSetup)
	assistant.Start()
	fmt.Fprintf(stdout, "Local web assistant listening on %s (loopback only).\n", assistant.URL())
	if *uiMode == "web" {
		fmt.Fprintf(stdout, "Open %s in your browser to follow the setup.\n", assistant.URL())
		if err := assistant.Open(assistant.URL()); err != nil {
			fmt.Fprintf(stderr, "could not open the browser automatically: %v\n", err)
		}
	}

	err = engine.Setup(setupCtx, provision.SetupOptions{
		ReleaseVersion: *version,
		FromDisk:       *fromDisk,
	})
	if err != nil {
		fmt.Fprintf(stderr, "\nSetup stopped: %v\n", err)
		fmt.Fprintf(stderr, "Rerun `mistral-review setup` to resume: completed steps are skipped; ambiguous steps fire duplicate guards that ask before retrying.\n")
		return err
	}
	fmt.Fprintf(stdout, "\nSetup finished. Rerun `mistral-review doctor` anytime for read-only diagnostics.\n")
	return nil
}

func runUpdate(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	common := addCommonFlags(fs)
	version := fs.String("release-version", "", "target worker release version (X.Y.Z), required")
	fromDisk := fs.Bool("from-disk", true, "deploy with --from-disk (experimental)")
	uiMode := fs.String("ui", "terminal", "interaction surface: web or terminal")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *version == "" {
		return fmt.Errorf("update requires --release-version X.Y.Z")
	}
	store, err := common.store()
	if err != nil {
		return err
	}
	var ui provision.UI = terminalui.New(stdin, stdout)
	if *uiMode == "web" {
		assistant, err := webui.New()
		if err != nil {
			return err
		}
		defer assistant.Close()
		assistant.Start()
		fmt.Fprintf(stdout, "Local web assistant listening on %s\n", assistant.URL())
		ui = assistant
	}
	deps := provision.Deps{
		Store:   store,
		Runner:  newRunner(),
		Release: common.releaseFetcher(),
		GitHub:  common.githubClient(),
		Mistral: common.mistralClient(),
		Deploy:  deployFunc,
		UI:      ui,
		Log:     stderr,
	}
	engine, err := provision.New(deps)
	if err != nil {
		return err
	}
	return engine.Update(ctx, provision.UpdateOptions{ReleaseVersion: *version, FromDisk: *fromDisk})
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
	if err := fs.Parse(args); err != nil {
		return err
	}
	store, err := common.store()
	if err != nil {
		return err
	}
	ui := terminalui.New(stdin, stdout)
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

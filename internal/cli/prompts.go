package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mistral-review/cli/internal/prompts"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/terminalui"
)

// Test seams for the prompts commands. Production uses the real
// implementations; tests inject fakes.
var (
	// newPromptsUpstreamResolver builds the upstream release resolver used
	// by `prompts diff --upstream`.
	newPromptsUpstreamResolver = func(apiBase string) prompts.UpstreamResolver {
		d := release.NewDiscoverer()
		d.APIBase = apiBase
		return prompts.DiscovererResolver{Discoverer: d}
	}
	// promptsDeployFunc is the deploy implementation used by
	// `prompts apply` / `prompts reset` (the same seam as setup/update).
	promptsDeployFunc = func() prompts.DeployFunc { return prompts.DeployFunc(deployFunc) }
)

const promptsUsage = `mistral-review prompts — customized worker review prompt lifecycle (issue #26)

Usage:
  mistral-review prompts show <mode> --default     print the built-in template from the verified release archive
  mistral-review prompts show <mode> --active      print the deployed template (active override, else the default)
  mistral-review prompts init <mode>               create an editable draft (never overwrites an existing draft)
  mistral-review prompts validate <mode>           validate the draft against the shared worker/CLI contract
  mistral-review prompts diff <mode>               compare default, active and draft content
  mistral-review prompts diff <mode> --upstream    compare the draft against the newest upstream default
  mistral-review prompts apply <mode>              deploy the draft as the mode's override (billed redeploy, explicit consent)
  mistral-review prompts reset <mode>              remove the mode's deployed override (billed redeploy, explicit consent)

<mode> is "general" or "security"; the two modes are fully independent.

Defaults and prompts/manifest.json are read only from the SHA256-verified
extracted worker release archive recorded in the local state. Overrides are
written only to prompts/custom/review.md and prompts/custom/security.md inside
that verified extraction, immediately before a deploy. Drafts live at
<home>/prompts/<mode>.md and are never overwritten, carried or deleted by
updates, apply or reset.

Common flags:
  --home DIR                 state directory (default $MISTRAL_REVIEW_HOME or ~/.mistral-review)
  --release-base-url URL     worker release download base (default github.com/mistral-review/workflow)
  --github-api-url URL       GitHub API base used by diff --upstream discovery
  --theme auto|light|dark    terminal color theme for the apply/reset consent prompt
`

// addPromptsFlags registers the flags shared by the prompts subcommands.
func addPromptsFlags(fs *flag.FlagSet) (home *string, releaseBaseURL *string, githubAPIURL *string) {
	home = fs.String("home", os.Getenv("MISTRAL_REVIEW_HOME"), "state directory")
	releaseBaseURL = fs.String("release-base-url", envOr("MISTRAL_REVIEW_RELEASE_BASE_URL", release.DefaultBaseURL), "worker release download base URL")
	githubAPIURL = fs.String("github-api-url", envOr("MISTRAL_REVIEW_GITHUB_API_URL", "https://api.github.com"), "GitHub API base URL (used by diff --upstream)")
	return home, releaseBaseURL, githubAPIURL
}

// promptsStateStore resolves the state store from the --home flag.
func promptsStateStore(home string) (*state.Store, error) {
	dir := home
	if dir == "" {
		var err error
		dir, err = state.DefaultDir()
		if err != nil {
			return nil, err
		}
	}
	return state.NewStore(dir), nil
}

// loadPromptsState loads the recorded state for a prompts command, requiring
// an existing installation record.
func loadPromptsState(store *state.Store) (*state.State, error) {
	st, err := store.Load()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("prompts: no local state found (run `mistral-review setup` first)")
		}
		return nil, fmt.Errorf("prompts: cannot load state: %w", err)
	}
	return st, nil
}

// parsePromptsMode splits "<mode> <flags...>" into the mode and the
// remaining flag arguments.
func parsePromptsMode(command string, args []string) (mode string, rest []string, err error) {
	if len(args) == 0 {
		return "", nil, fmt.Errorf("prompts %s: missing mode (expected general or security)", command)
	}
	mode = args[0]
	if !prompts.ValidMode(mode) {
		return "", nil, fmt.Errorf("prompts %s: unsupported mode %q (expected general or security)", command, mode)
	}
	return mode, args[1:], nil
}

func runPrompts(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, promptsUsage)
		return fmt.Errorf("prompts: missing subcommand (show, init, validate, diff, apply, reset)")
	}
	//nolint:gosec // G602: len(args) is checked above; args[0] and args[1:] are in range
	sub, rest := args[0], args[1:]
	switch sub {
	case "show":
		return runPromptsShow(ctx, rest, stdout, stderr)
	case "init":
		return runPromptsInit(ctx, rest, stdout, stderr)
	case "validate":
		return runPromptsValidate(ctx, rest, stdout, stderr)
	case "diff":
		return runPromptsDiff(ctx, rest, stdout, stderr)
	case "apply":
		return runPromptsApplyReset(ctx, rest, stdin, stdout, stderr, true)
	case "reset":
		return runPromptsApplyReset(ctx, rest, stdin, stdout, stderr, false)
	case "help", "--help", "-h":
		fmt.Fprint(stdout, promptsUsage)
		return nil
	default:
		fmt.Fprint(stderr, promptsUsage)
		return fmt.Errorf("prompts: unknown subcommand %q", sub)
	}
}

// verifiedRecordedRelease loads the state and extracts the recorded release
// into a fresh verified temporary directory for read-only commands.
func verifiedRecordedRelease(store *state.Store) (st *state.State, workDir string, cleanup func(), err error) {
	st, err = loadPromptsState(store)
	if err != nil {
		return nil, "", nil, err
	}
	if err := prompts.RequireRecordedRelease(st); err != nil {
		return nil, "", nil, err
	}
	workDir, cleanup, err = prompts.ExtractRecordedRelease(st)
	if err != nil {
		return nil, "", nil, err
	}
	return st, workDir, cleanup, nil
}

func runPromptsShow(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	mode, rest, err := parsePromptsMode("show", args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("prompts show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home, _, _ := addPromptsFlags(fs)
	showDefault := fs.Bool("default", false, "print the built-in default template")
	showActive := fs.Bool("active", false, "print the active (deployed) template")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if *showDefault == *showActive {
		return fmt.Errorf("prompts show: exactly one of --default or --active is required")
	}
	store, err := promptsStateStore(*home)
	if err != nil {
		return err
	}
	st, workDir, cleanup, err := verifiedRecordedRelease(store)
	if err != nil {
		return err
	}
	defer cleanup()
	manifest, err := prompts.LoadManifest(workDir)
	if err != nil {
		return fmt.Errorf("prompts: cannot load the release manifest: %w", err)
	}
	promptStore := prompts.NewStore(store)

	if *showDefault {
		raw, validated, err := prompts.LoadDefault(workDir, mode, manifest)
		if err != nil {
			return fmt.Errorf("prompts: cannot read the %s default: %w", mode, err)
		}
		if _, err := stdout.Write(raw); err != nil {
			return fmt.Errorf("prompts: write output: %w", err)
		}
		fmt.Fprintf(stderr, "prompts: built-in default for mode %s from the verified worker v%s archive (template sha256 %s…).\n", mode, st.Resources.ReleaseVersion, shortHash(validated.SHA256))
		return nil
	}

	// --active: the recorded active override when present, else the default.
	records, err := promptStore.Records(st)
	if err != nil {
		return err
	}
	if rec := records[mode].Active; rec != nil {
		if !promptStore.ActiveCopyExists(mode) {
			return fmt.Errorf("prompts: the state records an active %s override but its prompt-store copy is missing — refusing to guess; restore the copy or run `mistral-review prompts reset %s`", mode, mode)
		}
		raw, err := promptStore.ReadActive(mode)
		if err != nil {
			return fmt.Errorf("prompts: cannot read the active %s overlay: %w", mode, err)
		}
		validated, err := prompts.ValidateTemplate(raw, promptStore.ActivePath(mode), mode, manifest)
		if err != nil {
			return fmt.Errorf("prompts: the recorded active %s overlay does not satisfy the recorded release contract: %w — inspect %s and re-apply or reset", mode, err, promptStore.ActivePath(mode))
		}
		// Review finding 4: the copy must still match the SHA256 recorded at
		// the last confirmed apply; altered content is refused, never
		// reported as the deployed template.
		if err := prompts.VerifyActiveHash(mode, rec, raw); err != nil {
			return err
		}
		if _, err := stdout.Write(raw); err != nil {
			return fmt.Errorf("prompts: write output: %w", err)
		}
		fmt.Fprintf(stderr, "prompts: active override for mode %s (origin override, sha256 %s…, base worker v%s).\n", mode, shortHash(validated.SHA256), rec.BaseVersion)
		return nil
	}
	raw, validated, err := prompts.LoadDefault(workDir, mode, manifest)
	if err != nil {
		return fmt.Errorf("prompts: cannot read the %s default: %w", mode, err)
	}
	if _, err := stdout.Write(raw); err != nil {
		return fmt.Errorf("prompts: write output: %w", err)
	}
	fmt.Fprintf(stderr, "prompts: no active %s override; showing the built-in default (origin built-in, worker v%s, template sha256 %s…).\n", mode, st.Resources.ReleaseVersion, shortHash(validated.SHA256))
	return nil
}

func runPromptsInit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	mode, rest, err := parsePromptsMode("init", args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("prompts init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home, _, _ := addPromptsFlags(fs)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	store, err := promptsStateStore(*home)
	if err != nil {
		return err
	}
	st, workDir, cleanup, err := verifiedRecordedRelease(store)
	if err != nil {
		return err
	}
	defer cleanup()
	manifest, err := prompts.LoadManifest(workDir)
	if err != nil {
		return fmt.Errorf("prompts: cannot load the release manifest: %w", err)
	}
	raw, validated, err := prompts.LoadDefault(workDir, mode, manifest)
	if err != nil {
		return fmt.Errorf("prompts: cannot read the %s default: %w", mode, err)
	}
	promptStore := prompts.NewStore(store)
	if err := promptStore.WriteNewDraft(mode, raw); err != nil {
		return err
	}
	rec := &prompts.DraftRecord{
		Path:              promptStore.DraftPath(mode),
		BaseVersion:       st.Resources.ReleaseVersion,
		BaseDefaultSHA256: validated.SHA256,
		SHA256:            validated.SHA256,
		UpdatedAt:         time.Now().UTC().Format(time.RFC3339),
	}
	if err := promptStore.SetDraftRecord(st, mode, rec); err != nil {
		return fmt.Errorf("prompts: draft written to %s but the metadata could not be recorded: %w", promptStore.DraftPath(mode), err)
	}
	if err := store.Save(st); err != nil {
		return fmt.Errorf("prompts: draft written to %s but the state could not be saved: %w", promptStore.DraftPath(mode), err)
	}
	fmt.Fprintf(stdout, "Created the %s draft at %s (base worker v%s, default sha256 %s…).\n", mode, promptStore.DraftPath(mode), st.Resources.ReleaseVersion, shortHash(validated.SHA256))
	fmt.Fprintf(stdout, "Edit it, keep {{REVIEW_MODE}} and {{BOT_NAME}} in their exact forms if used, then run `mistral-review prompts validate %s` and `mistral-review prompts diff %s`.\n", mode, mode)
	return nil
}

func runPromptsValidate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	mode, rest, err := parsePromptsMode("validate", args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("prompts validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home, _, _ := addPromptsFlags(fs)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	store, err := promptsStateStore(*home)
	if err != nil {
		return err
	}
	_, workDir, cleanup, err := verifiedRecordedRelease(store)
	if err != nil {
		return err
	}
	defer cleanup()
	manifest, err := prompts.LoadManifest(workDir)
	if err != nil {
		return fmt.Errorf("prompts: cannot load the release manifest: %w", err)
	}
	promptStore := prompts.NewStore(store)
	if !promptStore.DraftExists(mode) {
		return fmt.Errorf("prompts: no %s draft found at %s — run `mistral-review prompts init %s` first", mode, promptStore.DraftPath(mode), mode)
	}
	raw, err := promptStore.ReadDraft(mode)
	if err != nil {
		return fmt.Errorf("prompts: cannot read the %s draft: %w", mode, err)
	}
	validated, err := prompts.ValidateTemplate(raw, promptStore.DraftPath(mode), mode, manifest)
	if err != nil {
		return fmt.Errorf("prompts: the %s draft is INVALID: %w", mode, err)
	}
	fmt.Fprintf(stdout, "valid: %s (%d characters after LF normalization, sha256 %s)\n", promptStore.DraftPath(mode), utf8.RuneCountInString(validated.Text), validated.SHA256)
	return nil
}

func runPromptsDiff(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	mode, rest, err := parsePromptsMode("diff", args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("prompts diff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	home, releaseBaseURL, githubAPIURL := addPromptsFlags(fs)
	upstream := fs.Bool("upstream", false, "compare the draft against the newest compatible upstream default")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	store, err := promptsStateStore(*home)
	if err != nil {
		return err
	}
	st, workDir, cleanup, err := verifiedRecordedRelease(store)
	if err != nil {
		return err
	}
	defer cleanup()
	manifest, err := prompts.LoadManifest(workDir)
	if err != nil {
		return fmt.Errorf("prompts: cannot load the release manifest: %w", err)
	}
	promptStore := prompts.NewStore(store)
	if !promptStore.DraftExists(mode) {
		return fmt.Errorf("prompts: no %s draft found at %s — run `mistral-review prompts init %s` first", mode, promptStore.DraftPath(mode), mode)
	}
	draftRaw, err := promptStore.ReadDraft(mode)
	if err != nil {
		return fmt.Errorf("prompts: cannot read the %s draft: %w", mode, err)
	}
	draftText := prompts.NormalizeTemplate(string(draftRaw))
	draftSHA := prompts.TemplateSHA256(draftText)
	if _, err := prompts.ValidateTemplate(draftRaw, promptStore.DraftPath(mode), mode, manifest); err != nil {
		fmt.Fprintf(stderr, "prompts: warning: the %s draft does not satisfy the contract: %v\n", mode, err)
	}

	_, defaultValidated, err := prompts.LoadDefault(workDir, mode, manifest)
	if err != nil {
		return fmt.Errorf("prompts: cannot read the %s default: %w", mode, err)
	}
	records, err := promptStore.Records(st)
	if err != nil {
		return err
	}
	draftRec := records[mode].Draft

	fmt.Fprintf(stdout, "default (worker v%s, sha256 %s…) vs draft (%s, sha256 %s…):\n", st.Resources.ReleaseVersion, shortHash(defaultValidated.SHA256), promptStore.DraftPath(mode), shortHash(draftSHA))
	if diff := prompts.UnifiedDiff(defaultValidated.Text, draftText, "default", "draft", 3); diff == "" {
		fmt.Fprintln(stdout, "  no differences")
	} else {
		fmt.Fprint(stdout, indentDiff(diff))
	}

	if rec := records[mode].Active; rec != nil {
		activeRaw, err := promptStore.ReadActive(mode)
		if err != nil {
			return fmt.Errorf("prompts: cannot read the active %s overlay: %w", mode, err)
		}
		// Review finding 4: refuse altered content instead of diffing it.
		if err := prompts.VerifyActiveHash(mode, rec, activeRaw); err != nil {
			return err
		}
		activeText := prompts.NormalizeTemplate(string(activeRaw))
		activeSHA := prompts.TemplateSHA256(activeText)
		fmt.Fprintf(stdout, "active override (sha256 %s…, base worker v%s) vs draft:\n", shortHash(activeSHA), rec.BaseVersion)
		if diff := prompts.UnifiedDiff(activeText, draftText, "active", "draft", 3); diff == "" {
			fmt.Fprintln(stdout, "  no differences")
		} else {
			fmt.Fprint(stdout, indentDiff(diff))
		}
	} else {
		fmt.Fprintf(stdout, "active: built-in default (no %s override deployed).\n", mode)
	}

	if !*upstream {
		return nil
	}

	// --upstream: compare against the newest compatible upstream default,
	// fetched and verified like any release, using the recorded base
	// metadata to show upstream drift.
	fetcher := release.NewFetcher()
	fetcher.BaseURL = *releaseBaseURL
	up, err := prompts.FetchUpstreamDefault(ctx, newPromptsUpstreamResolver(*githubAPIURL), fetcher, st.Resources.ReleaseVersion, Version, mode)
	if err != nil {
		return err
	}
	defer up.Cleanup()
	fmt.Fprintf(stdout, "upstream default (worker v%s, sha256 %s…) vs draft:\n", up.Version, shortHash(up.Validated.SHA256))
	if diff := prompts.UnifiedDiff(up.Validated.Text, draftText, "upstream-default", "draft", 3); diff == "" {
		fmt.Fprintln(stdout, "  no differences")
	} else {
		fmt.Fprint(stdout, indentDiff(diff))
	}
	if draftRec != nil {
		changed := draftRec.BaseDefaultSHA256 != up.Validated.SHA256
		fmt.Fprintf(stdout, "draft base metadata: worker v%s, default sha256 %s…; upstream worker v%s default sha256 %s… — upstream default %s since the draft base.\n",
			draftRec.BaseVersion, shortHash(draftRec.BaseDefaultSHA256), up.Version, shortHash(up.Validated.SHA256),
			map[bool]string{true: "CHANGED", false: "is UNCHANGED"}[changed])
	} else {
		fmt.Fprintln(stdout, "draft base metadata: none recorded for this draft (created outside `prompts init`); upstream drift cannot be computed.")
	}
	return nil
}

func runPromptsApplyReset(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, isApply bool) error {
	command := "reset"
	if isApply {
		command = "apply"
	}
	mode, rest, err := parsePromptsMode(command, args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("prompts "+command, flag.ContinueOnError)
	fs.SetOutput(stderr)
	home, _, _ := addPromptsFlags(fs)
	themeFlag := addThemeFlag(fs)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	theme, err := terminalui.ParseTheme(*themeFlag)
	if err != nil {
		return err
	}
	store, err := promptsStateStore(*home)
	if err != nil {
		return err
	}
	termUI := terminalui.NewWithTheme(stdin, stdout, theme)
	defer termUI.Flush()
	applier := &prompts.Applier{
		Store:    prompts.NewStore(store),
		States:   store,
		Deploy:   promptsDeployFunc(),
		Confirm:  termUI.Confirm,
		Log:      stderr,
		FromDisk: true,
	}
	if isApply {
		return applier.Apply(ctx, mode, stdout)
	}
	return applier.Reset(ctx, mode, stdout)
}

// indentDiff indents a unified diff body by two spaces for display under a
// comparison header, leaving the file headers at the left margin.
func indentDiff(diff string) string {
	lines := strings.SplitAfter(diff, "\n")
	var b strings.Builder
	for _, line := range lines {
		if strings.HasPrefix(line, "---") || strings.HasPrefix(line, "+++") {
			b.WriteString(line)
			continue
		}
		if line == "" {
			continue
		}
		b.WriteString("  ")
		b.WriteString(line)
	}
	return b.String()
}

// shortHash returns the first 16 hex characters of a SHA256 for display,
// matching the worker's provenance logging.
func shortHash(sha string) string {
	if len(sha) > 16 {
		return sha[:16]
	}
	return sha
}

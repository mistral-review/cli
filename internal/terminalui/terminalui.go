// Package terminalui is the terminal implementation of provision.UI, used
// when the web assistant is disabled or when a secret must be asked locally
// (the provisioning key is never collected by a browser form). The GitHub
// manifest callback still requires the loopback web assistant
// (provision.Browser).
//
// Three interaction modes are selected automatically at New():
//
//   - ModePlain: stdin or stdout is not a terminal (pipes, CI, files,
//     tests). Line-based prompts, zero ANSI sequences.
//   - ModeAccessible: a terminal, but MISTRAL_REVIEW_ACCESSIBLE is set (or
//     the caller forces it). Line-based prompts on the TTY, friendly to
//     screen readers.
//   - ModeInteractive: a terminal. Charm Huh forms (arrow keys, masked
//     input) and Lip Gloss styling; NO_COLOR and CLICOLOR=0 disable color.
//
// The color theme (--theme auto|light|dark) selects a palette whose accents
// stay readable on the detected background; primary text always renders in
// the terminal's native foreground. Auto detection is bounded and never
// hangs on terminals that do not answer the background query.
//
// Beyond provision.UI, UI exposes optional typed widgets — Select,
// MultiSelect, Hidden, Note and ReportStage — with primitive-only
// signatures so the engine can type-assert them without importing this
// package (see docs/terminal.md, "Engine integration").
package terminalui

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/term"
	"github.com/muesli/termenv"

	"github.com/mistral-review/cli/internal/provision"
)

// Mode is how the UI reads input and renders output.
type Mode int

const (
	// ModePlain is the line-based fallback for non-terminal stdin/stdout.
	ModePlain Mode = iota
	// ModeAccessible is line-based prompting on a terminal (screen readers).
	ModeAccessible
	// ModeInteractive uses Huh forms on a terminal.
	ModeInteractive
)

// String implements fmt.Stringer.
func (m Mode) String() string {
	switch m {
	case ModeAccessible:
		return "accessible"
	case ModeInteractive:
		return "interactive"
	default:
		return "plain"
	}
}

// Note kinds accepted by UI.Note.
const (
	NoteInfo    = "info"
	NoteSuccess = "success"
	NoteWarning = "warning"
	NoteError   = "error"
)

// errNonTerminalSecret is returned by Hidden when stdin is not a terminal:
// a secret must never be read from a pipe or file where it could be echoed
// or captured.
var errNonTerminalSecret = errors.New("cannot prompt for a secret on a non-terminal stdin: set MISTRAL_API_KEY in the environment instead (a secret is never echoed, logged or persisted)")

// invalidFd is reported by syncWriter.Fd when the wrapped writer has no file
// descriptor. Every TTY check (term.IsTerminal, console mode queries) fails
// on it, which is exactly the "not a terminal" answer those callers need.
const invalidFd = ^uintptr(0)

// syncWriter serializes writes coming from the UI, the Huh forms and the
// stage tracker, which all share the same output.
//
// It also implements term.File (Fd, Read, Close) so TTY-aware consumers —
// bubbletea, which drives the Huh forms — still detect the wrapped terminal:
// without Fd the form output looks like a plain pipe, window size queries
// fail and, on Windows, bubbletea never enables virtual-terminal processing
// on the console handle, so ANSI sequences would render as raw text. Read
// and Close exist only to satisfy that interface: bubbletea never reads the
// form output, and Close is deliberately a no-op so the shared underlying
// writer is never closed from under the UI.
//
// The descriptor is captured once at construction, while the file is known
// to be open, and stored as an immutable uintptr. Fd must never call
// os.File.Fd after construction: os.File.Close writes the internal descriptor
// field without synchronization, so a concurrent Fd (bubbletea's checkResize
// goroutines can fire after a form returns) would be a data race. The
// snapshot also means a later Close of the underlying file cannot turn Fd
// into a stale-descriptor read of a reused number — the caller owns the
// file lifecycle and must keep it open while the UI is in use.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
	fd uintptr // snapshot at construction; invalidFd when w is not an *os.File
}

// newSyncWriter wraps w for serialized writes, snapshotting the underlying
// file's descriptor when there is one so Fd never touches the file again.
func newSyncWriter(w io.Writer) *syncWriter {
	s := &syncWriter{w: w, fd: invalidFd}
	if f, ok := w.(*os.File); ok {
		s.fd = f.Fd()
	}
	return s
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// Fd implements term.File: it returns the descriptor snapshotted at
// construction, or invalidFd when the writer is not a file. It never
// dereferences the wrapped *os.File, so it is safe to call concurrently
// with os.File.Close on that file.
func (s *syncWriter) Fd() uintptr {
	return s.fd
}

// Read implements term.File. Nothing reads the form output; it forwards to
// the wrapped reader when there is one so the interface contract stays
// honest.
func (s *syncWriter) Read(p []byte) (int, error) {
	if r, ok := s.w.(io.Reader); ok {
		return r.Read(p)
	}
	return 0, errors.New("terminalui: syncWriter is not readable")
}

// Close implements term.File as a no-op: the underlying writer is shared
// with the UI and the stage tracker and must outlive any single form.
func (s *syncWriter) Close() error { return nil }

// UI prompts on the terminal. It implements provision.UI and the optional
// typed widgets described in the package doc.
type UI struct {
	rawIn  io.Reader     // unbuffered input, handed to Huh forms
	in     *bufio.Reader // buffered input for line-based prompts
	out    *syncWriter   // serialized output shared with forms and stages
	errOut io.Writer     // cue output for prompts that must stay visible when out is redirected (default os.Stderr)
	mode   Mode
	color  bool
	width  int
	theme  Theme
	pal    palette

	// hiddenMu serializes hidden (no-echo) reads so two prompts can never
	// disable echo or consume input concurrently on the same terminal.
	hiddenMu sync.Mutex

	// failureMu protects the last rendered error so the CLI can deduplicate
	// engine, outcome, and top-level error reporting.
	failureMu   sync.Mutex
	lastFailure string

	// compactMu deduplicates short safety summaries for repeated engine
	// narration; the full text remains available in verbose mode.
	compactMu    sync.Mutex
	compactShown map[string]bool

	// onCancel is called when the user aborts an interactive prompt
	// (Ctrl-C / esc). The entrypoint wires it to the setup context cancel
	// func so the engine takes its interrupted (resumable) path.
	onCancel func()
	// verbose forwards raw engine log lines to the LogWriter's next writer.
	verbose bool
	// now is the clock used for stage elapsed time (tests override it).
	now func() time.Time

	stages *stageTracker
	// readSecret replaces the hidden terminal read (package tests only).
	readSecret func() (string, error)
}

// New returns a terminal UI reading from in and writing to out, with the
// interaction mode detected from the streams and the environment, and the
// color theme auto-detected.
func New(in io.Reader, out io.Writer) *UI {
	return NewWithTheme(in, out, ThemeAuto)
}

// NewWithTheme returns a terminal UI with the given theme preference. The
// palette is resolved once here: an explicit light/dark preference wins,
// auto detection probes the terminal background with a bounded query (then
// COLORFGBG, then a dark default). When color is active the global Lip Gloss
// renderer's background is pinned to the resolved value so no lazy
// adaptive-color detection ever queries the terminal later.
func NewWithTheme(in io.Reader, out io.Writer, theme Theme) *UI {
	mode := DetectMode(in, out)
	u := &UI{
		rawIn:        in,
		in:           bufio.NewReader(in),
		out:          newSyncWriter(out),
		errOut:       os.Stderr,
		mode:         mode,
		theme:        theme,
		now:          time.Now,
		compactShown: map[string]bool{},
	}
	u.color = mode != ModePlain && colorsEnabled(out)
	dark := true
	if u.color {
		dark = detectDarkBackground(theme, in, out)
	}
	u.pal = paletteFor(dark)
	if mode != ModePlain && !u.color {
		// Force a global no-color profile so Huh themes and Lip Gloss
		// styles render plain text (NO_COLOR / CLICOLOR=0 / dumb term).
		lipgloss.SetColorProfile(termenv.Ascii)
	}
	if u.color {
		// Pin the shared renderer's background: adaptive colors resolve
		// against the resolved theme instead of probing the terminal.
		lipgloss.SetHasDarkBackground(dark)
	}
	u.width = 80
	if f, ok := out.(*os.File); ok && term.IsTerminal(f.Fd()) {
		if w, _, err := term.GetSize(f.Fd()); err == nil && w > 0 {
			u.width = clamp(w, 20, 120)
		}
	}
	u.stages = newStageTracker(u)
	return u
}

// DetectMode returns the interaction mode for the given streams.
func DetectMode(in io.Reader, out io.Writer) Mode {
	fin, okIn := in.(*os.File)
	fout, okOut := out.(*os.File)
	if !okIn || !okOut {
		return ModePlain
	}
	if !term.IsTerminal(fin.Fd()) || !term.IsTerminal(fout.Fd()) {
		return ModePlain
	}
	if os.Getenv("TERM") == "dumb" {
		return ModePlain
	}
	if os.Getenv("MISTRAL_REVIEW_ACCESSIBLE") != "" {
		return ModeAccessible
	}
	return ModeInteractive
}

// StdinIsTerminal reports whether in is a terminal (used by the entrypoint
// for non-interactive hints).
func StdinIsTerminal(in io.Reader) bool {
	f, ok := in.(*os.File)
	return ok && term.IsTerminal(f.Fd())
}

// colorsEnabled reports whether colored output is appropriate for out.
func colorsEnabled(out io.Writer) bool {
	f, ok := out.(*os.File)
	if !ok || !term.IsTerminal(f.Fd()) {
		return false
	}
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if os.Getenv("CLICOLOR") == "0" {
		return false
	}
	return os.Getenv("TERM") != "dumb"
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// Mode returns the detected interaction mode.
func (u *UI) Mode() Mode { return u.mode }

// Theme returns the requested theme preference.
func (u *UI) Theme() Theme { return u.theme }

// DarkBackground reports whether the resolved palette targets a dark
// terminal background.
func (u *UI) DarkBackground() bool { return u.pal.dark }

// SetOnCancel wires the abort hook called when an interactive prompt is
// cancelled by the user (Ctrl-C / esc).
func (u *UI) SetOnCancel(f func()) { u.onCancel = f }

// SetVerbose enables forwarding of raw engine log lines by LogWriter and
// restores the full informational narration suppressed by the compact view.
func (u *UI) SetVerbose(v bool) { u.verbose = v }

// Verbose reports whether detailed narration was requested.
func (u *UI) Verbose() bool { return u.verbose }

// SetWidth overrides the detected terminal width. It is useful to embedders
// and deterministic rendering tests; normal callers should use New's TTY
// detection. Widths are kept within the supported 20-120 column range.
func (u *UI) SetWidth(width int) {
	if width > 0 {
		u.width = clamp(width, 20, 120)
	}
}

// Flush emits any buffered skipped-stage summary. The cli calls it after the
// engine returns so a resume consisting entirely of completed stages still
// produces one compact line.
func (u *UI) Flush() { u.stages.flush() }

// SetSteps overrides the stage order and total used by ReportStage and the
// log bridge (default: provision.SetupSteps). The update command passes its
// own subset.
func (u *UI) SetSteps(steps []string) { u.stages.setSteps(steps) }

// Confirm implements provision.UI. Interactive mode uses a Huh confirm with
// the safe default (No) accepted by Enter; other modes keep the historic
// line-based "[y/N]" prompt. This is the gate for every destructive,
// billable, scope-expansion, ownership or reconciliation decision.
func (u *UI) Confirm(ctx context.Context, message string) (bool, error) {
	if u.mode == ModeInteractive {
		return u.confirmInteractive(ctx, message, false)
	}
	return u.confirmLine(ctx, message, false)
}

// ConfirmRoutine implements the optional provision routineConfirmer widget:
// a routine happy-path yes/no question whose displayed default is Yes, so
// Enter confirms it. Interactive mode preselects the Yes button; line-based
// modes show "[Y/n]" and accept an empty line as Yes. Safety gates keep
// Confirm (default No) — see the provision package contract.
func (u *UI) ConfirmRoutine(ctx context.Context, message string) (bool, error) {
	if u.mode == ModeInteractive {
		return u.confirmInteractive(ctx, message, true)
	}
	return u.confirmLine(ctx, message, true)
}

// confirmLine runs the line-based yes/no prompt shared by Confirm and
// ConfirmRoutine; defaultYes selects the displayed and empty-line default.
func (u *UI) confirmLine(ctx context.Context, message string, defaultYes bool) (bool, error) {
	suffix := " [y/N] "
	if defaultYes {
		suffix = " [Y/n] "
	}
	for {
		u.writePrompt(message, suffix)
		line, err := u.readLine(ctx)
		if err != nil {
			return false, err
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		case "":
			return defaultYes, nil
		default:
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintln(u.out, "Please answer y or n.")
		}
	}
}

// Ask implements provision.UI. Interactive mode prefills the displayed
// default so Enter accepts it; an explicitly cleared field still falls back
// to the default, matching the line-based semantics.
func (u *UI) Ask(ctx context.Context, prompt, defaultValue string) (string, error) {
	if u.mode == ModeInteractive {
		value, err := u.askInteractive(ctx, prompt, defaultValue)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(value) == "" {
			return defaultValue, nil
		}
		return value, nil
	}
	if defaultValue != "" {
		u.writePrompt(prompt, " ["+defaultValue+"] ")
	} else {
		u.writePrompt(prompt, " ")
	}
	line, err := u.readLine(ctx)
	if err != nil {
		return "", err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return defaultValue, nil
	}
	return line, nil
}

// Show implements provision.UI. Routine engine narration is condensed out of
// the default transcript and remains available with --verbose. Skip prose is
// always suppressed because the stage tracker renders one aggregate line;
// warnings, safety instructions, and decisions are never filtered out.
func (u *UI) Show(ctx context.Context, message string) {
	message = strings.TrimRight(message, "\r\n")
	trimmed := strings.TrimSpace(message)
	if trimmed == "" || skippedShowPattern.MatchString(trimmed) {
		return
	}
	if strings.HasPrefix(message, "Setup summary\n") || trimmed == "Setup summary" {
		u.showSetupSummary(message)
		return
	}
	if u.showCompactDuplicate(message) {
		return
	}
	if !u.verbose && !u.showByDefault(message) {
		return
	}
	u.writeText(message, u.stageIndent(), u.messageColor(message), false)
}

// Manual implements provision.UI. The block is rendered with Lip Gloss
// styling when color is available; the confirmation stays line-based in
// every mode so scripted and accessible flows keep working. The contract:
//   - Enter (empty line) confirms done;
//   - "abort" stops with an error;
//   - "o" + Enter, when the step carries links, returns
//     provision.ErrManualReopen so the engine re-opens the link and
//     presents the step again — the step is NOT marked done;
//   - any other text is rejected with a hint and re-prompted, never
//     silently treated as a confirmation.
func (u *UI) Manual(ctx context.Context, step provision.ManualStep) error {
	u.renderManualBlock(step)
	hasLinks := len(step.Links) > 0
	for {
		var prompt, reject string
		if hasLinks {
			prompt = fmt.Sprintf("Press Enter once done (%s), type 'o' + Enter to reopen the page, or 'abort' to stop.", step.ConfirmLabel)
			reject = "Please press Enter once done, type 'o' + Enter to reopen the page, or 'abort' to stop."
		} else {
			prompt = fmt.Sprintf("Press Enter once done (%s), or type 'abort' to stop.", step.ConfirmLabel)
			reject = "Please press Enter once done or type 'abort' to stop."
		}
		u.writePrompt(prompt, " ")
		line, err := u.readLine(ctx)
		if err != nil {
			return err
		}
		answer := strings.TrimSpace(line)
		switch {
		case answer == "":
			return nil
		case strings.EqualFold(answer, "abort"):
			return fmt.Errorf("manual step %q aborted by user", step.Title)
		case hasLinks && strings.EqualFold(answer, "o"):
			return provision.ErrManualReopen
		default:
			// Unrelated text is never a confirmation: reject and ask again.
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintln(u.out, reject)
		}
	}
}

// Fail implements provision.UI.
func (u *UI) Fail(ctx context.Context, err error) {
	u.PrintError(err)
}

// Select is an optional typed widget (not part of provision.UI): it asks the
// user to pick exactly one of options, with defaultValue pre-selected.
// Interactive mode uses a Huh select; other modes print a numbered list and
// accept a number, the literal value, or an empty line for the default.
func (u *UI) Select(ctx context.Context, title string, options []string, defaultValue string) (string, error) {
	if len(options) == 0 {
		return "", fmt.Errorf("terminalui: Select called with no options")
	}
	if u.mode == ModeInteractive {
		return u.selectInteractive(ctx, title, options, defaultValue)
	}
	indent := u.stageIndent()
	u.writeText(title, indent, u.pal.amber, true)
	for i, o := range options {
		u.writeText(fmt.Sprintf("%d. %s", i+1, o), indent+"  ", u.pal.text, false)
	}
	defIdx := indexOf(options, defaultValue)
	for {
		prompt := fmt.Sprintf("Enter a number 1-%d:", len(options))
		if defIdx >= 0 {
			prompt = fmt.Sprintf("Enter a number 1-%d [%d]:", len(options), defIdx+1)
		}
		u.writePrompt(prompt, " ")
		line, err := u.readLine(ctx)
		if err != nil {
			return "", err
		}
		line = strings.TrimSpace(line)
		if line == "" && defIdx >= 0 {
			return options[defIdx], nil
		}
		if n, err := strconv.Atoi(line); err == nil && n >= 1 && n <= len(options) {
			return options[n-1], nil
		}
		if idx := indexOf(options, line); idx >= 0 {
			return options[idx], nil
		}
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintln(u.out, "Please enter a listed number (or the exact value).")
	}
}

// MultiSelect is an optional typed widget (not part of provision.UI): it
// asks the user to pick any subset of options. Interactive mode uses a Huh
// multi-select; other modes print a numbered checklist and accept
// comma-separated numbers, an empty line (keep the shown defaults) or
// "none" (clear the selection).
func (u *UI) MultiSelect(ctx context.Context, title string, options []string, defaults []string) ([]string, error) {
	if len(options) == 0 {
		return nil, fmt.Errorf("terminalui: MultiSelect called with no options")
	}
	if u.mode == ModeInteractive {
		return u.multiSelectInteractive(ctx, title, options, defaults)
	}
	indent := u.stageIndent()
	u.writeText(title, indent, u.pal.amber, true)
	for i, o := range options {
		mark := " "
		if indexOf(defaults, o) >= 0 {
			mark = "x"
		}
		u.writeText(fmt.Sprintf("%d. [%s] %s", i+1, mark, o), indent+"  ", u.pal.text, false)
	}
	for {
		u.writePrompt("Enter numbers comma-separated (empty keeps the shown selection, 'none' clears):", " ")
		line, err := u.readLine(ctx)
		if err != nil {
			return nil, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			return append([]string(nil), defaults...), nil
		}
		if strings.EqualFold(line, "none") {
			return nil, nil
		}
		var picked []string
		valid := true
		for _, part := range strings.Split(line, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil || n < 1 || n > len(options) {
				//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
				fmt.Fprintf(u.out, "Invalid selection %q (numbers 1-%d).\n", strings.TrimSpace(part), len(options))
				valid = false
				break
			}
			picked = append(picked, options[n-1])
		}
		if valid {
			return picked, nil
		}
	}
}

// Hidden is an optional typed widget (not part of provision.UI): it reads a
// secret with no echo. The decision is based on stdin, not on the display
// mode: whenever stdin is a terminal the secret is read from it with echo
// disabled — interactive mode uses a masked Huh input, other modes (accessible,
// TERM=dumb, or stdout redirected to a file or pipe) read the TTY directly.
// When the UI output is not a terminal the prompt is written to errOut
// (stderr by default) so it stays visible. Piped or redirected stdin is
// always refused: a secret must never be read from a pipe or file where it
// could be echoed or captured. The value is returned to the caller only; it
// is never written to any output.
func (u *UI) Hidden(ctx context.Context, prompt string) (string, error) {
	if u.readSecret != nil {
		u.writePrompt(prompt, " ")
		return u.readSecret()
	}
	f, ok := u.rawIn.(*os.File)
	if !ok || !term.IsTerminal(f.Fd()) {
		return "", errNonTerminalSecret
	}
	if u.mode == ModeInteractive {
		return u.hiddenInteractive(ctx, prompt)
	}
	u.hiddenMu.Lock()
	defer u.hiddenMu.Unlock()
	// The prompt goes to the UI output when it is a terminal; otherwise to
	// errOut so the user still sees it when stdout is redirected.
	w := io.Writer(u.out)
	if !term.IsTerminal(u.out.Fd()) {
		w = u.errOut
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintln(w, "note: stdout is not a terminal; the hidden prompt is shown here on stderr (input is never echoed).")
	}
	//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
	fmt.Fprintf(w, "%s ", prompt)
	line, err := u.readPasswordCtx(ctx, f)
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		// End the prompt line once the read completed (success or error),
		// but not on cancellation, matching the historic behavior.
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintln(w)
	}
	return line, err
}

// Note is an optional typed widget (not part of provision.UI): it prints a
// semantically labeled line (INFO / OK / WARN / ERROR).
func (u *UI) Note(ctx context.Context, kind, message string) {
	prefix := map[string]string{
		NoteInfo:    "INFO",
		NoteSuccess: "OK",
		NoteWarning: "WARN",
		NoteError:   "ERROR",
	}[kind]
	if prefix == "" {
		prefix = "INFO"
	}
	color := u.pal.muted
	switch kind {
	case NoteSuccess:
		color = u.pal.ok
	case NoteWarning:
		color = u.pal.amber
	case NoteError:
		color = u.pal.err
	}
	// Preserve the historic short plain form for scripts, but use the same
	// wrapping path for color output and long messages.
	if !u.color && !messageTooLong(message, u.width) {
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintf(u.out, "%s %s\n", prefix, message)
		return
	}
	u.writeLabel(prefix, message, color, false)
}

// ReportStage is an optional typed widget (not part of provision.UI): it
// renders one provisioning stage transition. status is one of "started",
// "done", "failed", "interrupted", "skipped"; detail carries an optional
// error line for "failed". The engine may call it directly (see
// docs/terminal.md); today the LogWriter bridge derives the same calls from
// the engine's progress log.
func (u *UI) ReportStage(ctx context.Context, id, status, detail string) {
	u.stages.report(id, status, detail)
}

// LogWriter returns an io.Writer to install as provision.Deps.Log. Engine
// progress lines ("step <id>: started|done|failed|interrupted|already done")
// are rendered as numbered stages on the UI output; every other line is
// forwarded to next only in verbose mode. It is a temporary bridge until the
// engine calls ReportStage directly (see docs/terminal.md).
func (u *UI) LogWriter(next io.Writer) io.Writer {
	return u.stages.logWriter(next)
}

// readPasswordCtx reads one line from the TTY f with echo disabled, honoring
// ctx cancellation. The read is cancellable on every supported platform
// (see readpassword_*.go): the terminal state is restored before return on
// every path — including Ctrl-C, which the entrypoint maps to ctx
// cancellation — and no reader goroutine is left blocked on the terminal to
// steal the next prompt's input.
func (u *UI) readPasswordCtx(ctx context.Context, f *os.File) (string, error) {
	line, err := readPasswordTTY(ctx, f)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func (u *UI) readLine(ctx context.Context) (string, error) {
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := u.in.ReadString('\n')
		ch <- result{line: line, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil && r.line == "" {
			return "", r.err
		}
		if u.mode == ModePlain {
			// No terminal echo reaches the output in plain mode (pipes,
			// files, CI): end the prompt line ourselves so captures stay
			// readable. TTY modes rely on the terminal echo instead.
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintln(u.out)
		}
		return strings.TrimRight(r.line, "\r\n"), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func indexOf(list []string, value string) int {
	for i, v := range list {
		if v == value {
			return i
		}
	}
	return -1
}

package terminalui

import (
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mistral-review/cli/internal/provision"
)

// Stage statuses accepted by UI.ReportStage and produced by the log bridge.
const (
	StageStarted     = "started"
	StageDone        = "done"
	StageFailed      = "failed"
	StageInterrupted = "interrupted"
	StageSkipped     = "skipped"
)

// defaultStageNames maps step ids to user-facing stage names.
var defaultStageNames = map[string]string{
	provision.StepPreflight: "Preflight",
	provision.StepConfig:    "Configuration",
	provision.StepRelease:   "Release",
	provision.StepGitHubApp: "GitHub App",
	provision.StepDeploy:    "Deployment",
	provision.StepSecrets:   "Secrets",
	provision.StepWebhook:   "Webhook",
	provision.StepTrigger:   "Trigger",
	provision.StepHookURL:   "Hook URL",
	provision.StepInstall:   "Install",
	provision.StepVerify:    "Verify",
}

// shortStageNames keeps the verbose resume inventory compact. The default
// resume summary carries no per-stage names at all.
var shortStageNames = map[string]string{
	provision.StepPreflight: "Preflight",
	provision.StepConfig:    "Config",
	provision.StepRelease:   "Release",
	provision.StepGitHubApp: "GitHub App",
	provision.StepDeploy:    "Deploy",
	provision.StepSecrets:   "Secrets",
	provision.StepWebhook:   "Webhook",
	provision.StepTrigger:   "Trigger",
	provision.StepHookURL:   "Hook URL",
	provision.StepInstall:   "Install",
	provision.StepVerify:    "Verify",
}

// stepLogPattern matches the engine's progress log lines, e.g.
// "step preflight: started (attempt 1)" or "step deploy: failed: boom".
var stepLogPattern = regexp.MustCompile(`^step ([a-z_]+): (started|done|failed|interrupted|already done|skipped)\s*:?\s*(.*)$`)

// stageTracker renders numbered stages with elapsed time. Skipped stages are
// buffered instead of printed individually: a resume therefore costs one
// compact line, however many completed stages it encounters.
type stageTracker struct {
	u *UI

	mu         sync.Mutex
	steps      []string
	names      map[string]string
	activeID   string
	startedAt  map[string]time.Time
	skipped    []string
	skippedSet map[string]bool
	seenActive bool
}

func newStageTracker(u *UI) *stageTracker {
	return &stageTracker{
		u:          u,
		steps:      append([]string(nil), provision.SetupSteps...),
		names:      defaultStageNames,
		startedAt:  map[string]time.Time{},
		skippedSet: map[string]bool{},
	}
}

func (t *stageTracker) setSteps(steps []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.steps = append([]string(nil), steps...)
}

// active returns the id of the stage currently in progress, or "".
func (t *stageTracker) active() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.activeID
}

// flush emits a trailing aggregate skip line after the engine returns.
func (t *stageTracker) flush() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.flushSkippedLocked("")
}

// report renders one stage transition.
func (t *stageTracker) report(id, status, detail string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	name := t.names[id]
	if name == "" {
		name = humanize(id)
	}
	if status == StageSkipped {
		if !t.skippedSet[id] {
			t.skippedSet[id] = true
			t.skipped = append(t.skipped, id)
		}
		return
	}

	// A new active stage is the natural boundary for the resume summary.
	// The upcoming stage name lets the summary say where the run resumes.
	upcoming := ""
	if status == StageStarted {
		upcoming = name
	}
	t.flushSkippedLocked(upcoming)
	idx := -1
	for i, s := range t.steps {
		if s == id {
			idx = i
			break
		}
	}
	var header string
	if idx >= 0 {
		header = fmt.Sprintf("[%d/%d] %s", idx+1, len(t.steps), name)
	} else {
		header = name
	}
	elapsed := func() string {
		start, ok := t.startedAt[id]
		if !ok {
			return ""
		}
		return " (" + formatElapsed(t.u.now().Sub(start)) + ")"
	}

	switch status {
	case StageStarted:
		t.seenActive = true
		t.activeID = id
		t.startedAt[id] = t.u.now()
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintf(t.u.out, "\n%s\n", t.renderHeader(header))
	case StageDone:
		t.activeID = ""
		if t.u.decorative() {
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintf(t.u.out, "%s %s%s\n", t.renderOK("  ✓"), name, elapsed())
		} else {
			// Keep the historic plain marker for scripted transcripts.
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintf(t.u.out, "%s %s%s\n", t.renderOK("  OK  "), name, elapsed())
		}
	case StageFailed:
		t.activeID = ""
		// UI.Fail has already printed the complete error. Only add detail
		// here for direct ReportStage users in verbose mode.
		if t.u.decorative() {
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintf(t.u.out, "%s %s%s\n", t.renderErr("  ✗"), name, elapsed())
		} else {
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintf(t.u.out, "%s %s%s\n", t.renderErr("  ERROR"), name, elapsed())
		}
		if t.u.verbose && detail != "" {
			t.u.writeText(detail, "  ", t.u.pal.err, false)
		}
	case StageInterrupted:
		t.activeID = ""
		separator := t.u.symbol("—", "-")
		if t.u.decorative() {
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintf(t.u.out, "%s %s%s %s interrupted; rerun the command to resume\n", t.renderWarn("  STOP"), name, elapsed(), separator)
		} else {
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintf(t.u.out, "%s %s%s %s interrupted; rerun the command to resume\n", t.renderWarn("  STOP "), name, elapsed(), separator)
		}
	}
}

// flushSkippedLocked writes at most one default line and clears the buffer.
// The caller holds t.mu. upcoming is the display name of the stage about to
// start, or "" once the engine has returned. The default line is one short
// resume summary with no per-stage inventory; verbose mode appends the
// completed stage names. fitLine protects narrow terminals from wrapping.
func (t *stageTracker) flushSkippedLocked(upcoming string) {
	if len(t.skipped) == 0 {
		return
	}
	count := fmt.Sprintf("%d steps", len(t.skipped))
	if len(t.skipped) == 1 {
		count = "1 step"
	}
	separator := ": "
	if t.u.decorative() {
		separator = " · "
	}
	var line string
	switch {
	case upcoming != "" && !t.seenActive:
		line = "Resuming at " + upcoming + separator + count + " complete"
	case len(t.steps) > 0 && len(t.skipped) == len(t.steps):
		line = "All " + count + " already complete"
	default:
		line = count + " already complete"
	}
	if t.u.verbose {
		// Verbose users explicitly asked for detail: append the completed
		// stage names and allow the line to wrap instead of truncating.
		names := make([]string, 0, len(t.skipped))
		for _, id := range t.skipped {
			name := shortStageNames[id]
			if name == "" {
				name = humanize(id)
			}
			names = append(names, name)
		}
		line += " (" + strings.Join(names, ", ") + ")"
		t.u.writeText(line, "", t.u.pal.muted, false)
	} else {
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintln(t.u.out, t.u.paint(t.u.fitLine(line), t.u.pal.muted, false))
	}
	t.skipped = nil
	t.skippedSet = map[string]bool{}
}

// The render helpers return the plain string when color is disabled: plain
// mode must never emit ANSI sequences, whatever the process's global Lip Gloss
// profile is.
func (t *stageTracker) renderHeader(s string) string {
	return t.u.paint(t.u.symbol("→ ", "> ")+s, t.u.pal.amber, true)
}

func (t *stageTracker) renderOK(s string) string {
	return t.u.paint(s, t.u.pal.ok, true)
}

func (t *stageTracker) renderErr(s string) string {
	return t.u.paint(s, t.u.pal.err, true)
}

func (t *stageTracker) renderWarn(s string) string {
	return t.u.paint(s, t.u.pal.amber, true)
}

// logWriter returns an io.Writer that watches the engine's progress log and
// renders stage transitions. Step lines are consumed (rendered as stages);
// every other line is forwarded to next only when verbose is set.
func (t *stageTracker) logWriter(next io.Writer) io.Writer {
	return &stageLogWriter{t: t, next: next}
}

// stageLogWriter buffers partial writes and processes complete lines.
type stageLogWriter struct {
	t    *stageTracker
	next io.Writer

	mu  sync.Mutex
	buf string
}

func (w *stageLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf += string(p)
	for {
		line, rest, found := strings.Cut(w.buf, "\n")
		if !found {
			break
		}
		w.buf = rest
		w.handleLine(strings.TrimRight(line, "\r"))
	}
	return len(p), nil
}

func (w *stageLogWriter) handleLine(line string) {
	if m := stepLogPattern.FindStringSubmatch(line); m != nil {
		id, word, detail := m[1], m[2], strings.TrimSpace(m[3])
		status := map[string]string{
			"started":      StageStarted,
			"done":         StageDone,
			"failed":       StageFailed,
			"interrupted":  StageInterrupted,
			"already done": StageSkipped,
			"skipped":      StageSkipped,
		}[word]
		if status != "" {
			w.t.report(id, status, detail)
		}
		if w.t.u.verbose && w.next != nil {
			//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
			fmt.Fprintln(w.next, line)
		}
		return
	}
	if w.t.u.verbose && w.next != nil {
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintln(w.next, line)
	}
}

// humanize turns a step id like "github_app" into "Github App".
func humanize(id string) string {
	parts := strings.Split(id, "_")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, " ")
}

// formatElapsed renders a stage duration concisely.
func formatElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	m := int(d / time.Minute)
	s := int(d%time.Minute) / int(time.Second)
	return fmt.Sprintf("%dm%02ds", m, s)
}

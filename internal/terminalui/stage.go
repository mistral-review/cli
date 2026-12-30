package terminalui

import (
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/lipgloss"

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

// stepLogPattern matches the engine's progress log lines, e.g.
// "step preflight: started (attempt 1)" or "step deploy: failed: boom".
var stepLogPattern = regexp.MustCompile(`^step ([a-z_]+): (started|done|failed|interrupted|already done)\s*:?\s*(.*)$`)

// stageTracker renders numbered stages with elapsed time. It is driven
// either by UI.ReportStage (the optional engine integration) or by the
// LogWriter bridge that watches provision.Deps.Log.
type stageTracker struct {
	u *UI

	mu        sync.Mutex
	steps     []string
	names     map[string]string
	activeID  string
	startedAt map[string]time.Time
}

func newStageTracker(u *UI) *stageTracker {
	return &stageTracker{
		u:         u,
		steps:     append([]string(nil), provision.SetupSteps...),
		names:     defaultStageNames,
		startedAt: map[string]time.Time{},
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

// report renders one stage transition.
func (t *stageTracker) report(id, status, detail string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	idx := -1
	for i, s := range t.steps {
		if s == id {
			idx = i
			break
		}
	}
	name := t.names[id]
	if name == "" {
		name = humanize(id)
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
		t.activeID = id
		t.startedAt[id] = t.u.now()
		fmt.Fprintf(t.u.out, "\n%s\n", t.renderHeader(header))
	case StageDone:
		t.activeID = ""
		fmt.Fprintf(t.u.out, "%s %s%s\n", t.renderOK("  OK  "), name, elapsed())
	case StageFailed:
		t.activeID = ""
		// The engine's UI.Fail already printed the error line; the marker
		// stays concise.
		fmt.Fprintf(t.u.out, "%s %s%s\n", t.renderErr("  ERROR"), name, elapsed())
	case StageInterrupted:
		t.activeID = ""
		fmt.Fprintf(t.u.out, "%s %s%s — interrupted; rerun the command to resume\n", t.renderWarn("  STOP "), name, elapsed())
	case StageSkipped:
		fmt.Fprintf(t.u.out, "%s %s (already completed)\n", t.renderDim("  SKIP "), name)
	}
}

// The render helpers return the plain string when color is disabled: plain
// mode must never emit ANSI sequences, whatever the process's global
// Lip Gloss profile is.
func (t *stageTracker) renderHeader(s string) string {
	if !t.u.color {
		return s
	}
	return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6")).Render(s)
}

func (t *stageTracker) renderOK(s string) string {
	if !t.u.color {
		return s
	}
	return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("2")).Render(s)
}

func (t *stageTracker) renderErr(s string) string {
	if !t.u.color {
		return s
	}
	return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("1")).Render(s)
}

func (t *stageTracker) renderWarn(s string) string {
	if !t.u.color {
		return s
	}
	return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("3")).Render(s)
}

func (t *stageTracker) renderDim(s string) string {
	if !t.u.color {
		return s
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Render(s)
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
		}[word]
		if status != "" {
			w.t.report(id, status, detail)
		}
		if w.t.u.verbose && w.next != nil {
			fmt.Fprintln(w.next, line)
		}
		return
	}
	if w.t.u.verbose && w.next != nil {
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

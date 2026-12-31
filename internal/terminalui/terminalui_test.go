package terminalui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/mistral-review/cli/internal/provision"
)

// newPlainUI returns a UI in ModePlain (non-TTY streams) writing to out.
func newPlainUI(in io.Reader, out *bytes.Buffer) *UI {
	u := New(in, out)
	if u.Mode() != ModePlain {
		panic("expected ModePlain for non-TTY streams, got " + u.Mode().String())
	}
	return u
}

func TestDetectModeNonTTY(t *testing.T) {
	var out bytes.Buffer
	u := New(strings.NewReader(""), &out)
	if u.Mode() != ModePlain {
		t.Errorf("mode = %v, want plain", u.Mode())
	}
	if StdinIsTerminal(strings.NewReader("")) {
		t.Error("StdinIsTerminal(strings.Reader) = true, want false")
	}
}

func TestPlainConfirmAndAsk(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("y\n\noctocat\nmaybe\nn\n"), &out)
	ctx := context.Background()

	ok, err := u.Confirm(ctx, "Continue?")
	if err != nil || !ok {
		t.Errorf("Confirm = %v, %v; want true, nil", ok, err)
	}
	// Empty line accepts the default.
	v, err := u.Ask(ctx, "Owner", "default-owner")
	if err != nil || v != "default-owner" {
		t.Errorf("Ask = %q, %v; want default-owner", v, err)
	}
	v, err = u.Ask(ctx, "Login", "")
	if err != nil || v != "octocat" {
		t.Errorf("Ask = %q, %v; want octocat", v, err)
	}
	// Invalid answer reprompts, then "n" declines.
	ok, err = u.Confirm(ctx, "Sure?")
	if err != nil || ok {
		t.Errorf("Confirm = %v, %v; want false, nil", ok, err)
	}
	outStr := out.String()
	if !strings.Contains(outStr, "Please answer y or n.") {
		t.Errorf("missing reprompt hint:\n%s", outStr)
	}
	if strings.Contains(outStr, "\x1b") {
		t.Errorf("plain mode emitted ANSI sequences:\n%q", outStr)
	}
}

func TestPlainConfirmDefaultsToNo(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("\n"), &out)
	ok, err := u.Confirm(context.Background(), "Deploy?")
	if err != nil || ok {
		t.Errorf("Confirm with empty answer = %v, %v; want false (safe default), nil", ok, err)
	}
}

func TestReadLineCancellation(t *testing.T) {
	// A pipe with no writer blocks forever on read; ctx cancellation must
	// still release the prompt.
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()
	var out bytes.Buffer
	u := newPlainUI(pr, &out)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := u.Confirm(ctx, "Blocked?")
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("prompt did not return after ctx cancellation")
	}
}

func TestHiddenRefusedOnNonTTY(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("secret-on-stdin\n"), &out)
	_, err := u.Hidden(context.Background(), "Key:")
	if err == nil {
		t.Fatal("Hidden on non-TTY succeeded, want refusal")
	}
	if !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
		t.Errorf("error should point to the environment variable: %v", err)
	}
	if strings.Contains(out.String(), "secret-on-stdin") {
		t.Errorf("secret from stdin leaked into output:\n%s", out.String())
	}
}

func TestHiddenNeverEchoes(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	u.readSecret = func() (string, error) { return "super-secret-key", nil }
	v, err := u.Hidden(context.Background(), "Key:")
	if err != nil || v != "super-secret-key" {
		t.Errorf("Hidden = %q, %v", v, err)
	}
	if strings.Contains(out.String(), "super-secret-key") {
		t.Errorf("hidden value echoed to output:\n%s", out.String())
	}
}

// TestSyncWriterFdForwarding covers the TTY-detection contract the Huh forms
// rely on: bubbletea asserts the form output to term.File and, on Windows,
// enables virtual-terminal processing on the returned handle. A wrapper that
// hides the descriptor would silently disable both.
func TestSyncWriterFdForwarding(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sw := newSyncWriter(f)
	if sw.Fd() != f.Fd() {
		t.Errorf("Fd = %d, want the wrapped file's %d", sw.Fd(), f.Fd())
	}
	// Compile-time proof that bubbletea's type assertion succeeds.
	var _ term.File = sw

	// A non-file writer must report an invalid descriptor that every TTY
	// check treats as "not a terminal" (no panic, no false positive).
	buf := newSyncWriter(&bytes.Buffer{})
	if buf.Fd() != invalidFd {
		t.Errorf("Fd = %#x, want invalidFd %#x", buf.Fd(), invalidFd)
	}
	if term.IsTerminal(buf.Fd()) {
		t.Error("invalid descriptor reported as a terminal")
	}
}

// TestSyncWriterCloseIsNoOp guards the shared writer: bubbletea's renderer
// may close its output, and doing so must never close the underlying stream
// the UI and stage tracker still write to.
func TestSyncWriterCloseIsNoOp(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sw := newSyncWriter(f)
	if err := sw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := sw.Write([]byte("still-open")); err != nil {
		t.Errorf("write through syncWriter after Close failed: %v", err)
	}
	if _, err := f.WriteString("-direct"); err != nil {
		t.Errorf("underlying file was closed by syncWriter.Close: %v", err)
	}
}

// overlapDetectWriter fails the test if two Write calls ever overlap,
// which is exactly what syncWriter's mutex must prevent.
type overlapDetectWriter struct {
	active     atomic.Int32
	overlapped atomic.Bool
	buf        bytes.Buffer
}

func (w *overlapDetectWriter) Write(p []byte) (int, error) {
	if w.active.Add(1) > 1 {
		w.overlapped.Store(true)
	}
	time.Sleep(time.Millisecond) // widen the race window
	n, err := w.buf.Write(p)
	w.active.Add(-1)
	return n, err
}

func TestSyncWriterSerializesConcurrentWrites(t *testing.T) {
	w := &overlapDetectWriter{}
	sw := newSyncWriter(w)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				fmt.Fprintf(sw, "goroutine-%d-write-%d\n", g, i)
			}
		}(g)
	}
	wg.Wait()
	if w.overlapped.Load() {
		t.Error("concurrent writes overlapped: syncWriter did not serialize them")
	}
	if got := strings.Count(w.buf.String(), "\n"); got != 8*50 {
		t.Errorf("wrote %d complete lines, want %d", got, 8*50)
	}
}

// TestSyncWriterFdConcurrentWithFileClose is the regression test for the
// CI data race: bubbletea's checkResize goroutines can call Fd after a form
// returns, concurrently with the caller closing the underlying *os.File.
// os.File.Close writes the internal descriptor field and os.File.Fd reads it
// without synchronization, so Fd must return the constructor snapshot and
// never dereference the file. Running under -race, any regression that
// reintroduces a post-construction f.Fd() call fails here.
func TestSyncWriterFdConcurrentWithFileClose(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	sw := newSyncWriter(f)
	want := f.Fd()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if got := sw.Fd(); got != want {
						t.Errorf("Fd = %d, want snapshot %d", got, want)
						return
					}
				}
			}
		}()
	}
	// Close the underlying file while the Fd goroutines are running: this
	// is the exact interleaving that raced before the snapshot fix.
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(stop)
	wg.Wait()
	// The snapshot remains stable even after the file is closed.
	if got := sw.Fd(); got != want {
		t.Errorf("Fd after Close = %d, want snapshot %d", got, want)
	}
}

func TestSelectPlain(t *testing.T) {
	var out bytes.Buffer
	// "2" picks the second option; then empty line keeps the default;
	// then a literal value; then an invalid answer reprompts.
	u := newPlainUI(strings.NewReader("2\n\norg\n9\n1\n"), &out)
	ctx := context.Background()
	opts := []string{"user", "org"}

	v, err := u.Select(ctx, "Owner type", opts, "user")
	if err != nil || v != "org" {
		t.Errorf("Select = %q, %v; want org", v, err)
	}
	v, err = u.Select(ctx, "Owner type", opts, "user")
	if err != nil || v != "user" {
		t.Errorf("Select default = %q, %v; want user", v, err)
	}
	v, err = u.Select(ctx, "Owner type", opts, "user")
	if err != nil || v != "org" {
		t.Errorf("Select literal = %q, %v; want org", v, err)
	}
	v, err = u.Select(ctx, "Owner type", opts, "user")
	if err != nil || v != "user" {
		t.Errorf("Select after invalid = %q, %v; want user", v, err)
	}
	outStr := out.String()
	if !strings.Contains(outStr, "Please enter a listed number") {
		t.Errorf("missing invalid-selection hint:\n%s", outStr)
	}
	if strings.Contains(outStr, "\x1b") {
		t.Errorf("plain mode emitted ANSI sequences:\n%q", outStr)
	}
}

func TestMultiSelectPlain(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("1,3\n\nnone\n7\n2\n"), &out)
	ctx := context.Background()
	opts := []string{"opened", "reopened", "synchronize"}

	got, err := u.MultiSelect(ctx, "PR actions", opts, []string{"opened"})
	if err != nil || len(got) != 2 || got[0] != "opened" || got[1] != "synchronize" {
		t.Errorf("MultiSelect = %v, %v; want [opened synchronize]", got, err)
	}
	// Empty line keeps the shown defaults.
	got, err = u.MultiSelect(ctx, "PR actions", opts, []string{"opened"})
	if err != nil || len(got) != 1 || got[0] != "opened" {
		t.Errorf("MultiSelect default = %v, %v; want [opened]", got, err)
	}
	// "none" clears.
	got, err = u.MultiSelect(ctx, "PR actions", opts, []string{"opened"})
	if err != nil || len(got) != 0 {
		t.Errorf("MultiSelect none = %v, %v; want empty", got, err)
	}
	// Invalid number reprompts, then "2" picks reopened.
	got, err = u.MultiSelect(ctx, "PR actions", opts, nil)
	if err != nil || len(got) != 1 || got[0] != "reopened" {
		t.Errorf("MultiSelect after invalid = %v, %v; want [reopened]", got, err)
	}
	if strings.Contains(out.String(), "\x1b") {
		t.Errorf("plain mode emitted ANSI sequences:\n%q", out.String())
	}
}

func TestManualConfirmAndAbort(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("\nabort\n"), &out)
	ctx := context.Background()
	step := provision.ManualStep{
		Title:        "Create the secrets",
		Instructions: []string{"Open Studio", "Paste the values"},
		Links:        []provision.Link{{Label: "Open Studio", URL: "https://example.example/studio"}},
		ConfirmLabel: "I created the secrets",
	}
	if err := u.Manual(ctx, step); err != nil {
		t.Errorf("Manual with Enter = %v, want nil", err)
	}
	if err := u.Manual(ctx, step); err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Errorf("Manual with abort = %v, want abort error", err)
	}
	outStr := out.String()
	for _, want := range []string{"Manual: Create the secrets", "1. Open Studio", "2. Paste the values", "Open Studio: https://example.example/studio", "I created the secrets"} {
		if !strings.Contains(outStr, want) {
			t.Errorf("manual block missing %q:\n%s", want, outStr)
		}
	}
	if strings.Contains(outStr, "MANUAL STEP") || strings.Contains(outStr, "===") {
		t.Errorf("manual block retained heavy framing:\n%s", outStr)
	}
}

func TestFailAndNote(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	ctx := context.Background()
	u.Fail(ctx, errors.New("boom"))
	u.Note(ctx, NoteWarning, "careful")
	u.Note(ctx, NoteSuccess, "done")
	u.Note(ctx, "bogus-kind", "fallback")
	outStr := out.String()
	for _, want := range []string{"ERROR: boom", "WARN careful", "OK done", "INFO fallback"} {
		if !strings.Contains(outStr, want) {
			t.Errorf("output missing %q:\n%s", want, outStr)
		}
	}
	if strings.Contains(outStr, "\x1b") {
		t.Errorf("plain mode emitted ANSI sequences:\n%q", outStr)
	}
}

// fakeClock is a manually advanced clock for deterministic stage timings.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func TestStageTrackerRendering(t *testing.T) {
	var out, logBuf bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	clock := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	u.now = clock.Now
	lw := u.LogWriter(&logBuf)

	lw.Write([]byte("step preflight: started (attempt 1)\n"))
	clock.Advance(1500 * time.Millisecond)
	u.Show(context.Background(), "Checking required tools.")
	lw.Write([]byte("step preflight: done\n"))
	lw.Write([]byte("step config: started (attempt 1)\n"))
	clock.Advance(2 * time.Second)
	lw.Write([]byte("step config: failed: boom\n"))
	lw.Write([]byte("step release: already done, skipping\n"))
	lw.Write([]byte("step deploy: started (attempt 1)\n"))
	lw.Write([]byte("step deploy: interrupted\n"))
	// Non-step lines are suppressed unless verbose.
	lw.Write([]byte("error: could not persist state: x\n"))

	outStr := out.String()
	for _, want := range []string{
		"[1/11] Preflight",
		"OK   Preflight (1.5s)",
		"[2/11] Configuration",
		"ERROR Configuration (2.0s)",
		"1 step already complete",
		"[5/11] Deployment",
		"STOP  Deployment (0.0s) - interrupted; rerun the command to resume",
	} {
		if !strings.Contains(outStr, want) {
			t.Errorf("stage output missing %q:\n%s", want, outStr)
		}
	}
	if strings.Contains(outStr, "Checking required tools") {
		t.Errorf("routine narration should be hidden unless verbose:\n%s", outStr)
	}
	if strings.Contains(outStr, "SKIP") {
		t.Errorf("skipped stages should be aggregated, not repeated:\n%s", outStr)
	}
	if strings.Contains(outStr, "could not persist") {
		t.Errorf("non-step log line should be suppressed by default:\n%s", outStr)
	}
	if logBuf.Len() != 0 {
		t.Errorf("non-verbose log writer forwarded lines: %q", logBuf.String())
	}
	if strings.Contains(outStr, "\x1b") {
		t.Errorf("plain mode emitted ANSI sequences:\n%q", outStr)
	}
}

func TestStageLogWriterVerbose(t *testing.T) {
	var out, logBuf bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	u.SetVerbose(true)
	lw := u.LogWriter(&logBuf)
	lw.Write([]byte("step preflight: started (attempt 1)\n"))
	lw.Write([]byte("$ mistral apps deploy --organization org\n"))
	if !strings.Contains(logBuf.String(), "step preflight: started") {
		t.Errorf("verbose should forward step lines: %q", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "$ mistral apps deploy") {
		t.Errorf("verbose should forward subprocess lines: %q", logBuf.String())
	}
	// Partial writes are buffered until the newline arrives.
	lw.Write([]byte("step pre"))
	lw.Write([]byte("flight: done\n"))
	if !strings.Contains(out.String(), "OK   Preflight") {
		t.Errorf("partial-line buffering broken:\n%s", out.String())
	}
}

func TestReportStageDirect(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	u.now = func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	ctx := context.Background()
	u.ReportStage(ctx, provision.StepPreflight, StageStarted, "")
	u.ReportStage(ctx, provision.StepPreflight, StageDone, "")
	u.ReportStage(ctx, "custom_step", StageStarted, "")
	if !strings.Contains(out.String(), "[1/11] Preflight") {
		t.Errorf("missing numbered stage:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Custom Step") {
		t.Errorf("unknown step id should be humanized:\n%s", out.String())
	}
}

func TestSetStepsUpdateSubset(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	u.SetSteps([]string{provision.StepPreflight, provision.StepRelease, provision.StepDeploy, provision.StepSecrets, provision.StepVerify})
	u.ReportStage(context.Background(), provision.StepDeploy, StageStarted, "")
	if !strings.Contains(out.String(), "[3/5] Deployment") {
		t.Errorf("update subset numbering wrong:\n%s", out.String())
	}
}

// TestTranscriptNormalFlow checks a scripted normal flow in plain mode:
// numbered stages, safe defaults, compact markers and no ANSI. Detailed
// golden coverage for the new resume rendering lives in render_test.go.
func TestTranscriptNormalFlow(t *testing.T) {
	var out, logBuf bytes.Buffer
	stdin := strings.NewReader("y\noctocat\n")
	u := newPlainUI(stdin, &out)
	clock := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	u.now = clock.Now
	ctx := context.Background()
	lw := u.LogWriter(&logBuf)

	lw.Write([]byte("step preflight: started (attempt 1)\n"))
	u.Show(ctx, "Checking required tools and authenticated sessions (read-only).")
	clock.Advance(1200 * time.Millisecond)
	ok, err := u.Confirm(ctx, "Confirm the deployment target: organization \"Test Org\", workspace \"Test Workspace\".")
	if err != nil || !ok {
		t.Fatalf("Confirm = %v, %v", ok, err)
	}
	lw.Write([]byte("step preflight: done\n"))

	lw.Write([]byte("step config: started (attempt 1)\n"))
	clock.Advance(300 * time.Millisecond)
	v, err := u.Ask(ctx, "GitHub owner login (user or organization name)", "")
	if err != nil || v != "octocat" {
		t.Fatalf("Ask = %q, %v", v, err)
	}
	lw.Write([]byte("step config: done\n"))

	lw.Write([]byte("step release: already done, skipping\n"))
	u.Flush()

	got := out.String()
	for _, want := range []string{
		"> [1/11] Preflight",
		"Confirm the deployment target",
		"OK   Preflight (1.2s)",
		"> [2/11] Configuration",
		"GitHub owner login (user or organization name)",
		"OK   Configuration (0.3s)",
		"1 step already complete",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("transcript missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"Checking required tools", "SKIP", "already completed"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("transcript retained duplicated/routine text %q:\n%s", unwanted, got)
		}
	}
	if strings.Contains(got, "\x1b") {
		t.Errorf("transcript contains ANSI sequences: %q", got)
	}
}

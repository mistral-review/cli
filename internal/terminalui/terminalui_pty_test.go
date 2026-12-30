//go:build darwin || linux

package terminalui

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// hiddenResult carries one Hidden call's outcome out of its goroutine.
type hiddenResult struct {
	v   string
	err error
}

func callHidden(u *UI, ctx context.Context, prompt string) chan hiddenResult {
	ch := make(chan hiddenResult, 1)
	go func() {
		v, err := u.Hidden(ctx, prompt)
		ch <- hiddenResult{v, err}
	}()
	return ch
}

func awaitHidden(t *testing.T, ch chan hiddenResult) hiddenResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("Hidden did not return within 10s")
		return hiddenResult{}
	}
}

// waitFor polls cond until it holds, failing the test after 5s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// readAvailable collects everything f receives within timeout.
func readAvailable(t *testing.T, f *os.File, timeout time.Duration) string {
	t.Helper()
	fd := int(f.Fd())
	deadline := time.Now().Add(timeout)
	var out []byte
	buf := make([]byte, 1024)
	for time.Now().Before(deadline) {
		ready, err := pollReadable(fd, 100*time.Millisecond)
		if err != nil {
			t.Fatalf("poll: %v", err)
		}
		if !ready {
			continue
		}
		n, err := unix.Read(fd, buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err != nil && n == 0 {
			break
		}
	}
	return string(out)
}

// readLineFrom reads one newline-terminated line from f within timeout. It
// proves that no abandoned reader is holding the terminal: a stale blocked
// reader would consume the line and this read would time out.
func readLineFrom(t *testing.T, f *os.File, timeout time.Duration) string {
	t.Helper()
	fd := int(f.Fd())
	deadline := time.Now().Add(timeout)
	var line []byte
	buf := make([]byte, 256)
	for time.Now().Before(deadline) {
		ready, err := pollReadable(fd, 100*time.Millisecond)
		if err != nil {
			t.Fatalf("poll: %v", err)
		}
		if !ready {
			continue
		}
		n, err := unix.Read(fd, buf)
		if n > 0 {
			line = append(line, buf[:n]...)
			if bytes.IndexByte(line, '\n') >= 0 {
				return string(line)
			}
		}
		if err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	t.Fatalf("timed out waiting for a line on the terminal; got %q", line)
	return ""
}

// TestHiddenTTYReadWithRedirectedStdout covers the review finding that Hidden
// refused a valid terminal stdin merely because stdout was redirected: the
// secret must be read from the TTY with echo disabled, and the prompt must
// stay visible via the stderr cue instead of the redirected stdout.
func TestHiddenTTYReadWithRedirectedStdout(t *testing.T) {
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	var out, errOut bytes.Buffer
	u := New(slave, &out) // stdin is a TTY, stdout is not
	u.errOut = &errOut
	if u.Mode() != ModePlain {
		t.Fatalf("mode = %v, want plain with redirected stdout", u.Mode())
	}

	ch := callHidden(u, context.Background(), "Key:")
	waitFor(t, "echo to be disabled", func() bool { return !ptyEchoEnabled(t, slave) })
	if _, err := master.Write([]byte("s3cr3t-value\n")); err != nil {
		t.Fatalf("write secret to master: %v", err)
	}

	r := awaitHidden(t, ch)
	if r.err != nil {
		t.Fatalf("Hidden: %v", r.err)
	}
	if r.v != "s3cr3t-value" {
		t.Errorf("Hidden = %q, want %q", r.v, "s3cr3t-value")
	}
	if !ptyEchoEnabled(t, slave) {
		t.Error("echo was not restored after the hidden read")
	}
	if !strings.Contains(errOut.String(), "Key:") {
		t.Errorf("prompt missing from the stderr cue:\n%s", errOut.String())
	}
	if strings.Contains(out.String(), "Key:") {
		t.Errorf("prompt leaked into the redirected stdout:\n%s", out.String())
	}
	for name, b := range map[string]*bytes.Buffer{"stdout": &out, "stderr": &errOut} {
		if strings.Contains(b.String(), "s3cr3t-value") {
			t.Errorf("secret echoed to %s:\n%s", name, b.String())
		}
	}
	if echoed := readAvailable(t, master, 300*time.Millisecond); strings.Contains(echoed, "s3cr3t-value") {
		t.Errorf("secret echoed on the terminal: %q", echoed)
	}
}

// TestHiddenTTYReadWithTermDumb covers the other refusal from the review:
// with TERM=dumb on a real terminal the display mode is plain, but stdin is
// still a perfectly good terminal for a hidden read.
func TestHiddenTTYReadWithTermDumb(t *testing.T) {
	t.Setenv("TERM", "dumb")
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	var errOut bytes.Buffer
	u := New(slave, slave) // both streams are the terminal
	u.errOut = &errOut
	if u.Mode() != ModePlain {
		t.Fatalf("mode = %v, want plain under TERM=dumb", u.Mode())
	}

	ch := callHidden(u, context.Background(), "Key:")
	waitFor(t, "echo to be disabled", func() bool { return !ptyEchoEnabled(t, slave) })
	if _, err := master.Write([]byte("dumb-secret\n")); err != nil {
		t.Fatalf("write secret to master: %v", err)
	}

	r := awaitHidden(t, ch)
	if r.err != nil {
		t.Fatalf("Hidden: %v", r.err)
	}
	if r.v != "dumb-secret" {
		t.Errorf("Hidden = %q, want %q", r.v, "dumb-secret")
	}
	if !ptyEchoEnabled(t, slave) {
		t.Error("echo was not restored after the hidden read")
	}
	// stdout is the terminal here, so the prompt must be visible on it and
	// no stderr cue is needed.
	seen := readAvailable(t, master, 500*time.Millisecond)
	if !strings.Contains(seen, "Key:") {
		t.Errorf("prompt not visible on the terminal: %q", seen)
	}
	if strings.Contains(seen, "dumb-secret") {
		t.Errorf("secret echoed on the terminal: %q", seen)
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr cue written although stdout is a terminal: %q", errOut.String())
	}
}

// TestHiddenTTYCancelRestoresEchoAndLeavesNoStaleReader is the regression
// test for the abandoned term.ReadPassword goroutine: on cancellation (the
// Ctrl-C path, which the entrypoint maps to ctx cancellation) echo must be
// restored immediately and no reader may remain blocked on the terminal to
// steal the next prompt's input.
func TestHiddenTTYCancelRestoresEchoAndLeavesNoStaleReader(t *testing.T) {
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	var out, errOut bytes.Buffer
	u := New(slave, &out)
	u.errOut = &errOut

	ctx, cancel := context.WithCancel(context.Background())
	ch := callHidden(u, ctx, "Key:")
	waitFor(t, "echo to be disabled", func() bool { return !ptyEchoEnabled(t, slave) })
	cancel()

	select {
	case r := <-ch:
		if !errors.Is(r.err, context.Canceled) {
			t.Errorf("Hidden error = %v, want context.Canceled", r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Hidden did not return after cancellation")
	}
	if !ptyEchoEnabled(t, slave) {
		t.Error("echo was not restored after cancellation")
	}

	// Input typed after the cancelled prompt must reach the next reader
	// intact; an abandoned blocked reader would consume it instead.
	if _, err := master.Write([]byte("next-line\n")); err != nil {
		t.Fatalf("write to master: %v", err)
	}
	if got := readLineFrom(t, slave, 3*time.Second); got != "next-line\n" {
		t.Errorf("read after cancel = %q, want %q; a stale reader consumed the input", got, "next-line\n")
	}

	// A fresh hidden prompt on the same terminal still works end to end.
	ch2 := callHidden(u, context.Background(), "Key:")
	waitFor(t, "echo to be disabled again", func() bool { return !ptyEchoEnabled(t, slave) })
	if _, err := master.Write([]byte("second-secret\n")); err != nil {
		t.Fatalf("write to master: %v", err)
	}
	r := awaitHidden(t, ch2)
	if r.err != nil {
		t.Fatalf("second Hidden: %v", r.err)
	}
	if r.v != "second-secret" {
		t.Errorf("second Hidden = %q, want %q", r.v, "second-secret")
	}
	if !ptyEchoEnabled(t, slave) {
		t.Error("echo was not restored after the second hidden read")
	}
}

// TestHiddenTTYReadAccessibleMode keeps the pre-existing accessible-mode
// behavior covered now that Hidden no longer switches on the mode alone.
func TestHiddenTTYReadAccessibleMode(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("MISTRAL_REVIEW_ACCESSIBLE", "1")
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	u := New(slave, slave)
	if u.Mode() != ModeAccessible {
		t.Fatalf("mode = %v, want accessible", u.Mode())
	}

	ch := callHidden(u, context.Background(), "Key:")
	waitFor(t, "echo to be disabled", func() bool { return !ptyEchoEnabled(t, slave) })
	if _, err := master.Write([]byte("accessible-secret\n")); err != nil {
		t.Fatalf("write to master: %v", err)
	}
	r := awaitHidden(t, ch)
	if r.err != nil {
		t.Fatalf("Hidden: %v", r.err)
	}
	if r.v != "accessible-secret" {
		t.Errorf("Hidden = %q, want %q", r.v, "accessible-secret")
	}
	if !ptyEchoEnabled(t, slave) {
		t.Error("echo was not restored after the hidden read")
	}
	if seen := readAvailable(t, master, 500*time.Millisecond); !strings.Contains(seen, "Key:") {
		t.Errorf("prompt not visible on the terminal: %q", seen)
	}
}

// TestHiddenRefusesPipeStdinWithTerminalStdout guards the other side of the
// change: a piped stdin must still be refused even when a terminal is
// available on stdout, and the piped bytes must never be read as a secret.
func TestHiddenRefusesPipeStdinWithTerminalStdout(t *testing.T) {
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	if _, err := pw.Write([]byte("piped-secret\n")); err != nil {
		t.Fatal(err)
	}

	var errOut bytes.Buffer
	u := New(pr, slave) // stdin is a pipe, stdout is a terminal
	u.errOut = &errOut
	if u.Mode() != ModePlain {
		t.Fatalf("mode = %v, want plain with piped stdin", u.Mode())
	}
	_, err = u.Hidden(context.Background(), "Key:")
	if err == nil {
		t.Fatal("Hidden on piped stdin succeeded, want refusal")
	}
	if !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
		t.Errorf("refusal should point to the environment variable: %v", err)
	}
	if seen := readAvailable(t, master, 300*time.Millisecond); strings.Contains(seen, "Key:") || strings.Contains(seen, "piped-secret") {
		t.Errorf("terminal output despite refusal: %q", seen)
	}
}

// TestHiddenInteractiveFormOverPTY drives the masked Huh input end to end
// through a real PTY. It exercises the syncWriter term.File contract: with
// the descriptor forwarded, bubbletea detects the terminal, puts the input in
// raw mode and restores it on exit; the masked value must never be rendered.
func TestHiddenInteractiveFormOverPTY(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("MISTRAL_REVIEW_ACCESSIBLE", "")
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	u := New(slave, slave)
	if u.Mode() != ModeInteractive {
		t.Fatalf("mode = %v, want interactive", u.Mode())
	}

	// Drain the master so form rendering never blocks on a full PTY buffer.
	// The raw descriptor is captured up front and the goroutine is joined
	// before the files are closed, so Close never races with Fd or Read.
	masterFd := int(master.Fd())
	var mu sync.Mutex
	var drained bytes.Buffer
	stopDrain := make(chan struct{})
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		buf := make([]byte, 1024)
		for {
			select {
			case <-stopDrain:
				return
			default:
			}
			ready, err := pollReadable(masterFd, 50*time.Millisecond)
			if err != nil || !ready {
				continue
			}
			n, err := unix.Read(masterFd, buf)
			if n > 0 {
				mu.Lock()
				drained.Write(buf[:n])
				mu.Unlock()
			}
			if err != nil && n == 0 {
				return
			}
		}
	}()
	defer func() {
		close(stopDrain)
		<-drainDone
	}()
	drainedString := func() string {
		mu.Lock()
		defer mu.Unlock()
		return drained.String()
	}

	ch := callHidden(u, context.Background(), "Key:")
	// bubbletea puts the input in raw mode once the form is running.
	waitFor(t, "the form to enter raw mode", func() bool {
		return ptyGetTermios(t, slave).Lflag&unix.ICANON == 0
	})
	if _, err := master.Write([]byte("typed-secret")); err != nil {
		t.Fatalf("write to master: %v", err)
	}
	// The renderer repaints at its own frame rate: wait until the form title
	// actually reaches the terminal through the wrapped output before
	// submitting, so the rendering path itself is asserted.
	waitFor(t, "the form title to render through the wrapped output", func() bool {
		return strings.Contains(drainedString(), "Key:")
	})
	if _, err := master.Write([]byte("\r")); err != nil {
		t.Fatalf("write enter to master: %v", err)
	}

	r := awaitHidden(t, ch)
	if r.err != nil {
		t.Fatalf("Hidden: %v", r.err)
	}
	if r.v != "typed-secret" {
		t.Errorf("Hidden = %q, want %q", r.v, "typed-secret")
	}
	// bubbletea restores the terminal state when the form exits.
	waitFor(t, "the terminal state to be restored", func() bool { return ptyEchoEnabled(t, slave) })

	seen := drainedString()
	if strings.Contains(seen, "typed-secret") {
		t.Errorf("masked value rendered by the form: %q", seen)
	}
}

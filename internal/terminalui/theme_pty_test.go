//go:build darwin || linux

package terminalui

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// stubBackgroundQuery replaces the terminal background probe for the duration
// of a test (package tests run sequentially).
func stubBackgroundQuery(t *testing.T, dark bool, ok bool) {
	t.Helper()
	old := queryBackground
	queryBackground = func(in, out *os.File) (bool, bool) { return dark, ok }
	t.Cleanup(func() { queryBackground = old })
}

// driveConfirm runs one interactive confirm on the PTY and returns its
// outcome channel; the caller writes keys to the master.
func driveConfirm(t *testing.T, u *UI, routine bool, message string) chan confirmResult {
	t.Helper()
	ch := make(chan confirmResult, 1)
	go func() {
		var v bool
		var err error
		if routine {
			v, err = u.ConfirmRoutine(context.Background(), message)
		} else {
			v, err = u.Confirm(context.Background(), message)
		}
		ch <- confirmResult{v: v, err: err}
	}()
	return ch
}

type confirmResult struct {
	v   bool
	err error
}

func awaitConfirm(t *testing.T, ch chan confirmResult) confirmResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("confirm did not return within 15s")
		return confirmResult{}
	}
}

// TestConfirmRoutineEnterInPTYPreselectsYes drives a real Huh confirm on a
// pseudo-terminal and presses only Enter: a routine prompt must confirm Yes
// without typing "y".
func TestConfirmRoutineEnterInPTYPreselectsYes(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	t.Setenv("COLORFGBG", "")
	stubBackgroundQuery(t, true, true)
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	u := NewWithTheme(slave, slave, ThemeDark)
	if u.Mode() != ModeInteractive {
		t.Fatalf("mode = %v, want interactive", u.Mode())
	}
	ch := driveConfirm(t, u, true, "Create the Mistral webhook?")
	waitFor(t, "the confirm form to render", func() bool {
		return strings.Contains(readAvailable(t, master, 50*time.Millisecond), "Create the Mistral webhook?")
	})
	if _, err := master.Write([]byte("\r")); err != nil {
		t.Fatalf("write Enter: %v", err)
	}
	r := awaitConfirm(t, ch)
	if r.err != nil {
		t.Fatalf("ConfirmRoutine: %v", r.err)
	}
	if !r.v {
		t.Error("Enter on a routine confirm = No, want Yes (preselected)")
	}
}

// TestConfirmEnterInPTYKeepsSafeNo is the gate counterpart: a safety-gate
// confirm must keep No as the Enter default.
func TestConfirmEnterInPTYKeepsSafeNo(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	t.Setenv("COLORFGBG", "")
	stubBackgroundQuery(t, true, true)
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	u := NewWithTheme(slave, slave, ThemeDark)
	if u.Mode() != ModeInteractive {
		t.Fatalf("mode = %v, want interactive", u.Mode())
	}
	ch := driveConfirm(t, u, false, "Allow ALL repositories?")
	waitFor(t, "the confirm form to render", func() bool {
		return strings.Contains(readAvailable(t, master, 50*time.Millisecond), "Allow ALL repositories?")
	})
	if _, err := master.Write([]byte("\r")); err != nil {
		t.Fatalf("write Enter: %v", err)
	}
	r := awaitConfirm(t, ch)
	if r.err != nil {
		t.Fatalf("Confirm: %v", r.err)
	}
	if r.v {
		t.Error("Enter on a safety-gate confirm = Yes, want No (safe default kept)")
	}
}

// TestBackgroundQueryBoundedOnSilentTerminal proves the no-hang property on
// a terminal that never answers: the probe must return within a bounded
// time instead of blocking the CLI startup.
func TestBackgroundQueryBoundedOnSilentTerminal(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	start := time.Now()
	_, ok := queryTerminalBackground(slave, slave)
	elapsed := time.Since(start)
	if ok {
		t.Error("bare PTY answered the background query, want ok=false")
	}
	if elapsed > 3*time.Second {
		t.Errorf("background query took %v on a silent terminal, want bounded (<= %v)", elapsed, oscBackgroundQueryTimeout+2*time.Second)
	}
}

// TestReadBackgroundResponseDeadline exercises the read loop against a pipe:
// an answer is returned promptly, silence hits the deadline.
func TestReadBackgroundResponseDeadline(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	// Silence: the read must give up at the deadline.
	start := time.Now()
	resp, err := readBackgroundResponse(int(r.Fd()), 300*time.Millisecond)
	if err != nil {
		t.Fatalf("readBackgroundResponse: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("silent read took %v, want ~300ms deadline", elapsed)
	}
	if resp != "" {
		t.Errorf("silent read = %q, want empty", resp)
	}

	// An OSC answer arrives and is returned whole.
	go func() {
		time.Sleep(50 * time.Millisecond)
		w.Write([]byte("\x1b]11;rgb:FFFF/FFFF/FFFF\x1b\\"))
	}()
	resp, err = readBackgroundResponse(int(r.Fd()), 2*time.Second)
	if err != nil {
		t.Fatalf("readBackgroundResponse: %v", err)
	}
	dark, ok := parseOSCBackground(resp)
	if !ok || dark {
		t.Errorf("parseOSCBackground(%q) = %v,%v, want light (false,true)", resp, dark, ok)
	}
}

// TestReadBackgroundResponseSurvivesSignals interrupts the wait repeatedly:
// signals (the Go runtime sends itself SIGURG for preemption) must neither
// abort the read nor extend its deadline.
func TestReadBackgroundResponseSurvivesSignals(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_ = unix.Kill(unix.Getpid(), unix.SIGURG)
				time.Sleep(100 * time.Microsecond)
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()

	start := time.Now()
	resp, err := readBackgroundResponse(int(r.Fd()), 300*time.Millisecond)
	if err != nil || resp != "" {
		t.Fatalf("readBackgroundResponse = %q, %v, want empty response and no error", resp, err)
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond || elapsed > 2*time.Second {
		t.Errorf("interrupted read took %v, want ~300ms deadline", elapsed)
	}
}

// TestNewWithThemeNoColorStillDisablesColor proves --theme never overrides
// NO_COLOR on a real terminal.
func TestNewWithThemeNoColorStillDisablesColor(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	u := NewWithTheme(slave, slave, ThemeDark)
	if u.color {
		t.Error("color enabled despite NO_COLOR with --theme dark")
	}
}

// TestDetectDarkBackgroundQueryPathPTY runs the full auto detection on a
// PTY with a stubbed probe, proving the query result drives the palette.
func TestDetectDarkBackgroundQueryPathPTY(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("COLORFGBG", "")
	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	stubBackgroundQuery(t, false, true) // terminal reports a LIGHT background
	if detectDarkBackground(ThemeAuto, slave, slave) {
		t.Error("auto detection ignored the terminal's light-background answer")
	}
	stubBackgroundQuery(t, true, true) // dark background
	if !detectDarkBackground(ThemeAuto, slave, slave) {
		t.Error("auto detection ignored the terminal's dark-background answer")
	}
	// A probe that cannot answer falls back to the dark default.
	stubBackgroundQuery(t, false, false)
	if !detectDarkBackground(ThemeAuto, slave, slave) {
		t.Error("unanswered probe did not fall back to the dark default")
	}
}

//go:build darwin || linux

package terminalui

import (
	"errors"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// oscBackgroundQueryTimeout bounds the whole background-color probe. A
// terminal that does not answer OSC 11 still answers the cursor-position
// probe (CSI 6n), and one that answers neither hits this deadline, so an
// unsupported terminal costs at most this delay once per process — never a
// hang. Modern terminals answer in milliseconds.
const oscBackgroundQueryTimeout = 400 * time.Millisecond

// maxBackgroundResponse bounds the bytes read while probing; genuine
// responses are a few dozen bytes.
const maxBackgroundResponse = 64

// queryTerminalBackground asks the terminal for its default background color
// (OSC 11) and reports whether it is dark. The query is written to out and
// the answer is read from in with echo and canonical mode disabled and
// restored on every return path. ok is false when the terminal cannot or
// does not answer: callers then fall back to COLORFGBG and a dark default.
//
// The probe is skipped for terminal multiplexers (screen/tmux cannot answer
// OSC safely), dumb terminals, and background process groups — reading stdin
// from the background would stop the process with SIGTTIN.
func queryTerminalBackground(in, out *os.File) (dark bool, ok bool) {
	termName := os.Getenv("TERM")
	if termName == "" || termName == "dumb" ||
		strings.HasPrefix(termName, "screen") || strings.HasPrefix(termName, "tmux") {
		return false, false
	}
	fd := int(in.Fd())
	pgrp, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || pgrp != unix.Getpgrp() {
		return false, false
	}
	old, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return false, false
	}
	defer unix.IoctlSetTermios(fd, ioctlWriteTermios, old) //nolint:errcheck // best-effort restore of the saved termios on return; a failure here cannot be reported usefully
	noEcho := *old
	noEcho.Lflag &^= unix.ECHO | unix.ICANON
	noEcho.Cc[unix.VMIN] = 1
	noEcho.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, ioctlWriteTermios, &noEcho); err != nil {
		return false, false
	}
	// OSC 11 background query, then a cursor-position report as a liveness
	// probe: a terminal that ignores OSC still answers CSI 6n, which lets
	// the read loop conclude "OSC unsupported" instead of waiting out the
	// full deadline.
	if _, err := out.WriteString("\x1b]11;?\x1b\\\x1b[6n"); err != nil {
		return false, false
	}
	resp, err := readBackgroundResponse(fd, oscBackgroundQueryTimeout)
	if err != nil {
		return false, false
	}
	return parseOSCBackground(resp)
}

// readBackgroundResponse reads the terminal's answer until a complete
// response arrives, the stream looks like a cursor-position report without
// an OSC answer, or the deadline expires. It reads directly in this
// goroutine — no reader is left behind on any path.
func readBackgroundResponse(fd int, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	var buf []byte
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		var fds unix.FdSet
		fds.Set(fd)
		tv := unix.NsecToTimeval(remaining.Nanoseconds())
		n, err := unix.Select(fd+1, &fds, nil, nil, &tv)
		if errors.Is(err, unix.EINTR) {
			// A signal interrupted the wait: retry within the deadline.
			continue
		}
		if err != nil {
			return "", err
		}
		if n == 0 {
			break
		}
		var chunk [maxBackgroundResponse]byte
		m, err := unix.Read(fd, chunk[:])
		if m > 0 {
			buf = append(buf, chunk[:m]...)
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return string(buf), err
		}
		s := string(buf)
		// OSC answers end with BEL or ST; a bare cursor-position report
		// ends with 'R' and proves OSC is unsupported.
		if strings.Contains(s, "\a") || strings.Contains(s, "\x1b\\") {
			return s, nil
		}
		if strings.HasSuffix(s, "R") && !strings.Contains(s, "]11;") {
			return s, nil
		}
		if len(buf) >= maxBackgroundResponse {
			break
		}
	}
	return string(buf), nil
}

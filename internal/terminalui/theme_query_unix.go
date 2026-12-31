//go:build darwin || linux

package terminalui

import (
	"os"
	"strconv"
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
	defer unix.IoctlSetTermios(fd, ioctlWriteTermios, old) //nolint:errcheck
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
	for time.Now().Before(deadline) {
		var fds unix.FdSet
		fds.Set(fd)
		tv := unix.NsecToTimeval(time.Until(deadline).Nanoseconds())
		n, err := unix.Select(fd+1, &fds, nil, nil, &tv)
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

// parseOSCBackground extracts the rgb:RRRR/GGGG/BBBB answer of an OSC 11
// response and reports whether the background is dark, using Rec. 709
// luma on the normalized components. ok is false when the response carries
// no usable color (unsupported terminal, cursor-position answer only).
func parseOSCBackground(resp string) (dark bool, ok bool) {
	idx := strings.Index(resp, "]11;rgb:")
	if idx < 0 {
		return false, false
	}
	rest := resp[idx+len("]11;rgb:"):]
	// The color spec ends at the response terminator (BEL or ST) or at any
	// byte that cannot belong to it.
	end := len(rest)
	for i, c := range rest {
		if c == '\a' || c == '\x1b' || c == ';' || c == '[' || c == 'R' {
			end = i
			break
		}
	}
	parts := strings.Split(rest[:end], "/")
	if len(parts) != 3 {
		return false, false
	}
	var comp [3]float64
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || len(p) > 4 {
			return false, false
		}
		v, err := strconv.ParseUint(p, 16, 32)
		if err != nil {
			return false, false
		}
		max := float64(uint64(1)<<(4*uint(len(p))) - 1)
		comp[i] = float64(v) / max
	}
	luma := 0.2126*comp[0] + 0.7152*comp[1] + 0.0722*comp[2]
	return luma < 0.5, true
}

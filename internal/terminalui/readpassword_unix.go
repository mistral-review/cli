//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos

package terminalui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// hiddenPollInterval bounds how quickly a cancelled hidden read notices
// ctx.Done; it also caps the latency of echo restoration after Ctrl-C.
const hiddenPollInterval = 50 * time.Millisecond

// readPasswordTTY reads one line from the terminal f with echo disabled,
// honoring ctx cancellation.
//
// Unlike a blocked term.ReadPassword call abandoned in a goroutine, this
// loop polls the descriptor with a timeout and never leaves a reader behind:
// the terminal state is saved and restored in this goroutine on every return
// path, so echo is always re-enabled — including when ctx is cancelled
// (Ctrl-C, which the entrypoint maps to ctx cancellation) — and no stale
// reader can consume the next prompt's input.
func readPasswordTTY(ctx context.Context, f *os.File) (string, error) {
	fd := int(f.Fd())
	oldState, err := unix.IoctlGetTermios(fd, ioctlReadTermios)
	if err != nil {
		return "", err
	}
	noEcho := *oldState
	// Same flags as term.ReadPassword: keep canonical line editing (the
	// kernel handles backspace) and ISIG so Ctrl-C still raises SIGINT,
	// but never echo the secret.
	noEcho.Lflag &^= unix.ECHO
	noEcho.Lflag |= unix.ICANON | unix.ISIG
	noEcho.Iflag |= unix.ICRNL
	if err := unix.IoctlSetTermios(fd, ioctlWriteTermios, &noEcho); err != nil {
		return "", err
	}
	//nolint:errcheck // best-effort restore of the saved termios on return; a deferred call cannot report a failure usefully
	defer unix.IoctlSetTermios(fd, ioctlWriteTermios, oldState)

	var line []byte
	buf := make([]byte, 256)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		ready, err := pollReadable(fd, hiddenPollInterval)
		if err != nil {
			return "", err
		}
		if !ready {
			continue
		}
		n, err := unix.Read(fd, buf)
		if n > 0 {
			line = append(line, buf[:n]...)
			if i := bytes.IndexByte(line, '\n'); i >= 0 {
				return string(line[:i]), nil
			}
		}
		if err != nil {
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
				continue
			}
			if errors.Is(err, io.EOF) && len(line) > 0 {
				return string(line), nil
			}
			return "", err
		}
		if n == 0 {
			// EOF (Ctrl-D) on a canonical terminal.
			if len(line) > 0 {
				return string(line), nil
			}
			return "", io.EOF
		}
	}
}

// pollReadable reports whether fd has input available within timeout.
func pollReadable(fd int, timeout time.Duration) (bool, error) {
	//nolint:gosec // G115: fd is a valid open file descriptor (small positive int); the int->int32 conversion cannot overflow
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, int(timeout/time.Millisecond))
	if err != nil {
		if errors.Is(err, unix.EINTR) {
			return false, nil
		}
		return false, err
	}
	return n > 0 && fds[0].Revents&unix.POLLIN != 0, nil
}

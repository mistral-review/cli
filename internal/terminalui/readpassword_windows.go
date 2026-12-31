//go:build windows

package terminalui

import (
	"context"
	"errors"
	"os"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// hiddenPollIntervalMs bounds how quickly a cancelled hidden read notices
// ctx.Done; it also caps the latency of echo restoration after Ctrl-C.
const hiddenPollIntervalMs = 50

// readPasswordTTY reads one line from the Windows console f with echo
// disabled, honoring ctx cancellation.
//
// The console is switched out of line-input mode so reads return as soon as
// any character is available, and input is awaited with WaitForSingleObject
// instead of a blocked read abandoned in a goroutine: the console mode is
// restored in this goroutine on every return path, so echo is always
// re-enabled — including when ctx is cancelled (Ctrl-C raises a
// CTRL_C_EVENT that the entrypoint maps to ctx cancellation) — and no stale
// reader can consume the next prompt's input.
func readPasswordTTY(ctx context.Context, f *os.File) (string, error) {
	handle := windows.Handle(f.Fd())
	var oldMode uint32
	if err := windows.GetConsoleMode(handle, &oldMode); err != nil {
		return "", err
	}
	// Disable echo and line input; keep ENABLE_PROCESSED_INPUT (part of the
	// default console mode) so Ctrl-C is still processed as a signal.
	newMode := oldMode &^ (windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT)
	if err := windows.SetConsoleMode(handle, newMode); err != nil {
		return "", err
	}
	//nolint:errcheck // best-effort restore of the saved console mode on return; a deferred call cannot report a failure usefully
	defer windows.SetConsoleMode(handle, oldMode)

	var line []uint16
	buf := make([]uint16, 256)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		event, err := windows.WaitForSingleObject(handle, hiddenPollIntervalMs)
		if err != nil {
			return "", err
		}
		switch event {
		case windows.WAIT_OBJECT_0:
			// Input is available; without ENABLE_LINE_INPUT ReadConsole
			// returns immediately with the pending characters.
		case uint32(windows.WAIT_TIMEOUT):
			continue
		default:
			return "", errors.New("terminalui: unexpected wait result on the console input handle")
		}
		var n uint32
		//nolint:gosec // G115: buf is a fixed 256-element slice, so uint32(len(buf)) cannot overflow
		if err := windows.ReadConsole(handle, &buf[0], uint32(len(buf)), &n, nil); err != nil {
			return "", err
		}
		for _, c := range buf[:n] {
			switch c {
			case '\r':
				return string(utf16.Decode(line)), nil
			case '\n':
				// Ignored: the carriage return ends the line.
			case '\b':
				if len(line) > 0 {
					line = line[:len(line)-1]
				}
			default:
				line = append(line, c)
			}
		}
		if n == 0 {
			// No character was pending (e.g. a non-character input
			// event); keep waiting rather than reporting a spurious EOF.
			continue
		}
	}
}

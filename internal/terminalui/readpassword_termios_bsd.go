//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package terminalui

import "golang.org/x/sys/unix"

// Termios ioctl requests, mirroring charmbracelet/x/term's platform split.
const (
	ioctlReadTermios  = unix.TIOCGETA
	ioctlWriteTermios = unix.TIOCSETA
)

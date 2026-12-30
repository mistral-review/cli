//go:build aix || linux || solaris || zos

package terminalui

import "golang.org/x/sys/unix"

// Termios ioctl requests, mirroring charmbracelet/x/term's platform split.
const (
	ioctlReadTermios  = unix.TCGETS
	ioctlWriteTermios = unix.TCSETS
)

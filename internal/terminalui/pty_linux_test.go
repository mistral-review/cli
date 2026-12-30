//go:build linux

package terminalui

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// openPTY allocates a master/slave pseudo-terminal pair for the hidden-input
// tests: open /dev/ptmx, unlock it, then open the numbered slave in /dev/pts.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("open /dev/ptmx: %v", err)
	}
	if err := unix.IoctlSetPointerInt(m, unix.TIOCSPTLCK, 0); err != nil {
		unix.Close(m)
		t.Skipf("unlockpt: %v", err)
	}
	n, err := unix.IoctlGetInt(m, unix.TIOCGPTN)
	if err != nil {
		unix.Close(m)
		t.Skipf("TIOCGPTN: %v", err)
	}
	slaveName := fmt.Sprintf("/dev/pts/%d", n)
	s, err := unix.Open(slaveName, unix.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		unix.Close(m)
		t.Skipf("open %s: %v", slaveName, err)
	}
	master = os.NewFile(uintptr(m), "/dev/ptmx")
	slave = os.NewFile(uintptr(s), slaveName)
	initPTY(t, slave)
	return master, slave
}

// initPTY gives the slave a deterministic size and termios: echo, canonical
// line editing and signal characters enabled, CR mapped to NL.
func initPTY(t *testing.T, slave *os.File) {
	t.Helper()
	fd := int(slave.Fd())
	if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 80}); err != nil {
		t.Fatalf("TIOCSWINSZ: %v", err)
	}
	ts := ptyGetTermios(t, slave)
	ts.Lflag |= unix.ECHO | unix.ICANON | unix.ISIG
	ts.Iflag |= unix.ICRNL
	ptySetTermios(t, slave, ts)
}

func ptyGetTermios(t *testing.T, f *os.File) *unix.Termios {
	t.Helper()
	ts, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatalf("IoctlGetTermios: %v", err)
	}
	return ts
}

func ptySetTermios(t *testing.T, f *os.File, ts *unix.Termios) {
	t.Helper()
	if err := unix.IoctlSetTermios(int(f.Fd()), unix.TCSETS, ts); err != nil {
		t.Fatalf("IoctlSetTermios: %v", err)
	}
}

// ptyEchoEnabled reports whether terminal echo is currently on for f.
func ptyEchoEnabled(t *testing.T, f *os.File) bool {
	t.Helper()
	return ptyGetTermios(t, f).Lflag&unix.ECHO != 0
}

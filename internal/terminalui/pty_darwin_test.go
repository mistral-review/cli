//go:build darwin

package terminalui

import (
	"bytes"
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// openPTY allocates a master/slave pseudo-terminal pair for the hidden-input
// tests. On macOS this mirrors posix_openpt/grantpt/unlockpt/ptsname with
// ioctls on the master: TIOCPTYGRANT and TIOCPTYUNLK fix the slave device
// permissions (without them the slave stays root:tty 0620 and cannot be
// opened), then TIOCPTYGNAME returns its path.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	m, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("open /dev/ptmx: %v", err)
	}
	for _, req := range []uintptr{unix.TIOCPTYGRANT, unix.TIOCPTYUNLK} {
		//nolint:staticcheck // x/sys/unix ships no wrapper for the ptmx ioctls (TIOCPTYGRANT/TIOCPTYUNLK); the raw SYS_IOCTL number is required on darwin
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(m), req, 0); errno != 0 {
			unix.Close(m)
			t.Skipf("pty ioctl %#x: %v", req, errno)
		}
	}
	var name [128]byte
	//nolint:staticcheck // x/sys/unix ships no wrapper for TIOCPTYGNAME; the raw SYS_IOCTL number is required on darwin
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(m), uintptr(unix.TIOCPTYGNAME), uintptr(unsafe.Pointer(&name[0]))); errno != 0 {
		unix.Close(m)
		t.Skipf("TIOCPTYGNAME: %v", errno)
	}
	idx := bytes.IndexByte(name[:], 0)
	if idx < 0 {
		idx = len(name)
	}
	slaveName := string(name[:idx])
	if slaveName == "" {
		unix.Close(m)
		t.Skip("TIOCPTYGNAME returned an empty slave name")
	}
	if slaveName[0] != '/' {
		slaveName = "/dev/" + slaveName
	}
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
	ts, err := unix.IoctlGetTermios(int(f.Fd()), unix.TIOCGETA)
	if err != nil {
		t.Fatalf("IoctlGetTermios: %v", err)
	}
	return ts
}

func ptySetTermios(t *testing.T, f *os.File, ts *unix.Termios) {
	t.Helper()
	if err := unix.IoctlSetTermios(int(f.Fd()), unix.TIOCSETA, ts); err != nil {
		t.Fatalf("IoctlSetTermios: %v", err)
	}
}

// ptyEchoEnabled reports whether terminal echo is currently on for f.
func ptyEchoEnabled(t *testing.T, f *os.File) bool {
	t.Helper()
	return ptyGetTermios(t, f).Lflag&unix.ECHO != 0
}

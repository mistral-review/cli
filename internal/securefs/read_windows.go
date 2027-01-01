//go:build windows

package securefs

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// sharedReadShareMode is the share mode used to read files that this process
// replaces through AtomicRename. Go's os.ReadFile opens files with
// FILE_SHARE_READ|FILE_SHARE_WRITE only (Go src/syscall/syscall_windows.go,
// the sharemode computed in Open), so a reader holding the file open makes
// MoveFileEx(MOVEFILE_REPLACE_EXISTING) fail with ERROR_ACCESS_DENIED. That
// is the post-merge Windows CI failure of TestStatusPageConcurrentWithEngine:
// the status page read state.json while the engine renamed a new version over
// it. Adding FILE_SHARE_DELETE lets a concurrent AtomicRename proceed while
// the read handle stays open; the handle keeps referencing the replaced
// file's content, so a reader still observes one complete version, never a
// partial file.
const sharedReadShareMode = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

// openSharedRead opens path for reading with sharedReadShareMode. It is a
// separate function so tests can hold the handle open across a rename.
func openSharedRead(path string) (windows.Handle, error) {
	pathUTF16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, fmt.Errorf("securefs: read: invalid path %q: %w", path, err)
	}
	h, err := windows.CreateFile(
		pathUTF16,
		windows.GENERIC_READ,
		sharedReadShareMode,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return windows.InvalidHandle, readPathError("open", path, err)
	}
	return h, nil
}

// ReadFile reads the named file with delete sharing (see sharedReadShareMode)
// so a concurrent AtomicRename over the same path does not fail with
// "Access is denied". A missing file reports an error matching os.ErrNotExist,
// preserving the os.ReadFile error contract that callers rely on.
func ReadFile(path string) ([]byte, error) {
	h, err := openSharedRead(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(h) }()

	var data []byte
	buf := make([]byte, 64*1024)
	for {
		var n uint32
		err := windows.ReadFile(h, buf, &n, nil)
		if errors.Is(err, windows.ERROR_HANDLE_EOF) {
			break
		}
		if err != nil {
			return nil, readPathError("read", path, err)
		}
		if n == 0 {
			break
		}
		data = append(data, buf[:n]...)
	}
	return data, nil
}

// readPathError wraps err in an *os.PathError, mapping the Windows not-found
// errors to os.ErrNotExist so errors.Is(err, os.ErrNotExist) and os.IsNotExist
// behave exactly as they do for os.ReadFile errors.
func readPathError(op, path string, err error) error {
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return &os.PathError{Op: op, Path: path, Err: os.ErrNotExist}
	}
	return &os.PathError{Op: op, Path: path, Err: err}
}

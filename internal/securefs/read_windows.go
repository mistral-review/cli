//go:build windows

package securefs

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// sharedReadShareMode is the share mode used to read files that this process
// replaces through AtomicRename. Go's os.ReadFile opens files with
// FILE_SHARE_READ|FILE_SHARE_WRITE only (Go src/syscall/syscall_windows.go,
// the sharemode computed in Open), so a reader holding the file open makes
// any replace of that file fail with ERROR_ACCESS_DENIED. That was the
// post-merge Windows CI failure of TestStatusPageConcurrentWithEngine: the
// status page read state.json while the engine renamed a new version over it.
//
// Delete sharing is NECESSARY but NOT SUFFICIENT on its own: real Windows CI
// (PR #28, run 53120012724) showed MoveFileEx(MOVEFILE_REPLACE_EXISTING)
// still failing with Access is denied while a delete-sharing reader held the
// target open. The second required piece is on the writer side:
// securefs.AtomicRename uses POSIX replace semantics (FileRenameInfoEx with
// FILE_RENAME_REPLACE_IF_EXISTS|FILE_RENAME_POSIX_SEMANTICS), which Microsoft
// documents as allowing replacement "even if there are existing handles to
// it", with existing handles keeping the replaced file's content valid. A
// reader using this share mode then observes one complete version, never a
// partial file.
const sharedReadShareMode = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

// openSharedRead opens path for reading with sharedReadShareMode. It is a
// separate function so tests can hold the handle open across a rename.
func openSharedRead(path string) (windows.Handle, error) {
	pathUTF16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, &os.PathError{Op: "open", Path: path, Err: err}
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

// ReadFile reads the named file with delete sharing (see sharedReadShareMode).
// Together with the POSIX replace in AtomicRename this lets a concurrent
// rename over the same path proceed while the read handle stays open. A
// missing file reports an error matching os.ErrNotExist, preserving the
// os.ReadFile error contract that callers rely on.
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

// readPathError wraps err in an *os.PathError, preserving the original Windows
// error value. Go's syscall.Errno.Is already maps ERROR_FILE_NOT_FOUND and
// ERROR_PATH_NOT_FOUND to os.ErrNotExist (and ERROR_ACCESS_DENIED to
// os.ErrPermission), so errors.Is(err, os.ErrNotExist) and os.IsNotExist keep
// working exactly as they do for os.ReadFile errors without replacing the
// underlying errno.
func readPathError(op, path string, err error) error {
	return &os.PathError{Op: op, Path: path, Err: err}
}

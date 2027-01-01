//go:build windows

package securefs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// openWithShareMode opens path for reading with an explicit share mode, the
// way Go's os.Open does internally: src/syscall/syscall_windows.go computes
// sharemode := FILE_SHARE_READ|FILE_SHARE_WRITE in Open, without
// FILE_SHARE_DELETE. The caller owns the returned handle and must close it
// exactly once: handle values can be reused by the OS after a close, so a
// second CloseHandle on a stale value could close an unrelated handle.
func openWithShareMode(t *testing.T, path string, shareMode uint32) windows.Handle {
	t.Helper()
	pathUTF16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("UTF16PtrFromString: %v", err)
	}
	h, err := windows.CreateFile(pathUTF16, windows.GENERIC_READ, shareMode, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	return h
}

func readAllHandle(t *testing.T, h windows.Handle) string {
	t.Helper()
	var b strings.Builder
	buf := make([]byte, 64)
	for {
		var n uint32
		err := windows.ReadFile(h, buf, &n, nil)
		if errors.Is(err, windows.ERROR_HANDLE_EOF) {
			break
		}
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if n == 0 {
			break
		}
		b.Write(buf[:n])
	}
	return b.String()
}

func writeTempAndRename(t *testing.T, dir, target, content string) error {
	t.Helper()
	tmp, err := os.CreateTemp(dir, ".tmp-rename-test-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		t.Fatalf("WriteString: %v", err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return AtomicRename(name, target)
}

// TestAtomicRenameBlockedByDefaultShareModeReader is the hazard control: a
// reader holding the target open with Go's default os.ReadFile share mode —
// FILE_SHARE_READ|FILE_SHARE_WRITE without FILE_SHARE_DELETE — must still
// make the replace fail with ERROR_ACCESS_DENIED. POSIX replace semantics
// govern handles that DO share delete; a handle that does not share delete
// still blocks replacement of the name through share-mode enforcement, which
// is why this control keeps its expectation. Real Windows CI is the arbiter
// if official semantics ever prove otherwise.
func TestAtomicRenameBlockedByDefaultShareModeReader(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Exactly the share mode Go's os.ReadFile uses.
	h := openWithShareMode(t, target, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
	open := true
	defer func() {
		if open {
			_ = windows.CloseHandle(h)
		}
	}()

	err := writeTempAndRename(t, dir, target, "new")
	if err == nil {
		t.Fatal("AtomicRename succeeded while a non-delete-sharing reader held the file open; want an access-denied failure")
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !strings.Contains(err.Error(), "Access is denied") {
		t.Fatalf("AtomicRename error = %v, want an access-denied failure", err)
	}

	// Once the reader closes the handle, the same rename succeeds. The handle
	// is closed exactly once: the deferred guard above is disarmed here.
	if err := windows.CloseHandle(h); err != nil {
		t.Fatalf("CloseHandle: %v", err)
	}
	open = false
	if err := writeTempAndRename(t, dir, target, "new"); err != nil {
		t.Fatalf("AtomicRename after the reader closed: %v", err)
	}
}

// TestAtomicRenameSucceedsWithSharedReadHandleOpen proves the writer side of
// the fix: with the target held open by a delete-sharing reader,
// AtomicRename's POSIX replace (FileRenameInfoEx with
// FILE_RENAME_REPLACE_IF_EXISTS|FILE_RENAME_POSIX_SEMANTICS) succeeds —
// MoveFileEx alone still fails in exactly this situation (real Windows CI,
// PR #28 run 53120012724) — the held handle keeps reading the old complete
// content (one consistent version, never a partial or mixed file), and a
// fresh ReadFile observes the new complete content. Delete sharing on the
// reader alone is not sufficient; both pieces are required.
func TestAtomicRenameSucceedsWithSharedReadHandleOpen(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	oldContent := `{"iteration":0,"payload":"aaaaaaaa"}`
	newContent := `{"iteration":1,"payload":"bbbbbbbb"}`
	if err := os.WriteFile(target, []byte(oldContent), 0o600); err != nil {
		t.Fatal(err)
	}

	h, err := openSharedRead(target)
	if err != nil {
		t.Fatalf("openSharedRead: %v", err)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	// Read part of the old content through the held handle.
	buf := make([]byte, 8)
	var n uint32
	if err := windows.ReadFile(h, buf, &n, nil); err != nil {
		t.Fatalf("partial ReadFile: %v", err)
	}
	if string(buf[:n]) != oldContent[:8] {
		t.Fatalf("partial read = %q, want %q", buf[:n], oldContent[:8])
	}

	// The rename must succeed while the shared read handle is open.
	if err := writeTempAndRename(t, dir, target, newContent); err != nil {
		t.Fatalf("AtomicRename with a shared read handle open: %v", err)
	}

	// The held handle still references the replaced file: the remainder of
	// the read returns the old complete content.
	if got := string(buf[:n]) + readAllHandle(t, h); got != oldContent {
		t.Fatalf("held handle read = %q, want the old complete content %q", got, oldContent)
	}

	// A fresh read observes the new complete content.
	data, err := ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile after rename: %v", err)
	}
	if string(data) != newContent {
		t.Fatalf("ReadFile after rename = %q, want %q", data, newContent)
	}
}

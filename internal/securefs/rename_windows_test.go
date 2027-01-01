//go:build windows

package securefs

import (
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Compile-time layout assertions for fileRenameInfoEx against the documented
// FILE_RENAME_INFO layout (winbase.h / ntifs.h): the 4-byte Flags union comes
// first, RootDirectory sits at the first pointer-aligned offset after it,
// FileNameLength one pointer later, and FileName immediately after
// FileNameLength; the struct size is that offset rounded up to pointer
// alignment. Each pair of array lengths asserts equality in both directions:
// a negative array length is a compile error, so these are verified by
// cross-compilation for GOARCH=386 and GOARCH=amd64 on any host, and by
// TestFileRenameInfoExLayout at runtime on real Windows.
const ptrSize = unsafe.Sizeof(uintptr(0))

var (
	_ [int(unsafe.Offsetof(fileRenameInfoEx{}.RootDirectory)) - int(ptrSize)]struct{}
	_ [int(ptrSize) - int(unsafe.Offsetof(fileRenameInfoEx{}.RootDirectory))]struct{}
	_ [int(unsafe.Offsetof(fileRenameInfoEx{}.FileNameLength)) - int(2*ptrSize)]struct{}
	_ [int(2*ptrSize) - int(unsafe.Offsetof(fileRenameInfoEx{}.FileNameLength))]struct{}
	_ [int(unsafe.Offsetof(fileRenameInfoEx{}.FileName)) - int(2*ptrSize+4)]struct{}
	_ [int(2*ptrSize+4) - int(unsafe.Offsetof(fileRenameInfoEx{}.FileName))]struct{}
	_ [int(unsafe.Sizeof(fileRenameInfoEx{})) - int((2*ptrSize+6+ptrSize-1)/ptrSize*ptrSize)]struct{}
	_ [int((2*ptrSize+6+ptrSize-1)/ptrSize*ptrSize) - int(unsafe.Sizeof(fileRenameInfoEx{}))]struct{}
)

// TestFileRenameInfoExLayout pins the FILE_RENAME_INFO buffer layout at
// runtime on real Windows, per pointer size, with the explicit offsets
// derived from the documented C structure.
func TestFileRenameInfoExLayout(t *testing.T) {
	var info fileRenameInfoEx
	gotRoot := unsafe.Offsetof(info.RootDirectory)
	gotLen := unsafe.Offsetof(info.FileNameLength)
	gotName := unsafe.Offsetof(info.FileName)
	gotSize := unsafe.Sizeof(info)
	t.Logf("ptrSize=%d RootDirectory@%d FileNameLength@%d FileName@%d Sizeof=%d",
		ptrSize, gotRoot, gotLen, gotName, gotSize)

	wantRoot, wantLen, wantName := ptrSize, 2*ptrSize, 2*ptrSize+4
	wantSize := (2*ptrSize + 6 + ptrSize - 1) / ptrSize * ptrSize
	if gotRoot != wantRoot || gotLen != wantLen || gotName != wantName || gotSize != wantSize {
		t.Fatalf("layout mismatch: got Root@%d Len@%d Name@%d Size=%d, want Root@%d Len@%d Name@%d Size=%d (ptrSize=%d)",
			gotRoot, gotLen, gotName, gotSize, wantRoot, wantLen, wantName, wantSize, ptrSize)
	}
	switch ptrSize {
	case 8: // 64-bit
		if gotRoot != 8 || gotLen != 16 || gotName != 20 || gotSize != 24 {
			t.Fatalf("64-bit layout: got Root@%d Len@%d Name@%d Size=%d, want 8/16/20/24", gotRoot, gotLen, gotName, gotSize)
		}
	case 4: // 32-bit
		if gotRoot != 4 || gotLen != 8 || gotName != 12 || gotSize != 16 {
			t.Fatalf("32-bit layout: got Root@%d Len@%d Name@%d Size=%d, want 4/8/12/16", gotRoot, gotLen, gotName, gotSize)
		}
	default:
		t.Fatalf("unexpected pointer size %d", ptrSize)
	}
}

// TestRenameBufLenCapacity pins the deliberate over-capacity of the
// FILE_RENAME_INFO buffer: for a range of name lengths (up to the 32767-character
// path bound) the capacity must cover both the current minimum layout
// (Offsetof(FileName)+nameLen) and the sizeof-based allocation older Win32
// SetFileInformationByHandle examples use (sizeof(fileRenameInfoEx)+nameLen),
// plus two bytes for a trailing NUL that the zero-initialized buffer leaves
// beyond the name. FileNameLength itself is unchanged: nameLen bytes excluding
// the NUL.
func TestRenameBufLenCapacity(t *testing.T) {
	for _, nameLen := range []int{0, 2, 8, 260, 4096, 65534} {
		capacity := renameBufLen(nameLen)
		minimum := unsafe.Offsetof(fileRenameInfoEx{}.FileName) + uintptr(nameLen)
		sizeofBased := unsafe.Sizeof(fileRenameInfoEx{}) + uintptr(nameLen)
		if capacity < minimum {
			t.Fatalf("renameBufLen(%d) = %d < minimum layout %d", nameLen, capacity, minimum)
		}
		if capacity < sizeofBased+2 {
			t.Fatalf("renameBufLen(%d) = %d < sizeof-based %d + trailing NUL", nameLen, capacity, sizeofBased)
		}
	}
}

// TestPosixReplaceDirect exercises the POSIX replace path directly rather
// than through AtomicRename, whose MoveFileEx fallback could mask a POSIX
// failure: with no open handles the replace must succeed, the target must
// hold the new content and the source name must be gone. On a filesystem
// without FileRenameInfoEx support this fails, which is itself the signal
// that the AtomicRename fallback is carrying the load there.
func TestPosixReplaceDirect(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.json")
	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(source, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := posixReplace(source, target); err != nil {
		t.Fatalf("posixReplace: %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(data) != "new" {
		t.Fatalf("target = %q, want %q", data, "new")
	}
	if _, err := os.Stat(source); !os.IsNotExist(err) {
		t.Fatalf("source still exists or unexpected stat error: %v", err)
	}
}

// TestPosixReplaceOverDeleteSharingHandle isolates the POSIX path from the
// MoveFileEx fallback: with the target held open by a delete-sharing reader,
// posixReplace itself must succeed — this is the mechanism MoveFileEx lacks
// (real Windows CI, PR #28 run 53120012724) — the held handle must keep
// reading the old complete content, and a fresh read must see the new content.
func TestPosixReplaceOverDeleteSharingHandle(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.json")
	target := filepath.Join(dir, "target.json")
	oldContent := "old-content"
	newContent := "new-content"
	if err := os.WriteFile(source, []byte(newContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(oldContent), 0o600); err != nil {
		t.Fatal(err)
	}

	h, err := openSharedRead(target)
	if err != nil {
		t.Fatalf("openSharedRead: %v", err)
	}
	defer func() { _ = windows.CloseHandle(h) }()

	if err := posixReplace(source, target); err != nil {
		t.Fatalf("posixReplace with a delete-sharing handle open: %v", err)
	}
	if got := readAllHandle(t, h); got != oldContent {
		t.Fatalf("held handle read = %q, want the old complete content %q", got, oldContent)
	}
	data, err := ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile after replace: %v", err)
	}
	if string(data) != newContent {
		t.Fatalf("ReadFile after replace = %q, want %q", data, newContent)
	}
}

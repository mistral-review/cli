//go:build windows

package securefs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileRenameInfoEx mirrors the Windows FILE_RENAME_INFO structure (winbase.h)
// as used with SetFileInformationByHandle and the FileRenameInfoEx class: the
// first field is the documented union of BOOLEAN ReplaceIfExists (FileRenameInfo)
// and DWORD Flags (FileRenameInfoEx), followed by RootDirectory, FileNameLength
// and FileName. Go's layout rules match C for these field types on both 32-bit
// and 64-bit; the offsets are pinned by compile-time assertions in
// rename_windows_test.go and by TestFileRenameInfoExLayout on real Windows.
type fileRenameInfoEx struct {
	Flags          uint32
	RootDirectory  windows.Handle
	FileNameLength uint32
	FileName       [1]uint16
}

// AtomicRename replaces the target file with the source file atomically.
//
// Two pieces are required on Windows for the replace to succeed while a
// reader holds the target open, and neither is sufficient alone:
//
//  1. Readers must open with FILE_SHARE_DELETE (see ReadFile in
//     read_windows.go). Go's default os.ReadFile share mode
//     (FILE_SHARE_READ|FILE_SHARE_WRITE only) makes any replace fail with
//     ERROR_ACCESS_DENIED while the reader holds the file.
//  2. The writer must use POSIX replace semantics: SetFileInformationByHandle
//     with FileRenameInfoEx and FILE_RENAME_REPLACE_IF_EXISTS |
//     FILE_RENAME_POSIX_SEMANTICS. Microsoft documents that this combination
//     "allow[s] replacing a file even if there are existing handles to it",
//     with existing handles keeping the replaced file's content valid
//     (Learn, FILE_RENAME_INFORMATION, ntifs.h). MoveFileEx with
//     MOVEFILE_REPLACE_EXISTING does NOT have this property: real Windows CI
//     (PR #28, run 53120012724) showed it failing with Access is denied while
//     a delete-sharing reader held the target open.
//
// When the POSIX path cannot be used (Windows releases before 10 RS1 or
// filesystems without FileRenameInfoEx support), AtomicRename falls back to
// the previous MoveFileEx(MOVEFILE_REPLACE_EXISTING|MOVEFILE_WRITE_THROUGH)
// plus os.Rename behavior. On such systems a replace can still be refused
// while readers hold handles open; that limitation is inherent to the
// fallback, not hidden by it.
func AtomicRename(source, target string) error {
	posixErr := posixReplace(source, target)
	if posixErr == nil {
		// The POSIX replace succeeded and the rename is complete.
		// SetFileInformationByHandle is synchronous: an error return means the
		// rename was NOT performed, so reaching the fallback below can never
		// duplicate a completed rename, and no second rename is attempted
		// after a successful one.
		return nil
	}

	// Fallback: the previous mechanism, unchanged.
	sourceUTF16, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return renameError(source, target,
			fmt.Errorf("posix replace: %w", posixErr),
			fmt.Errorf("invalid source path: %w", err),
		)
	}
	targetUTF16, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return renameError(source, target,
			fmt.Errorf("posix replace: %w", posixErr),
			fmt.Errorf("invalid target path: %w", err),
		)
	}
	// MOVEFILE_REPLACE_EXISTING (0x1) | MOVEFILE_WRITE_THROUGH (0x8)
	const flags = windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH
	moveErr := windows.MoveFileEx(sourceUTF16, targetUTF16, flags)
	if moveErr == nil {
		return nil
	}
	// Fall back to os.Rename for error consistency; it may succeed if
	// the file was closed between the MoveFileEx attempt and now.
	renameErr := os.Rename(source, target)
	if renameErr == nil {
		return nil
	}
	// Every mechanism failed. Preserve all causes with operation context:
	// errors.Join keeps each one reachable through errors.Is/errors.As.
	return renameError(source, target,
		fmt.Errorf("posix replace: %w", posixErr),
		fmt.Errorf("MoveFileEx: %w", moveErr),
		fmt.Errorf("os.Rename: %w", renameErr),
	)
}

// renameError builds the AtomicRename failure error: operation context plus
// every causal error joined so errors.Is/errors.As can reach each one.
func renameError(source, target string, causes ...error) error {
	return fmt.Errorf("securefs: rename %q -> %q: %w", source, target, errors.Join(causes...))
}

// posixReplace renames source over target using POSIX replace semantics
// (FileRenameInfoEx). It is the only Windows mechanism documented to replace
// a target that has open handles: existing handles keep the replaced file's
// content valid, and new opens of the target name see the renamed file.
func posixReplace(source, target string) error {
	absSource, err := filepath.Abs(source)
	if err != nil {
		return fmt.Errorf("securefs: posix rename: resolve source %q: %w", source, err)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("securefs: posix rename: resolve target %q: %w", target, err)
	}
	sourceUTF16, err := windows.UTF16PtrFromString(absSource)
	if err != nil {
		return &os.PathError{Op: "open", Path: absSource, Err: err}
	}

	// GENERIC_WRITE is required by FlushFileBuffers (Microsoft Learn);
	// DELETE is required to rename through the handle (SetFileInformationByHandle
	// requires the handle to be opened with the permissions the change needs);
	// SYNCHRONIZE is the standard wait right. Full sharing so this open neither
	// blocks nor is blocked by other holders of the temp file. The temp file
	// carries the protected user-only DACL applied by SecureFile at the call
	// sites, which grants the current user full control including these rights;
	// no ACL or attribute is changed here.
	h, err := windows.CreateFile(
		sourceUTF16,
		windows.GENERIC_WRITE|windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return &os.PathError{Op: "open", Path: absSource, Err: err}
	}
	defer func() { _ = windows.CloseHandle(h) }()

	// Flush the file's buffered data to disk before the rename. The previous
	// MoveFileEx path flushed nothing for same-volume renames: MOVEFILE_WRITE_THROUGH
	// only guarantees a flush for a move "performed as a copy and delete
	// operation" (Microsoft Learn), and a same-volume rename copies nothing.
	// Flushing here makes file-data durability strictly stronger than before.
	// Directory-metadata durability is unchanged: neither path flushes the
	// directory, and NTFS logs metadata operations for atomicity either way.
	if err := windows.FlushFileBuffers(h); err != nil {
		return &os.PathError{Op: "flush", Path: absSource, Err: err}
	}

	// Build the FILE_RENAME_INFO buffer. FileNameLength stays the name size in
	// bytes EXCLUDING the null terminator, per current Microsoft documentation
	// ("A terminating null character is not required") and Go's internal
	// Renameat (src/internal/syscall/windows/at_windows.go, which uses
	// (len(p16)-1)*2). RootDirectory is NULL and FileName is an absolute path
	// (the documented common case). The buffer CAPACITY is deliberately larger
	// than the minimum Offsetof(FileName)+nameLen — see renameBufLen — so the
	// call also satisfies older sizeof-based Win32 examples; the zero
	// initialization leaves a trailing NUL/padding past the name that
	// FileNameLength does not count.
	//
	// Windows paths are limited to 32767 wide characters; beyond that the
	// rename cannot work anyway, and the bound keeps the byte length far
	// inside uint32 range.
	targetUTF16, err := windows.UTF16FromString(absTarget)
	if err != nil {
		return &os.PathError{Op: "rename", Path: absTarget, Err: err}
	}
	if len(targetUTF16) > 32767 {
		return &os.PathError{Op: "rename", Path: absTarget, Err: windows.ERROR_FILENAME_EXCED_RANGE}
	}
	nameLen := len(targetUTF16)*2 - 2 // bytes, excluding the null terminator
	bufLen := renameBufLen(nameLen)
	buf := make([]byte, bufLen) // zero-initialized: bytes past the name stay NUL
	//nolint:gosec // G103: buf is a locally allocated, zero-initialized byte slice whose capacity renameBufLen pins against the compile-time layout assertions in rename_windows_test.go; the cast reinterprets its first bytes as the documented FILE_RENAME_INFO struct, mirroring x/sys's own TestNtCreateFileAndNtSetInformationFile and Go's internal Renameat.
	info := (*fileRenameInfoEx)(unsafe.Pointer(&buf[0]))
	info.Flags = windows.FILE_RENAME_REPLACE_IF_EXISTS | windows.FILE_RENAME_POSIX_SEMANTICS
	info.RootDirectory = 0
	info.FileNameLength = uint32(nameLen) //nolint:gosec // G115: nameLen is bounded by the 32767-wide-character path check above (max 65534 bytes), far inside uint32 range.
	//nolint:gosec // G103: unsafe.Slice views the same locally sized buffer as a uint16 slice of exactly nameLen/2 characters, which fits the buffer by construction.
	copy(unsafe.Slice(&info.FileName[0], nameLen/2), targetUTF16[:nameLen/2])

	//nolint:gosec // G115: bufLen is sizeof(fileRenameInfoEx)+nameLen+2 with nameLen bounded by the 32767-character path check above (max ~65.6 KB), far inside uint32 range.
	if err := windows.SetFileInformationByHandle(h, windows.FileRenameInfoEx, &buf[0], uint32(bufLen)); err != nil {
		return &os.PathError{Op: "rename", Path: absTarget, Err: err}
	}
	return nil
}

// renameBufLen returns the capacity of the FILE_RENAME_INFO buffer for a name
// of nameLen bytes (the FileNameLength value, excluding the null terminator).
// The capacity is deliberately larger than the minimum Offsetof(FileName)+
// nameLen: it also covers sizeof(fileRenameInfoEx)+nameLen, the allocation
// older Win32 SetFileInformationByHandle examples use, plus two bytes for a
// trailing NUL. Because sizeof(fileRenameInfoEx) >= Offsetof(FileName) on
// every architecture, this single formula covers both interpretations. The
// buffer is zero-initialized, so the bytes past the name — including that
// trailing NUL — are zero even though FileNameLength does not count them, and
// dwBufferSize receives this full capacity.
func renameBufLen(nameLen int) uintptr {
	return unsafe.Sizeof(fileRenameInfoEx{}) + uintptr(nameLen) + 2
}

//go:build windows

package securefs

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// AtomicRename replaces the target file with the source file atomically.
// On Windows, os.Rename fails with "Access is denied" when the target file
// is open for reading by another process (e.g. the status page hammering
// state.json). MoveFileEx with MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH
// is the Windows API designed for atomic replacement and succeeds even when
// the target is open for reading (but not for writing).
func AtomicRename(source, target string) error {
	sourceUTF16, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return fmt.Errorf("securefs: rename: invalid source path: %w", err)
	}
	targetUTF16, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return fmt.Errorf("securefs: rename: invalid target path: %w", err)
	}
	// MOVEFILE_REPLACE_EXISTING (0x1) | MOVEFILE_WRITE_THROUGH (0x8)
	const flags = windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH
	if err := windows.MoveFileEx(sourceUTF16, targetUTF16, flags); err != nil {
		// Fall back to os.Rename for error consistency; it may succeed if
		// the file was closed between the MoveFileEx attempt and now.
		if renameErr := os.Rename(source, target); renameErr != nil {
			return fmt.Errorf("securefs: rename: MoveFileEx: %w; os.Rename: %w", err, renameErr)
		}
	}
	return nil
}

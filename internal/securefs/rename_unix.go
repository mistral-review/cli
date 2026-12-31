//go:build !windows

package securefs

import "os"

// AtomicRename replaces the target file with the source file atomically.
// On Unix, os.Rename is already atomic and replaces existing files.
func AtomicRename(source, target string) error {
	return os.Rename(source, target)
}

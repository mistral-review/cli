//go:build !windows

package state

import (
	"fmt"
	"os"
)

func secureDir(path string) error {
	//nolint:gosec // G302: 0700 is the required mode for a directory; the 0600-or-less rule targets files (see secureFile)
	if err := os.Chmod(path, 0o700); err != nil {
		return fmt.Errorf("chmod directory %s: %w", path, err)
	}
	return nil
}

func secureFile(path string) error {
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chmod file %s: %w", path, err)
	}
	return nil
}

// CheckDirPermissions verifies that path is a directory with 0700 permissions.
func CheckDirPermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		return fmt.Errorf("directory %s permissions are %04o, want 0700", path, got)
	}
	return nil
}

// CheckFilePermissions verifies that path is a regular file with 0600 permissions.
func CheckFilePermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		return fmt.Errorf("file %s permissions are %04o, want 0600", path, got)
	}
	return nil
}

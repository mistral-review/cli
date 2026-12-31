//go:build !windows

package securefs

import (
	"fmt"
	"os"
)

func secureDir(path string) error {
	//nolint:gosec // G302: 0700 is the required mode for a directory; the 0600-or-less rule targets files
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

func checkDirPermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if got := info.Mode().Perm(); got != 0o700 {
		return fmt.Errorf("directory %s permissions are %04o, want 0700", path, got)
	}
	return nil
}

func checkFilePermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if got := info.Mode().Perm(); got != 0o600 {
		return fmt.Errorf("file %s permissions are %04o, want 0600", path, got)
	}
	return nil
}

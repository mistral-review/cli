// Package securefs provides shared file and directory permission helpers
// used by both the state store and the vault file backend. It centralizes
// the user-only permission model (0600 files, 0700 directories on Unix;
// protected user-only DACL on Windows) and the dangerous-directory refusals
// so that every credential-bearing write path enforces the same guarantees.
package securefs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SecureDir sets user-only permissions on a directory (0700 on Unix,
// protected user-only DACL on Windows).
func SecureDir(path string) error {
	return secureDir(path)
}

// SecureFile sets user-only permissions on a file (0600 on Unix,
// protected user-only DACL on Windows).
func SecureFile(path string) error {
	return secureFile(path)
}

// CheckDirPermissions verifies that path is a directory with user-only
// permissions (0700 on Unix, protected user-only DACL on Windows).
func CheckDirPermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return checkDirPermissions(path)
}

// CheckFilePermissions verifies that path is a regular file with user-only
// permissions (0600 on Unix, protected user-only DACL on Windows).
func CheckFilePermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return checkFilePermissions(path)
}

// RefuseDangerousDir refuses directory paths whose use would be catastrophic
// or ambiguous: the empty path, the filesystem root and the user's home
// directory (also after resolving symlinks). op names the calling operation
// in the error messages.
func RefuseDangerousDir(dir, op string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("securefs: %s: refusing an empty directory path", op)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("securefs: %s: resolve directory %q: %w", op, dir, err)
	}
	candidates := []string{abs}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		candidates = append(candidates, resolved)
	}
	home, _ := os.UserHomeDir()
	homeAbs := ""
	if home != "" {
		homeAbs, _ = filepath.Abs(home)
	}
	for _, c := range candidates {
		vol := filepath.VolumeName(c)
		if c == string(filepath.Separator) || c == vol+string(filepath.Separator) {
			return fmt.Errorf("securefs: %s: refusing the filesystem root %q as directory", op, c)
		}
		if homeAbs != "" && c == homeAbs {
			return fmt.Errorf("securefs: %s: refusing the home directory %q as directory; point at a dedicated subdirectory", op, c)
		}
	}
	return nil
}

// PrepareDir makes sure the directory exists and is user-only before any
// file is written into it. Because the directory path is user-customizable,
// a pre-existing directory is only ever VERIFIED, never modified: its
// permissions or ACLs are never replaced, since it may be a shared or
// third-party folder. A directory the tool creates itself is created 0700
// and secured. Dangerous targets (empty path, filesystem root, the user's
// home directory, a symlink) are refused before any modification.
func PrepareDir(dir string) error {
	if err := RefuseDangerousDir(dir, "write"); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("securefs: refusing directory %q: it is a symlink; point at a dedicated real directory", dir)
		}
		if !info.IsDir() {
			return fmt.Errorf("securefs: refusing directory %q: not a directory", dir)
		}
	case os.IsNotExist(err):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("securefs: create dir %s: %w", dir, err)
		}
		if err := SecureDir(dir); err != nil {
			return fmt.Errorf("securefs: secure dir %s: %w", dir, err)
		}
	default:
		return fmt.Errorf("securefs: inspect directory %s: %w", dir, err)
	}
	// Verify only: a pre-existing directory is used when it is already
	// user-only and refused otherwise — its rights are never replaced.
	if err := CheckDirPermissions(dir); err != nil {
		return fmt.Errorf("securefs: refusing directory %q: %w; point at a dedicated directory with user-only permissions", dir, err)
	}
	return nil
}

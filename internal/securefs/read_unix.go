//go:build !windows

package securefs

import "os"

// ReadFile reads the named file. On Unix a rename over an open file already
// succeeds and readers keep seeing one complete version, so this delegates to
// os.ReadFile; only Windows needs the delete-sharing open in read_windows.go.
func ReadFile(path string) ([]byte, error) {
	//nolint:gosec // G304: deliberate low-level delegate with os.ReadFile semantics; path validation is the caller's contract, exactly as for os.ReadFile itself.
	return os.ReadFile(path)
}

package vault

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/mistral-review/cli/internal/securefs"
)

// FileStore is the explicit restricted-file fallback backend. It persists
// secrets in a single JSON file inside the state directory with user-only
// permissions enforced through the shared securefs package (0600 file, 0700
// directory on Unix; protected user-only DACL on Windows).
//
// This backend exists for headless machines (SSH, WSL, CI) where no native OS
// vault is reachable. It is NEVER selected silently: the caller must explicitly
// opt in via --credentials-backend file, and a backend that previously
// succeeded is never transparently replaced by FileStore.
//
// Every write validates the canonical directory (dangerous-path refusals,
// symlink refusal, user-only permission verification) BEFORE any secret bytes
// touch the disk. A refused write leaves no file and no entries behind.
type FileStore struct {
	mu   sync.Mutex
	path string
}

// FileStoreName is the BackendName of the file fallback backend.
const FileStoreName = "file"

// NewFileStore returns a FileStore persisting entries in the given file.
// The file must live inside the state directory so the shared directory
// permission checks apply.
func NewFileStore(path string) *FileStore {
	return &FileStore{path: path}
}

// BackendName returns "file".
func (f *FileStore) BackendName() string { return FileStoreName }

// Path returns the backing file path (non-sensitive metadata).
func (f *FileStore) Path() string { return f.path }

// Available checks that the parent directory exists and is writable. The
// file itself may not exist yet (first write creates it).
func (f *FileStore) Available() error {
	dir := filepath.Dir(f.path)
	info, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // the state store creates the directory on first write
		}
		return fmt.Errorf("%w: cannot stat %s: %w", ErrUnavailable, dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", ErrUnavailable, dir)
	}
	return nil
}

// Get returns the value stored under key.
func (f *FileStore) Get(key string) (string, error) {
	entries, err := f.load()
	if err != nil {
		return "", err
	}
	v, ok := entries[key]
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return v, nil
}

// Set stores value under key, atomically replacing the file. The directory
// is validated BEFORE any secret bytes are written: a refused write leaves
// no file and no entries behind.
func (f *FileStore) Set(key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Validate the directory BEFORE writing any secret material.
	if err := securefs.PrepareDir(filepath.Dir(f.path)); err != nil {
		return fmt.Errorf("vault: file backend: directory validation failed (no bytes written): %w", err)
	}
	entries, err := f.loadUnlocked()
	if err != nil {
		return err
	}
	entries[key] = value
	return f.saveUnlocked(entries)
}

// Delete removes key. Deleting an absent key is not an error.
func (f *FileStore) Delete(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	entries, err := f.loadUnlocked()
	if err != nil {
		return err
	}
	if _, ok := entries[key]; !ok {
		return nil
	}
	delete(entries, key)
	if len(entries) == 0 {
		// Remove the file entirely when the last entry is gone, so no
		// empty credentials file lingers after uninstall.
		if err := os.Remove(f.path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("vault: file backend: remove %s: %w", f.path, err)
		}
		return nil
	}
	return f.saveUnlocked(entries)
}

// IsCorrupted reports whether the backing file exists but cannot be parsed
// as valid JSON. Used by recovery to detect corruption with typed errors
// instead of substring matching on error messages.
func (f *FileStore) IsCorrupted() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, err := f.loadUnlocked()
	return errors.Is(err, ErrCorrupted)
}

// load reads and decodes the backing file. A missing file is an empty store.
func (f *FileStore) load() (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loadUnlocked()
}

func (f *FileStore) loadUnlocked() (map[string]string, error) {
	// securefs.ReadFile opens with delete sharing on Windows and
	// securefs.AtomicRename replaces via POSIX semantics, so a concurrent
	// rename over the vault file does not fail while a reader holds it open.
	data, err := securefs.ReadFile(f.path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("vault: file backend: read %s: %w", f.path, err)
	}
	var entries map[string]string
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("%w: file backend: parse %s: %w", ErrCorrupted, f.path, err)
	}
	if entries == nil {
		entries = map[string]string{}
	}
	return entries, nil
}

// saveUnlocked writes entries atomically with user-only permissions enforced
// through securefs (0600 on Unix, protected user-only DACL on Windows).
// The directory has already been validated by Set before this is called.
func (f *FileStore) saveUnlocked(entries map[string]string) error {
	dir := filepath.Dir(f.path)
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("vault: file backend: marshal: %w", err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".tmp-vault-*")
	if err != nil {
		return fmt.Errorf("vault: file backend: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) //nolint:errcheck // best-effort cleanup; after rename the temp no longer exists
	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck,gosec // error path: the write error is the one reported
		return fmt.Errorf("vault: file backend: write temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("vault: file backend: close temp file: %w", err)
	}
	// Use securefs.SecureFile for platform-correct user-only permissions
	// (0600 on Unix, protected user-only DACL on Windows). A bare
	// os.Chmod(0600) sets no Windows ACL and would regress protection.
	if err := securefs.SecureFile(tmpName); err != nil {
		return fmt.Errorf("vault: file backend: secure temp file: %w", err)
	}
	if err := securefs.AtomicRename(tmpName, f.path); err != nil {
		return fmt.Errorf("vault: file backend: rename into %s: %w", f.path, err)
	}
	return nil
}

package vault

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// FileStore is the explicit restricted-file fallback backend. It persists
// secrets in a single JSON file inside the state directory with user-only
// permissions (0600 file, 0700 directory, or the equivalent user-only ACL on
// Windows).
//
// This backend exists for headless machines (SSH, WSL, CI) where no native OS
// vault is reachable. It is NEVER selected silently: the caller must explicitly
// opt in, and a backend that previously succeeded is never transparently
// replaced by FileStore. The backend name "file" is persisted as non-sensitive
// metadata in state.json so doctor and the user can always see which backend
// holds the credentials.
//
// The file format is a flat JSON object mapping installation-scoped keys to
// secret values. Multiline PEM values round-trip exactly (JSON string
// escaping preserves newlines).
type FileStore struct {
	mu   sync.Mutex
	path string
}

// FileStoreName is the BackendName of the file fallback backend.
const FileStoreName = "file"

// NewFileStore returns a FileStore persisting entries in the given file.
// The file should live inside the state directory so the existing directory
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

// Set stores value under key, atomically replacing the file.
func (f *FileStore) Set(key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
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

// Has reports whether key exists.
func (f *FileStore) Has(key string) bool {
	entries, err := f.load()
	if err != nil {
		return false
	}
	_, ok := entries[key]
	return ok
}

// load reads and decodes the backing file. A missing file is an empty store.
func (f *FileStore) load() (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loadUnlocked()
}

func (f *FileStore) loadUnlocked() (map[string]string, error) {
	data, err := os.ReadFile(f.path)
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

// saveUnlocked writes entries atomically with user-only permissions.
func (f *FileStore) saveUnlocked(entries map[string]string) error {
	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("vault: file backend: create dir %s: %w", dir, err)
	}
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
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("vault: file backend: secure temp file: %w", err)
	}
	if err := os.Rename(tmpName, f.path); err != nil {
		return fmt.Errorf("vault: file backend: rename into %s: %w", f.path, err)
	}
	return nil
}

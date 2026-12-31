package vault

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFileStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vault.json")
	fs := NewFileStore(path)

	if err := fs.Set("key1", "value1"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := fs.Get("key1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got != "value1" {
		t.Errorf("Get = %q, want %q", got, "value1")
	}
	if !fs.Has("key1") {
		t.Error("Has(key1) = false after Set")
	}
	if fs.Has("missing") {
		t.Error("Has(missing) = true")
	}
}

func TestFileStoreDurability(t *testing.T) {
	// A fresh FileStore instance must see writes from a previous instance:
	// this proves the backend is durable across process restarts.
	dir := t.TempDir()
	path := filepath.Join(dir, "vault.json")
	fs1 := NewFileStore(path)
	if err := fs1.Set("key", "durable-value"); err != nil {
		t.Fatal(err)
	}
	fs2 := NewFileStore(path)
	got, err := fs2.Get("key")
	if err != nil {
		t.Fatalf("fresh instance Get: %v", err)
	}
	if got != "durable-value" {
		t.Errorf("fresh instance Get = %q", got)
	}
}

func TestFileStoreDelete(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vault.json")
	fs := NewFileStore(path)
	if err := fs.Set("k1", "v1"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Set("k2", "v2"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Delete("k1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if fs.Has("k1") {
		t.Error("k1 should be gone after Delete")
	}
	if !fs.Has("k2") {
		t.Error("k2 must survive k1 deletion")
	}
	// Deleting an absent key is not an error.
	if err := fs.Delete("nonexistent"); err != nil {
		t.Errorf("Delete absent key: %v", err)
	}
	// Deleting the last entry removes the file entirely.
	if err := fs.Delete("k2"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("vault file should be removed when the last entry is deleted")
	}
}

func TestFileStoreCorruptedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vault.json")
	if err := os.WriteFile(path, []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	fs := NewFileStore(path)
	if _, err := fs.Get("key"); !errors.Is(err, ErrCorrupted) {
		t.Errorf("Get on corrupted file should wrap ErrCorrupted, got %v", err)
	}
}

func TestFileStorePermissions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vault.json")
	fs := NewFileStore(path)
	if err := fs.Set("key", "secret-value"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// On Unix, the file must be 0600.
	if info.Mode().Perm() != 0o600 {
		t.Errorf("vault file mode = %o, want 600", info.Mode().Perm())
	}
}

func TestFileStoreAvailable(t *testing.T) {
	dir := t.TempDir()
	fs := NewFileStore(filepath.Join(dir, "vault.json"))
	if err := fs.Available(); err != nil {
		t.Errorf("Available on empty dir: %v", err)
	}
	// Available on a path whose parent is a file, not a directory.
	filePath := filepath.Join(dir, "afile")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fs2 := NewFileStore(filepath.Join(filePath, "vault.json"))
	if err := fs2.Available(); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Available with file as parent should wrap ErrUnavailable, got %v", err)
	}
}

func TestFileStoreBackendName(t *testing.T) {
	fs := NewFileStore("/tmp/x")
	if fs.BackendName() != FileStoreName {
		t.Errorf("BackendName = %q, want %q", fs.BackendName(), FileStoreName)
	}
}

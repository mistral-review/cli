package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/securefs"
)

func TestGenerateInstallationID(t *testing.T) {
	id1, err := GenerateInstallationID()
	if err != nil {
		t.Fatal(err)
	}
	id2, err := GenerateInstallationID()
	if err != nil {
		t.Fatal(err)
	}
	if id1 == id2 {
		t.Error("two generated IDs must differ")
	}
	if len(id1) != 16 {
		t.Errorf("ID length = %d, want 16", len(id1))
	}
}

func TestKeyFormat(t *testing.T) {
	if got := Key("abc123", FieldPEM); got != "mistral-review/abc123/github-app-pem" {
		t.Errorf("Key = %q", got)
	}
}

func TestNamespacedRefusesEmptyID(t *testing.T) {
	mock := NewMockStore()
	if _, err := NewNamespaced(mock, ""); err == nil {
		t.Error("expected error for empty installation ID")
	}
	if _, err := NewNamespaced(nil, "abc"); err == nil {
		t.Error("expected error for nil backend")
	}
}

func TestNamespacedRoundTrip(t *testing.T) {
	mock := NewMockStore()
	ns, err := NewNamespaced(mock, "install-1")
	if err != nil {
		t.Fatal(err)
	}
	const pem = "-----BEGIN RSA PRIVATE KEY-----\nline1\nline2\n-----END RSA PRIVATE KEY-----\n"
	if err := ns.Set(FieldPEM, pem); err != nil {
		t.Fatal(err)
	}
	got, err := ns.Get(FieldPEM)
	if err != nil {
		t.Fatal(err)
	}
	if got != pem {
		t.Errorf("round trip mismatch")
	}
	entries := mock.Entries()
	if _, ok := entries["mistral-review/install-1/github-app-pem"]; !ok {
		t.Errorf("backend missing scoped key: %v", entries)
	}
}

func TestNamespacedDistinctInstallations(t *testing.T) {
	mock := NewMockStore()
	ns1, _ := NewNamespaced(mock, "install-1")
	ns2, _ := NewNamespaced(mock, "install-2")
	if err := ns1.Set(FieldPEM, "pem-one"); err != nil {
		t.Fatal(err)
	}
	if err := ns2.Set(FieldPEM, "pem-two"); err != nil {
		t.Fatal(err)
	}
	v1, _ := ns1.Get(FieldPEM)
	v2, _ := ns2.Get(FieldPEM)
	if v1 != "pem-one" || v2 != "pem-two" {
		t.Errorf("cross-installation leak: ns1=%q ns2=%q", v1, v2)
	}
	if err := ns1.Delete(FieldPEM); err != nil {
		t.Fatal(err)
	}
	if _, err := ns1.Get(FieldPEM); !errors.Is(err, ErrNotFound) {
		t.Error("ns1 should return ErrNotFound after delete")
	}
	if v2after, _ := ns2.Get(FieldPEM); v2after != "pem-two" {
		t.Error("ns2 must retain its PEM after ns1 delete")
	}
}

func TestMockStoreFailureInjection(t *testing.T) {
	mock := NewMockStore()
	mock.SetErr = ErrLocked
	if err := mock.Set("k", "v"); !errors.Is(err, ErrLocked) {
		t.Errorf("Set should return ErrLocked, got %v", err)
	}
	mock.SetErr = nil
	mock.GetErr = ErrUnavailable
	if _, err := mock.Get("k"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Get should return ErrUnavailable, got %v", err)
	}
	mock.GetErr = nil
	mock.DeleteErr = ErrPermissionDenied
	if err := mock.Delete("k"); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("Delete should return ErrPermissionDenied, got %v", err)
	}
}

func TestMockStoreNotFound(t *testing.T) {
	mock := NewMockStore()
	if _, err := mock.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get missing should wrap ErrNotFound, got %v", err)
	}
}

func TestMockStoreGetHook(t *testing.T) {
	// GetHook fires before Get, enabling read-back failure simulation.
	mock := NewMockStore()
	if err := mock.Set("k", "v"); err != nil {
		t.Fatal(err)
	}
	mock.GetHook = func(key string) error { return ErrCorrupted }
	if _, err := mock.Get("k"); !errors.Is(err, ErrCorrupted) {
		t.Errorf("GetHook should inject ErrCorrupted, got %v", err)
	}
}

func TestFileStoreRoundTrip(t *testing.T) {
	dir := secureTestDir(t)
	// securefs.PrepareDir requires 0700; t.TempDir gives 0700 on Unix.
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
		t.Errorf("Get = %q", got)
	}
}

func TestFileStoreValidatesDirBeforeWrite(t *testing.T) {
	// A shared (0755) directory must be refused BEFORE any bytes are written.
	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "vault.json")
	fs := NewFileStore(path)
	err := fs.Set("key", "secret-value")
	if err == nil {
		t.Fatal("Set into a shared directory should be refused")
	}
	// No file may have been created.
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Error("refused write must not create the vault file")
	}
}

func TestFileStoreDelete(t *testing.T) {
	dir := secureTestDir(t)
	path := filepath.Join(dir, "vault.json")
	fs := NewFileStore(path)
	if err := fs.Set("k1", "v1"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Delete("k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Get("k1"); !errors.Is(err, ErrNotFound) {
		t.Error("k1 should be gone after delete")
	}
	// File removed when last entry is deleted.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("vault file should be removed when last entry is deleted")
	}
}

func TestFileStoreCorruptedFile(t *testing.T) {
	dir := secureTestDir(t)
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
	dir := secureTestDir(t)
	path := filepath.Join(dir, "vault.json")
	fs := NewFileStore(path)
	if err := fs.Set("key", "secret"); err != nil {
		t.Fatal(err)
	}
	// Use securefs.CheckFilePermissions for platform-correct verification:
	// 0600 mode on Unix, protected user-only DACL on Windows. A bare
	// os.Stat().Mode().Perm() check is meaningless on Windows.
	if err := securefs.CheckFilePermissions(path); err != nil {
		t.Errorf("vault file permissions: %v", err)
	}
}

func TestMultilinePEMRoundTrip(t *testing.T) {
	pem := strings.Join([]string{
		"-----BEGIN RSA PRIVATE KEY-----",
		"MIIEowIBAAKCAQEAxn36vsxpr0k7lswz2j3+S1jBwOcgA0F1DU7sIXUcE3RylLGy",
		"-----END RSA PRIVATE KEY-----",
		"",
	}, "\n")
	dir := secureTestDir(t)
	fs := NewFileStore(filepath.Join(dir, "vault.json"))
	ns, _ := NewNamespaced(fs, "inst")
	if err := ns.Set(FieldPEM, pem); err != nil {
		t.Fatal(err)
	}
	// Fresh instance proves durability.
	fs2 := NewFileStore(filepath.Join(dir, "vault.json"))
	ns2, _ := NewNamespaced(fs2, "inst")
	got, err := ns2.Get(FieldPEM)
	if err != nil {
		t.Fatal(err)
	}
	if got != pem {
		t.Errorf("PEM round trip mismatch: got %d bytes, want %d", len(got), len(pem))
	}
}

// secureTestDir returns a user-only protected directory for FileStore tests.
// t.TempDir() creates 0755 directories on macOS and inherited-DACL directories
// on Windows, both of which securefs.PrepareDir correctly refuses. FileStore
// tests need a directory secured through the proper securefs helper.
func secureTestDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Use securefs.SecureDir for platform-correct protection: 0700 on Unix,
	// protected user-only DACL on Windows. A bare os.Chmod is a no-op for
	// DACL on Windows.
	if err := securefs.SecureDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

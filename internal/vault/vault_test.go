package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallationIDStable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	id1, err := InstallationID(dir)
	if err != nil {
		t.Fatalf("InstallationID: %v", err)
	}
	id2, err := InstallationID(dir)
	if err != nil {
		t.Fatalf("InstallationID second call: %v", err)
	}
	if id1 != id2 {
		t.Errorf("InstallationID not stable: %q vs %q", id1, id2)
	}
	if len(id1) != 16 {
		t.Errorf("InstallationID length = %d, want 16 hex chars", len(id1))
	}
}

func TestInstallationIDDistinctDirs(t *testing.T) {
	base := t.TempDir()
	id1, _ := InstallationID(filepath.Join(base, "install-a"))
	id2, _ := InstallationID(filepath.Join(base, "install-b"))
	if id1 == id2 {
		t.Errorf("distinct directories must yield distinct installation IDs, both got %q", id1)
	}
}

func TestInstallationIDStableBeforeAndAfterDirExists(t *testing.T) {
	// Regression test: EvalSymlinks returned different results depending on
	// whether the directory existed, producing different IDs between the
	// setup run (dir absent) and subsequent runs (dir present).
	base := t.TempDir()
	dir := filepath.Join(base, "not-yet-created", "home")
	before, err := InstallationID(dir)
	if err != nil {
		t.Fatalf("before mkdir: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	after, err := InstallationID(dir)
	if err != nil {
		t.Fatalf("after mkdir: %v", err)
	}
	if before != after {
		t.Errorf("InstallationID changed after directory creation: %q vs %q", before, after)
	}
}

func TestKeyFormat(t *testing.T) {
	key := Key("abc123", FieldPEM)
	if key != "mistral-review/abc123/github-app-pem" {
		t.Errorf("Key = %q", key)
	}
}

func TestNamespacedRefusesEmptyID(t *testing.T) {
	mock := NewMockStore()
	if _, err := NewNamespaced(mock, ""); err == nil {
		t.Error("expected error for empty installation ID")
	}
	if _, err := NewNamespaced(mock, "   "); err == nil {
		t.Error("expected error for whitespace-only installation ID")
	}
	if _, err := NewNamespaced(nil, "abc"); err == nil {
		t.Error("expected error for nil backend")
	}
}

func TestNamespacedRoundTrip(t *testing.T) {
	mock := NewMockStore()
	ns, err := NewNamespaced(mock, "install-1")
	if err != nil {
		t.Fatalf("NewNamespaced: %v", err)
	}
	const pem = "-----BEGIN RSA PRIVATE KEY-----\nline1\nline2\n-----END RSA PRIVATE KEY-----\n"
	if err := ns.Set(FieldPEM, pem); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := ns.Get(FieldPEM)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got != pem {
		t.Errorf("round trip mismatch:\n got: %q\nwant: %q", got, pem)
	}
	// The backend sees the fully scoped key.
	entries := mock.Entries()
	if _, ok := entries["mistral-review/install-1/github-app-pem"]; !ok {
		t.Errorf("backend entries missing scoped key: %v", entries)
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
	// Deleting from one installation must not affect the other.
	if err := ns1.Delete(FieldPEM); err != nil {
		t.Fatal(err)
	}
	if ns1.Has(FieldPEM) {
		t.Error("ns1 should not have PEM after delete")
	}
	if !ns2.Has(FieldPEM) {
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
	if mock.Has("k") {
		t.Error("Has should return false when GetErr is set")
	}
	mock.GetErr = nil
	mock.DeleteErr = ErrPermissionDenied
	if err := mock.Delete("k"); !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("Delete should return ErrPermissionDenied, got %v", err)
	}
	mock.DeleteErr = nil
	mock.AvailableErr = ErrLocked
	if err := mock.Available(); !errors.Is(err, ErrLocked) {
		t.Errorf("Available should return ErrLocked, got %v", err)
	}
}

func TestMockStoreNotFound(t *testing.T) {
	mock := NewMockStore()
	if _, err := mock.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get missing key should wrap ErrNotFound, got %v", err)
	}
}

func TestValidateField(t *testing.T) {
	for _, f := range Fields {
		if !ValidateField(f) {
			t.Errorf("ValidateField(%q) = false", f)
		}
	}
	if ValidateField("nonexistent") {
		t.Error("ValidateField(nonexistent) = true")
	}
}

func TestMultilinePEMRoundTrip(t *testing.T) {
	// A realistic multiline PEM must round-trip byte-for-byte through every
	// backend, without truncation or newline mangling.
	pem := strings.Join([]string{
		"-----BEGIN RSA PRIVATE KEY-----",
		"MIIEowIBAAKCAQEAxn36vsxpr0k7lswz2j3+S1jBwOcgA0F1DU7sIXUcE3RylLGy",
		"HDoTE04Yq96d9TwmYMHNq1ZnJjklczXuzv5YH2xJ21C87abWCUlU4K/e5seJuG7e",
		"-----END RSA PRIVATE KEY-----",
		"",
	}, "\n")

	t.Run("mock", func(t *testing.T) {
		mock := NewMockStore()
		ns, _ := NewNamespaced(mock, "inst")
		if err := ns.Set(FieldPEM, pem); err != nil {
			t.Fatal(err)
		}
		got, err := ns.Get(FieldPEM)
		if err != nil {
			t.Fatal(err)
		}
		if got != pem {
			t.Errorf("PEM round trip mismatch: got %d bytes, want %d", len(got), len(pem))
		}
	})

	t.Run("file", func(t *testing.T) {
		dir := t.TempDir()
		fs := NewFileStore(filepath.Join(dir, "vault.json"))
		ns, _ := NewNamespaced(fs, "inst")
		if err := ns.Set(FieldPEM, pem); err != nil {
			t.Fatal(err)
		}
		// Read from a FRESH FileStore instance to prove durability.
		fs2 := NewFileStore(filepath.Join(dir, "vault.json"))
		ns2, _ := NewNamespaced(fs2, "inst")
		got, err := ns2.Get(FieldPEM)
		if err != nil {
			t.Fatal(err)
		}
		if got != pem {
			t.Errorf("PEM round trip mismatch: got %d bytes, want %d", len(got), len(pem))
		}
	})
}

func TestLargePayloadRoundTrip(t *testing.T) {
	// Test a large credential payload (e.g. a big PEM or a large secret)
	// against backend limits. Windows generic credentials have a ~2560 byte
	// blob limit for CRED_TYPE_GENERIC; the file and mock backends must
	// handle larger payloads without truncation.
	large := strings.Repeat("A", 64*1024) // 64 KB
	dir := t.TempDir()
	fs := NewFileStore(filepath.Join(dir, "vault.json"))
	ns, _ := NewNamespaced(fs, "inst")
	if err := ns.Set(FieldPEM, large); err != nil {
		t.Fatalf("Set large payload: %v", err)
	}
	got, err := ns.Get(FieldPEM)
	if err != nil {
		t.Fatalf("Get large payload: %v", err)
	}
	if got != large {
		t.Errorf("large payload truncated: got %d bytes, want %d", len(got), len(large))
	}
}

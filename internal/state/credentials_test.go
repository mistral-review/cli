package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/vault"
)

func testCreds() *Credentials {
	return &Credentials{
		GitHubAppID:   12345,
		GitHubAppSlug: "test-app",
		ClientID:      "client-id-fake",
		ClientSecret:  "client-secret-fake",
		WebhookSecret: "webhook-secret-fake",
		PEM: "-----BEGIN RSA PRIVATE KEY-----\n" +
			"MIIEowIBAAKCAQEAxn36vsxpr0k7lswz2j3+S1jBwOcgA0F1DU7sIXUcE3RylLGy\n" +
			"-----END RSA PRIVATE KEY-----\n",
	}
}

func newTestCS(t *testing.T, backend vault.Store) (*CredentialStore, *Store) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "home")
	store := NewStore(dir)
	cs, err := NewCredentialStore(store, backend, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	return cs, store
}

func TestCredentialStoreRoundTrip(t *testing.T) {
	mock := vault.NewMockStore()
	cs, _ := newTestCS(t, mock)
	creds := testCreds()
	if err := cs.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	loaded, err := cs.LoadCredentials()
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if loaded.GitHubAppID != creds.GitHubAppID || loaded.PEM != creds.PEM ||
		loaded.ClientSecret != creds.ClientSecret || loaded.WebhookSecret != creds.WebhookSecret {
		t.Error("round trip mismatch")
	}
}

func TestCredentialStoreInstallationIDPersisted(t *testing.T) {
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	if err := cs.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}
	// A fresh CredentialStore must load the SAME installation ID.
	cs2, err := NewCredentialStore(store, mock, "")
	if err != nil {
		t.Fatal(err)
	}
	if cs2.InstallationID() != cs.InstallationID() {
		t.Errorf("installation ID not persisted: %q vs %q", cs2.InstallationID(), cs.InstallationID())
	}
}

func TestCredentialStoreOverwriteGuard(t *testing.T) {
	mock := vault.NewMockStore()
	cs, _ := newTestCS(t, mock)
	creds1 := testCreds()
	creds1.GitHubAppID = 111
	if err := cs.SaveCredentials(creds1); err != nil {
		t.Fatal(err)
	}
	// Saving a different App ID must be refused.
	creds2 := testCreds()
	creds2.GitHubAppID = 222
	if err := cs.SaveCredentials(creds2); err == nil {
		t.Error("SaveCredentials with different App ID should be refused")
	} else if !strings.Contains(err.Error(), "refuse to overwrite") {
		t.Errorf("error should mention overwrite refusal: %v", err)
	}
	// Explicit overwrite must succeed.
	if err := cs.SaveCredentialsOverwrite(creds2); err != nil {
		t.Errorf("SaveCredentialsOverwrite should succeed: %v", err)
	}
}

func TestCredentialStoreValidatesRequiredFields(t *testing.T) {
	mock := vault.NewMockStore()
	cs, _ := newTestCS(t, mock)
	if err := cs.SaveCredentials(nil); err == nil {
		t.Error("nil credentials should be refused")
	}
	if err := cs.SaveCredentials(&Credentials{}); err == nil {
		t.Error("zero AppID should be refused")
	}
	c := testCreds()
	c.ClientSecret = ""
	if err := cs.SaveCredentials(c); err == nil {
		t.Error("empty client secret should be refused")
	}
	c = testCreds()
	c.WebhookSecret = ""
	if err := cs.SaveCredentials(c); err == nil {
		t.Error("empty webhook secret should be refused")
	}
}

func TestCredentialStoreProbeDistinguishesFailures(t *testing.T) {
	mock := vault.NewMockStore()
	cs, _ := newTestCS(t, mock)
	if err := cs.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}

	// Healthy.
	status := cs.ProbeCredentials()
	if !status.Present || status.Error != nil {
		t.Errorf("healthy probe: %+v", status)
	}

	// Locked.
	mock.GetErr = vault.ErrLocked
	status = cs.ProbeCredentials()
	if status.Error == nil || !errors.Is(status.Error, vault.ErrLocked) {
		t.Errorf("locked probe should wrap ErrLocked: %+v", status)
	}
	if status.NotFound {
		t.Error("locked must NOT be reported as not-found")
	}

	// Unavailable.
	mock.GetErr = vault.ErrUnavailable
	status = cs.ProbeCredentials()
	if status.Error == nil || !errors.Is(status.Error, vault.ErrUnavailable) {
		t.Errorf("unavailable probe should wrap ErrUnavailable: %+v", status)
	}

	// Genuine not-found (empty vault, reachable backend).
	mock2 := vault.NewMockStore()
	cs2, store2 := newTestCS(t, mock2)
	// Record backend metadata without writing secrets.
	st, _ := store2.LoadOrNew()
	st.Config[ConfigKeyCredentialsBackend] = "mock"
	st.Config[ConfigKeyCredentialsInstallationID] = cs2.InstallationID()
	st.Resources.GitHubAppID = 1
	if err := store2.Save(st); err != nil {
		t.Fatal(err)
	}
	status = cs2.ProbeCredentials()
	if !status.NotFound {
		t.Errorf("empty vault should report NotFound: %+v", status)
	}
}

func TestCredentialStoreDeleteVerifiesIdentity(t *testing.T) {
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	if err := cs.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}
	// Create a store with a DIFFERENT installation ID.
	cs2, err := NewCredentialStore(store, mock, "different-id")
	if err != nil {
		t.Fatal(err)
	}
	// Delete must refuse due to identity mismatch.
	if err := cs2.DeleteCredentials(); err == nil {
		t.Error("DeleteCredentials with mismatched ID should be refused")
	} else if !strings.Contains(err.Error(), "refuse to delete") {
		t.Errorf("error should mention refusal: %v", err)
	}
	// Original entries must still exist.
	if _, err := cs.LoadCredentials(); err != nil {
		t.Errorf("original credentials should survive refused delete: %v", err)
	}
}

func TestMigrationSuccess(t *testing.T) {
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	if err := store.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}
	migrated, err := cs.MigrateLegacyCredentials()
	if err != nil {
		t.Fatalf("MigrateLegacyCredentials: %v", err)
	}
	if !migrated {
		t.Error("should report migrated=true")
	}
	if cs.LegacyCredentialsPresent() {
		t.Error("legacy file should be removed after migration")
	}
	loaded, err := cs.LoadCredentials()
	if err != nil {
		t.Fatalf("LoadCredentials after migration: %v", err)
	}
	if loaded.PEM != testCreds().PEM {
		t.Error("migrated PEM mismatch")
	}
}

func TestMigrationValidatesAllFields(t *testing.T) {
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	// Legacy file with empty client secret.
	creds := testCreds()
	creds.ClientSecret = ""
	if err := store.SaveCredentials(creds); err != nil {
		t.Fatal(err)
	}
	migrated, err := cs.MigrateLegacyCredentials()
	if err == nil {
		t.Error("migration with empty client secret should fail")
	}
	if migrated {
		t.Error("should report migrated=false")
	}
	if !cs.LegacyCredentialsPresent() {
		t.Error("legacy file must be preserved")
	}
}

func TestMigrationFatalOnStateLoadError(t *testing.T) {
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	if err := store.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}
	// Corrupt state.json so Load fails with a non-NotExist error.
	if err := os.WriteFile(filepath.Join(store.Dir(), StateFile), []byte("{corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrated, err := cs.MigrateLegacyCredentials()
	if err == nil {
		t.Error("migration with corrupted state.json should fail")
	}
	if migrated {
		t.Error("should report migrated=false")
	}
	if !cs.LegacyCredentialsPresent() {
		t.Error("legacy file must be preserved")
	}
}

func TestMigrationRetryAfterFailure(t *testing.T) {
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	if err := store.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}
	mock.SetErr = vault.ErrUnavailable
	if _, err := cs.MigrateLegacyCredentials(); err == nil {
		t.Fatal("first attempt should fail")
	}
	if !cs.LegacyCredentialsPresent() {
		t.Fatal("legacy file must survive failed migration")
	}
	mock.SetErr = nil
	migrated, err := cs.MigrateLegacyCredentials()
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !migrated {
		t.Error("retry should succeed")
	}
}

func TestMigrationRefusesOverwrite(t *testing.T) {
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	ns, _ := vault.NewNamespaced(mock, cs.InstallationID())
	if err := ns.Set(vault.FieldPEM, "different-pem"); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}
	migrated, err := cs.MigrateLegacyCredentials()
	if err == nil {
		t.Error("migration should refuse to overwrite differing vault entry")
	}
	if migrated {
		t.Error("should report migrated=false")
	}
	got, _ := ns.Get(vault.FieldPEM)
	if got != "different-pem" {
		t.Error("existing vault entry must be untouched")
	}
}

func TestMigrationRoundTripVerification(t *testing.T) {
	// GetHook fires on read-back AFTER writes succeed, genuinely simulating
	// a backend that writes but reads back corrupted data.
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	if err := store.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}
	mock.GetHook = func(key string) error { return vault.ErrCorrupted }
	migrated, err := cs.MigrateLegacyCredentials()
	if err == nil {
		t.Error("migration should fail when read-back is corrupted")
	}
	if migrated {
		t.Error("should report migrated=false")
	}
	if !cs.LegacyCredentialsPresent() {
		t.Error("legacy file must be preserved")
	}
}

func TestDeleteCredentialsRecoveryCorruptedFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	store := NewStore(dir)
	// Do NOT pre-create the directory: the state package creates it with
	// proper user-only permissions (0700 Unix, protected DACL Windows) on
	// first Save. Pre-creating with os.MkdirAll would create inherited DACL
	// on Windows, which securefs correctly refuses.
	fs := vault.NewFileStore(filepath.Join(dir, VaultFile))
	cs, err := NewCredentialStore(store, fs, "")
	if err != nil {
		t.Fatal(err)
	}
	// Save credentials first — this creates the directory through the
	// state package's prepareDir with proper platform-specific protection.
	if err := cs.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}
	// Corrupt the vault file.
	if err := os.WriteFile(filepath.Join(dir, VaultFile), []byte("{corrupted json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Normal delete should fail.
	if err := cs.DeleteCredentials(); err == nil {
		t.Fatal("DeleteCredentials on corrupted file should fail")
	}
	// Recovery should succeed.
	recovered, err := cs.DeleteCredentialsRecovery()
	if err != nil {
		t.Fatalf("DeleteCredentialsRecovery: %v", err)
	}
	if !recovered {
		t.Error("should report recovered=true for corrupted file")
	}
	// Vault file should be gone.
	if _, err := os.Stat(filepath.Join(dir, VaultFile)); !os.IsNotExist(err) {
		t.Error("corrupted vault file should be removed")
	}
}

func TestDeleteCredentialsRecoveryNativeBackendRefused(t *testing.T) {
	mock := vault.NewMockStoreNamed("keychain")
	cs, _ := newTestCS(t, mock)
	if err := cs.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}
	// Inject corruption error.
	mock.GetErr = vault.ErrCorrupted
	mock.DeleteErr = vault.ErrCorrupted
	recovered, err := cs.DeleteCredentialsRecovery()
	if err == nil {
		t.Error("recovery on native backend should be refused")
	}
	if recovered {
		t.Error("should report recovered=false for native backend")
	}
}

func TestDeleteCredentialsRecoveryIdentityMismatch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	store := NewStore(dir)
	// Do NOT pre-create: state package creates the directory with proper
	// platform-specific protection on first Save.
	fs := vault.NewFileStore(filepath.Join(dir, VaultFile))
	cs, err := NewCredentialStore(store, fs, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.SaveCredentials(testCreds()); err != nil {
		t.Fatal(err)
	}
	// Corrupt the vault file.
	if err := os.WriteFile(filepath.Join(dir, VaultFile), []byte("{corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Create a store with a different installation ID.
	cs2, err := NewCredentialStore(store, fs, "different-id")
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := cs2.DeleteCredentialsRecovery()
	if err == nil {
		t.Error("recovery with identity mismatch should be refused")
	}
	if recovered {
		t.Error("should report recovered=false on identity mismatch")
	}
	// Corrupted file must still exist.
	if _, err := os.Stat(filepath.Join(dir, VaultFile)); err != nil {
		t.Error("corrupted file must be preserved on identity mismatch")
	}
}

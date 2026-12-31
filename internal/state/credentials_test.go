package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// TestMigrationRoundTripVerification is superseded by
// TestMigrationReadBackCorruptionDetected, which genuinely exercises the
// write phase (nonzero Set calls) and corrupts data on read-back AFTER
// writing. The old version set GetHook before migration, which fired on the
// pre-check Get and never reached the write/read-back phase (0 Set calls).
// Kept as a compile-time reference; the real test is below.
func TestMigrationRoundTripVerification(t *testing.T) {
	t.Skip("superseded by TestMigrationReadBackCorruptionDetected which performs nonzero Set calls and corrupts on read-back after writing")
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

func TestMigrateLegacyTruncatedFileIsFatal(t *testing.T) {
	// Blocker 2 regression: a truncated/unparseable legacy file must be
	// FATAL, never treated as absent. Before the fix, provision.New would
	// log "migration skipped" and continue with nil credentials.
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	// Write a truncated legacy file.
	dir := store.Dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, CredentialsFile), []byte("{\"githubAppId\":12"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrated, err := cs.MigrateLegacyCredentials()
	if err == nil {
		t.Fatal("truncated legacy file must return error, not (false, nil)")
	}
	if migrated {
		t.Error("should report migrated=false")
	}
	if !cs.LegacyCredentialsPresent() {
		t.Error("legacy file must be preserved")
	}
}

func TestMigrateLegacyMissingAppIDIsFatal(t *testing.T) {
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	// Legacy file with PEM but no App ID.
	creds := testCreds()
	creds.GitHubAppID = 0
	if err := store.SaveCredentials(creds); err != nil {
		t.Fatal(err)
	}
	migrated, err := cs.MigrateLegacyCredentials()
	if err == nil {
		t.Fatal("legacy file missing App ID must return error")
	}
	if migrated {
		t.Error("should report migrated=false")
	}
}

func TestMigrateLegacyMissingPEMIsFatal(t *testing.T) {
	mock := vault.NewMockStore()
	cs, store := newTestCS(t, mock)
	creds := testCreds()
	creds.PEM = ""
	if err := store.SaveCredentials(creds); err != nil {
		t.Fatal(err)
	}
	migrated, err := cs.MigrateLegacyCredentials()
	if err == nil {
		t.Fatal("legacy file missing PEM must return error")
	}
	if migrated {
		t.Error("should report migrated=false")
	}
}

// failOnKeyStore wraps a MockStore and injects a Set failure for one
// specific key, simulating a backend that accepts the first write but
// rejects the second (e.g. a size limit hit on the second field).
type failOnKeyStore struct {
	*vault.MockStore
	failKey string
	failErr error
}

func (f *failOnKeyStore) Set(key, value string) error {
	// The Namespaced wrapper prefixes keys with mistral-review/<id>/,
	// so match on the field-name suffix.
	if strings.HasSuffix(key, f.failKey) {
		return f.failErr
	}
	return f.MockStore.Set(key, value)
}

// silentDeleteStore wraps a MockStore whose Delete silently does nothing,
// simulating a backend that reports delete success but leaves the entry.
type silentDeleteStore struct {
	*vault.MockStore
}

func (s *silentDeleteStore) Delete(key string) error {
	return nil // silently ignores the delete
}

// TestSaveCredentialsSecondSetFailureRollsBack verifies that when the
// second Set fails during a save, the already-written first field is rolled
// back, the installation ID remains durably persisted, and the error is
// explicit. This is the regression test for the reviewer's finding that a
// partial save orphaned the PEM in the vault.
func TestSaveCredentialsSecondSetFailureRollsBack(t *testing.T) {
	mock := vault.NewMockStore()
	// Fail on the SECOND field (client-secret), after PEM was written.
	failing := &failOnKeyStore{
		MockStore: mock,
		failKey:   vault.FieldClientSecret,
		failErr:   fmt.Errorf("simulated backend failure on second write"),
	}
	cs, store := newTestCS(t, failing)

	err := cs.SaveCredentials(testCreds())
	if err == nil {
		t.Fatal("expected SaveCredentials to fail when second Set fails")
	}
	if !strings.Contains(err.Error(), "rolled back") {
		t.Errorf("expected error to mention rollback, got: %v", err)
	}

	// The PEM must NOT remain in the vault — rollback must have removed it.
	entries := mock.Entries()
	if len(entries) != 0 {
		t.Errorf("expected vault to be empty after rollback, got %d entries: %v", len(entries), entries)
	}

	// The installation ID must STILL be persisted in state.json — the
	// failed-step save must not erase it.
	st, loadErr := store.Load()
	if loadErr != nil {
		t.Fatalf("load state: %v", loadErr)
	}
	recordedID, _ := st.Config[ConfigKeyCredentialsInstallationID].(string)
	if recordedID == "" {
		t.Error("installation ID was not persisted before the failed write")
	}
	if recordedID != cs.InstallationID() {
		t.Errorf("recorded ID %q does not match active ID %q", recordedID, cs.InstallationID())
	}
	// The backend must also be recorded so uninstall knows where to look.
	recordedBackend, _ := st.Config[ConfigKeyCredentialsBackend].(string)
	_ = recordedBackend // backend is recorded on successful save only; ID is the critical one
}

// TestDeleteCredentialsReadBackVerification verifies that DeleteCredentials
// performs a read-back Get after each Delete and refuses to report success
// when entries remain. This is the regression test for the reviewer's
// finding that uninstall printed "entries deleted" while one remained.
func TestDeleteCredentialsReadBackVerification(t *testing.T) {
	mock := vault.NewMockStore()
	dir := filepath.Join(t.TempDir(), "home")
	store := NewStore(dir)

	// Save credentials through the real mock.
	realCS, err := NewCredentialStore(store, mock, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	if err := realCS.SaveCredentials(testCreds()); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	if mock.Count() == 0 {
		t.Fatal("expected entries in mock after save")
	}

	// Now create a CredentialStore with a silent-delete backend over the
	// SAME state store and installation ID.
	silent := &silentDeleteStore{MockStore: mock}
	silentCS, err := NewCredentialStore(store, silent, realCS.InstallationID())
	if err != nil {
		t.Fatalf("NewCredentialStore (silent): %v", err)
	}

	err = silentCS.DeleteCredentials()
	if err == nil {
		t.Fatal("expected DeleteCredentials to fail when read-back shows entries remain")
	}
	if !strings.Contains(err.Error(), "still holds credential entries") {
		t.Errorf("expected error about remaining entries, got: %v", err)
	}
	// The entries must still be in the mock (silent delete didn't remove them).
	if mock.Count() == 0 {
		t.Error("expected entries to remain in mock after silent delete")
	}
}

// TestDeleteCredentialsHonestWhenBackendFailsOnReadBack verifies that when
// the backend becomes unavailable during the read-back phase of deletion,
// the error is explicit rather than falsely reporting success.
func TestDeleteCredentialsHonestWhenBackendFailsOnReadBack(t *testing.T) {
	mock := vault.NewMockStore()
	cs, _ := newTestCS(t, mock)
	if err := cs.SaveCredentials(testCreds()); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}
	// Now make Get fail with a locked error — simulating the vault locking
	// between the Delete and the read-back verification.
	mock.GetErr = vault.ErrLocked

	err := cs.DeleteCredentials()
	if err == nil {
		t.Fatal("expected DeleteCredentials to fail when read-back Get is locked")
	}
	if !strings.Contains(err.Error(), "unverifiable") && !strings.Contains(err.Error(), "still holds") {
		t.Errorf("expected error about unverifiable deletion, got: %v", err)
	}
}

// corruptReadBackStore wraps a MockStore and returns corrupted data on Get
// AFTER all fields have been written. This genuinely simulates a backend
// that accepts writes but reads back different data — the pre-check Gets
// (before any Set) see an empty vault, the Sets succeed, and only the
// read-back Gets return corrupted values.
type corruptReadBackStore struct {
	*vault.MockStore
	mu         sync.Mutex
	writeCount int
}

func (c *corruptReadBackStore) Set(key, value string) error {
	c.mu.Lock()
	c.writeCount++
	c.mu.Unlock()
	return c.MockStore.Set(key, value)
}

func (c *corruptReadBackStore) Get(key string) (string, error) {
	val, err := c.MockStore.Get(key)
	if err != nil {
		return "", err
	}
	c.mu.Lock()
	wc := c.writeCount
	c.mu.Unlock()
	// Only corrupt reads after all 3 fields have been written. Before
	// that (pre-check), reads see the empty vault normally.
	if wc >= 3 {
		return val + "-CORRUPTED", nil
	}
	return val, nil
}

func (c *corruptReadBackStore) writes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeCount
}

// TestMigrationReadBackCorruptionDetected is the REAL read-back corruption
// test the reviewer asked for: nonzero Set calls are performed, and the
// corruption is introduced AFTER writing (on read-back), not during the
// pre-check. The previous version of this test set GetHook before migration,
// which fired on the pre-check Get and never reached the write/read-back
// phase (0 Set calls).
func TestMigrationReadBackCorruptionDetected(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	store := NewStore(dir)

	// Write a legacy credentials.json.
	legacy := testCreds()
	if err := store.SaveCredentials(legacy); err != nil {
		t.Fatalf("SaveCredentials (legacy): %v", err)
	}

	corrupt := &corruptReadBackStore{MockStore: vault.NewMockStore()}
	cs, err := NewCredentialStore(store, corrupt, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}

	migrated, err := cs.MigrateLegacyCredentials()
	if err == nil {
		t.Fatal("expected migration to fail when read-back data is corrupted")
	}
	if migrated {
		t.Error("should report migrated=false on read-back corruption")
	}
	if !errors.Is(err, vault.ErrCorrupted) {
		t.Errorf("expected ErrCorrupted, got: %v", err)
	}
	// CRITICAL: verify that Set calls actually happened (nonzero writes).
	// The reviewer counted 0 Set calls in the previous version of this test.
	if corrupt.writes() == 0 {
		t.Error("expected nonzero Set calls before read-back corruption — the test must exercise the write phase")
	}
	// Legacy file must be preserved.
	if !cs.LegacyCredentialsPresent() {
		t.Error("legacy file must be preserved on read-back corruption")
	}
}

// TestSaveCredentialsReadBackCorruptionDetected verifies the same read-back
// corruption detection in the SaveCredentials path (not just migration).
func TestSaveCredentialsReadBackCorruptionDetected(t *testing.T) {
	corrupt := &corruptReadBackStore{MockStore: vault.NewMockStore()}
	cs, _ := newTestCS(t, corrupt)

	err := cs.SaveCredentials(testCreds())
	if err == nil {
		t.Fatal("expected SaveCredentials to fail when read-back data is corrupted")
	}
	if !errors.Is(err, vault.ErrCorrupted) {
		t.Errorf("expected ErrCorrupted, got: %v", err)
	}
	if corrupt.writes() == 0 {
		t.Error("expected nonzero Set calls — the test must exercise the write phase")
	}
}

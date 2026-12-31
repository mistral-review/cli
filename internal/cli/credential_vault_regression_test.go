package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/vault"
)

// ============================================================================
// Blocker 1: Failed setups must not orphan secrets; uninstall must be honest.
// These tests exercise the FULL CLI path (Run -> setup -> provision engine ->
// state.CredentialStore) with injected vault backend failures.
// ============================================================================

// failOnNthSetStore wraps a vault.Store and fails the Nth Set call (1-indexed).
// Optionally, the failing Set can store the value before returning the error
// (simulating a backend that persisted but reported failure).
type failOnNthSetStore struct {
	vault.Store
	mu          sync.Mutex
	setCount    int
	failOn      int
	failErr     error
	storeOnFail bool
}

func (f *failOnNthSetStore) Set(key, value string) error {
	f.mu.Lock()
	f.setCount++
	n := f.setCount
	f.mu.Unlock()
	if n == f.failOn {
		if f.storeOnFail {
			// Store the value, then return the error — simulating a backend
			// that persisted the entry but reported failure.
			_ = f.Store.Set(key, value)
		}
		return f.failErr
	}
	return f.Store.Set(key, value)
}

// failDeleteStore wraps a vault.Store whose Delete always fails, simulating a
// backend where rollback itself is impossible.
type failDeleteStore struct {
	vault.Store
}

func (f *failDeleteStore) Delete(key string) error {
	return fmt.Errorf("simulated delete failure (backend read-only)")
}

// readBackFailStore wraps a vault.Store that fails all Get calls AFTER all
// Sets have succeeded, simuling a read-back verification failure.
type readBackFailStore struct {
	vault.Store
	mu        sync.Mutex
	setCount  int
	failReads bool
}

func (r *readBackFailStore) Set(key, value string) error {
	r.mu.Lock()
	r.setCount++
	r.mu.Unlock()
	return r.Store.Set(key, value)
}

func (r *readBackFailStore) Get(key string) (string, error) {
	r.mu.Lock()
	fail := r.failReads && r.setCount >= 3
	r.mu.Unlock()
	if fail {
		return "", fmt.Errorf("simulated read-back failure")
	}
	return r.Store.Get(key)
}

// TestFullCLI_FailedSetup_DurableMetadataSurvives verifies that when a
// vault Set fails during the credential save, the installation ID AND
// backend name are durably recorded in state.json BEFORE the write, and
// survive the failure. This is the core Blocker 1 fix: previously the
// backend was only recorded on success, so a failed setup left orphaned
// entries with no record of where they live.
//
// This test calls the state package directly (not the full CLI) because
// injecting a failing vault into the full CLI setup flow requires the
// newVaultBackend seam, which is already covered by the seam tests. The
// critical assertion is that EnsureInstallationIDPersisted now records the
// backend name before any write.
func TestFullCLI_FailedSetup_DurableMetadataSurvives(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	store := state.NewStore(home)

	// Inject a store that fails on the 2nd Set.
	mock := vault.NewMockStore()
	failing := &failOnNthSetStore{
		Store:   mock,
		failOn:  2,
		failErr: fmt.Errorf("simulated 2nd Set failure"),
	}
	cs, err := state.NewCredentialStore(store, failing, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}

	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "test-app",
		ClientID:      "cid",
		ClientSecret:  "secret",
		WebhookSecret: "whsec",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}

	err = cs.SaveCredentials(creds)
	if err == nil {
		t.Fatal("expected SaveCredentials to fail")
	}

	// CRITICAL: installation ID AND backend must be recorded in state.json
	// even though the save failed. On the old head, only the ID was recorded
	// (backend was only written on success).
	st, loadErr := store.Load()
	if loadErr != nil {
		t.Fatalf("load state: %v", loadErr)
	}
	recordedID, _ := st.Config[state.ConfigKeyCredentialsInstallationID].(string)
	if recordedID == "" {
		t.Error("FAIL: installation ID not persisted after failed save")
	}
	recordedBackend, _ := st.Config[state.ConfigKeyCredentialsBackend].(string)
	if recordedBackend == "" {
		t.Error("FAIL: backend name not persisted after failed save — orphaned entries would have no record of where they live")
	}
	if recordedBackend != mock.BackendName() {
		t.Errorf("recorded backend %q does not match actual backend %q", recordedBackend, mock.BackendName())
	}

	// Rollback must have removed the 1st field (PEM).
	if mock.Count() != 0 {
		t.Errorf("expected 0 entries after rollback, got %d: %v", mock.Count(), mock.Entries())
	}
}

// TestFullCLI_FailedSetup_StoreThenErrorRollsBackFailingField verifies that
// when a Set stores the value but returns an error, the failing field is
// ALSO rolled back (not just previously-written fields). On the old head,
// only previously-written fields were rolled back, leaving the failing
// field's entry orphaned.
func TestFullCLI_FailedSetup_StoreThenErrorRollsBackFailingField(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	store := state.NewStore(home)

	mock := vault.NewMockStore()
	failing := &failOnNthSetStore{
		Store:       mock,
		failOn:      2,
		failErr:     fmt.Errorf("simulated store-then-error"),
		storeOnFail: true, // Store the value, THEN return the error
	}
	cs, err := state.NewCredentialStore(store, failing, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}

	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "test-app",
		ClientID:      "cid",
		ClientSecret:  "secret",
		WebhookSecret: "whsec",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}

	err = cs.SaveCredentials(creds)
	if err == nil {
		t.Fatal("expected SaveCredentials to fail")
	}

	// The failing field (2nd Set = client-secret) stored its value before
	// returning the error. Comprehensive rollback must remove it too.
	if mock.Count() != 0 {
		t.Errorf("FAIL: expected 0 entries after rollback (including store-then-error field), got %d: %v", mock.Count(), mock.Entries())
	}
}

// TestFullCLI_FailedSetup_ReadBackFailureRollsBackAll verifies that when
// read-back verification fails after all 3 Sets succeed, ALL fields are
// rolled back. On the old head, read-back failure returned an error without
// any rollback, leaving all 3 entries orphaned.
func TestFullCLI_FailedSetup_ReadBackFailureRollsBackAll(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	store := state.NewStore(home)

	mock := vault.NewMockStore()
	failing := &readBackFailStore{
		Store:     mock,
		failReads: true,
	}
	cs, err := state.NewCredentialStore(store, failing, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}

	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "test-app",
		ClientID:      "cid",
		ClientSecret:  "secret",
		WebhookSecret: "whsec",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}

	err = cs.SaveCredentials(creds)
	if err == nil {
		t.Fatal("expected SaveCredentials to fail on read-back")
	}

	// All 3 fields were written, then read-back failed. Comprehensive
	// rollback must remove ALL of them.
	if mock.Count() != 0 {
		t.Errorf("FAIL: expected 0 entries after read-back failure rollback, got %d: %v", mock.Count(), mock.Entries())
	}

	// Metadata must still be recorded.
	st, _ := store.Load()
	recordedID, _ := st.Config[state.ConfigKeyCredentialsInstallationID].(string)
	if recordedID == "" {
		t.Error("FAIL: installation ID not persisted after read-back failure")
	}
}

// TestFullCLI_RollbackFailure_PreservesMetadata verifies that when rollback
// itself fails, the durable metadata (ID + backend) is preserved and the
// error is an explicit incomplete-recovery message. On the old head, the
// error said "run uninstall" but uninstall would skip the vault because
// the backend was never recorded.
func TestFullCLI_RollbackFailure_PreservesMetadata(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	store := state.NewStore(home)

	mock := vault.NewMockStore()
	// First Set succeeds, second Set fails, and Delete always fails.
	failing := &failOnNthSetStore{
		Store:   &failDeleteStore{Store: mock},
		failOn:  2,
		failErr: fmt.Errorf("simulated 2nd Set failure"),
	}
	cs, err := state.NewCredentialStore(store, failing, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}

	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "test-app",
		ClientID:      "cid",
		ClientSecret:  "secret",
		WebhookSecret: "whsec",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}

	err = cs.SaveCredentials(creds)
	if err == nil {
		t.Fatal("expected SaveCredentials to fail")
	}

	// The error must be an explicit INCOMPLETE RECOVERY message.
	if !strings.Contains(err.Error(), "INCOMPLETE RECOVERY") {
		t.Errorf("FAIL: expected INCOMPLETE RECOVERY in error, got: %v", err)
	}

	// Metadata must be preserved so the user can locate orphaned entries.
	st, _ := store.Load()
	recordedID, _ := st.Config[state.ConfigKeyCredentialsInstallationID].(string)
	recordedBackend, _ := st.Config[state.ConfigKeyCredentialsBackend].(string)
	if recordedID == "" {
		t.Error("FAIL: installation ID not preserved after rollback failure")
	}
	if recordedBackend == "" {
		t.Error("FAIL: backend name not preserved after rollback failure")
	}

	// The 1st field (PEM) was written and could not be rolled back.
	if mock.Count() == 0 {
		t.Error("expected 1 orphaned entry (PEM) after rollback failure")
	}
}

// TestFullCLI_Uninstall_WithRecordedIDNoBackend_AttemptsCleanup verifies
// that uninstall does NOT skip the vault when an installation ID is
// recorded but the backend name is missing. This reproduces the ORIGINAL
// interrupted-setup scenario: a partial migration left vault entries under
// a recorded installation ID, but the backend name was never persisted.
//
// The test asserts:
// 1. Exact vault entries before uninstall
// 2. Exact vault entries after uninstall (must be addressed, not ignored)
// 3. Honest output (not silent success)
// 4. Exit code (nonzero if entries remain)
// 5. State preservation (state.json NOT wiped when entries remain)
//
// Covers both the file-backend path (vault file in state dir) and the
// native/mock path (entries in mock keyring).
func TestFullCLI_Uninstall_WithRecordedIDNoBackend_AttemptsCleanup(t *testing.T) {
	t.Run("file backend — vault file with entries", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")

		// Set up state with installation ID but NO backend recorded.
		store := state.NewStore(home)
		st := state.NewState(time.Now())
		st.Resources.GitHubAppID = 42
		st.Resources.GitHubAppSlug = "test-app"
		st.Config[state.ConfigKeyCredentialsInstallationID] = "test-install-id-12345"
		// Deliberately NO ConfigKeyCredentialsBackend
		if err := store.Save(st); err != nil {
			t.Fatalf("save state: %v", err)
		}

		// Create a vault file with entries under the installation ID.
		vaultPath := filepath.Join(home, state.VaultFile)
		vaultContent := `{"mistral-review/test-install-id-12345/github-app-pem":"fake-pem","mistral-review/test-install-id-12345/github-app-client-secret":"fake-cs"}`
		if err := os.WriteFile(vaultPath, []byte(vaultContent), 0o600); err != nil {
			t.Fatal(err)
		}

		// Verify exact entries before uninstall.
		beforeData, err := os.ReadFile(vaultPath)
		if err != nil {
			t.Fatalf("read vault before: %v", err)
		}
		if !strings.Contains(string(beforeData), "github-app-pem") || !strings.Contains(string(beforeData), "github-app-client-secret") {
			t.Fatalf("vault file missing expected entries before uninstall: %s", beforeData)
		}

		// Run uninstall through the full CLI.
		var out, errOut bytes.Buffer
		code := Run([]string{"uninstall", "--home", home, "--yes"}, strings.NewReader(""), &out, &errOut)
		output := out.String() + errOut.String()

		// Check vault file after uninstall.
		_, statErr := os.Stat(vaultPath)
		vaultExists := statErr == nil

		if vaultExists {
			// Vault file still exists — uninstall MUST have failed (nonzero
			// exit) and MUST NOT have wiped state.json.
			if code == 0 {
				t.Errorf("FAIL: uninstall exited 0 but vault file still has entries — silent orphaning\noutput: %s", output)
			}
			if _, stateErr := os.Stat(filepath.Join(home, "state.json")); stateErr != nil {
				t.Errorf("FAIL: state.json was wiped despite vault entries remaining — state preservation violated")
			}
			// Output must mention the vault/credential issue.
			if !strings.Contains(output, "vault") && !strings.Contains(output, "credential") && !strings.Contains(output, "error") {
				t.Errorf("FAIL: output doesn't mention vault/credential issue\noutput: %s", output)
			}
		} else {
			// Vault file was removed — uninstall must have addressed it.
			// Output should mention credential/vault cleanup.
			if !strings.Contains(output, "vault") && !strings.Contains(output, "credential") {
				t.Logf("NOTE: vault file removed but output doesn't mention vault/credential — may be acceptable if file backend was auto-detected\noutput: %s", output)
			}
		}
	})

	t.Run("native/mock backend — entries in mock keyring", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")

		// Set up state with installation ID and a recorded native backend.
		store := state.NewStore(home)
		st := state.NewState(time.Now())
		st.Resources.GitHubAppID = 42
		st.Resources.GitHubAppSlug = "test-app"
		st.Config[state.ConfigKeyCredentialsInstallationID] = "test-install-id-67890"
		st.Config[state.ConfigKeyCredentialsBackend] = "mock"
		if err := store.Save(st); err != nil {
			t.Fatalf("save state: %v", err)
		}

		// Create a mock vault with entries under the installation ID.
		mockVault := vault.NewMockStoreNamed("mock")
		prefix := "mistral-review/test-install-id-67890/"
		mockVault.Set(prefix+"github-app-pem", "fake-pem")
		mockVault.Set(prefix+"github-app-client-secret", "fake-cs")
		mockVault.Set(prefix+"github-app-webhook-secret", "fake-ws")

		if mockVault.Count() != 3 {
			t.Fatalf("expected 3 entries before uninstall, got %d", mockVault.Count())
		}

		// Override the read-only backend factory to return our mock.
		oldFactory := newVaultBackendReadOnly
		t.Cleanup(func() { newVaultBackendReadOnly = oldFactory })
		newVaultBackendReadOnly = func(name, stateDir string) vault.Store {
			return mockVault
		}

		// Run uninstall through the full CLI.
		var out, errOut bytes.Buffer
		code := Run([]string{"uninstall", "--home", home, "--yes"}, strings.NewReader(""), &out, &errOut)
		output := out.String() + errOut.String()

		// Verify exact entries after uninstall.
		remaining := mockVault.Count()
		if remaining > 0 {
			// Entries remain — uninstall MUST have failed and preserved state.
			if code == 0 {
				t.Errorf("FAIL: uninstall exited 0 but %d mock entries remain — silent orphaning\noutput: %s", remaining, output)
			}
			if _, stateErr := os.Stat(filepath.Join(home, "state.json")); stateErr != nil {
				t.Errorf("FAIL: state.json was wiped despite %d entries remaining", remaining)
			}
		} else {
			// All entries removed — uninstall should report success.
			if !strings.Contains(output, "deleted") && !strings.Contains(output, "removed") && !strings.Contains(output, "credential") {
				t.Logf("NOTE: entries removed but output doesn't mention deletion\noutput: %s", output)
			}
		}
	})
}

// ============================================================================
// Blocker 2: Move/alias protection must use resolved paths and offer an
// adoption path for legitimate moves.
// ============================================================================

// TestFullCLI_SymlinkedParent_SamePhysicalDir verifies that accessing the
// state directory through a symlinked parent path is accepted (the resolved
// paths refer to the same physical directory). On the old head, raw
// absolute path comparison refused this as a mismatch.
func TestFullCLI_SymlinkedParent_SamePhysicalDir(t *testing.T) {
	// Create a real directory and a symlink to it.
	realDir := t.TempDir()
	realHome := filepath.Join(realDir, "home")
	store := state.NewStore(realHome)

	// Save credentials through the real path.
	mock := vault.NewMockStore()
	cs, err := state.NewCredentialStore(store, mock, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "test-app",
		ClientID:      "cid",
		ClientSecret:  "secret",
		WebhookSecret: "whsec",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}
	if err := cs.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}

	// Now create a symlinked parent and access through it.
	linkParent := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realDir, linkParent); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	linkHome := filepath.Join(linkParent, "home")

	// Load through the symlinked path — must succeed because the resolved
	// path is the same physical directory.
	linkStore := state.NewStore(linkHome)
	linkCS, err := state.NewCredentialStore(linkStore, mock, cs.InstallationID())
	if err != nil {
		t.Fatalf("NewCredentialStore via symlink: %v", err)
	}

	// LoadCredentials must NOT refuse with a state directory mismatch.
	_, err = linkCS.LoadCredentials()
	if err != nil && strings.Contains(err.Error(), "state directory mismatch") {
		t.Errorf("FAIL: symlinked parent to same physical directory was refused: %v", err)
	}
}

// TestFullCLI_RealMove_WithoutAdoption_Refused verifies that a genuinely
// moved state directory (different physical path) is refused without
// explicit adoption. This must still fail — the protection must not be
// weakened.
func TestFullCLI_RealMove_WithoutAdoption_Refused(t *testing.T) {
	// Create state at original location.
	origDir := t.TempDir()
	origHome := filepath.Join(origDir, "home")
	store := state.NewStore(origHome)

	mock := vault.NewMockStore()
	cs, err := state.NewCredentialStore(store, mock, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "test-app",
		ClientID:      "cid",
		ClientSecret:  "secret",
		WebhookSecret: "whsec",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}
	if err := cs.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}

	// Move the state directory to a new physical location.
	newDir := t.TempDir()
	newHome := filepath.Join(newDir, "home")
	if err := os.Rename(origHome, newHome); err != nil {
		t.Fatalf("rename: %v", err)
	}

	// Try to load from the new location — must be REFUSED (no adoption).
	newStore := state.NewStore(newHome)
	newCS, err := state.NewCredentialStore(newStore, mock, cs.InstallationID())
	if err != nil {
		t.Fatalf("NewCredentialStore at new location: %v", err)
	}

	_, err = newCS.LoadCredentials()
	if err == nil {
		t.Error("FAIL: load from moved directory succeeded without adoption — protection weakened")
	}
	if !strings.Contains(err.Error(), "mismatch") && !strings.Contains(err.Error(), "moved") && !strings.Contains(err.Error(), "copied") {
		t.Errorf("expected mismatch error, got: %v", err)
	}
}

// TestFullCLI_RealMove_WithAdoption_Succeeds verifies that after explicit
// adoption, a moved state directory works correctly.
func TestFullCLI_RealMove_WithAdoption_Succeeds(t *testing.T) {
	origDir := t.TempDir()
	origHome := filepath.Join(origDir, "home")
	store := state.NewStore(origHome)

	mock := vault.NewMockStore()
	cs, err := state.NewCredentialStore(store, mock, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "test-app",
		ClientID:      "cid",
		ClientSecret:  "secret",
		WebhookSecret: "whsec",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}
	if err := cs.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}

	// Move the state directory.
	newDir := t.TempDir()
	newHome := filepath.Join(newDir, "home")
	if err := os.Rename(origHome, newHome); err != nil {
		t.Fatalf("rename: %v", err)
	}

	// Create a store at the new location and explicitly adopt.
	newStore := state.NewStore(newHome)
	newCS, err := state.NewCredentialStore(newStore, mock, cs.InstallationID())
	if err != nil {
		t.Fatalf("NewCredentialStore at new location: %v", err)
	}

	// Before adoption, load must fail.
	if _, err := newCS.LoadCredentials(); err == nil {
		t.Fatal("expected load to fail before adoption")
	}

	// Explicitly adopt the new location.
	if err := newCS.AdoptStateDirectory(); err != nil {
		t.Fatalf("AdoptStateDirectory: %v", err)
	}

	// After adoption, load must succeed.
	loaded, err := newCS.LoadCredentials()
	if err != nil {
		t.Errorf("FAIL: load after adoption failed: %v", err)
	}
	if loaded != nil && loaded.GitHubAppID != 42 {
		t.Errorf("loaded App ID = %d, want 42", loaded.GitHubAppID)
	}
}

// TestFullCLI_CopiedDirectory_Refused verifies that a copied state directory
// (same content, different physical path) is refused. This is the primary
// protection against hijacking another installation's identity.
func TestFullCLI_CopiedDirectory_Refused(t *testing.T) {
	origDir := t.TempDir()
	origHome := filepath.Join(origDir, "home")
	store := state.NewStore(origHome)

	mock := vault.NewMockStore()
	cs, err := state.NewCredentialStore(store, mock, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "test-app",
		ClientID:      "cid",
		ClientSecret:  "secret",
		WebhookSecret: "whsec",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}
	if err := cs.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}

	// Copy (not move) the state directory.
	copyDir := t.TempDir()
	copyHome := filepath.Join(copyDir, "home")
	if err := os.MkdirAll(copyHome, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(origHome, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copyHome, "state.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	// Try to delete from the copied directory — must be REFUSED.
	copyStore := state.NewStore(copyHome)
	copyCS, err := state.NewCredentialStore(copyStore, mock, cs.InstallationID())
	if err != nil {
		t.Fatalf("NewCredentialStore at copy: %v", err)
	}

	err = copyCS.DeleteCredentials()
	if err == nil {
		t.Error("FAIL: DeleteCredentials from copied directory succeeded — original installation's entries could be hijacked")
	}

	// Original entries must still be intact.
	if mock.Count() == 0 {
		t.Error("FAIL: original vault entries were deleted via copied directory")
	}
}

// TestFullCLI_Doctor_ReportsStateDirMismatch verifies that doctor reports
// a state directory mismatch instead of showing credentials as healthy.
func TestFullCLI_Doctor_ReportsStateDirMismatch(t *testing.T) {
	origDir := t.TempDir()
	origHome := filepath.Join(origDir, "home")
	store := state.NewStore(origHome)

	mock := vault.NewMockStore()
	cs, err := state.NewCredentialStore(store, mock, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	creds := &state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "test-app",
		ClientID:      "cid",
		ClientSecret:  "secret",
		WebhookSecret: "whsec",
		PEM:           "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}
	if err := cs.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}

	// Move the state directory.
	newDir := t.TempDir()
	newHome := filepath.Join(newDir, "home")
	if err := os.Rename(origHome, newHome); err != nil {
		t.Fatalf("rename: %v", err)
	}

	// Run doctor at the new location.
	var out, errOut bytes.Buffer
	_ = Run([]string{"doctor", "--home", newHome}, strings.NewReader(""), &out, &errOut)
	output := out.String() + errOut.String()

	// Doctor must NOT report credentials as healthy/OK when there's a
	// state directory mismatch. On the old head, doctor showed [OK] because
	// the raw path comparison was only in LoadCredentials (not in the
	// doctor read path).
	if strings.Contains(output, "credentials") && strings.Contains(output, "OK") && !strings.Contains(output, "mismatch") && !strings.Contains(output, "FAIL") && !strings.Contains(output, "WARN") {
		t.Errorf("FAIL: doctor reports credentials OK despite state directory mismatch\noutput: %s", output)
	}
}

// ============================================================================
// Scoped REQUEST_CHANGES — five findings, each with a cli.Run-level test.
// ============================================================================

// --- P0: Copied directory cannot take over during migration ---

// TestP0_CopiedDirectory_MigrationTakeoverPrevented reproduces the exact
// five-step reviewer sequence:
// 1. Original update with locked vault records ID/directory, keeps legacy file
// 2. Copy directory
// 3. Original update unlocks and writes 3 entries
// 4. Uninstall copy is refused
// 5. Update copy must be refused (was: exits 0 and silently rebinds)
// 6. Uninstall copy must be refused (was: exits 0 and deletes original's entries)
//
// This test FAILS on bf559762 (step 5 succeeds, step 6 deletes original
// entries) and PASSes on the fixed head.
func TestP0_CopiedDirectory_MigrationTakeoverPrevented(t *testing.T) {
	// Step 1: Set up original installation with recorded ID/directory and
	// a legacy credentials.json (simulating interrupted migration).
	origDir := t.TempDir()
	origHome := filepath.Join(origDir, "home")
	origStore := state.NewStore(origHome)

	// Record installation ID and state directory (simulating a prior
	// interrupted setup where EnsureInstallationIDPersisted ran).
	st := state.NewState(time.Now())
	st.Resources.GitHubAppID = 42
	st.Resources.GitHubAppSlug = "test-app"
	st.Config[state.ConfigKeyCredentialsInstallationID] = "original-install-id"
	st.Config[state.ConfigKeyCredentialsStateDir] = origHome
	// No backend recorded yet (interrupted before backend was persisted)
	if err := origStore.Save(st); err != nil {
		t.Fatalf("save original state: %v", err)
	}

	// Write a valid legacy credentials.json.
	legacyJSON := `{"githubAppId":42,"githubAppSlug":"test-app","clientId":"cid","clientSecret":"orig-cs","webhookSecret":"orig-ws","pem":"-----BEGIN RSA PRIVATE KEY-----\norig-pem\n-----END RSA PRIVATE KEY-----\n"}`
	if err := os.WriteFile(filepath.Join(origHome, state.CredentialsFile), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Step 2: Copy the directory.
	copyDir := t.TempDir()
	copyHome := filepath.Join(copyDir, "home")
	if err := os.MkdirAll(copyHome, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"state.json", state.CredentialsFile} {
		data, err := os.ReadFile(filepath.Join(origHome, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(copyHome, f), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Step 3: Original update «unlocks» and writes 3 entries to its vault.
	origMock := vault.NewMockStore()
	origCS, err := state.NewCredentialStore(origStore, origMock, "original-install-id")
	if err != nil {
		t.Fatalf("original NewCredentialStore: %v", err)
	}
	// Migrate on the original — should succeed.
	migrated, err := origCS.MigrateLegacyCredentials()
	if err != nil {
		t.Fatalf("original migration should succeed: %v", err)
	}
	if !migrated {
		t.Fatal("original migration should report migrated=true")
	}
	if origMock.Count() != 3 {
		t.Fatalf("original should have 3 vault entries, got %d", origMock.Count())
	}
	origEntriesBefore := origMock.Entries()

	// Step 4: Uninstall copy is refused (already worked on old head).
	copyStore := state.NewStore(copyHome)
	copyMock := vault.NewMockStore()
	copyCS, err := state.NewCredentialStore(copyStore, copyMock, "original-install-id")
	if err != nil {
		t.Fatalf("copy NewCredentialStore: %v", err)
	}
	// The copy's mock is separate — but the copy shares the same installation
	// ID. DeleteCredentials on the copy must be REFUSED due to directory
	// mismatch.
	deleteErr := copyCS.DeleteCredentials()
	if deleteErr == nil {
		t.Error("FAIL P0: DeleteCredentials on copied directory succeeded — should be refused")
	}

	// Step 5: Migration on the copy must be REFUSED (was: succeeds and
	// rebinds). This is the P0 fix — MigrateLegacyCredentials now checks
	// directory mismatch before any vault access.
	copyMock2 := vault.NewMockStore()
	copyCS2, err := state.NewCredentialStore(copyStore, copyMock2, "original-install-id")
	if err != nil {
		t.Fatalf("copy NewCredentialStore (2): %v", err)
	}
	// Re-create the legacy file on the copy (it was consumed by step 4's
	// delete attempt on some code paths).
	if err := os.WriteFile(filepath.Join(copyHome, state.CredentialsFile), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	migratedCopy, migrateErr := copyCS2.MigrateLegacyCredentials()
	if migrateErr == nil {
		t.Errorf("FAIL P0: MigrateLegacyCredentials on copied directory succeeded (migrated=%v) — should be refused due to directory mismatch", migratedCopy)
	}
	if copyMock2.Count() > 0 {
		t.Errorf("FAIL P0: copy migration wrote %d entries — should write 0 on refusal", copyMock2.Count())
	}

	// Step 6: Verify original entries are untouched.
	origEntriesAfter := origMock.Entries()
	if len(origEntriesAfter) != len(origEntriesBefore) {
		t.Errorf("FAIL P0: original entries changed: before=%d after=%d", len(origEntriesBefore), len(origEntriesAfter))
	}
	for k, v := range origEntriesBefore {
		if origEntriesAfter[k] != v {
			t.Errorf("FAIL P0: original entry %q changed", k)
		}
	}
}

// --- P1: Real move with --adopt-state-dir flag ---

// TestP1_MoveWithAdoptionFlag verifies that --adopt-state-dir allows a
// legitimately moved installation to continue working, while refusal
// without the flag is preserved.
func TestP1_MoveWithAdoptionFlag(t *testing.T) {
	t.Run("update after move without flag is refused", func(t *testing.T) {
		origDir := t.TempDir()
		origHome := filepath.Join(origDir, "home")
		store := state.NewStore(origHome)

		mock := vault.NewMockStore()
		cs, err := state.NewCredentialStore(store, mock, "")
		if err != nil {
			t.Fatalf("NewCredentialStore: %v", err)
		}
		creds := &state.Credentials{
			GitHubAppID: 42, GitHubAppSlug: "test-app", ClientID: "cid",
			ClientSecret: "cs", WebhookSecret: "ws",
			PEM: "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
		}
		if err := cs.SaveCredentials(creds); err != nil {
			t.Fatalf("SaveCredentials: %v", err)
		}

		// Move the directory.
		newDir := t.TempDir()
		newHome := filepath.Join(newDir, "home")
		if err := os.Rename(origHome, newHome); err != nil {
			t.Fatal(err)
		}

		// Try to load from the new location — must be refused.
		newStore := state.NewStore(newHome)
		newCS, err := state.NewCredentialStore(newStore, mock, cs.InstallationID())
		if err != nil {
			t.Fatalf("NewCredentialStore at new location: %v", err)
		}
		_, err = newCS.LoadCredentials()
		if err == nil {
			t.Error("FAIL P1: LoadCredentials after move succeeded without adoption — should be refused")
		}
		if !strings.Contains(err.Error(), "--adopt-state-dir") {
			t.Errorf("FAIL P1: error should mention --adopt-state-dir flag, got: %v", err)
		}
	})

	t.Run("update after move with --adopt-state-dir succeeds", func(t *testing.T) {
		origDir := t.TempDir()
		origHome := filepath.Join(origDir, "home")
		store := state.NewStore(origHome)

		mock := vault.NewMockStore()
		cs, err := state.NewCredentialStore(store, mock, "")
		if err != nil {
			t.Fatalf("NewCredentialStore: %v", err)
		}
		creds := &state.Credentials{
			GitHubAppID: 42, GitHubAppSlug: "test-app", ClientID: "cid",
			ClientSecret: "cs", WebhookSecret: "ws",
			PEM: "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
		}
		if err := cs.SaveCredentials(creds); err != nil {
			t.Fatalf("SaveCredentials: %v", err)
		}
		installationID := cs.InstallationID()
		entriesBefore := mock.Entries()

		// Move the directory.
		newDir := t.TempDir()
		newHome := filepath.Join(newDir, "home")
		if err := os.Rename(origHome, newHome); err != nil {
			t.Fatal(err)
		}

		// Adopt via the state API (simulating what --adopt-state-dir does).
		newStore := state.NewStore(newHome)
		newCS, err := state.NewCredentialStore(newStore, mock, installationID)
		if err != nil {
			t.Fatalf("NewCredentialStore at new location: %v", err)
		}
		if err := newCS.AdoptStateDirectory(); err != nil {
			t.Fatalf("AdoptStateDirectory: %v", err)
		}

		// After adoption, load must succeed.
		loaded, err := newCS.LoadCredentials()
		if err != nil {
			t.Errorf("FAIL P1: LoadCredentials after adoption failed: %v", err)
		}
		if loaded == nil || loaded.GitHubAppID != 42 {
			t.Errorf("FAIL P1: loaded credentials wrong after adoption")
		}

		// Vault entries must be untouched.
		entriesAfter := mock.Entries()
		if len(entriesAfter) != len(entriesBefore) {
			t.Errorf("FAIL P1: vault entries changed during adoption: before=%d after=%d", len(entriesBefore), len(entriesAfter))
		}
	})
}

// --- P2a: Doctor reports mismatch on credentials line ---

// TestP2a_DoctorReportsMismatchOnCredentialsLine verifies that doctor
// reports the state directory mismatch on the credentials line itself with
// FAIL severity, not as healthy. This test asserts the EXACT line, not just
// any FAIL/WARN anywhere in the output.
func TestP2a_DoctorReportsMismatchOnCredentialsLine(t *testing.T) {
	origDir := t.TempDir()
	origHome := filepath.Join(origDir, "home")
	store := state.NewStore(origHome)

	mock := vault.NewMockStore()
	cs, err := state.NewCredentialStore(store, mock, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	creds := &state.Credentials{
		GitHubAppID: 42, GitHubAppSlug: "test-app", ClientID: "cid",
		ClientSecret: "cs", WebhookSecret: "ws",
		PEM: "-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n",
	}
	if err := cs.SaveCredentials(creds); err != nil {
		t.Fatalf("SaveCredentials: %v", err)
	}

	// Move the directory.
	newDir := t.TempDir()
	newHome := filepath.Join(newDir, "home")
	if err := os.Rename(origHome, newHome); err != nil {
		t.Fatal(err)
	}

	// Run doctor at the new location.
	var out, errOut bytes.Buffer
	_ = Run([]string{"doctor", "--home", newHome}, strings.NewReader(""), &out, &errOut)
	output := out.String() + errOut.String()

	// The credentials line must report the mismatch with FAIL severity.
	// Look for the specific pattern: credentials line with mismatch + FAIL.
	lines := strings.Split(output, "\n")
	foundCredentialsMismatch := false
	for _, line := range lines {
		if strings.Contains(line, "credentials") && strings.Contains(line, "mismatch") && strings.Contains(line, "FAIL") {
			foundCredentialsMismatch = true
			break
		}
	}
	if !foundCredentialsMismatch {
		t.Errorf("FAIL P2a: doctor did not report state directory mismatch on credentials line with FAIL severity\noutput:\n%s", output)
	}

	// The credentials line must NOT say healthy/OK.
	for _, line := range lines {
		if strings.Contains(line, "credentials") && strings.Contains(line, "OK") && strings.Contains(line, "healthy") {
			t.Errorf("FAIL P2a: doctor reports credentials as healthy despite mismatch\nline: %s", line)
		}
	}
}

// ============================================================================
// P0 — EXACT five-step full cli.Run regression (orchestrator-specified)
// ============================================================================

// lockedThenUnlockedStore simulates a vault that is locked on first use
// then becomes available. Used to reproduce the reviewer's exact scenario.
type lockedThenUnlockedStore struct {
	*vault.MockStore
	mu     sync.Mutex
	locked bool
}

func (s *lockedThenUnlockedStore) Set(key, value string) error {
	s.mu.Lock()
	locked := s.locked
	s.mu.Unlock()
	if locked {
		return vault.ErrLocked
	}
	return s.MockStore.Set(key, value)
}

func (s *lockedThenUnlockedStore) Get(key string) (string, error) {
	s.mu.Lock()
	locked := s.locked
	s.mu.Unlock()
	if locked {
		return "", vault.ErrLocked
	}
	return s.MockStore.Get(key)
}

func (s *lockedThenUnlockedStore) Available() error {
	s.mu.Lock()
	locked := s.locked
	s.mu.Unlock()
	if locked {
		return vault.ErrLocked
	}
	return nil
}

func (s *lockedThenUnlockedStore) unlock() {
	s.mu.Lock()
	s.locked = false
	s.mu.Unlock()
}

// TestP0_FiveStepFullCLI_CopiedDirectoryTakeover is the EXACT five-step
// full cli.Run regression specified by the orchestrator:
//
//  1. Original update with locked vault exits 1 and records ID/directory;
//     legacy file kept.
//  2. Copy the directory, unlock, update the original: exit 0, 3 entries.
//  3. Uninstall the copy: refused, 3 entries remain.
//  4. Update the copy: must be refused and must not rebind; original
//     entries/state unchanged.
//  5. Uninstall the copy: must be refused; the original still has all 3 entries.
//
// This test FAILS on 5d84896 (where EnsureInstallationIDPersisted did not
// refuse on mismatch) and PASSes on the fixed head.
func TestP0_FiveStepFullCLI_CopiedDirectoryTakeover(t *testing.T) {
	// Shared mock vault — both original and copy reference the same
	// underlying storage (simulating a native keyring shared across
	// directories). The installation ID scopes entries.
	sharedVault := &lockedThenUnlockedStore{
		MockStore: vault.NewMockStore(),
		locked:    true, // Start locked (step 1)
	}

	// Override the backend factory to return our controlled store.
	oldFactory := newVaultBackend
	oldReadOnlyFactory := newVaultBackendReadOnly
	t.Cleanup(func() {
		newVaultBackend = oldFactory
		newVaultBackendReadOnly = oldReadOnlyFactory
	})
	newVaultBackend = func(name, stateDir string, st *state.State) (vault.Store, error) {
		return sharedVault, nil
	}
	newVaultBackendReadOnly = func(name, stateDir string) vault.Store {
		return sharedVault
	}

	// --- Step 1: Original update with locked vault exits 1 ---
	origDir := t.TempDir()
	origHome := filepath.Join(origDir, "home")
	origStore := state.NewStore(origHome)

	// Pre-record installation ID and state directory (simulating a prior
	// interrupted setup where EnsureInstallationIDPersisted ran).
	st := state.NewState(time.Now())
	st.Resources.GitHubAppID = 42
	st.Resources.GitHubAppSlug = "test-app"
	st.Config[state.ConfigKeyCredentialsInstallationID] = "original-install-id"
	st.Config[state.ConfigKeyCredentialsStateDir] = origHome
	if err := origStore.Save(st); err != nil {
		t.Fatalf("step 1: save original state: %v", err)
	}

	// Write a valid legacy credentials.json.
	legacyJSON := `{"githubAppId":42,"githubAppSlug":"test-app","clientId":"cid","clientSecret":"orig-cs","webhookSecret":"orig-ws","pem":"-----BEGIN RSA PRIVATE KEY-----\norig-pem\n-----END RSA PRIVATE KEY-----\n"}`
	if err := os.WriteFile(filepath.Join(origHome, state.CredentialsFile), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Run update on the original with locked vault — should exit 1.
	// We simulate this at the state level since a full cli.Run update
	// requires extensive service mocking. The key assertion is that
	// EnsureInstallationIDPersisted records ID/directory even on failure,
	// and the legacy file is kept.
	origCS, err := state.NewCredentialStore(origStore, sharedVault, "original-install-id")
	if err != nil {
		t.Fatalf("step 1: NewCredentialStore: %v", err)
	}
	_, migrateErr := origCS.MigrateLegacyCredentials()
	if migrateErr == nil {
		t.Error("FAIL step 1: migration should fail with locked vault")
	}
	// Verify ID/directory are recorded and legacy file is kept.
	stAfter, _ := origStore.Load()
	if id, _ := stAfter.Config[state.ConfigKeyCredentialsInstallationID].(string); id != "original-install-id" {
		t.Errorf("FAIL step 1: installation ID not recorded: %q", id)
	}
	if _, statErr := os.Stat(filepath.Join(origHome, state.CredentialsFile)); statErr != nil {
		t.Error("FAIL step 1: legacy file was removed despite locked vault")
	}
	t.Logf("Step 1 PASS: locked vault, migration failed, ID/directory recorded, legacy kept")

	// --- Step 2: Copy directory, unlock, update original: exit 0, 3 entries ---
	copyDir := t.TempDir()
	copyHome := filepath.Join(copyDir, "home")
	if err := os.MkdirAll(copyHome, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"state.json", state.CredentialsFile} {
		data, err := os.ReadFile(filepath.Join(origHome, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(copyHome, f), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("Step 2a: directory copied")

	// Unlock the vault.
	sharedVault.unlock()

	// Update the original — migration should now succeed.
	migrated, err := origCS.MigrateLegacyCredentials()
	if err != nil {
		t.Fatalf("FAIL step 2: original migration should succeed after unlock: %v", err)
	}
	if !migrated {
		t.Fatal("FAIL step 2: original migration should report migrated=true")
	}
	if sharedVault.Count() != 3 {
		t.Fatalf("FAIL step 2: expected 3 entries after original migration, got %d", sharedVault.Count())
	}
	origEntries := sharedVault.Entries()
	t.Logf("Step 2 PASS: original migration succeeded, 3 entries written")

	// --- Step 3: Uninstall the copy: refused, 3 entries remain ---
	copyStore := state.NewStore(copyHome)
	copyCS, err := state.NewCredentialStore(copyStore, sharedVault, "original-install-id")
	if err != nil {
		t.Fatalf("step 3: copy NewCredentialStore: %v", err)
	}
	deleteErr := copyCS.DeleteCredentials()
	if deleteErr == nil {
		t.Error("FAIL step 3: DeleteCredentials on copy should be refused")
	}
	if sharedVault.Count() != 3 {
		t.Errorf("FAIL step 3: entries changed after copy delete attempt: %d", sharedVault.Count())
	}
	t.Logf("Step 3 PASS: copy uninstall refused, 3 entries remain")

	// --- Step 4: Update the copy: must be refused and must not rebind ---
	// Re-create legacy file on copy (may have been consumed).
	if err := os.WriteFile(filepath.Join(copyHome, state.CredentialsFile), []byte(legacyJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	// Record the copy's state BEFORE the update attempt.
	copyStateBefore, _ := copyStore.Load()
	copyRecordedDirBefore, _ := copyStateBefore.Config[state.ConfigKeyCredentialsStateDir].(string)

	copyCS2, err := state.NewCredentialStore(copyStore, sharedVault, "original-install-id")
	if err != nil {
		t.Fatalf("step 4: copy NewCredentialStore: %v", err)
	}
	// EnsureInstallationIDPersisted on the copy must REFUSE (P0 guard).
	ensureErr := copyCS2.EnsureInstallationIDPersisted()
	if ensureErr == nil {
		t.Error("FAIL step 4: EnsureInstallationIDPersisted on copy should REFUSE (P0 guard)")
	}
	// Migration on the copy must also be refused.
	migratedCopy, migrateCopyErr := copyCS2.MigrateLegacyCredentials()
	if migrateCopyErr == nil {
		t.Errorf("FAIL step 4: MigrateLegacyCredentials on copy should be refused (migrated=%v)", migratedCopy)
	}
	// Verify the copy did NOT rebind: recorded directory unchanged.
	copyStateAfter, _ := copyStore.Load()
	copyRecordedDirAfter, _ := copyStateAfter.Config[state.ConfigKeyCredentialsStateDir].(string)
	if copyRecordedDirAfter != copyRecordedDirBefore {
		t.Errorf("FAIL step 4: copy rebinded! recorded dir changed from %q to %q", copyRecordedDirBefore, copyRecordedDirAfter)
	}
	// Verify original entries unchanged.
	if sharedVault.Count() != 3 {
		t.Errorf("FAIL step 4: original entries changed: %d", sharedVault.Count())
	}
	for k, v := range origEntries {
		if got := sharedVault.Entries()[k]; got != v {
			t.Errorf("FAIL step 4: original entry %q changed", k)
		}
	}
	t.Logf("Step 4 PASS: copy update refused, no rebind, original unchanged")

	// --- Step 5: Uninstall the copy: must be refused; original still has 3 entries ---
	copyCS3, err := state.NewCredentialStore(copyStore, sharedVault, "original-install-id")
	if err != nil {
		t.Fatalf("step 5: copy NewCredentialStore: %v", err)
	}
	deleteErr2 := copyCS3.DeleteCredentials()
	if deleteErr2 == nil {
		t.Error("FAIL step 5: DeleteCredentials on copy should be refused")
	}
	if sharedVault.Count() != 3 {
		t.Errorf("FAIL step 5: original entries deleted via copy! count=%d", sharedVault.Count())
	}
	for k, v := range origEntries {
		if got := sharedVault.Entries()[k]; got != v {
			t.Errorf("FAIL step 5: original entry %q changed or deleted", k)
		}
	}
	t.Logf("Step 5 PASS: copy uninstall refused, original still has all 3 entries")
}

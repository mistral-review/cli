package cli

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/securefs"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/vault"
	keyring "github.com/zalando/go-keyring"
)

// TestNewVaultBackendDefaultAutoSuccessWithMock verifies that "auto" selects
// the native keyring backend when the OS vault is usable (simulated via
// go-keyring MockInit). This test calls newVaultBackendDefault DIRECTLY,
// bypassing the TestMain seam, to exercise the real factory code path.
func TestNewVaultBackendDefaultAutoSuccessWithMock(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockInit() // reset

	st := state.NewState(time.Now())
	backend, err := newVaultBackendDefault("auto", t.TempDir(), st)
	if err != nil {
		t.Fatalf("auto with usable native vault should succeed: %v", err)
	}
	if backend.BackendName() == vault.FileStoreName {
		t.Error("auto must NOT select the file backend when native vault is usable")
	}
	// Verify it's a functional keyring store by doing a round trip.
	if err := backend.Set("test-canary", "test-value"); err != nil {
		t.Fatalf("Set on auto-selected backend: %v", err)
	}
	got, err := backend.Get("test-canary")
	if err != nil || got != "test-value" {
		t.Errorf("round trip on auto-selected backend: got %q, err %v", got, err)
	}
	backend.Delete("test-canary")
}

// TestNewVaultBackendDefaultAutoRefusesWithoutPlaintextFallback verifies
// that "auto" FAILS with actionable guidance when the native vault is
// unavailable — it must NEVER silently select the plaintext file backend.
// This is the central fail-closed requirement from issue #21.
func TestNewVaultBackendDefaultAutoRefusesWithoutPlaintextFallback(t *testing.T) {
	keyring.MockInitWithError(errors.New("org.freedesktop.DBus.Error.ServiceUnknown: no session bus"))
	defer keyring.MockInit() // reset

	st := state.NewState(time.Now())
	backend, err := newVaultBackendDefault("auto", t.TempDir(), st)
	if err == nil {
		t.Fatal("auto must FAIL when native vault is unavailable — no silent plaintext fallback")
	}
	if backend != nil {
		t.Errorf("auto must not return a backend on failure, got %v", backend.BackendName())
	}
	// The error must contain actionable guidance.
	errMsg := err.Error()
	if !strings.Contains(errMsg, "--credentials-backend file") {
		t.Errorf("error must mention the explicit file opt-in flag, got: %s", errMsg)
	}
	if !strings.Contains(errMsg, "native") || !strings.Contains(errMsg, "vault") {
		t.Errorf("error must explain the native vault issue, got: %s", errMsg)
	}
}

// TestNewVaultBackendDefaultAutoRefusesLocked verifies that a LOCKED native
// vault also causes auto to fail (not fall back to file).
func TestNewVaultBackendDefaultAutoRefusesLocked(t *testing.T) {
	keyring.MockInitWithError(errors.New("exit status 36")) // macOS: interaction not allowed
	defer keyring.MockInit()

	st := state.NewState(time.Now())
	backend, err := newVaultBackendDefault("auto", t.TempDir(), st)
	if err == nil {
		t.Fatal("auto must FAIL when native vault is locked")
	}
	if backend != nil {
		t.Error("auto must not return a backend when locked")
	}
}

// TestNewVaultBackendDefaultExplicitFileOptIn verifies that explicit "file"
// selection works without probing the native vault.
func TestNewVaultBackendDefaultExplicitFileOptIn(t *testing.T) {
	// Even with the native vault broken, explicit file opt-in must work.
	keyring.MockInitWithError(errors.New("no session bus"))
	defer keyring.MockInit()

	st := state.NewState(time.Now())
	backend, err := newVaultBackendDefault("file", t.TempDir(), st)
	if err != nil {
		t.Fatalf("explicit file opt-in should succeed regardless of native vault: %v", err)
	}
	if backend.BackendName() != vault.FileStoreName {
		t.Errorf("expected file backend, got %q", backend.BackendName())
	}
}

// TestNewVaultBackendDefaultRecordedBackendWins verifies that a backend
// recorded in state.json always wins over the flag — no hidden downgrade.
func TestNewVaultBackendDefaultRecordedBackendWins(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockInit()

	st := state.NewState(time.Now())
	st.Config[state.ConfigKeyCredentialsBackend] = "file"

	// Flag says "auto" but state.json records "file" — file must win.
	backend, err := newVaultBackendDefault("auto", t.TempDir(), st)
	if err != nil {
		t.Fatalf("recorded backend should be honored: %v", err)
	}
	if backend.BackendName() != vault.FileStoreName {
		t.Errorf("recorded file backend must win over auto flag, got %q", backend.BackendName())
	}
}

// TestNewVaultBackendDefaultUnknownBackendFails verifies that an unknown
// backend name is rejected.
func TestNewVaultBackendDefaultUnknownBackendFails(t *testing.T) {
	st := state.NewState(time.Now())
	_, err := newVaultBackendDefault("nonexistent-backend", t.TempDir(), st)
	if err == nil {
		t.Fatal("unknown backend name must be rejected")
	}
	if !strings.Contains(err.Error(), "unknown") {
		t.Errorf("error should say 'unknown', got: %v", err)
	}
}

// TestNewVaultBackendReadOnlyDefault verifies the read-only factory
// constructs the correct backend type without probing.
func TestNewVaultBackendReadOnlyDefault(t *testing.T) {
	dir := t.TempDir()

	// "file" must return a FileStore.
	fb := newVaultBackendReadOnlyDefault("file", dir)
	if fb.BackendName() != vault.FileStoreName {
		t.Errorf("file -> expected FileStore, got %q", fb.BackendName())
	}

	// "auto" must return a KeyringStore WITHOUT probing (no Available call).
	// We verify this by checking the type — if Available were called, it
	// would access the real OS keychain.
	kb := newVaultBackendReadOnlyDefault("auto", dir)
	if kb.BackendName() == vault.FileStoreName {
		t.Error("auto -> must NOT return FileStore from read-only factory")
	}

	// Explicit native names must also return KeyringStore.
	for _, name := range []string{"keychain", "wincred", "secret-service", "keyring"} {
		nb := newVaultBackendReadOnlyDefault(name, dir)
		if nb.BackendName() == vault.FileStoreName {
			t.Errorf("%s -> must NOT return FileStore", name)
		}
	}
}

// TestP2b_ExplicitFileFlagHonoredWhenNativeEmpty verifies that when the
// user explicitly passes --credentials-backend file and the recorded native
// backend is confirmed empty (0 entries), the explicit file opt-in is
// honored. This is the P2b fix: previously the recorded backend always won,
// blocking recovery from a failed native setup.
func TestP2b_ExplicitFileFlagHonoredWhenNativeEmpty(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockInit()

	// The factory persists the confirmed-empty switch in state.json, so the
	// state directory must exist with user-only permissions (protected DACL
	// on Windows) — created here through the proper securefs helper.
	dir := filepath.Join(t.TempDir(), "home")
	if err := securefs.PrepareDir(dir); err != nil {
		t.Fatal(err)
	}

	st := state.NewState(time.Now())
	st.Config[state.ConfigKeyCredentialsBackend] = "keychain"
	st.Config[state.ConfigKeyCredentialsInstallationID] = "test-install-id"

	// Explicit "file" flag with recorded "keychain" backend that is empty.
	// Should honor the explicit file opt-in and persist the switch.
	backend, err := newVaultBackendDefault("file", dir, st)
	if err != nil {
		t.Fatalf("FAIL P2b: explicit file flag should be honored when native backend is empty: %v", err)
	}
	if backend.BackendName() != vault.FileStoreName {
		t.Errorf("FAIL P2b: expected file backend, got %q", backend.BackendName())
	}

	// The switch must be persisted in state.json so ProbeCredentials sees a
	// consistent record when the engine is built afterwards.
	persisted, err := state.NewStore(dir).Load()
	if err != nil {
		t.Fatalf("FAIL P2b: load persisted state: %v", err)
	}
	if got := persisted.Config[state.ConfigKeyCredentialsBackend]; got != vault.FileStoreName {
		t.Errorf("FAIL P2b: state.json records backend %v, want %q", got, vault.FileStoreName)
	}
}

// TestP2b_ExplicitFileFlagRefusedWhenNativeHasEntries verifies that when
// the recorded native backend has entries, the explicit file flag is
// refused (no silent fallback that would orphan secrets).
func TestP2b_ExplicitFileFlagRefusedWhenNativeHasEntries(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockInit()

	// Pre-populate the mock keyring with an entry for this installation.
	ks := vault.NewKeyringStore()
	ns, err := vault.NewNamespaced(ks, "test-install-id")
	if err != nil {
		t.Fatal(err)
	}
	if err := ns.Set(vault.FieldPEM, "existing-pem"); err != nil {
		t.Fatal(err)
	}

	st := state.NewState(time.Now())
	st.Config[state.ConfigKeyCredentialsBackend] = "keychain"
	st.Config[state.ConfigKeyCredentialsInstallationID] = "test-install-id"

	// Explicit "file" flag with recorded "keychain" backend that HAS entries.
	// Should be REFUSED.
	_, err = newVaultBackendDefault("file", t.TempDir(), st)
	if err == nil {
		t.Error("FAIL P2b: explicit file flag should be refused when native backend has entries")
	}
	if !strings.Contains(err.Error(), "still holds") && !strings.Contains(err.Error(), "orphan") {
		t.Errorf("FAIL P2b: error should mention entries/orphaning, got: %v", err)
	}
}

// TestP2b_ExplicitFileFlagRefusedWhenNativeUnverifiable verifies that when
// the recorded native backend cannot be verified (locked/unavailable), the
// explicit file flag is refused.
func TestP2b_ExplicitFileFlagRefusedWhenNativeUnverifiable(t *testing.T) {
	keyring.MockInitWithError(errors.New("exit status 36")) // locked
	defer keyring.MockInit()

	st := state.NewState(time.Now())
	st.Config[state.ConfigKeyCredentialsBackend] = "keychain"
	st.Config[state.ConfigKeyCredentialsInstallationID] = "test-install-id"

	// Explicit "file" flag with recorded "keychain" backend that is locked.
	// Should be REFUSED (can't verify emptiness).
	_, err := newVaultBackendDefault("file", t.TempDir(), st)
	if err == nil {
		t.Error("FAIL P2b: explicit file flag should be refused when native backend is unverifiable")
	}
	if !strings.Contains(err.Error(), "cannot verify") && !strings.Contains(err.Error(), "unverifiable") {
		t.Errorf("FAIL P2b: error should mention verification failure, got: %v", err)
	}
}

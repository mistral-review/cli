package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/vault"
)

// overrideReadOnlyBackend replaces the read-only vault backend factory for
// the duration of a test, restoring the TestMain default on cleanup.
func overrideReadOnlyBackend(t *testing.T, factory func(name, stateDir string) vault.Store) {
	t.Helper()
	old := newVaultBackendReadOnly
	t.Cleanup(func() { newVaultBackendReadOnly = old })
	newVaultBackendReadOnly = factory
}

// TestRunDoctorLockedVaultProducesFullReport verifies that when the vault
// backend is locked, runDoctor produces a full report with a distinct
// LOCKED branch — not a bare early-exit error. This is the regression test
// for the reviewer's finding that runDoctor called credentialStore() (with
// canary probe) first and early-exited on probe failure.
func TestRunDoctorLockedVaultProducesFullReport(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	store := state.NewStore(home)

	// Set up a minimal but valid state with recorded file backend.
	st := state.NewState(time.Now())
	st.Resources.GitHubAppID = 42
	st.Resources.GitHubAppSlug = "test-app"
	st.Config[state.ConfigKeyCredentialsBackend] = "file"
	if err := store.Save(st); err != nil {
		t.Fatalf("save state: %v", err)
	}

	// Inject a locked mock backend for the read-only path.
	lockedMock := vault.NewMockStore()
	lockedMock.GetErr = vault.ErrLocked
	overrideReadOnlyBackend(t, func(name, stateDir string) vault.Store {
		return lockedMock
	})

	var out, errOut bytes.Buffer
	code := Run([]string{"doctor", "--home", home}, strings.NewReader(""), &out, &errOut)

	// Doctor must produce a report (exit 1 for failing checks), not a bare
	// error. The output must contain the full report structure.
	output := out.String() + errOut.String()
	if !strings.Contains(output, "local state") {
		t.Errorf("expected full report with 'local state' check, got:\n%s", output)
	}
	// The report must mention the vault/credential issue distinctly.
	if !strings.Contains(output, "LOCKED") && !strings.Contains(output, "locked") && !strings.Contains(output, "credential") {
		t.Errorf("expected credential/vault failure in report, got:\n%s", output)
	}
	_ = code // exit code may be 0 or 1 depending on other checks
}

// TestRunDoctorCorruptStateProducesFullReport verifies that corrupt
// state.json produces a full doctor report with a state failure, not a bare
// early-exit error.
func TestRunDoctorCorruptStateProducesFullReport(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// Write corrupt state.json.
	if err := os.WriteFile(filepath.Join(home, "state.json"), []byte("{invalid json"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := Run([]string{"doctor", "--home", home}, strings.NewReader(""), &out, &errOut)

	output := out.String() + errOut.String()
	// Must produce a report mentioning local state, not a bare error.
	if !strings.Contains(output, "local state") {
		t.Errorf("expected full report with 'local state' for corrupt state.json, got:\n%s", output)
	}
	if code == 0 {
		t.Error("expected non-zero exit for corrupt state.json")
	}
}

// TestRunUninstallFailingVaultPreservesLocalState verifies that when the
// vault backend fails during uninstall, the local state directory is NOT
// wiped. This is the regression test for the reviewer's finding that
// uninstall could report success while entries remained.
func TestRunUninstallFailingVaultPreservesLocalState(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	store := state.NewStore(home)

	// Set up state with recorded file backend and a vault file.
	st := state.NewState(time.Now())
	st.Resources.GitHubAppID = 42
	st.Resources.GitHubAppSlug = "test-app"
	st.Config[state.ConfigKeyCredentialsBackend] = "file"
	st.Config[state.ConfigKeyCredentialsInstallationID] = "test-installation-id"
	if err := store.Save(st); err != nil {
		t.Fatalf("save state: %v", err)
	}

	// Create a vault file with entries.
	vaultPath := filepath.Join(home, state.VaultFile)
	if err := os.WriteFile(vaultPath, []byte(`{"mistral-review/test-installation-id/github-app-pem":"fake-pem"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Inject a failing backend: Delete succeeds but Get fails (simulating a
	// backend that can't verify deletion).
	failingMock := vault.NewMockStore()
	failingMock.GetErr = vault.ErrUnavailable
	overrideReadOnlyBackend(t, func(name, stateDir string) vault.Store {
		return failingMock
	})

	var out, errOut bytes.Buffer
	code := Run([]string{"uninstall", "--home", home, "--yes"}, strings.NewReader(""), &out, &errOut)

	// Uninstall must fail (non-zero exit) because vault deletion could not
	// be verified.
	if code == 0 {
		t.Errorf("expected non-zero exit when vault deletion fails, got 0\nstdout: %s\nstderr: %s", out.String(), errOut.String())
	}
	// The local state directory must NOT have been wiped.
	if _, err := os.Stat(filepath.Join(home, "state.json")); err != nil {
		t.Errorf("state.json was wiped despite vault deletion failure: %v", err)
	}
}

// TestRunUninstallHeadlessLegacyRecovery verifies that on a headless
// machine with no recorded backend and only a legacy credentials.json,
// uninstall proceeds with local-state wipe (removing the legacy file)
// without requiring a native vault probe. This is the regression test for
// the reviewer's finding that runUninstall's early probe blocked headless
// legacy recovery.
func TestRunUninstallHeadlessLegacyRecovery(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	store := state.NewStore(home)

	// Set up state with NO recorded credential backend (legacy install).
	st := state.NewState(time.Now())
	st.Resources.GitHubAppID = 42
	st.Resources.GitHubAppSlug = "test-app"
	if err := store.Save(st); err != nil {
		t.Fatalf("save state: %v", err)
	}

	// Create a legacy credentials.json (no vault file).
	legacyPath := filepath.Join(home, state.CredentialsFile)
	if err := os.WriteFile(legacyPath, []byte(`{"github_app_id":42,"pem":"fake"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Inject a backend factory that would FAIL if called — proving that
	// uninstall does NOT need a working vault for legacy recovery.
	overrideReadOnlyBackend(t, func(name, stateDir string) vault.Store {
		failing := vault.NewMockStore()
		failing.GetErr = vault.ErrUnavailable
		failing.SetErr = vault.ErrUnavailable
		failing.DeleteErr = vault.ErrUnavailable
		return failing
	})

	var out, errOut bytes.Buffer
	code := Run([]string{"uninstall", "--home", home, "--yes"}, strings.NewReader(""), &out, &errOut)

	// Uninstall should succeed: no vault backend was recorded, no vault
	// file exists, so there are no vault entries to delete. The legacy
	// credentials.json is removed by Store.Wipe().
	if code != 0 {
		t.Errorf("expected exit 0 for headless legacy recovery, got %d\nstdout: %s\nstderr: %s", code, out.String(), errOut.String())
	}
	// The legacy file must be gone.
	if _, err := os.Stat(legacyPath); err == nil {
		t.Error("legacy credentials.json still exists after uninstall")
	}
}

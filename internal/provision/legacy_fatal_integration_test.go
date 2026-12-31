package provision

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/vault"
)

// TestProvisionNew_LegacyFileFatal_DeployCounter is the REAL integration
// test for the provision.New legacy-file handling bug. It exercises the
// production provisioning path (New -> Setup) with an actual deploy counter,
// not just the state-level MigrateLegacyCredentials function.
//
// On ed0ac45, provision.New treated an unparseable/truncated/missing-field
// legacy credentials.json as "no valid legacy file" and continued with nil
// credentials. Setup() then proceeded to deploy. This test proves that:
// 1. New() returns a FATAL error for ANY existing-but-invalid legacy file
// 2. ZERO deploy calls are made
// 3. The legacy file is preserved
//
// The test FAILS on ed0ac45 (New succeeds, Setup deploys) and PASSes on
// the fixed head (New returns fatal error, zero deploys).
func TestProvisionNew_LegacyFileFatal_DeployCounter(t *testing.T) {
	scenarios := []struct {
		name          string
		legacyContent string
		description   string
	}{
		{
			name:          "truncated JSON",
			legacyContent: `{"githubAppId":42,"pem":"truncated`,
			description:   "unparseable JSON — LoadCredentials fails",
		},
		{
			name:          "missing AppID",
			legacyContent: `{"githubAppId":0,"pem":"-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n","clientSecret":"cs","webhookSecret":"ws"}`,
			description:   "parseable but GitHubAppID is 0",
		},
		{
			name:          "missing PEM",
			legacyContent: `{"githubAppId":42,"pem":"","clientSecret":"cs","webhookSecret":"ws"}`,
			description:   "parseable but PEM is empty",
		},
		{
			name:          "missing client secret",
			legacyContent: `{"githubAppId":42,"pem":"-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n","clientSecret":"","webhookSecret":"ws"}`,
			description:   "parseable but clientSecret is empty",
		},
		{
			name:          "missing webhook secret",
			legacyContent: `{"githubAppId":42,"pem":"-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n","clientSecret":"cs","webhookSecret":""}`,
			description:   "parseable but webhookSecret is empty",
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			h := newHarness(t)

			// Set up a CredentialStore with a mock vault backend.
			// This is the production code path — provision.New with
			// deps.Credentials != nil.
			mockVault := vault.NewMockStore()
			credStore, err := state.NewCredentialStore(h.store, mockVault, "")
			if err != nil {
				t.Fatalf("NewCredentialStore: %v", err)
			}
			h.deps.Credentials = credStore

			// Write the legacy credentials.json file.
			legacyPath := filepath.Join(h.store.Dir(), state.CredentialsFile)
			if err := os.MkdirAll(h.store.Dir(), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(legacyPath, []byte(sc.legacyContent), 0o600); err != nil {
				t.Fatal(err)
			}

			// Call provision.New — this is the production entry point.
			engine, newErr := New(h.deps)

			// On the FIXED head: New() must return a FATAL error.
			// On the BUGGY head (ed0ac45): New() succeeds with nil creds.
			if newErr == nil {
				// New() succeeded — this is the bug. Now run Setup() and
				// count deploy calls to prove the damage.
				t.Logf("New() succeeded (bug present) — running Setup() to count deploys")
				setupErr := h.runSetup(t, engine)
				deployCount := len(h.fs.deployCalls)
				if deployCount > 0 {
					t.Errorf("FAIL: %s: New() succeeded and Setup() made %d deploy call(s) with invalid legacy file (%s). Setup error: %v",
						sc.name, deployCount, sc.description, setupErr)
				} else {
					t.Errorf("FAIL: %s: New() succeeded with invalid legacy file (%s) — should have been fatal. Setup error: %v",
						sc.name, sc.description, setupErr)
				}
				return
			}

			// New() returned an error — verify it's the right kind of error.
			errMsg := newErr.Error()
			if !strings.Contains(errMsg, "legacy") && !strings.Contains(errMsg, "migration") && !strings.Contains(errMsg, "credential") {
				t.Errorf("FAIL: %s: New() error doesn't mention legacy/migration/credential: %v", sc.name, newErr)
			}

			// Verify ZERO deploy calls were made.
			if len(h.fs.deployCalls) != 0 {
				t.Errorf("FAIL: %s: %d deploy call(s) made despite fatal New() error", sc.name, len(h.fs.deployCalls))
			}

			// Verify the legacy file is preserved.
			if _, statErr := os.Stat(legacyPath); statErr != nil {
				t.Errorf("FAIL: %s: legacy file was removed despite migration failure", sc.name)
			}

			// Verify no vault entries were written.
			if mockVault.Count() != 0 {
				t.Errorf("FAIL: %s: %d vault entries written despite fatal error", sc.name, mockVault.Count())
			}

			t.Logf("PASS: %s: New() correctly returned fatal error: %v", sc.name, newErr)
		})
	}
}

// TestProvisionNew_LegacyFileUnreadable_Fatal verifies that an unreadable
// legacy file (permission denied) is also fatal, not treated as absent.
func TestProvisionNew_LegacyFileUnreadable_Fatal(t *testing.T) {
	h := newHarness(t)

	mockVault := vault.NewMockStore()
	credStore, err := state.NewCredentialStore(h.store, mockVault, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	h.deps.Credentials = credStore

	// Write a valid legacy file, then make it unreadable.
	legacyPath := filepath.Join(h.store.Dir(), state.CredentialsFile)
	if err := os.MkdirAll(h.store.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	validJSON := `{"githubAppId":42,"pem":"-----BEGIN RSA PRIVATE KEY-----\nfake\n-----END RSA PRIVATE KEY-----\n","clientSecret":"cs","webhookSecret":"ws"}`
	if err := os.WriteFile(legacyPath, []byte(validJSON), 0o000); err != nil {
		t.Fatal(err)
	}
	// Restore permissions after test so cleanup works.
	t.Cleanup(func() { os.Chmod(legacyPath, 0o600) })

	engine, newErr := New(h.deps)
	if newErr == nil {
		setupErr := h.runSetup(t, engine)
		t.Errorf("FAIL: New() succeeded with unreadable legacy file — should be fatal. Setup error: %v, deploys: %d",
			setupErr, len(h.fs.deployCalls))
		return
	}

	if len(h.fs.deployCalls) != 0 {
		t.Errorf("FAIL: %d deploy calls made despite unreadable legacy file", len(h.fs.deployCalls))
	}
	t.Logf("PASS: unreadable legacy file correctly fatal: %v", newErr)
}

// TestProvisionNew_NoLegacyFile_NotFatal is a CONTROL test: when NO legacy
// file exists at all, New() must succeed (fresh install path). This proves
// the fatal check doesn't break fresh installs.
func TestProvisionNew_NoLegacyFile_NotFatal(t *testing.T) {
	h := newHarness(t)

	mockVault := vault.NewMockStore()
	credStore, err := state.NewCredentialStore(h.store, mockVault, "")
	if err != nil {
		t.Fatalf("NewCredentialStore: %v", err)
	}
	h.deps.Credentials = credStore

	// No legacy file — fresh install.
	engine, newErr := New(h.deps)
	if newErr != nil {
		t.Errorf("FAIL: New() failed on fresh install (no legacy file): %v", newErr)
		return
	}
	if engine == nil {
		t.Error("FAIL: New() returned nil engine on fresh install")
	}
	t.Logf("PASS: fresh install (no legacy file) correctly succeeds")
}

// TestP2c_DeployRefusalMessageActionable verifies that the deploy refusal
// error message provides accurate, actionable recovery instructions — not
// a dead-end "rerun setup" that skips the completed github_app step, and
// not hand-editing state.json (which leaves App-dependent steps stale).
func TestP2c_DeployRefusalMessageActionable(t *testing.T) {
	h := newHarness(t)

	// Create an engine with NO credentials (simulating missing vault entries).
	engine, err := New(h.deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// stepDeploy checks nil creds FIRST, before anything else. Call it
	// directly — it should refuse immediately with an actionable message.
	err = engine.stepDeploy(context.Background(), SetupOptions{FromDisk: true})
	if err == nil {
		t.Fatal("FAIL P2c: stepDeploy should refuse with nil credentials")
	}

	errMsg := err.Error()

	// The message must NOT recommend hand-editing state.json step statuses
	// (dead end — App-dependent steps would remain stale from the old App).
	if strings.Contains(errMsg, "set steps.github_app.status") || strings.Contains(errMsg, "clear that step") {
		t.Errorf("FAIL P2c: message recommends hand-editing state.json — leaves App-dependent steps stale: %s", errMsg)
	}

	// The message must recommend the uninstall + fresh setup recovery path.
	hasUninstallGuidance := strings.Contains(errMsg, "uninstall")
	hasFreshSetupGuidance := strings.Contains(errMsg, "setup") && strings.Contains(errMsg, "fresh")
	if !hasUninstallGuidance || !hasFreshSetupGuidance {
		t.Errorf("FAIL P2c: message lacks uninstall + fresh setup recovery guidance: %s", errMsg)
	}

	// The message must also mention resolving the vault backend issue.
	if !strings.Contains(errMsg, "vault backend") && !strings.Contains(errMsg, "--credentials-backend") {
		t.Errorf("FAIL P2c: message lacks vault backend resolution guidance: %s", errMsg)
	}

	t.Logf("PASS P2c: deploy refusal message recommends uninstall + fresh setup: %s", errMsg)
}

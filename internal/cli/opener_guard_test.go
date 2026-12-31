package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/vault"
)

// openerGuard records every URL the process-wide default opener is asked to
// open. The default is fail-closed: it returns an error instead of invoking
// the real OS opener (open/xdg-open/rundll32), so a test that forgets both
// --no-browser and an explicit opener stub can never open a real browser tab.
type openerGuard struct {
	mu   sync.Mutex
	urls []string
}

func (g *openerGuard) open(url string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.urls = append(g.urls, url)
	return fmt.Errorf("opener guard: refusing to open %q in a real browser from a test; pass --no-browser or install an explicit recorder stub", url)
}

func (g *openerGuard) snapshot() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.urls...)
}

// guard is the process-wide recorder installed by TestMain. Tests that need
// to observe opener calls install their own recorder and restore this one.
var guard = &openerGuard{}

// TestMain installs a fail-closed default browser opener for the whole cli
// test package. Production code defaults openBrowserFunc to
// provision.OpenBrowser, which execs the real OS opener; without this guard
// any test that drives setup/update without --no-browser and without stubbing
// the opener would open real browser tabs on the developer machine.
func TestMain(m *testing.M) {
	openBrowserFunc = func() func(string) error { return guard.open }
	// Inject the file vault backend for all CLI tests: the real keyring probe
	// would access the developer's OS keychain, which tests must never do.
	// FileStore persists to disk within the test's temp directory, so
	// credentials survive across setup/update runs within a single test.
	// Tests that need a specific backend behavior override newVaultBackend
	// themselves and restore it via t.Cleanup.
	newVaultBackend = func(name, stateDir string, st *state.State) (vault.Store, error) {
		return vault.NewFileStore(filepath.Join(stateDir, state.VaultFile)), nil
	}
	// Also seam the read-only backend factory (used by doctor/uninstall) so
	// those paths never touch the real OS keychain either.
	newVaultBackendReadOnly = func(name, stateDir string) vault.Store {
		return vault.NewFileStore(filepath.Join(stateDir, state.VaultFile))
	}
	os.Exit(m.Run())
}

// TestOpenerGuardFailClosedProvesNoRealBrowser proves the process-wide
// default opener refuses to open URLs and records the attempt, so a regression
// that drops --no-browser or an explicit stub fails loudly instead of opening
// real browser tabs.
func TestOpenerGuardFailClosedProvesNoRealBrowser(t *testing.T) {
	// The guard must be the installed default: save and restore whatever a
	// previous test left behind, then verify the guard itself.
	old := openBrowserFunc
	t.Cleanup(func() { openBrowserFunc = old })
	openBrowserFunc = func() func(string) error { return guard.open }

	opener := openBrowserFunc()
	if opener == nil {
		t.Fatal("default opener factory returned nil, want a fail-closed function")
	}
	if err := opener("https://example.example/should-not-open"); err == nil {
		t.Fatal("default opener opened a URL without error, want a fail-closed refusal")
	} else if !strings.Contains(err.Error(), "opener guard") {
		t.Fatalf("default opener error = %q, want the guard refusal", err.Error())
	}
	found := false
	for _, u := range guard.snapshot() {
		if u == "https://example.example/should-not-open" {
			found = true
		}
	}
	if !found {
		t.Fatal("guard did not record the blocked URL")
	}
}

// TestScriptedSetupFixtureNeverOpensRealBrowser is the regression test for
// the leak where newCLIUpdateFixture called runScriptedSetupFixture without
// --no-browser and without an opener stub, opening real macOS tabs via
// provision.OpenBrowser -> exec.Command("open", url). The fixture must pass
// --no-browser so the opener factory is never even invoked.
func TestScriptedSetupFixtureNeverOpensRealBrowser(t *testing.T) {
	before := len(guard.snapshot())
	_, _, code, _, _ := runScriptedSetupFixture(t, "--no-browser")
	if code != 0 {
		t.Fatalf("setup exit = %d", code)
	}
	if got := guard.snapshot()[before:]; len(got) != 0 {
		t.Fatalf("opener guard recorded %v during --no-browser setup, want none", got)
	}
}

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/vault"
	keyring "github.com/zalando/go-keyring"
)

// freshSetupStdin answers every prompt of a fresh terminal setup in order:
// target confirm, owner type, owner login, repositories, app name, app home
// page, auto reviews, trigger authors, model, reasoning effort, budgets,
// derived-values confirm, deploy, secrets names, binding confirm, webhook,
// trigger, hook URL, install Enter, verify test.
var freshSetupStdin = []string{
	"y", "", "octocat", "octocat/hello", "", "", "n", "octocat", "", "", "n",
	"y", "y", "y", "y", "y", "y", "y", "", "n",
}

// resumeGitHubAppStdin answers a setup resumed at the GitHub App step after
// an ambiguous previous attempt (preflight/config/release already done):
// new-manifest-flow confirm, derived-values confirm, deploy, secrets names,
// binding confirm, webhook, trigger, hook URL, install Enter, verify test.
var resumeGitHubAppStdin = []string{
	"y", "y", "y", "y", "y", "y", "y", "y", "", "n",
}

// runSetupWithHome runs a full cli.Run setup against fake services using a
// specific home directory and stdin script. Unlike runScriptedSetupFixture it
// returns immediately when the process exits before emitting a registration
// URL (e.g. an early backend refusal), so regression runs on unfixed heads
// fail on assertions instead of hanging on the browser wait.
func runSetupWithHome(t *testing.T, home string, stdinLines []string, extraArgs ...string) (stdout, stderr string, exitCode int, services *e2eServices) {
	t.Helper()
	services = newE2EServices(t)

	oldRunner, oldDeploy := newRunner, deployFunc
	defer func() { newRunner, deployFunc = oldRunner, oldDeploy }()
	newRunner = func() preflight.Runner { return fakeRunner{} }
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		writeE2EDeploymentBlock(t, workDir)
		services.markDeployed()
		return "mistral-review-worker", nil
	}
	t.Setenv("MISTRAL_API_KEY", "test-key")

	args := []string{
		"setup",
		"--home", home,
		"--release-base-url", services.relSrv.URL,
		"--github-api-url", services.ghSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
		"--ui", "terminal",
		"--no-browser",
	}
	args = append(args, extraArgs...)

	out := &syncBuffer{}
	errOut := &syncBuffer{}
	stdin := strings.NewReader(strings.Join(stdinLines, "\n") + "\n")
	done := make(chan int, 1)
	go func() { done <- Run(args, stdin, out, errOut) }()

	// Wait for the registration URL or an early process exit.
	re := regexp.MustCompile(`http://127\.0\.0\.1:\d+/github/manifest/register\?id=[a-f0-9]+`)
	var registerURL string
	deadline := time.Now().Add(30 * time.Second)
	for registerURL == "" {
		select {
		case code := <-done:
			return out.String(), errOut.String(), code, services
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("setup produced no registration URL and did not exit\nstdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
		}
		registerURL = re.FindString(out.String())
		if registerURL == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Play the browser: registration page, then the manifest callback.
	resp, err := http.Get(registerURL)
	if err != nil {
		select {
		case code := <-done:
			return out.String(), errOut.String(), code, services
		default:
			t.Fatalf("get registration page: %v", err)
		}
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := regexp.MustCompile(`state=([A-Za-z0-9_-]+)`).FindSubmatch(body)
	if m == nil {
		t.Fatalf("no state in registration page:\n%s", body)
	}
	assistantURL := registerURL[:strings.Index(registerURL, "/github/")]
	cbResp, err := http.Get(assistantURL + "/github/manifest/callback?code=e2e-code&state=" + string(m[1]))
	if err != nil {
		select {
		case code := <-done:
			return out.String(), errOut.String(), code, services
		default:
			t.Fatalf("callback: %v", err)
		}
	}
	cbResp.Body.Close()

	select {
	case code := <-done:
		exitCode = code
	case <-time.After(30 * time.Second):
		t.Fatalf("setup did not finish\nstdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
	}
	return out.String(), errOut.String(), exitCode, services
}

// failSecondSetStore wraps a vault.Store and fails the second Set call,
// simulating a native backend that dies mid-write during setup.
type failSecondSetStore struct {
	vault.Store
	mu       sync.Mutex
	setCount int
}

func (f *failSecondSetStore) Set(key, value string) error {
	f.mu.Lock()
	f.setCount++
	n := f.setCount
	f.mu.Unlock()
	if n == 2 {
		return fmt.Errorf("simulated native backend failure on second Set")
	}
	return f.Store.Set(key, value)
}

// TestP2_1_EndToEnd_FileFallbackAfterNativeFailure is the required end-to-end
// cli.Run regression for the explicit file fallback. A native setup fails on
// the second vault Set and rolls back to zero entries; rerunning setup with
// --credentials-backend file against the real factory (native reachable and
// empty) must complete successfully on the file backend.
//
// On the unfixed head the second run exits 1 with a backend mismatch
// ("state records keychain, configured file") because the switch was never
// persisted in state.json before the engine was built.
func TestP2_1_EndToEnd_FileFallbackAfterNativeFailure(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockInit()

	oldFactory := newVaultBackend
	t.Cleanup(func() { newVaultBackend = oldFactory })

	home := filepath.Join(t.TempDir(), "home")

	// Phase 1: native backend fails on the second Set during github_app.
	nativeStore := &failSecondSetStore{Store: vault.NewKeyringStore()}
	newVaultBackend = func(name, stateDir string, st *state.State) (vault.Store, error) {
		return nativeStore, nil
	}
	stdout1, stderr1, code1, _ := runSetupWithHome(t, home, freshSetupStdin)
	if code1 == 0 {
		t.Fatalf("phase 1: first setup should fail with the native backend error\nstdout: %s\nstderr: %s", stdout1, stderr1)
	}

	store := state.NewStore(home)
	st1, err := store.Load()
	if err != nil {
		t.Fatalf("phase 1: load state after failed setup: %v", err)
	}
	recorded1, _ := st1.Config[state.ConfigKeyCredentialsBackend].(string)
	installID1, _ := st1.Config[state.ConfigKeyCredentialsInstallationID].(string)
	if recorded1 == "" || recorded1 == vault.FileStoreName {
		t.Errorf("phase 1: recorded backend = %q, want a native backend name", recorded1)
	}
	if installID1 == "" {
		t.Errorf("phase 1: installation ID was not persisted before the failed credential write")
	}
	// The rollback must have removed the already-written PEM from the mock.
	ns1, err := vault.NewNamespaced(vault.NewKeyringStore(), installID1)
	if err != nil {
		t.Fatalf("phase 1: NewNamespaced: %v", err)
	}
	for _, field := range vault.Fields {
		if _, getErr := ns1.Get(field); !errors.Is(getErr, vault.ErrNotFound) {
			t.Errorf("phase 1: rollback left native entry %q behind (err=%v)", field, getErr)
		}
	}

	// Phase 2: rerun with the explicit file flag through the REAL factory.
	// The mock native vault is reachable and empty, so newVaultBackendDefault
	// honors the explicit opt-in; the fix persists the switch in state.json
	// before the engine is built.
	newVaultBackend = newVaultBackendDefault
	keyring.MockInit() // reset the mock: reachable and empty

	stdout2, stderr2, code2, services2 := runSetupWithHome(t, home, resumeGitHubAppStdin, "--credentials-backend", "file")
	if code2 != 0 {
		t.Fatalf("phase 2: setup with --credentials-backend file should complete, got code=%d\nstdout: %s\nstderr: %s", code2, stdout2, stderr2)
	}

	st2, err := store.Load()
	if err != nil {
		t.Fatalf("phase 2: load state: %v", err)
	}
	recorded2, _ := st2.Config[state.ConfigKeyCredentialsBackend].(string)
	if recorded2 != vault.FileStoreName {
		t.Errorf("phase 2: state.json records backend %q, want %q", recorded2, vault.FileStoreName)
	}

	// The vault file holds the exact fake values under the same installation ID.
	cs2, err := state.NewCredentialStore(store, vault.NewFileStore(filepath.Join(home, state.VaultFile)), "")
	if err != nil {
		t.Fatalf("phase 2: NewCredentialStore: %v", err)
	}
	creds2, err := cs2.LoadCredentials()
	if err != nil {
		t.Fatalf("phase 2: LoadCredentials: %v", err)
	}
	if creds2.PEM != services2.pemPEM || creds2.ClientSecret != "client-secret-e2e" || creds2.WebhookSecret != "whsec" {
		t.Errorf("phase 2: vault values mismatch: PEM match=%v clientSecret=%q webhookSecret=%q",
			creds2.PEM == services2.pemPEM, creds2.ClientSecret, creds2.WebhookSecret)
	}
	if cs2.InstallationID() != installID1 {
		t.Errorf("phase 2: installation ID changed from %q to %q", installID1, cs2.InstallationID())
	}

	// Every setup step completed on the file backend.
	for _, step := range provision.SetupSteps {
		if st2.Steps[step] == nil || st2.Steps[step].Status != state.StatusDone {
			t.Errorf("phase 2: step %s is %v, expected done", step, st2.Steps[step])
		}
	}

	// The resumed run performed the full remote workflow exactly once.
	for key, want := range map[string]int{
		"conversions":      1, // new GitHub App created through the manifest flow
		"secret.put":       6, // complete worker-secret set
		"webhooks":         1, // Mistral webhook created
		"triggers":         1,
		"hookconfig.PATCH": 1, // hook URL updated
		"installations":    1, // installation check
	} {
		if got := services2.count(key); got != want {
			t.Errorf("phase 2: service call %s = %d, want %d", key, got, want)
		}
	}
	if !services2.deployed {
		t.Errorf("phase 2: expected deployed=true")
	}
}

// TestP2_1_RefusalWhenNativeHasEntries proves through cli.Run that the
// explicit file flag is still refused when the recorded native backend holds
// entries for this installation, and that the refusal changes nothing.
func TestP2_1_RefusalWhenNativeHasEntries(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockInit()
	t.Setenv("MISTRAL_API_KEY", "test-key")

	// Exercise the real factory: the refusal logic lives in
	// newVaultBackendDefault, not in an injected test factory.
	oldFactory := newVaultBackend
	t.Cleanup(func() { newVaultBackend = oldFactory })
	newVaultBackend = newVaultBackendDefault

	services := newE2EServices(t)
	home := filepath.Join(t.TempDir(), "home")
	nativeName := vault.NewKeyringStore().BackendName()
	installID := "test-install-id-entries"

	store := state.NewStore(home)
	st := state.NewState(time.Now())
	st.Config[state.ConfigKeyCredentialsBackend] = nativeName
	st.Config[state.ConfigKeyCredentialsInstallationID] = installID
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	// The native vault still holds an entry for this installation.
	ns, err := vault.NewNamespaced(vault.NewKeyringStore(), installID)
	if err != nil {
		t.Fatal(err)
	}
	if err := ns.Set(vault.FieldPEM, "existing-pem"); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := Run([]string{
		"setup", "--home", home, "--credentials-backend", "file",
		"--release-base-url", services.relSrv.URL,
		"--github-api-url", services.ghSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
		"--ui", "terminal", "--no-browser",
	}, strings.NewReader(""), &out, &errOut)
	if code == 0 {
		t.Errorf("setup with explicit file flag should be refused while native entries remain\nstdout: %s\nstderr: %s", out.String(), errOut.String())
	}
	combined := out.String() + errOut.String()
	if !strings.Contains(combined, "still holds credential entries") {
		t.Errorf("refusal missing the entries-remain explanation:\n%s", combined)
	}

	stAfter, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	recorded, _ := stAfter.Config[state.ConfigKeyCredentialsBackend].(string)
	if recorded != nativeName {
		t.Errorf("state.json backend changed to %q on refusal, want %q", recorded, nativeName)
	}
	if _, err := ns.Get(vault.FieldPEM); err != nil {
		t.Errorf("native entry was removed during the refused switch: %v", err)
	}
}

// TestP2_1_RefusalWhenNativeLocked proves through cli.Run that the explicit
// file flag is refused when the recorded native backend cannot be verified as
// empty (locked), and that the refusal changes nothing.
func TestP2_1_RefusalWhenNativeLocked(t *testing.T) {
	keyring.MockInitWithError(fmt.Errorf("exit status 36"))
	defer keyring.MockInit()
	t.Setenv("MISTRAL_API_KEY", "test-key")

	oldFactory := newVaultBackend
	t.Cleanup(func() { newVaultBackend = oldFactory })
	newVaultBackend = newVaultBackendDefault

	services := newE2EServices(t)
	home := filepath.Join(t.TempDir(), "home")
	nativeName := vault.NewKeyringStore().BackendName()
	installID := "test-install-id-locked"

	store := state.NewStore(home)
	st := state.NewState(time.Now())
	st.Config[state.ConfigKeyCredentialsBackend] = nativeName
	st.Config[state.ConfigKeyCredentialsInstallationID] = installID
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	code := Run([]string{
		"setup", "--home", home, "--credentials-backend", "file",
		"--release-base-url", services.relSrv.URL,
		"--github-api-url", services.ghSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
		"--ui", "terminal", "--no-browser",
	}, strings.NewReader(""), &out, &errOut)
	if code == 0 {
		t.Errorf("setup with explicit file flag should be refused while the native backend is locked\nstdout: %s\nstderr: %s", out.String(), errOut.String())
	}
	combined := out.String() + errOut.String()
	if !strings.Contains(combined, "cannot verify whether recorded backend") {
		t.Errorf("refusal missing the locked/unverifiable explanation:\n%s", combined)
	}

	stAfter, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	recorded, _ := stAfter.Config[state.ConfigKeyCredentialsBackend].(string)
	if recorded != nativeName {
		t.Errorf("state.json backend changed to %q on refusal, want %q", recorded, nativeName)
	}
}

// TestP2_2_EndToEnd_UninstallFreshSetupRecovery is the required end-to-end
// cli.Run regression for the deploy-refusal recovery advice. A completed
// installation whose vault entries went missing must refuse update with zero
// deploys and advice that actually works: uninstall, then a fresh setup on
// the same home must produce a complete, usable installation.
//
// On the unfixed head the refusal recommends hand-editing
// steps.github_app.status, which leaves App-dependent steps stale and
// produces a broken installation that still prints "Setup finished".
func TestP2_2_EndToEnd_UninstallFreshSetupRecovery(t *testing.T) {
	// CLI 0.1.0: setup installs worker 0.1.0 and update discovers 0.1.1,
	// matching the proven worker-update fixture conditions.
	useReleasedCLIVersion(t)

	oldFactory := newVaultBackend
	t.Cleanup(func() { newVaultBackend = oldFactory })
	newVaultBackend = func(name, stateDir string, st *state.State) (vault.Store, error) {
		return vault.NewFileStore(filepath.Join(stateDir, state.VaultFile)), nil
	}

	home := filepath.Join(t.TempDir(), "home")
	store := state.NewStore(home)

	// Phase 1: complete setup creates a working installation.
	stdout1, stderr1, code1, services1 := runSetupWithHome(t, home, freshSetupStdin)
	if code1 != 0 {
		t.Fatalf("phase 1: initial setup should succeed, got code=%d\nstdout: %s\nstderr: %s", code1, stdout1, stderr1)
	}
	st1, err := store.Load()
	if err != nil {
		t.Fatalf("phase 1: load state: %v", err)
	}
	oldInstallID, _ := st1.Config[state.ConfigKeyCredentialsInstallationID].(string)
	if oldInstallID == "" {
		t.Fatal("phase 1: no installation ID recorded")
	}

	// Phase 2: simulate missing vault entries (the vault file is gone while
	// state.json still records the installation ID and backend).
	if err := os.Remove(filepath.Join(home, state.VaultFile)); err != nil {
		t.Fatalf("phase 2: remove vault file: %v", err)
	}

	// Phase 3: update must refuse with zero deploys and recovery advice that
	// names the uninstall + fresh-setup path, never a state.json hand-edit.
	oldRunner, oldDeploy := newRunner, deployFunc
	newRunner = func() preflight.Runner { return fakeRunner{} }
	var deployCalls []string
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		deployCalls = append(deployCalls, org+"/"+workspace)
		writeE2EDeploymentBlock(t, workDir)
		services1.markDeployed()
		return "mistral-review-worker", nil
	}
	code3, stdout3, stderr3 := runCLIUpdate(t, home, services1, "")
	newRunner, deployFunc = oldRunner, oldDeploy
	if code3 == 0 {
		t.Errorf("phase 3: update with missing vault entries should refuse\nstdout: %s\nstderr: %s", stdout3, stderr3)
	}
	if len(deployCalls) != 0 {
		t.Errorf("phase 3: update made %d deploy calls with missing credentials, want 0: %v", len(deployCalls), deployCalls)
	}
	combined3 := stdout3 + stderr3
	if !strings.Contains(combined3, "uninstall") || !strings.Contains(combined3, "setup") {
		t.Errorf("phase 3: refusal lacks the uninstall + fresh-setup recovery path:\n%s", combined3)
	}
	if strings.Contains(combined3, "steps.github_app.status") || strings.Contains(combined3, "hand-edit") && strings.Contains(combined3, "to recover") {
		t.Errorf("phase 3: refusal still recommends hand-editing state.json:\n%s", combined3)
	}

	// Phase 4: follow the recommended recovery — uninstall wipes the broken
	// local state (the vault entries are already gone).
	var out4, errOut4 bytes.Buffer
	code4 := Run([]string{"uninstall", "--home", home, "--yes"}, strings.NewReader(""), &out4, &errOut4)
	if code4 != 0 {
		t.Errorf("phase 4: uninstall should complete the recovery cleanup, got code=%d\nstdout: %s\nstderr: %s", code4, out4.String(), errOut4.String())
	}
	if _, err := os.Stat(filepath.Join(home, "state.json")); !os.IsNotExist(err) {
		t.Errorf("phase 4: state.json still exists after uninstall: %v", err)
	}

	// Phase 5: fresh setup on the same home must rebuild a complete
	// installation — new App, webhook, trigger, hook URL, installation check,
	// and the same complete worker-secret set as a fresh setup.
	stdout5, stderr5, code5, services5 := runSetupWithHome(t, home, freshSetupStdin)
	if code5 != 0 {
		t.Fatalf("phase 5: fresh setup after uninstall should succeed, got code=%d\nstdout: %s\nstderr: %s", code5, stdout5, stderr5)
	}
	st5, err := store.Load()
	if err != nil {
		t.Fatalf("phase 5: load state: %v", err)
	}
	for _, step := range provision.SetupSteps {
		if st5.Steps[step] == nil || st5.Steps[step].Status != state.StatusDone {
			t.Errorf("phase 5: step %s is %v, expected done", step, st5.Steps[step])
		}
	}
	newInstallID, _ := st5.Config[state.ConfigKeyCredentialsInstallationID].(string)
	if newInstallID == "" || newInstallID == oldInstallID {
		t.Errorf("phase 5: installation ID = %q, want a fresh ID different from %q", newInstallID, oldInstallID)
	}
	for key, want := range map[string]int{
		"conversions":      1,
		"secret.put":       6,
		"webhooks":         1,
		"triggers":         1,
		"hookconfig.PATCH": 1,
		"installations":    1,
	} {
		if got := services5.count(key); got != want {
			t.Errorf("phase 5: service call %s = %d, want %d (stale App-dependent state would skip these)", key, got, want)
		}
	}
	if !services5.deployed {
		t.Errorf("phase 5: expected deployed=true")
	}

	// The recovered credentials round-trip with the exact fake values.
	cs5, err := state.NewCredentialStore(store, vault.NewFileStore(filepath.Join(home, state.VaultFile)), "")
	if err != nil {
		t.Fatalf("phase 5: NewCredentialStore: %v", err)
	}
	creds5, err := cs5.LoadCredentials()
	if err != nil {
		t.Fatalf("phase 5: LoadCredentials: %v", err)
	}
	if creds5.PEM != services5.pemPEM || creds5.ClientSecret != "client-secret-e2e" || creds5.WebhookSecret != "whsec" {
		t.Errorf("phase 5: recovered vault values mismatch: PEM match=%v clientSecret=%q webhookSecret=%q",
			creds5.PEM == services5.pemPEM, creds5.ClientSecret, creds5.WebhookSecret)
	}

	// Phase 6: the recovered installation is usable — a real update discovers
	// worker 0.1.1 and deploys it exactly once with the new credentials.
	oldRunner, oldDeploy = newRunner, deployFunc
	newRunner = func() preflight.Runner { return fakeRunner{} }
	var deployCalls5 []string
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		deployCalls5 = append(deployCalls5, org+"/"+workspace)
		writeE2EDeploymentBlock(t, workDir)
		services5.markDeployed()
		return "mistral-review-worker", nil
	}
	code6, stdout6, stderr6 := runCLIUpdate(t, home, services5, "y\nn\n")
	newRunner, deployFunc = oldRunner, oldDeploy
	if code6 != 0 {
		t.Errorf("phase 6: update on the recovered installation should succeed, got code=%d\nstdout: %s\nstderr: %s", code6, stdout6, stderr6)
	}
	if len(deployCalls5) != 1 {
		t.Errorf("phase 6: expected exactly one deploy call on the recovered installation, got %v", deployCalls5)
	}
}

package state

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "home"))
	st := NewState(time.Now())
	store.Step(st, "preflight").Status = StatusDone
	st.Resources.GitHubAppSlug = "my-app"
	st.Config["answers"] = map[string]any{"ownerLogin": "octocat"}
	if err := store.Save(st); err != nil {
		t.Fatalf("save: %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.Steps["preflight"].Status != StatusDone {
		t.Errorf("step status not persisted: %+v", loaded.Steps["preflight"])
	}
	if loaded.Resources.GitHubAppSlug != "my-app" {
		t.Errorf("resource not persisted: %+v", loaded.Resources)
	}
	if loaded.FormatVersion != FormatVersion {
		t.Errorf("format version = %d", loaded.FormatVersion)
	}
}

// TestStateRoundTripPreservesPrereleaseVersions proves the full RC version
// string survives a save/load round trip in every version-bearing field:
// active release, pending update target, work directory and archive path.
// Pending, resume and rollback logic keys off these exact strings.
func TestStateRoundTripPreservesPrereleaseVersions(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "home"))
	st := NewState(time.Now())
	st.Resources.ReleaseVersion = "0.3.0-rc.1"
	st.Resources.PendingReleaseVersion = "0.3.0-rc.2"
	st.Resources.WorkDir = filepath.Join(dir, "releases", "work", "0.3.0-rc.1")
	st.Resources.ArchivePath = filepath.Join(dir, "releases", "archives", "mistral-review_0.3.0-rc.1_darwin_arm64.tar.gz")
	if err := store.Save(st); err != nil {
		t.Fatalf("save: %v", err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.Resources.ReleaseVersion != "0.3.0-rc.1" {
		t.Errorf("ReleaseVersion = %q, want the full 0.3.0-rc.1", loaded.Resources.ReleaseVersion)
	}
	if loaded.Resources.PendingReleaseVersion != "0.3.0-rc.2" {
		t.Errorf("PendingReleaseVersion = %q, want the full 0.3.0-rc.2", loaded.Resources.PendingReleaseVersion)
	}
	if loaded.Resources.WorkDir != st.Resources.WorkDir {
		t.Errorf("WorkDir = %q, want %q", loaded.Resources.WorkDir, st.Resources.WorkDir)
	}
	if loaded.Resources.ArchivePath != st.Resources.ArchivePath {
		t.Errorf("ArchivePath = %q, want %q", loaded.Resources.ArchivePath, st.Resources.ArchivePath)
	}
}

func TestFilePermissions(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "home"))
	st := NewState(time.Now())
	if err := store.Save(st); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := store.SaveCredentials(&Credentials{GitHubAppID: 1, PEM: "secret-pem", WebhookSecret: "secret-wh"}); err != nil {
		t.Fatalf("save credentials: %v", err)
	}
	for _, name := range []string{StateFile, CredentialsFile} {
		if err := CheckFilePermissions(filepath.Join(store.Dir(), name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := CheckDirPermissions(store.Dir()); err != nil {
		t.Errorf("dir: %v", err)
	}
}

// TestSaveRefusesDangerousDirs proves the write path refuses catastrophic
// targets before any modification. The home directory is faked through the
// environment so the real home is never referenced, let alone touched.
func TestSaveRefusesDangerousDirs(t *testing.T) {
	for name, dir := range map[string]string{
		"empty": "",
		"root":  string(filepath.Separator),
	} {
		t.Run(name, func(t *testing.T) {
			if err := NewStore(dir).Save(NewState(time.Now())); err == nil || !strings.Contains(err.Error(), "refusing") {
				t.Errorf("save to %q should be refused, got %v", dir, err)
			}
		})
	}
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "afile")
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := NewStore(path).Save(NewState(time.Now())); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("save to a file path should be refused, got %v", err)
		}
	})
	t.Run("home", func(t *testing.T) {
		fakeHome := filepath.Join(t.TempDir(), "fake-home")
		t.Setenv("HOME", fakeHome)
		t.Setenv("USERPROFILE", fakeHome)
		if err := NewStore(fakeHome).Save(NewState(time.Now())); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("save to the home directory should be refused, got %v", err)
		}
		if _, err := os.Lstat(fakeHome); !os.IsNotExist(err) {
			t.Errorf("refused save must not create the home directory")
		}
	})
}

// TestSaveRefusesSymlinkDir proves a symlinked store directory is refused
// before any modification and the link target keeps its exact rights.
func TestSaveRefusesSymlinkDir(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	beforeInfo, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	beforeCheck := CheckDirPermissions(target)
	if err := NewStore(link).Save(NewState(time.Now())); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("save through a symlinked store dir should be refused, got %v", err)
	}
	// The target is untouched: no state file, same mode, same posture.
	if _, err := os.Lstat(filepath.Join(target, StateFile)); !os.IsNotExist(err) {
		t.Errorf("refused save must not write into the symlink target")
	}
	afterInfo, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if beforeInfo.Mode() != afterInfo.Mode() {
		t.Errorf("symlink target mode changed: %v -> %v", beforeInfo.Mode(), afterInfo.Mode())
	}
	if afterCheck := CheckDirPermissions(target); (afterCheck == nil) != (beforeCheck == nil) {
		t.Errorf("symlink target user-only posture changed: before %v, after %v", beforeCheck, afterCheck)
	}
}

// TestSaveRefusesSharedDir proves a pre-existing directory that is not
// user-only — a potentially shared, third-party folder such as /tmp — is
// refused and its rights are never replaced.
func TestSaveRefusesSharedDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		// MkdirAll honors the umask; force the shared mode explicitly.
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	thirdParty := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(thirdParty, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	beforeInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	beforeCheck := CheckDirPermissions(dir)
	if beforeCheck == nil {
		t.Fatal("fixture dir should not be user-only")
	}
	if err := NewStore(dir).Save(NewState(time.Now())); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("save into a shared dir should be refused, got %v", err)
	}
	// Rights preserved: same mode, same posture, no state file written, and
	// the third-party content is intact.
	afterInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if beforeInfo.Mode() != afterInfo.Mode() {
		t.Errorf("shared dir mode changed: %v -> %v", beforeInfo.Mode(), afterInfo.Mode())
	}
	if afterCheck := CheckDirPermissions(dir); (afterCheck == nil) != (beforeCheck == nil) {
		t.Errorf("shared dir user-only posture changed: before %v, after %v", beforeCheck, afterCheck)
	}
	if _, err := os.Lstat(filepath.Join(dir, StateFile)); !os.IsNotExist(err) {
		t.Errorf("refused save must not write state.json into the shared dir")
	}
	if data, err := os.ReadFile(thirdParty); err != nil || string(data) != "mine" {
		t.Errorf("third-party file touched: %q, %v", data, err)
	}
}

// TestSaveReusesExistingDedicatedDir proves a pre-existing directory that is
// already user-only — a dedicated store left by a previous run — is reused
// without error, and repeated saves keep working.
func TestSaveReusesExistingDedicatedDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := secureDir(dir); err != nil {
		t.Fatal(err)
	}
	store := NewStore(dir)
	if err := store.Save(NewState(time.Now())); err != nil {
		t.Fatalf("save into an existing dedicated dir: %v", err)
	}
	if err := store.Save(NewState(time.Now())); err != nil {
		t.Fatalf("second save into the same dir: %v", err)
	}
	if err := CheckDirPermissions(dir); err != nil {
		t.Errorf("dir permissions after saves: %v", err)
	}
}

// TestConcurrentSaveLoad proves that readers sharing a Store never contend
// with atomic replacement for Windows file handles and never see partial JSON.
func TestConcurrentSaveLoad(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "home"))
	if err := store.Save(NewState(time.Now())); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	stop := make(chan struct{})
	errCh := make(chan error, 5)

	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		<-start
		for i := 0; i < 50; i++ {
			st := NewState(time.Now())
			st.Config["iteration"] = i
			if err := store.Save(st); err != nil {
				errCh <- fmt.Errorf("save: %w", err)
				return
			}
		}
	}()

	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := store.Load(); err != nil {
					errCh <- fmt.Errorf("load: %w", err)
					return
				}
			}
		}()
	}

	close(start)
	writer.Wait()
	close(stop)
	readers.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

// TestConcurrentSaveLoadAcrossInstances mirrors the production race shape:
// runSetup builds separate Store instances for the engine, the credential
// store and the status page over the same directory, so the per-instance
// mutex does not coordinate them. Reads must always observe a complete state
// file and writes must never fail. On Windows this exercises both required
// pieces together: securefs.ReadFile's delete-sharing open and
// securefs.AtomicRename's POSIX replace — with Go's default os.ReadFile share
// mode, or with MoveFileEx alone, the renames fail with "Access is denied"
// while a reader holds the file open (real Windows CI, PR #28 run 53120012724).
func TestConcurrentSaveLoadAcrossInstances(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	writer := NewStore(dir)
	reader := NewStore(dir) // a distinct instance over the same directory
	if err := writer.Save(NewState(time.Now())); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	stop := make(chan struct{})
	errCh := make(chan error, 5)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 50; i++ {
			st := NewState(time.Now())
			st.Config["iteration"] = i
			if err := writer.Save(st); err != nil {
				errCh <- fmt.Errorf("save: %w", err)
				return
			}
		}
	}()

	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := reader.Load(); err != nil {
					errCh <- fmt.Errorf("load: %w", err)
					return
				}
			}
		}()
	}

	close(start)
	wg.Wait()
	close(stop)
	readers.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestLoadMissing(t *testing.T) {
	store := NewStore(t.TempDir())
	if _, err := store.Load(); err == nil {
		t.Fatal("expected error for missing state")
	} else if !os.IsNotExist(unwrap(err)) {
		t.Errorf("error should wrap os.ErrNotExist: %v", err)
	}
	st, err := store.LoadOrNew()
	if err != nil {
		t.Fatalf("LoadOrNew: %v", err)
	}
	if st == nil || st.Steps == nil {
		t.Error("LoadOrNew should return a fresh state")
	}
}

func TestMarkStepAttempts(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "home"))
	st := NewState(time.Now())
	if err := store.MarkStep(st, "deploy", StatusInProgress, ""); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkStep(st, "deploy", StatusInProgress, ""); err != nil {
		t.Fatal(err)
	}
	if got := store.Step(st, "deploy").Attempts; got != 2 {
		t.Errorf("attempts = %d, want 2", got)
	}
}

func TestWipe(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "home"))
	if err := store.Save(NewState(time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.Wipe(); err != nil {
		t.Fatal(err)
	}
	if store.Exists() {
		t.Error("state should be gone after wipe")
	}
}

// TestWipeRemovesOnlyInstallerFiles proves Wipe deletes exactly what the
// installation owns and preserves every third-party file.
func TestWipeRemovesOnlyInstallerFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	store := NewStore(dir)
	if err := store.Save(NewState(time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCredentials(&Credentials{GitHubAppID: 1, PEM: "x"}); err != nil {
		t.Fatal(err)
	}
	// Installer-owned release files.
	mustWrite := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(filepath.Join(dir, "releases", "archives", "mistral-review-workflow_0.1.0.tar.gz"), "archive")
	mustWrite(filepath.Join(dir, "releases", "work", "0.1.0", "mistral.json"), "{}")
	mustWrite(filepath.Join(dir, ".tmp-state.json-123"), "tmp")
	// Third-party files that must survive.
	mustWrite(filepath.Join(dir, "notes.txt"), "mine")
	mustWrite(filepath.Join(dir, "releases", "archives", "other-tool_1.0.0.tar.gz"), "other")
	mustWrite(filepath.Join(dir, "releases", "work", "not-a-version", "keep.txt"), "keep")
	mustWrite(filepath.Join(dir, "other-dir", "file.txt"), "keep")

	if err := store.Wipe(); err != nil {
		t.Fatalf("wipe: %v", err)
	}
	for _, gone := range []string{
		filepath.Join(dir, StateFile),
		filepath.Join(dir, CredentialsFile),
		filepath.Join(dir, "releases", "archives", "mistral-review-workflow_0.1.0.tar.gz"),
		filepath.Join(dir, "releases", "work", "0.1.0"),
		filepath.Join(dir, ".tmp-state.json-123"),
	} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("installer file %s should be removed", gone)
		}
	}
	for _, kept := range []string{
		filepath.Join(dir, "notes.txt"),
		filepath.Join(dir, "releases", "archives", "other-tool_1.0.0.tar.gz"),
		filepath.Join(dir, "releases", "work", "not-a-version", "keep.txt"),
		filepath.Join(dir, "other-dir", "file.txt"),
	} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("third-party file %s should be preserved: %v", kept, err)
		}
	}
	// The store directory itself survives because it still holds
	// third-party content.
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("store dir with third-party files should survive: %v", err)
	}
}

// TestWipeNeverFollowsSymlinks proves a symlinked entry is removed as a
// link and its target is never touched.
func TestWipeNeverFollowsSymlinks(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "home")
	store := NewStore(dir)
	if err := store.Save(NewState(time.Now())); err != nil {
		t.Fatal(err)
	}
	// A third-party target outside the store.
	target := filepath.Join(root, "precious")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "data.txt"), []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	// state.json replaced by a symlink to the third-party target file.
	if err := os.Remove(filepath.Join(dir, StateFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(target, "data.txt"), filepath.Join(dir, StateFile)); err != nil {
		t.Fatal(err)
	}
	// A version-shaped work dir replaced by a symlink to the target dir.
	workLink := filepath.Join(dir, "releases", "work", "0.1.0")
	if err := os.MkdirAll(filepath.Dir(workLink), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, workLink); err != nil {
		t.Fatal(err)
	}

	if err := store.Wipe(); err != nil {
		t.Fatalf("wipe: %v", err)
	}
	// The links are gone...
	for _, link := range []string{filepath.Join(dir, StateFile), workLink} {
		if _, err := os.Lstat(link); !os.IsNotExist(err) {
			t.Errorf("symlink %s should be removed", link)
		}
	}
	// ...and the target is untouched.
	data, err := os.ReadFile(filepath.Join(target, "data.txt"))
	if err != nil {
		t.Fatalf("symlink target was touched: %v", err)
	}
	if string(data) != "precious" {
		t.Errorf("target content changed: %q", data)
	}
}

// TestWipeRefusesDangerousDirs proves the classic catastrophic targets are
// refused before anything is removed.
func TestWipeRefusesDangerousDirs(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	for name, dir := range map[string]string{
		"empty": "",
		"root":  string(filepath.Separator),
		"home":  home,
	} {
		t.Run(name, func(t *testing.T) {
			store := NewStore(dir)
			if err := store.Wipe(); err == nil || !strings.Contains(err.Error(), "refusing") {
				t.Errorf("wipe of %q should be refused, got %v", dir, err)
			}
		})
	}
	// A symlinked store dir pointing at the home directory is refused too.
	root := t.TempDir()
	link := filepath.Join(root, "link-home")
	if err := os.Symlink(home, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if err := NewStore(link).Wipe(); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Errorf("symlinked home wipe should be refused, got %v", err)
	}
}

func TestStateFileContainsNoCredentialValues(t *testing.T) {
	// The state file must never contain credential values even when a caller
	// mistakenly puts them in a detail string: this test documents the
	// contract that redaction happens before persisting (see provision tests).
	dir := filepath.Join(t.TempDir(), "home")
	store := NewStore(dir)
	st := NewState(time.Now())
	st.Resources.GitHubAppSlug = "app"
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, StateFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"pem", "secret", "PRIVATE KEY"} {
		if strings.Contains(strings.ToLower(string(data)), strings.ToLower(forbidden)) {
			t.Errorf("state file contains %q", forbidden)
		}
	}
}

func unwrap(err error) error {
	for {
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return err
		}
		err = u.Unwrap()
	}
}

// TestWipeRemovesPrereleaseReleaseFiles proves Wipe removes the extraction
// directories and archives of an exact prerelease worker pin (version-shaped
// names carry the suffix verbatim) while still preserving third-party
// entries.
func TestWipeRemovesPrereleaseReleaseFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "home")
	store := NewStore(dir)
	if err := store.Save(NewState(time.Now())); err != nil {
		t.Fatal(err)
	}
	mustWrite := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(filepath.Join(dir, "releases", "archives", "mistral-review-workflow_0.3.0-rc.1.tar.gz"), "archive")
	mustWrite(filepath.Join(dir, "releases", "work", "0.3.0-rc.1", "mistral.json"), "{}")
	mustWrite(filepath.Join(dir, "releases", "work", "not-a-version", "keep.txt"), "keep")

	if err := store.Wipe(); err != nil {
		t.Fatalf("wipe: %v", err)
	}
	for _, gone := range []string{
		filepath.Join(dir, "releases", "archives", "mistral-review-workflow_0.3.0-rc.1.tar.gz"),
		filepath.Join(dir, "releases", "work", "0.3.0-rc.1"),
	} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("prerelease release file %s should be removed", gone)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "releases", "work", "not-a-version", "keep.txt")); err != nil {
		t.Errorf("third-party file should be preserved: %v", err)
	}
}

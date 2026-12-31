package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/mistral-review/cli/internal/vault"
)

// Credential metadata field names persisted in state.json (non-sensitive).
const (
	ConfigKeyCredentialsBackend        = "credentialsBackend"
	ConfigKeyCredentialsInstallationID = "credentialsInstallationId"
	ConfigKeyCredentialsUpdatedAt      = "credentialsUpdatedAt"
	ConfigKeyCredentialsMigratedAt     = "credentialsMigratedAt"
	// ConfigKeyCredentialsStateDir records the canonical state directory the
	// installation ID was generated for. Used to detect moved state dirs.
	ConfigKeyCredentialsStateDir = "credentialsStateDir"
)

// CredentialStore manages the GitHub App credentials of one installation.
// Secret values live exclusively in the injected vault backend, scoped to a
// random nonsecret installation ID generated once and persisted in state.json.
// Non-sensitive metadata lives in state.json.
type CredentialStore struct {
	stateStore     *Store
	vault          *vault.Namespaced
	installationID string
	now            func() time.Time
}

// NewCredentialStore returns a CredentialStore. The installation ID is loaded
// from state.json if present; otherwise a new random one is generated and
// persisted. An explicit installationID overrides both (tests only).
func NewCredentialStore(stateStore *Store, backend vault.Store, installationID string) (*CredentialStore, error) {
	if stateStore == nil {
		return nil, fmt.Errorf("state: nil state store for credential store")
	}
	if backend == nil {
		return nil, fmt.Errorf("state: nil vault backend for credential store")
	}
	if installationID == "" {
		// Try to load a previously persisted installation ID.
		if st, err := stateStore.Load(); err == nil {
			if id, ok := st.Config[ConfigKeyCredentialsInstallationID].(string); ok && id != "" {
				installationID = id
			}
		}
		// Generate a new random ID if none was persisted.
		if installationID == "" {
			id, err := vault.GenerateInstallationID()
			if err != nil {
				return nil, err
			}
			installationID = id
		}
	}
	ns, err := vault.NewNamespaced(backend, installationID)
	if err != nil {
		return nil, err
	}
	return &CredentialStore{
		stateStore:     stateStore,
		vault:          ns,
		installationID: installationID,
		now:            time.Now,
	}, nil
}

// SetNow overrides the clock (used by tests).
func (c *CredentialStore) SetNow(now func() time.Time) { c.now = now }

// InstallationID returns the stable nonsecret installation identifier.
func (c *CredentialStore) InstallationID() string { return c.installationID }

// BackendName returns the name of the configured vault backend.
func (c *CredentialStore) BackendName() string { return c.vault.BackendName() }

// VaultAvailable reports whether the configured backend is usable right now.
func (c *CredentialStore) VaultAvailable() error { return c.vault.Available() }

// EnsureInstallationIDPersisted persists the installation ID, intended
// backend name, and canonical state directory in state.json if not already
// recorded. Called before any credential write so the identity AND the
// intended backend are durable even if every subsequent vault operation
// fails. Without the backend recorded up front, a failed setup leaves
// secrets in the vault with no record of where they live, and uninstall
// would skip the vault entirely.
func (c *CredentialStore) EnsureInstallationIDPersisted() error {
	st, err := c.stateStore.LoadOrNew()
	if err != nil {
		return err
	}
	if st.Config == nil {
		st.Config = map[string]any{}
	}
	changed := false
	if existing, _ := st.Config[ConfigKeyCredentialsInstallationID].(string); existing != c.installationID {
		st.Config[ConfigKeyCredentialsInstallationID] = c.installationID
		changed = true
	}
	// Record the intended backend BEFORE any secret write. On failure the
	// backend name stays recorded so uninstall knows where to look for
	// orphaned entries.
	if backend := c.vault.BackendName(); backend != "" {
		if existing, _ := st.Config[ConfigKeyCredentialsBackend].(string); existing != backend {
			st.Config[ConfigKeyCredentialsBackend] = backend
			changed = true
		}
	}
	// Record the canonical (symlink-resolved) state directory so aliases
	// of the same physical directory compare equal on future checks.
	// P0: NEVER silently overwrite a DIFFERENT recorded directory — that
	// would let a copied state directory rebind to the copy and orphan the
	// original's vault entries. Legitimate aliases (symlinks, Windows 8.3
	// short names) are canonicalized via pathsReferToSameDir which uses
	// resolved paths and os.SameFile (file identity, not path strings).
	// Legitimate moves go only through the explicit --adopt-state-dir path.
	abs := resolvedDir(c.stateStore.Dir())
	if existing, _ := st.Config[ConfigKeyCredentialsStateDir].(string); existing != "" && existing != abs {
		// A different directory string is recorded. Check if it refers to
		// the same physical directory (handles symlinks, 8.3 short names,
		// bind mounts via os.SameFile file identity comparison).
		if !pathsReferToSameDir(existing, abs) {
			return fmt.Errorf("state: refuse to persist installation ID: state.json records state directory %q but the current directory resolves to %q — these are different physical directories; refusing to rebind a copied or moved state directory. If this is a legitimate move, rerun with --adopt-state-dir", existing, abs)
		}
		// Same physical directory — canonicalize to the resolved form.
	}
	if existing, _ := st.Config[ConfigKeyCredentialsStateDir].(string); existing != abs {
		st.Config[ConfigKeyCredentialsStateDir] = abs
		changed = true
	}
	if changed {
		return c.stateStore.Save(st)
	}
	return nil
}

// resolvedDir returns the canonical form of a directory path, resolving
// symlinks so that aliases of the same physical directory compare equal.
// Falls back to Abs+Clean when EvalSymlinks fails (e.g. the path does not
// exist yet).
func resolvedDir(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		if abs, err := filepath.Abs(resolved); err == nil {
			return filepath.Clean(abs)
		}
		return filepath.Clean(resolved)
	}
	if abs, err := filepath.Abs(path); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(path)
}

// pathsReferToSameDir reports whether two directory paths refer to the same
// physical directory. It first compares resolved (symlink-evaluated) paths,
// then falls back to os.SameFile on the directory file handles for cases
// where symlink resolution is inconclusive (e.g. bind mounts).
func pathsReferToSameDir(a, b string) bool {
	ra, rb := resolvedDir(a), resolvedDir(b)
	if ra == rb {
		return true
	}
	// Fallback: compare file identity. This catches bind mounts and other
	// cases where EvalSymlinks produces different paths for the same inode.
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(fa, fb)
	}
	return false
}

// StateDirectoryMismatchError is returned when the recorded canonical state
// directory does not match the current one. It carries enough information
// for the caller to offer an explicit adoption path.
type StateDirectoryMismatchError struct {
	RecordedDir string
	CurrentDir  string
}

func (e *StateDirectoryMismatchError) Error() string {
	return fmt.Sprintf("state directory mismatch: recorded %q, current %q", e.RecordedDir, e.CurrentDir)
}

// CheckStateDirectoryMismatch compares the recorded canonical state
// directory against the current one using resolved paths. Returns nil when
// they refer to the same physical directory (including symlinked aliases),
// a *StateDirectoryMismatchError on a real mismatch, or nil when no
// directory was recorded (fresh installation).
func (c *CredentialStore) CheckStateDirectoryMismatch() error {
	st, err := c.stateStore.Load()
	if err != nil {
		return nil // no state yet — nothing to compare
	}
	recordedDir, ok := st.Config[ConfigKeyCredentialsStateDir].(string)
	if !ok || recordedDir == "" {
		return nil
	}
	currentDir := c.stateStore.Dir()
	if pathsReferToSameDir(recordedDir, currentDir) {
		return nil
	}
	return &StateDirectoryMismatchError{
		RecordedDir: recordedDir,
		CurrentDir:  resolvedDir(currentDir),
	}
}

// AdoptStateDirectory updates the recorded canonical state directory to the
// current one after explicit user confirmation. This is the recovery path
// for a legitimately moved state directory: the user confirms the move, and
// the recorded metadata is atomically updated. The installation ID is
// preserved — only the directory path changes. Original vault entries are
// NOT touched; they remain scoped to the same installation ID.
//
// The caller MUST have verified that the current directory is the
// legitimate new location (e.g. via explicit user confirmation) before
// calling this. Without confirmation, a copied state directory could be
// used to hijack the original installation's identity.
func (c *CredentialStore) AdoptStateDirectory() error {
	st, err := c.stateStore.LoadOrNew()
	if err != nil {
		return fmt.Errorf("state: adopt: cannot load state: %w", err)
	}
	if st.Config == nil {
		st.Config = map[string]any{}
	}
	// Verify the installation ID matches — adoption must not change
	// identity, only location.
	if recordedID, ok := st.Config[ConfigKeyCredentialsInstallationID].(string); ok && recordedID != "" && recordedID != c.installationID {
		return fmt.Errorf("state: adopt: refuse to adopt state directory: installation ID mismatch (%q vs %q); the state directory may have been copied from a different installation", recordedID, c.installationID)
	}
	st.Config[ConfigKeyCredentialsStateDir] = resolvedDir(c.stateStore.Dir())
	if err := c.stateStore.Save(st); err != nil {
		return fmt.Errorf("state: adopt: cannot persist updated state directory: %w", err)
	}
	return nil
}

// LoadCredentials reads every credential secret from the vault. It
// distinguishes genuine not-found from locked/unavailable/corrupted/denied
// backends — callers must NOT treat a locked vault as "no credentials".
func (c *CredentialStore) LoadCredentials() (*Credentials, error) {
	st, err := c.stateStore.Load()
	if err != nil {
		return nil, err
	}
	backend, _ := st.Config[ConfigKeyCredentialsBackend].(string)
	if backend == "" {
		return nil, fmt.Errorf("%w: no credential backend recorded in state.json", os.ErrNotExist)
	}
	if backend != c.vault.BackendName() {
		return nil, fmt.Errorf("state: credential backend mismatch: state.json records %q but the configured backend is %q; refusing to read from a different backend than the one that wrote the secrets", backend, c.vault.BackendName())
	}
	// Verify the installation ID matches what was persisted.
	if recordedID, ok := st.Config[ConfigKeyCredentialsInstallationID].(string); ok && recordedID != "" && recordedID != c.installationID {
		return nil, fmt.Errorf("state: installation ID mismatch: state.json records %q but the active installation ID is %q; the state directory may have been copied or moved — restore the original state or re-run setup", recordedID, c.installationID)
	}
	// Verify the recorded canonical state directory matches the current one.
	// Uses resolved paths (EvalSymlinks + os.SameFile) so symlinked aliases
	// of the same physical directory are accepted, while genuinely copied
	// or moved directories are refused.
	if mismatchErr := c.CheckStateDirectoryMismatch(); mismatchErr != nil {
		var mismatch *StateDirectoryMismatchError
		if errors.As(mismatchErr, &mismatch) {
			return nil, fmt.Errorf("state: state directory mismatch: state.json was recorded for %q but the current directory resolves to %q; the state directory may have been copied or moved — restore the original --home path, or if this is a legitimate move, rerun with --adopt-state-dir to explicitly confirm and update the recorded path", mismatch.RecordedDir, mismatch.CurrentDir)
		}
		return nil, mismatchErr
	}
	creds := &Credentials{
		GitHubAppID:   st.Resources.GitHubAppID,
		GitHubAppSlug: st.Resources.GitHubAppSlug,
	}
	if creds.GitHubAppID == 0 {
		return nil, fmt.Errorf("%w: no GitHub App identity recorded in state.json", vault.ErrNotFound)
	}
	pem, err := c.vault.Get(vault.FieldPEM)
	if err != nil {
		return nil, fmt.Errorf("state: load credential pem: %w", err)
	}
	clientSecret, err := c.vault.Get(vault.FieldClientSecret)
	if err != nil {
		return nil, fmt.Errorf("state: load credential client secret: %w", err)
	}
	webhookSecret, err := c.vault.Get(vault.FieldWebhookSecret)
	if err != nil {
		return nil, fmt.Errorf("state: load credential webhook secret: %w", err)
	}
	creds.PEM = pem
	creds.ClientSecret = clientSecret
	creds.WebhookSecret = webhookSecret
	if cid, ok := st.Config["githubClientID"].(string); ok {
		creds.ClientID = cid
	}
	return creds, nil
}

// CredentialsStatus probes the vault and returns a structured status
// distinguishing all failure modes. Used by provision.New and doctor.
type CredentialsStatus struct {
	Present  bool   // All required fields present and readable
	Backend  string // Recorded backend name
	Error    error  // Nil when healthy; wraps a vault sentinel otherwise
	NotFound bool   // True only when the backend is reachable but entries are absent
}

// ProbeCredentials checks the vault and returns a structured status. It
// never collapses distinct failure modes into "missing".
func (c *CredentialStore) ProbeCredentials() CredentialsStatus {
	st, err := c.stateStore.Load()
	if err != nil {
		// A missing state file means a fresh install with no credentials
		// yet — this is a genuine not-found, not a backend failure.
		if errors.Is(err, os.ErrNotExist) {
			return CredentialsStatus{NotFound: true, Error: err}
		}
		return CredentialsStatus{Error: err}
	}
	backend, _ := st.Config[ConfigKeyCredentialsBackend].(string)
	status := CredentialsStatus{Backend: backend}
	if backend == "" {
		status.NotFound = true
		status.Error = fmt.Errorf("%w: no credential backend recorded", os.ErrNotExist)
		return status
	}
	if backend != c.vault.BackendName() {
		status.Error = fmt.Errorf("backend mismatch: state records %q, configured %q", backend, c.vault.BackendName())
		return status
	}
	// Try to read every field. The first error determines the status.
	for _, field := range vault.Fields {
		_, err := c.vault.Get(field)
		if err != nil {
			status.Error = err
			status.NotFound = errors.Is(err, vault.ErrNotFound)
			return status
		}
	}
	status.Present = true
	return status
}

// SaveCredentials writes every credential secret to the vault with an
// overwrite guard: if the vault already holds credentials for a DIFFERENT
// GitHub App ID, the save is refused unless the caller explicitly confirms
// the overwrite. This prevents a deferred migration from being silently
// overwritten by a different App.
func (c *CredentialStore) SaveCredentials(creds *Credentials) error {
	return c.saveCredentialsInternal(creds, false)
}

// SaveCredentialsOverwrite is SaveCredentials with the overwrite guard
// explicitly lifted. Use only when the caller has verified the overwrite is
// intended (e.g. the user confirmed replacing the GitHub App).
func (c *CredentialStore) SaveCredentialsOverwrite(creds *Credentials) error {
	return c.saveCredentialsInternal(creds, true)
}

func (c *CredentialStore) saveCredentialsInternal(creds *Credentials, allowOverwrite bool) error {
	if creds == nil {
		return fmt.Errorf("state: refuse to save nil credentials")
	}
	if creds.GitHubAppID == 0 {
		return fmt.Errorf("state: refuse to save credentials without a GitHub App ID")
	}
	if creds.PEM == "" {
		return fmt.Errorf("state: refuse to save credentials with an empty PEM")
	}
	if creds.ClientSecret == "" {
		return fmt.Errorf("state: refuse to save credentials with an empty client secret")
	}
	if creds.WebhookSecret == "" {
		return fmt.Errorf("state: refuse to save credentials with an empty webhook secret")
	}

	// Overwrite guard: check if the vault already holds credentials for a
	// different App ID.
	if !allowOverwrite {
		st, err := c.stateStore.Load()
		if err == nil {
			if existingID := st.Resources.GitHubAppID; existingID != 0 && existingID != creds.GitHubAppID {
				// Check if vault entries actually exist for the old App.
				if _, getErr := c.vault.Get(vault.FieldPEM); getErr == nil {
					return fmt.Errorf("state: refuse to overwrite credentials: vault holds credentials for GitHub App ID %d but asked to save App ID %d; use SaveCredentialsOverwrite only after explicit user confirmation", existingID, creds.GitHubAppID)
				}
			}
		}
	}

	// Persist the installation ID, intended backend, and canonical state
	// directory BEFORE writing any secret. This metadata must survive every
	// failure path so uninstall can always locate orphaned entries.
	if err := c.EnsureInstallationIDPersisted(); err != nil {
		return fmt.Errorf("state: persist installation ID before credential write: %w", err)
	}

	values := map[string]string{
		vault.FieldPEM:           creds.PEM,
		vault.FieldClientSecret:  creds.ClientSecret,
		vault.FieldWebhookSecret: creds.WebhookSecret,
	}

	// rollbackAttempts deletes every field that was ATTEMPTED (not just
	// successfully written). A Set that stored the value but returned an
	// error still leaves the entry in the vault, so the failing field must
	// be rolled back too. Returns the list of fields that could NOT be
	// rolled back.
	rollbackAttempts := func(attempted []string) []string {
		var failed []string
		for _, field := range attempted {
			if err := c.vault.Delete(field); err != nil && !errors.Is(err, vault.ErrNotFound) {
				failed = append(failed, fmt.Sprintf("%s: %v", field, err))
			}
		}
		return failed
	}

	// incompleteError builds the explicit incomplete-recovery error used
	// when rollback itself fails. The durable metadata (installation ID,
	// backend, state dir) was already persisted before the first write, so
	// the user can always locate and clean up orphaned entries manually.
	incompleteError := func(cause error, attempted []string, rollFailed []string) error {
		return fmt.Errorf("state: save credentials to vault backend %q: %w — INCOMPLETE RECOVERY: rollback failed for %v. "+
			"Orphaned entries may remain under installation %s in backend %q. "+
			"The installation ID and backend are recorded in state.json. "+
			"To clean up: run `mistral-review uninstall` (it will attempt scoped deletion), or manually delete the entries "+
			"for installation %s from the %s backend before retrying setup",
			c.vault.BackendName(), cause, rollFailed, c.installationID, c.vault.BackendName(), c.installationID, c.vault.BackendName())
	}

	// Track every field we attempt to write, in order.
	var attempted []string
	for _, field := range vault.Fields {
		attempted = append(attempted, field)
		if err := c.vault.Set(field, values[field]); err != nil {
			// Roll back EVERY attempted field, including the one whose Set
			// just failed — it may have stored the value before returning
			// the error.
			rollFailed := rollbackAttempts(attempted)
			if len(rollFailed) > 0 {
				return incompleteError(err, attempted, rollFailed)
			}
			return fmt.Errorf("state: save credential %s to vault backend %q: %w (rolled back %d attempted field(s); no entries remain)", field, c.vault.BackendName(), err, len(attempted))
		}
	}
	// Read back and verify the round trip before persisting metadata.
	// On ANY read-back failure, roll back ALL fields — a partial write is
	// worse than no write because it leaves orphaned secrets.
	for _, field := range vault.Fields {
		got, err := c.vault.Get(field)
		if err != nil {
			rollFailed := rollbackAttempts(attempted)
			if len(rollFailed) > 0 {
				return incompleteError(fmt.Errorf("verify credential %s round trip: %w", field, err), attempted, rollFailed)
			}
			return fmt.Errorf("state: verify credential %s round trip on backend %q: %w (rolled back all %d field(s); no entries remain)", field, c.vault.BackendName(), err, len(attempted))
		}
		if got != values[field] {
			rollFailed := rollbackAttempts(attempted)
			if len(rollFailed) > 0 {
				return incompleteError(fmt.Errorf("%w: credential %s round trip mismatch", vault.ErrCorrupted, field), attempted, rollFailed)
			}
			return fmt.Errorf("%w: credential %s round trip mismatch on backend %q: written %d bytes, read back %d bytes (rolled back all %d field(s); no entries remain)", vault.ErrCorrupted, field, c.vault.BackendName(), len(values[field]), len(got), len(attempted))
		}
	}
	// Persist non-secret metadata.
	st, err := c.stateStore.LoadOrNew()
	if err != nil {
		rollFailed := rollbackAttempts(attempted)
		if len(rollFailed) > 0 {
			return incompleteError(fmt.Errorf("load state for credential metadata: %w", err), attempted, rollFailed)
		}
		return fmt.Errorf("state: load state for credential metadata: %w (rolled back all %d field(s); no entries remain)", err, len(attempted))
	}
	if st.Config == nil {
		st.Config = map[string]any{}
	}
	st.Config[ConfigKeyCredentialsBackend] = c.vault.BackendName()
	st.Config[ConfigKeyCredentialsInstallationID] = c.installationID
	st.Config[ConfigKeyCredentialsUpdatedAt] = c.now().UTC().Format(time.RFC3339)
	st.Config["githubClientID"] = creds.ClientID
	st.Resources.GitHubAppID = creds.GitHubAppID
	st.Resources.GitHubAppSlug = creds.GitHubAppSlug
	if err := c.stateStore.Save(st); err != nil {
		// Secrets are verified in the vault but metadata could not be
		// persisted. Roll back the secrets to avoid orphaning them without
		// metadata.
		rollFailed := rollbackAttempts(attempted)
		if len(rollFailed) > 0 {
			return incompleteError(fmt.Errorf("persist credential metadata: %w", err), attempted, rollFailed)
		}
		return fmt.Errorf("state: persist credential metadata: %w (rolled back all %d vault field(s); no entries remain)", err, len(attempted))
	}
	return nil
}

// DeleteCredentialsRecovery attempts credential deletion with a recovery
// path for corrupted file backends. When the file backend's backing file is
// corrupted (unparseable JSON), the entries cannot be read or individually
// deleted — the only safe recovery is to remove the entire corrupted file,
// which affects ONLY this installation's file (the file lives inside this
// installation's state directory). Native keyring backends are NEVER
// affected by this recovery path: their entries are deleted individually
// through the normal DeleteCredentials path.
//
// Returns (recovered, error). recovered=true means the corrupted file was
// removed and metadata cleared. The caller must inform the user that the
// corrupted file's contents were destroyed without individual entry
// verification.
func (c *CredentialStore) DeleteCredentialsRecovery() (bool, error) {
	// First try the normal deletion path.
	err := c.DeleteCredentials()
	if err == nil {
		return false, nil
	}
	// Only recover for the file backend — native backends must never have
	// their entries bulk-deleted.
	if c.vault.BackendName() != vault.FileStoreName {
		return false, err
	}
	// Check for corruption using TYPED errors, not substring matching.
	// Substring matching on "parse" or "corrupted" can false-positive on
	// directory names (e.g. a state directory named "parser").
	// Instead, directly probe the FileStore: if its load fails with
	// ErrCorrupted, the file is genuinely corrupted.
	fileBackend, ok := c.vaultBackendAsFileStore()
	if !ok {
		return false, err
	}
	if !fileBackend.IsCorrupted() {
		// Not a corruption issue — return the original error as-is.
		return false, err
	}
	// Verify installation identity before removing anything.
	st, loadErr := c.stateStore.Load()
	if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
		return false, fmt.Errorf("state: recovery: cannot verify installation identity: %w", loadErr)
	}
	if loadErr == nil {
		if recordedID, ok := st.Config[ConfigKeyCredentialsInstallationID].(string); ok && recordedID != "" && recordedID != c.installationID {
			return false, fmt.Errorf("state: recovery: refuse to remove corrupted file: installation ID mismatch (%q vs %q)", recordedID, c.installationID)
		}
	}
	// Remove the corrupted vault file. It lives inside this installation's
	// state directory, so this affects only this installation.
	vaultPath := filepath.Join(c.stateStore.Dir(), VaultFile)
	if err := os.Remove(vaultPath); err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("state: recovery: cannot remove corrupted vault file %s: %w", vaultPath, err)
	}
	// Clear metadata from state.json.
	if loadErr == nil {
		delete(st.Config, ConfigKeyCredentialsBackend)
		delete(st.Config, ConfigKeyCredentialsInstallationID)
		delete(st.Config, ConfigKeyCredentialsUpdatedAt)
		delete(st.Config, ConfigKeyCredentialsMigratedAt)
		delete(st.Config, ConfigKeyCredentialsStateDir)
		delete(st.Config, "githubClientID")
		if err := c.stateStore.Save(st); err != nil {
			return true, fmt.Errorf("state: recovery: corrupted file removed but metadata clear failed: %w", err)
		}
	}
	return true, nil
}

// DeleteCredentials removes every credential secret of this installation
// from the vault. It verifies the recorded installation ID matches the
// active one BEFORE deleting, so an aliased or moved state directory cannot
// cause entries to be orphaned while reporting success.
func (c *CredentialStore) DeleteCredentials() error {
	// Verify installation identity before deleting anything.
	st, err := c.stateStore.Load()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if recordedID, ok := st.Config[ConfigKeyCredentialsInstallationID].(string); ok && recordedID != "" && recordedID != c.installationID {
		return fmt.Errorf("state: refuse to delete credentials: state.json records installation ID %q but the active ID is %q; the state directory may have been copied or moved — refusing to delete entries that may be orphaned", recordedID, c.installationID)
	}
	// Also verify the recorded canonical state directory matches. Uses
	// resolved paths so symlinked aliases of the same physical directory
	// are accepted, while genuinely copied directories are refused.
	if mismatchErr := c.CheckStateDirectoryMismatch(); mismatchErr != nil {
		var mismatch *StateDirectoryMismatchError
		if errors.As(mismatchErr, &mismatch) {
			return fmt.Errorf("state: refuse to delete credentials: state.json was recorded for directory %q but the current directory resolves to %q; the state directory may have been copied — refusing to delete entries that belong to the original installation. If this is a legitimate move, rerun with --adopt-state-dir first", mismatch.RecordedDir, mismatch.CurrentDir)
		}
		return mismatchErr
	}

	var errs []string
	for _, field := range vault.Fields {
		if err := c.vault.Delete(field); err != nil {
			// ErrNotFound on delete is fine — the entry is already gone.
			if !errors.Is(err, vault.ErrNotFound) {
				errs = append(errs, fmt.Sprintf("%s: %v", field, err))
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("state: delete credentials from vault backend %q: %v", c.vault.BackendName(), errs)
	}
	// Read-back verification: after Delete, every field MUST return
	// ErrNotFound. If any field still returns a value, the deletion did not
	// actually happen (e.g. a backend that silently ignores deletes) and we
	// must NOT report success — the caller (uninstall) would otherwise
	// print "entries deleted" while secrets remain in the vault.
	var remaining []string
	for _, field := range vault.Fields {
		val, getErr := c.vault.Get(field)
		if getErr == nil && val != "" {
			remaining = append(remaining, field)
			continue
		}
		if getErr != nil && !errors.Is(getErr, vault.ErrNotFound) {
			// A locked/unavailable backend on read-back means we cannot
			// confirm deletion. Report it honestly rather than claiming
			// success.
			remaining = append(remaining, fmt.Sprintf("%s (unverifiable: %v)", field, getErr))
		}
	}
	if len(remaining) > 0 {
		return fmt.Errorf("state: vault backend %q still holds credential entries after delete: %v — deletion could not be verified; resolve the backend issue and rerun uninstall", c.vault.BackendName(), remaining)
	}
	delete(st.Config, ConfigKeyCredentialsBackend)
	delete(st.Config, ConfigKeyCredentialsInstallationID)
	delete(st.Config, ConfigKeyCredentialsUpdatedAt)
	delete(st.Config, ConfigKeyCredentialsMigratedAt)
	delete(st.Config, ConfigKeyCredentialsStateDir)
	delete(st.Config, "githubClientID")
	if err := c.stateStore.Save(st); err != nil {
		return fmt.Errorf("state: clear credential metadata: %w", err)
	}
	return nil
}

// vaultBackendAsFileStore returns the underlying FileStore if the vault
// backend is a file backend, or nil otherwise. Used by recovery to check
// corruption with typed errors instead of substring matching.
func (c *CredentialStore) vaultBackendAsFileStore() (*vault.FileStore, bool) {
	fs, ok := c.vaultInner().(*vault.FileStore)
	return fs, ok
}

// vaultInner returns the unwrapped backend store (bypassing the Namespaced
// wrapper) for type assertions.
func (c *CredentialStore) vaultInner() vault.Store {
	return c.vault.Inner()
}

// LegacyCredentialsPresent reports whether a legacy credentials.json exists.
func (c *CredentialStore) LegacyCredentialsPresent() bool {
	return c.stateStore.HasCredentials()
}

// MigrateLegacyCredentials migrates an existing credentials.json into the
// vault. The migration is safe and resumable. Any failure before the final
// step leaves the legacy file intact. The function validates ALL required
// fields (nonempty PEM, client secret, webhook secret) and the App identity
// against state.json. It refuses to overwrite differing vault entries.
//
// Returns (migrated, error). When no legacy file exists, returns (false, nil).
func (c *CredentialStore) MigrateLegacyCredentials() (bool, error) {
	// P0: Check state directory mismatch BEFORE any vault or metadata
	// access. A copied state directory must not be able to rebind to the
	// copy and delete the original installation's vault entries during
	// migration or rollback. The check must happen before EnsureInstallationIDPersisted
	// (which would otherwise overwrite the recorded directory with the
	// copy's path) and before any vault read/write.
	if mismatchErr := c.CheckStateDirectoryMismatch(); mismatchErr != nil {
		var mismatch *StateDirectoryMismatchError
		if errors.As(mismatchErr, &mismatch) {
			return false, fmt.Errorf("state: migrate: refuse to migrate from a copied or moved state directory: state.json was recorded for %q but the current directory resolves to %q — refusing to touch vault entries that belong to the original installation. If this is a legitimate move, rerun with --adopt-state-dir", mismatch.RecordedDir, mismatch.CurrentDir)
		}
		return false, fmt.Errorf("state: migrate: cannot verify state directory identity: %w", mismatchErr)
	}

	legacyPath := filepath.Join(c.stateStore.Dir(), CredentialsFile)
	if _, err := os.Lstat(legacyPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("state: inspect legacy credentials file: %w", err)
	}

	// Step 1: load and validate the legacy file — ALL required fields.
	legacy, err := c.stateStore.LoadCredentials()
	if err != nil {
		return false, fmt.Errorf("state: migrate: cannot read legacy credentials.json (file preserved): %w", err)
	}
	if legacy.GitHubAppID == 0 {
		return false, fmt.Errorf("state: migrate: legacy credentials.json is missing the GitHub App ID; file preserved for manual recovery")
	}
	if legacy.PEM == "" {
		return false, fmt.Errorf("state: migrate: legacy credentials.json has an empty PEM; file preserved for manual recovery")
	}
	if legacy.ClientSecret == "" {
		return false, fmt.Errorf("state: migrate: legacy credentials.json has an empty client secret; file preserved for manual recovery")
	}
	if legacy.WebhookSecret == "" {
		return false, fmt.Errorf("state: migrate: legacy credentials.json has an empty webhook secret; file preserved for manual recovery")
	}

	// Validate App identity against state.json — a load error here is FATAL,
	// not ignorable: migrating without identity validation could strand
	// credentials under the wrong App.
	st, stErr := c.stateStore.Load()
	if stErr != nil && !errors.Is(stErr, os.ErrNotExist) {
		return false, fmt.Errorf("state: migrate: cannot load state.json for identity validation (legacy file preserved): %w", stErr)
	}
	if stErr == nil && st.Resources.GitHubAppID != 0 && st.Resources.GitHubAppID != legacy.GitHubAppID {
		return false, fmt.Errorf("state: migrate: legacy credentials.json App ID %d does not match the recorded App ID %d; refusing to migrate a mismatched identity (file preserved)", legacy.GitHubAppID, st.Resources.GitHubAppID)
	}

	// Refuse to overwrite differing existing vault entries.
	values := map[string]string{
		vault.FieldPEM:           legacy.PEM,
		vault.FieldClientSecret:  legacy.ClientSecret,
		vault.FieldWebhookSecret: legacy.WebhookSecret,
	}
	for _, field := range vault.Fields {
		existing, getErr := c.vault.Get(field)
		if getErr == nil && existing != values[field] {
			return false, fmt.Errorf("state: migrate: vault already holds a DIFFERENT value for %s on backend %q; refusing to overwrite (legacy file preserved). Reconcile the vault entry explicitly before retrying", field, c.vault.BackendName())
		}
		if getErr != nil && !errors.Is(getErr, vault.ErrNotFound) {
			return false, fmt.Errorf("state: migrate: cannot check existing vault entry %s on backend %q (legacy file preserved): %w", field, c.vault.BackendName(), getErr)
		}
	}

	// Persist installation ID, intended backend, and state directory before
	// writing secrets. This metadata survives every failure path.
	if err := c.EnsureInstallationIDPersisted(); err != nil {
		return false, fmt.Errorf("state: migrate: cannot persist installation ID (legacy file preserved): %w", err)
	}

	// rollbackAttempts deletes every attempted field. Shared logic with
	// saveCredentialsInternal: a Set that stored then returned an error
	// still leaves the entry, so the failing field is rolled back too.
	rollbackAttempts := func(attempted []string) []string {
		var failed []string
		for _, field := range attempted {
			if err := c.vault.Delete(field); err != nil && !errors.Is(err, vault.ErrNotFound) {
				failed = append(failed, fmt.Sprintf("%s: %v", field, err))
			}
		}
		return failed
	}

	// Step 2: write every secret to the vault. On ANY failure, roll back
	// every attempted field so no orphaned entries remain.
	var attempted []string
	for _, field := range vault.Fields {
		attempted = append(attempted, field)
		if err := c.vault.Set(field, values[field]); err != nil {
			rollFailed := rollbackAttempts(attempted)
			if len(rollFailed) > 0 {
				return false, fmt.Errorf("state: migrate: vault write of %s failed on backend %q: %w — INCOMPLETE RECOVERY: rollback failed for %v; orphaned entries may remain under installation %s (recorded in state.json); legacy file preserved", field, c.vault.BackendName(), err, rollFailed, c.installationID)
			}
			return false, fmt.Errorf("state: migrate: vault write of %s failed on backend %q: %w (rolled back %d attempted field(s); legacy file preserved, migration resumable)", field, c.vault.BackendName(), err, len(attempted))
		}
	}

	// Step 3: read back and verify the round trip. On failure, roll back
	// ALL fields.
	for _, field := range vault.Fields {
		got, err := c.vault.Get(field)
		if err != nil {
			rollFailed := rollbackAttempts(attempted)
			if len(rollFailed) > 0 {
				return false, fmt.Errorf("state: migrate: vault read-back of %s failed on backend %q: %w — INCOMPLETE RECOVERY: rollback failed for %v; legacy file preserved", field, c.vault.BackendName(), err, rollFailed)
			}
			return false, fmt.Errorf("state: migrate: vault read-back of %s failed on backend %q: %w (rolled back all %d field(s); legacy file preserved, migration resumable)", field, c.vault.BackendName(), err, len(attempted))
		}
		if got != values[field] {
			rollFailed := rollbackAttempts(attempted)
			if len(rollFailed) > 0 {
				return false, fmt.Errorf("%w: state: migrate: vault round trip mismatch for %s on backend %q — INCOMPLETE RECOVERY: rollback failed for %v; legacy file preserved", vault.ErrCorrupted, field, c.vault.BackendName(), rollFailed)
			}
			return false, fmt.Errorf("%w: state: migrate: vault round trip mismatch for %s on backend %q (rolled back all %d field(s); legacy file preserved)", vault.ErrCorrupted, field, c.vault.BackendName(), len(attempted))
		}
	}

	// Step 4: persist the non-secret metadata.
	st, err = c.stateStore.LoadOrNew()
	if err != nil {
		rollFailed := rollbackAttempts(attempted)
		if len(rollFailed) > 0 {
			return false, fmt.Errorf("state: migrate: cannot load state for metadata: %w — INCOMPLETE RECOVERY: rollback failed for %v; legacy file preserved", err, rollFailed)
		}
		return false, fmt.Errorf("state: migrate: cannot load state for metadata: %w (rolled back all %d vault field(s); legacy file preserved)", err, len(attempted))
	}
	if st.Config == nil {
		st.Config = map[string]any{}
	}
	st.Config[ConfigKeyCredentialsBackend] = c.vault.BackendName()
	st.Config[ConfigKeyCredentialsInstallationID] = c.installationID
	st.Config[ConfigKeyCredentialsUpdatedAt] = c.now().UTC().Format(time.RFC3339)
	st.Config[ConfigKeyCredentialsMigratedAt] = c.now().UTC().Format(time.RFC3339)
	st.Config["githubClientID"] = legacy.ClientID
	st.Resources.GitHubAppID = legacy.GitHubAppID
	st.Resources.GitHubAppSlug = legacy.GitHubAppSlug
	if err := c.stateStore.Save(st); err != nil {
		rollFailed := rollbackAttempts(attempted)
		if len(rollFailed) > 0 {
			return false, fmt.Errorf("state: migrate: cannot persist metadata: %w — INCOMPLETE RECOVERY: rollback failed for %v; legacy file preserved", err, rollFailed)
		}
		return false, fmt.Errorf("state: migrate: cannot persist metadata: %w (rolled back all %d vault field(s); legacy file preserved)", err, len(attempted))
	}

	// Step 5: only now remove the legacy file.
	if err := os.Remove(legacyPath); err != nil {
		return true, fmt.Errorf("state: migrate: secrets are verified in the vault and metadata is persisted, but the legacy file could not be removed: %w — delete %s manually after confirming the vault contents", err, legacyPath)
	}
	return true, nil
}

// CredentialMetadata returns the non-sensitive credential metadata recorded
// in state.json, for doctor reporting. No secret value is ever included.
type CredentialMetadata struct {
	Backend        string
	InstallationID string
	UpdatedAt      string
	MigratedAt     string
	LegacyPresent  bool
	StateDir       string
}

// ReadCredentialMetadata reads the non-sensitive credential metadata from
// state.json without touching the vault.
func (c *CredentialStore) ReadCredentialMetadata() (*CredentialMetadata, error) {
	st, err := c.stateStore.Load()
	if err != nil {
		return nil, err
	}
	meta := &CredentialMetadata{LegacyPresent: c.stateStore.HasCredentials()}
	meta.Backend, _ = st.Config[ConfigKeyCredentialsBackend].(string)
	meta.InstallationID, _ = st.Config[ConfigKeyCredentialsInstallationID].(string)
	meta.UpdatedAt, _ = st.Config[ConfigKeyCredentialsUpdatedAt].(string)
	meta.MigratedAt, _ = st.Config[ConfigKeyCredentialsMigratedAt].(string)
	meta.StateDir, _ = st.Config[ConfigKeyCredentialsStateDir].(string)
	return meta, nil
}

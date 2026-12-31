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

// EnsureInstallationIDPersisted persists the installation ID and canonical
// state directory in state.json if not already recorded. Called before any
// credential write so the identity is durable.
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
	abs, err := filepath.Abs(c.stateStore.Dir())
	if err == nil {
		abs = filepath.Clean(abs)
		if existing, _ := st.Config[ConfigKeyCredentialsStateDir].(string); existing != abs {
			st.Config[ConfigKeyCredentialsStateDir] = abs
			changed = true
		}
	}
	if changed {
		return c.stateStore.Save(st)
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
	// This catches copied state directories: copying state.json to another
	// directory copies the installation ID too, but the recorded state dir
	// won't match the current path.
	if recordedDir, ok := st.Config[ConfigKeyCredentialsStateDir].(string); ok && recordedDir != "" {
		currentDir, err := filepath.Abs(c.stateStore.Dir())
		if err == nil {
			currentDir = filepath.Clean(currentDir)
			if recordedDir != currentDir {
				return nil, fmt.Errorf("state: state directory mismatch: state.json was recorded for %q but the current directory is %q; the state directory may have been copied or moved — restore the original --home path or re-run setup", recordedDir, currentDir)
			}
		}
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

	// Persist the installation ID before writing secrets.
	if err := c.EnsureInstallationIDPersisted(); err != nil {
		return fmt.Errorf("state: persist installation ID before credential write: %w", err)
	}

	values := map[string]string{
		vault.FieldPEM:           creds.PEM,
		vault.FieldClientSecret:  creds.ClientSecret,
		vault.FieldWebhookSecret: creds.WebhookSecret,
	}
	// Track which fields were successfully written so we can roll back on
	// partial failure. Without rollback, a failure on the second Set would
	// orphan the first field's secret in the vault.
	var written []string
	for _, field := range vault.Fields {
		if err := c.vault.Set(field, values[field]); err != nil {
			// Roll back already-written fields on a best-effort basis.
			var rollErrs []string
			for _, wf := range written {
				if rbErr := c.vault.Delete(wf); rbErr != nil {
					rollErrs = append(rollErrs, fmt.Sprintf("%s: %v", wf, rbErr))
				}
			}
			if len(rollErrs) > 0 {
				return fmt.Errorf("state: save credential %s to vault backend %q: %w — ROLLBACK ALSO FAILED for %v; vault may contain orphaned entries for installation %s; run `mistral-review uninstall` to clean up or delete entries manually", field, c.vault.BackendName(), err, rollErrs, c.installationID)
			}
			return fmt.Errorf("state: save credential %s to vault backend %q: %w (rolled back %d already-written field(s))", field, c.vault.BackendName(), err, len(written))
		}
		written = append(written, field)
	}
	// Read back and verify the round trip before persisting metadata.
	for _, field := range vault.Fields {
		got, err := c.vault.Get(field)
		if err != nil {
			return fmt.Errorf("state: verify credential %s round trip on backend %q: %w", field, c.vault.BackendName(), err)
		}
		if got != values[field] {
			return fmt.Errorf("%w: credential %s round trip mismatch on backend %q: written %d bytes, read back %d bytes", vault.ErrCorrupted, field, c.vault.BackendName(), len(values[field]), len(got))
		}
	}
	// Persist non-secret metadata.
	st, err := c.stateStore.LoadOrNew()
	if err != nil {
		return fmt.Errorf("state: load state for credential metadata: %w", err)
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
		return fmt.Errorf("state: persist credential metadata (secrets are already in the vault): %w", err)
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
	// Also verify the recorded canonical state directory matches. This
	// catches copied state directories where the installation ID was copied
	// along with state.json but the directory path differs.
	if recordedDir, ok := st.Config[ConfigKeyCredentialsStateDir].(string); ok && recordedDir != "" {
		currentDir, err := filepath.Abs(c.stateStore.Dir())
		if err == nil {
			currentDir = filepath.Clean(currentDir)
			if recordedDir != currentDir {
				return fmt.Errorf("state: refuse to delete credentials: state.json was recorded for directory %q but the current directory is %q; the state directory may have been copied — refusing to delete entries that belong to the original installation", recordedDir, currentDir)
			}
		}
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

	// Persist installation ID before writing secrets.
	if err := c.EnsureInstallationIDPersisted(); err != nil {
		return false, fmt.Errorf("state: migrate: cannot persist installation ID (legacy file preserved): %w", err)
	}

	// Step 2: write every secret to the vault.
	for _, field := range vault.Fields {
		if err := c.vault.Set(field, values[field]); err != nil {
			return false, fmt.Errorf("state: migrate: vault write of %s failed on backend %q (legacy file preserved, migration resumable): %w", field, c.vault.BackendName(), err)
		}
	}

	// Step 3: read back and verify the round trip.
	for _, field := range vault.Fields {
		got, err := c.vault.Get(field)
		if err != nil {
			return false, fmt.Errorf("state: migrate: vault read-back of %s failed on backend %q (legacy file preserved, migration resumable): %w", field, c.vault.BackendName(), err)
		}
		if got != values[field] {
			return false, fmt.Errorf("%w: state: migrate: vault round trip mismatch for %s on backend %q (legacy file preserved)", vault.ErrCorrupted, field, c.vault.BackendName())
		}
	}

	// Step 4: persist the non-secret metadata.
	st, err = c.stateStore.LoadOrNew()
	if err != nil {
		return false, fmt.Errorf("state: migrate: cannot load state for metadata (legacy file preserved, secrets already in vault): %w", err)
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
		return false, fmt.Errorf("state: migrate: cannot persist metadata (legacy file preserved, secrets already verified in vault): %w", err)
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

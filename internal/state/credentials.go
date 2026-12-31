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
// These record WHICH backend holds the secrets and the installation scope,
// never any secret value.
const (
	// ConfigKeyCredentialsBackend records the vault backend name (e.g.
	// "file", "mock", "keychain") that holds the credential secrets.
	ConfigKeyCredentialsBackend = "credentialsBackend"
	// ConfigKeyCredentialsInstallationID records the stable nonsecret
	// installation identifier used to scope vault entries.
	ConfigKeyCredentialsInstallationID = "credentialsInstallationId"
	// ConfigKeyCredentialsUpdatedAt records when credentials were last
	// written to the vault (RFC 3339).
	ConfigKeyCredentialsUpdatedAt = "credentialsUpdatedAt"
	// ConfigKeyCredentialsMigratedAt records when a legacy credentials.json
	// was successfully migrated into the vault (RFC 3339). Empty when the
	// install never had a legacy file.
	ConfigKeyCredentialsMigratedAt = "credentialsMigratedAt"
)

// CredentialStore manages the GitHub App credentials of one installation.
// Secret values (PEM, client secret, webhook secret) live exclusively in the
// injected vault backend, scoped to this installation. Non-sensitive metadata
// (which backend, which installation ID, when migrated) lives in state.json.
//
// The store never silently falls back to plaintext: when the configured
// backend fails, the error is returned to the caller. The legacy
// credentials.json file is only read during an explicit migration and is
// removed only after a verified vault round-trip.
type CredentialStore struct {
	stateStore     *Store
	vault          *vault.Namespaced
	installationID string
	now            func() time.Time
}

// NewCredentialStore returns a CredentialStore for the given state store and
// vault backend. The installation ID is derived from the state directory
// unless explicitly provided (tests may override it to simulate distinct
// installations sharing one backend).
func NewCredentialStore(stateStore *Store, backend vault.Store, installationID string) (*CredentialStore, error) {
	if stateStore == nil {
		return nil, fmt.Errorf("state: nil state store for credential store")
	}
	if backend == nil {
		return nil, fmt.Errorf("state: nil vault backend for credential store")
	}
	if installationID == "" {
		id, err := vault.InstallationID(stateStore.Dir())
		if err != nil {
			return nil, err
		}
		installationID = id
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

// HasCredentials reports whether all required credential fields are present
// in the vault. It returns false when the backend is unreachable; callers
// needing the failure mode must call LoadCredentials.
func (c *CredentialStore) HasCredentials() bool {
	for _, field := range vault.Fields {
		if !c.vault.Has(field) {
			return false
		}
	}
	return true
}

// LoadCredentials reads every credential secret from the vault and assembles
// the Credentials struct. Non-secret identity fields (GitHubAppID,
// GitHubAppSlug, ClientID) come from state.json metadata, which is where they
// have always lived (state.Resources). It returns os.ErrNotExist (wrapped)
// when no credential metadata is recorded, and the vault sentinel error when
// the backend fails.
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
	// Verify the installation ID is consistent: a mismatch means the state
	// directory moved or the derivation changed, and the vault entries would
	// be looked up under the wrong scope.
	if recordedID, ok := st.Config[ConfigKeyCredentialsInstallationID].(string); ok && recordedID != "" && recordedID != c.installationID {
		return nil, fmt.Errorf("state: installation ID mismatch: state.json records %q but the current state directory derives %q; the state directory may have moved — restore the original --home path or re-run setup", recordedID, c.installationID)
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
	// ClientID is non-secret and persisted in state.json config.
	if cid, ok := st.Config["githubClientID"].(string); ok {
		creds.ClientID = cid
	}
	return creds, nil
}

// SaveCredentials writes every credential secret to the vault and persists
// the non-secret metadata in state.json. The vault write happens FIRST: if
// any secret write fails, no metadata is persisted and the previous state
// (including any legacy credentials.json) is left untouched. After the vault
// writes succeed, every value is read back and verified byte-for-byte before
// the metadata is persisted — a truncated or corrupted write is detected
// here, not on the next run.
//
// Non-secret identity fields (GitHubAppID, GitHubAppSlug, ClientID) are
// persisted in state.json alongside the backend metadata.
func (c *CredentialStore) SaveCredentials(creds *Credentials) error {
	if creds == nil {
		return fmt.Errorf("state: refuse to save nil credentials")
	}
	if creds.GitHubAppID == 0 {
		return fmt.Errorf("state: refuse to save credentials without a GitHub App ID")
	}
	if creds.PEM == "" {
		return fmt.Errorf("state: refuse to save credentials with an empty PEM")
	}
	values := map[string]string{
		vault.FieldPEM:           creds.PEM,
		vault.FieldClientSecret:  creds.ClientSecret,
		vault.FieldWebhookSecret: creds.WebhookSecret,
	}
	// Write every secret to the vault first.
	for _, field := range vault.Fields {
		if err := c.vault.Set(field, values[field]); err != nil {
			return fmt.Errorf("state: save credential %s to vault backend %q: %w", field, c.vault.BackendName(), err)
		}
	}
	// Read back and verify the round trip before persisting any metadata.
	// A backend that truncates, drops or corrupts a value is caught here.
	for _, field := range vault.Fields {
		got, err := c.vault.Get(field)
		if err != nil {
			return fmt.Errorf("state: verify credential %s round trip on backend %q: %w", field, c.vault.BackendName(), err)
		}
		if got != values[field] {
			return fmt.Errorf("%w: credential %s round trip mismatch on backend %q: written %d bytes, read back %d bytes", vault.ErrCorrupted, field, c.vault.BackendName(), len(values[field]), len(got))
		}
	}
	// All secrets are durably in the vault and verified. Now persist the
	// non-secret metadata in state.json.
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

// DeleteCredentials removes every credential secret of this installation
// from the vault and clears the non-secret metadata from state.json. It only
// ever touches entries scoped to this installation ID: other installations
// sharing the same backend are not affected. Backend failures are returned;
// the metadata is cleared only after every vault delete succeeded.
func (c *CredentialStore) DeleteCredentials() error {
	var errs []string
	for _, field := range vault.Fields {
		if err := c.vault.Delete(field); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", field, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("state: delete credentials from vault backend %q: %v", c.vault.BackendName(), errs)
	}
	st, err := c.stateStore.Load()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // nothing to clear
		}
		return err
	}
	delete(st.Config, ConfigKeyCredentialsBackend)
	delete(st.Config, ConfigKeyCredentialsInstallationID)
	delete(st.Config, ConfigKeyCredentialsUpdatedAt)
	delete(st.Config, ConfigKeyCredentialsMigratedAt)
	delete(st.Config, "githubClientID")
	if err := c.stateStore.Save(st); err != nil {
		return fmt.Errorf("state: clear credential metadata: %w", err)
	}
	return nil
}

// LegacyCredentialsPresent reports whether a legacy credentials.json file
// exists in the state directory (the pre-vault storage format).
func (c *CredentialStore) LegacyCredentialsPresent() bool {
	return c.stateStore.HasCredentials()
}

// MigrateLegacyCredentials migrates an existing credentials.json into the
// vault. The migration is safe and resumable:
//
//  1. The legacy file is parsed and validated (required fields present, App
//     identity consistent with state.json when state.json records one).
//  2. Every secret is written to the vault.
//  3. Every secret is read back and verified byte-for-byte (round trip).
//  4. The non-secret metadata is persisted in state.json.
//  5. ONLY THEN is the legacy credentials.json removed.
//
// Any failure before step 5 leaves the legacy file intact, so the migration
// can be retried. The function refuses to overwrite existing vault entries
// that differ from the legacy values (a previous partial migration or a
// conflicting installation): the caller must reconcile explicitly.
//
// It returns (false, nil) when no legacy file exists (nothing to migrate).
func (c *CredentialStore) MigrateLegacyCredentials() (bool, error) {
	legacyPath := filepath.Join(c.stateStore.Dir(), CredentialsFile)
	if _, err := os.Lstat(legacyPath); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("state: inspect legacy credentials file: %w", err)
	}

	// Step 1: load and validate the legacy file.
	legacy, err := c.stateStore.LoadCredentials()
	if err != nil {
		return false, fmt.Errorf("state: migrate: cannot read legacy credentials.json (file preserved): %w", err)
	}
	if legacy.GitHubAppID == 0 || legacy.PEM == "" {
		return false, fmt.Errorf("state: migrate: legacy credentials.json is missing required fields (App ID or PEM); file preserved for manual recovery")
	}
	// Validate App identity against state.json when state records one: a
	// mismatched file must never be migrated into this installation's vault
	// scope.
	if st, stErr := c.stateStore.Load(); stErr == nil && st.Resources.GitHubAppID != 0 {
		if st.Resources.GitHubAppID != legacy.GitHubAppID {
			return false, fmt.Errorf("state: migrate: legacy credentials.json App ID %d does not match the recorded App ID %d; refusing to migrate a mismatched identity (file preserved)", legacy.GitHubAppID, st.Resources.GitHubAppID)
		}
	}

	// Refuse to overwrite differing existing vault entries: they may belong
	// to a previous migration attempt or to a conflicting installation.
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
	st, err := c.stateStore.LoadOrNew()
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

	// Step 5: only now remove the legacy file. Ordinary deletion cannot
	// guarantee erasure of old filesystem backups or snapshots; this is
	// documented in docs/security.md.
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
	return meta, nil
}

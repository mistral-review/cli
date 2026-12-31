// Package vault defines the injectable credential-store interface used by the
// installer to persist GitHub App secrets (PEM private key, client secret,
// webhook secret) outside the non-sensitive state.json.
//
// Backends shipped in this build:
//
//   - KeyringStore: native OS vault via zalando/go-keyring (macOS Keychain,
//     Windows Credential Manager/DPAPI, Linux Secret Service). Preferred by
//     the "auto" backend selection when probeable.
//   - FileStore: explicit restricted-file fallback (0600/0700 or user-only
//     DACL), selected only when the user explicitly opts in on a headless
//     machine where no native vault is reachable. NEVER a silent downgrade.
//   - MockStore: in-memory, for tests only. Never used in production.
//
// All entries are scoped to a single installation through a random nonsecret
// installation identifier generated once and persisted in state.json, bound
// to the canonical state directory and exact GitHub App ID.
package vault

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors distinguishing backend failure modes. Callers must never
// treat these as equivalent: a locked vault needs a different recovery than
// a missing entry or a corrupted one.
var (
	// ErrNotFound reports that the requested entry does not exist.
	ErrNotFound = errors.New("vault: entry not found")
	// ErrLocked reports that the vault exists but is locked (e.g. the
	// keyring is locked until the user logs in).
	ErrLocked = errors.New("vault: backend is locked")
	// ErrUnavailable reports that no usable backend is reachable (e.g. no
	// Secret Service daemon on a headless Linux host).
	ErrUnavailable = errors.New("vault: backend unavailable")
	// ErrPermissionDenied reports that the OS refused access to the vault.
	ErrPermissionDenied = errors.New("vault: permission denied")
	// ErrCorrupted reports that an entry exists but its content cannot be
	// decoded or failed integrity verification.
	ErrCorrupted = errors.New("vault: entry corrupted")
	// ErrTooLarge reports that a value exceeds the backend's size limit
	// (e.g. Windows Credential Manager 2560-byte password limit, macOS
	// Keychain ~3000-byte combined limit). Distinct from permission denied:
	// the OS accepted the request but the value is too big.
	ErrTooLarge = errors.New("vault: value exceeds backend size limit")
)

// Store is the injectable credential-store interface. Implementations must
// never log, echo or persist secret values outside the backend itself.
type Store interface {
	// Get returns the secret stored under key. It returns ErrNotFound when
	// the key is absent, and the appropriate sentinel error when the backend
	// is locked, unavailable, denies permission or returns corrupted data.
	Get(key string) (string, error)
	// Set stores value under key, replacing any previous value. It returns
	// the appropriate sentinel error on backend failure. A successful Set
	// must be durable: a subsequent Get from a fresh process must return the
	// same value.
	Set(key, value string) error
	// Delete removes the entry under key. Deleting an absent key is not an
	// error. It returns the appropriate sentinel error on backend failure.
	Delete(key string) error
	// BackendName returns the stable identifier of this backend (e.g.
	// "mock", "file", "keychain", "wincred", "secret-service"). It is
	// persisted as non-sensitive metadata in state.json.
	BackendName() string
	// Available reports whether the backend is usable right now. A nil
	// return means reads and writes are expected to succeed; a non-nil
	// return describes why the backend cannot be used (wrapping one of the
	// sentinel errors above).
	Available() error
}

// GenerateInstallationID returns a cryptographically random nonsecret
// installation identifier (16 hex characters / 64 bits). It is generated
// once per installation and persisted in state.json; it is NOT derived from
// the state directory path, so moving or aliasing the directory does not
// change the identity. The caller is responsible for persisting it.
func GenerateInstallationID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("vault: generate installation ID: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// Key builds the installation-scoped vault key for one credential field.
// The format "mistral-review/<install-id>/<field>" guarantees that two
// installations never collide and that entries are trivially identifiable
// as belonging to this tool during manual vault inspection.
func Key(installationID, field string) string {
	return "mistral-review/" + installationID + "/" + field
}

// Credential field names used as the <field> component of vault keys.
// These are descriptive identifiers, not credential values.
const (
	FieldPEM           = "github-app-pem"
	FieldClientSecret  = "github-app-client-secret"  //nolint:gosec // G101: descriptive field name, not a credential
	FieldWebhookSecret = "github-app-webhook-secret" //nolint:gosec // G101: descriptive field name, not a credential
)

// Fields lists every credential field stored in the vault, in a stable order.
var Fields = []string{FieldPEM, FieldClientSecret, FieldWebhookSecret}

// ValidateField reports whether field is a known credential field name.
func ValidateField(field string) bool {
	for _, f := range Fields {
		if f == field {
			return true
		}
	}
	return false
}

// Namespaced wraps a Store and transparently prefixes every key with the
// installation scope, so callers work with bare field names while the
// backend only ever sees installation-scoped keys.
type Namespaced struct {
	inner          Store
	installationID string
}

// NewNamespaced returns a Namespaced store scoping all keys to
// installationID. An empty installationID is refused: unscoped keys could
// collide across installations.
func NewNamespaced(inner Store, installationID string) (*Namespaced, error) {
	if inner == nil {
		return nil, fmt.Errorf("vault: nil backend store")
	}
	if strings.TrimSpace(installationID) == "" {
		return nil, fmt.Errorf("vault: refusing an empty installation identifier; entries would not be scoped to one installation")
	}
	return &Namespaced{inner: inner, installationID: installationID}, nil
}

// InstallationID returns the installation scope of this store.
func (n *Namespaced) InstallationID() string { return n.installationID }

// Inner returns the wrapped backend store, for type assertions in callers
// that need backend-specific behavior (e.g. corruption checks).
func (n *Namespaced) Inner() Store { return n.inner }

// BackendName returns the wrapped backend's name.
func (n *Namespaced) BackendName() string { return n.inner.BackendName() }

// Available delegates to the wrapped backend.
func (n *Namespaced) Available() error { return n.inner.Available() }

// Get returns the secret for the given bare field name.
func (n *Namespaced) Get(field string) (string, error) {
	return n.inner.Get(Key(n.installationID, field))
}

// Set stores value under the given bare field name.
func (n *Namespaced) Set(field, value string) error {
	return n.inner.Set(Key(n.installationID, field), value)
}

// Delete removes the entry for the given bare field name.
func (n *Namespaced) Delete(field string) error {
	return n.inner.Delete(Key(n.installationID, field))
}

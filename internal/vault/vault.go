// Package vault defines the injectable credential-store interface used by the
// installer to persist GitHub App secrets (PEM private key, client secret,
// webhook secret) outside the non-sensitive state.json.
//
// The interface is deliberately small (Get/Set/Delete/Has) so that native OS
// backends (macOS Keychain, Windows Credential Manager, Linux Secret Service)
// can be plugged in without changing the callers. This run ships two
// backends:
//
//   - MockStore: in-memory, for tests only. Never used in production.
//   - FileStore: the explicit restricted-file fallback (0600/0700), selected
//     only when the user explicitly opts in on a headless machine where no
//     native vault is reachable. It is NEVER a silent downgrade: selecting it
//     requires an explicit choice, and a backend that previously succeeded
//     writing to a native vault is never silently replaced by FileStore.
//
// Native OS vault backends (go-keyring or equivalent) are designed-for but
// not implemented in this run: real macOS/Windows/Linux vault validation is
// not authorized in the current verification environment. See
// docs/security.md for the backend contract and docs/limits.md for the
// simulated-versus-live verification boundary.
//
// All entries are scoped to a single installation through a stable,
// nonsecret installation identifier derived from the canonical state
// directory, so two installations never overwrite each other's entries.
package vault

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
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
	// Has reports whether key exists. It returns false on any backend error
	// (the caller must use Get to distinguish the failure mode).
	Has(key string) bool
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

// InstallationID derives the stable, nonsecret installation identifier from
// the canonical state directory. The absolute, cleaned path is hashed with
// SHA-256 and truncated to 16 hex characters (64 bits): stable across runs
// on the same machine, unique across installations, and revealing nothing
// about the path itself.
//
// Symlinks are deliberately NOT resolved: EvalSymlinks returns different
// results depending on whether the target directory exists yet (the state
// directory may not exist on first run), which would produce a different
// installation ID between the setup run that creates the directory and every
// subsequent run. The absolute cleaned path is deterministic regardless of
// filesystem state. Two different path strings that point to the same
// directory through symlinks intentionally yield different installation IDs:
// they are treated as distinct installations, which is the safe direction.
func InstallationID(stateDir string) (string, error) {
	abs, err := filepath.Abs(stateDir)
	if err != nil {
		return "", fmt.Errorf("vault: resolve state directory %q: %w", stateDir, err)
	}
	abs = filepath.Clean(abs)
	sum := sha256.Sum256([]byte(abs))
	return hex.EncodeToString(sum[:8]), nil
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

// Has reports whether the given bare field name has an entry.
func (n *Namespaced) Has(field string) bool {
	return n.inner.Has(Key(n.installationID, field))
}

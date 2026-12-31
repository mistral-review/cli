package vault

import (
	"errors"
	"fmt"
	"strings"

	keyring "github.com/zalando/go-keyring"
)

// KeyringStore is the native OS credential vault backend, implemented over
// zalando/go-keyring. It uses:
//   - macOS Keychain (go-keyring invokes /usr/bin/security as a subprocess,
//     passing the secret via stdin — never as a command-line argument)
//   - Windows Credential Manager (via WinCred / DPAPI)
//   - Linux Secret Service (via D-Bus; GNOME Keyring, KWallet compatible)
//
// Entries are stored under the service name "mistral-review" with the
// installation-scoped key as the username, so entries are isolated per
// installation and identifiable during manual vault inspection.
//
// Size limits (from go-keyring documentation):
//   - macOS: service + username + password combined should not exceed ~3000 bytes
//   - Windows: service limited to 32KiB, password limited to 2560 bytes
//   - Linux: no theoretical limit, performance suffers above ~100KiB
//
// A 2048-bit RSA PEM (~1675 bytes) fits all backends. A 4096-bit RSA PEM
// (~3243 bytes) exceeds the Windows password limit and the macOS combined
// limit; Set returns ErrSetDataTooBig in that case, which this backend
// surfaces as a clear error with actionable guidance rather than silently
// truncating or splitting the value.
//
// Real vault round-trip validation on macOS, Windows and Linux has NOT been
// executed in this build's verification environment. The backend is
// implemented against the go-keyring API contract and tested with the
// library's own MockInit provider. See docs/limits.md.
type KeyringStore struct {
	service string
	// probeDone records whether an availability probe has already run.
	// The probe performs a real Set/Get/Delete cycle with a nonsecret
	// canary value to verify the backend is usable right now.
	probeDone bool
	probeErr  error
}

// KeyringServiceName is the go-keyring service name used for all entries.
const KeyringServiceName = "mistral-review"

// Keyring backend names per platform, used for state.json metadata.
const (
	KeyringBackendMacOS   = "keychain"
	KeyringBackendWindows = "wincred"
	KeyringBackendLinux   = "secret-service"
)

// NewKeyringStore returns a KeyringStore using the default service name.
func NewKeyringStore() *KeyringStore {
	return &KeyringStore{service: KeyringServiceName}
}

// BackendName returns the platform-appropriate native backend name.
func (k *KeyringStore) BackendName() string {
	return nativeBackendName()
}

// Available probes the native vault with a real Set/Get/Delete canary cycle.
// A nil return means the vault is usable right now. A non-nil return wraps
// the appropriate sentinel error (ErrLocked, ErrUnavailable,
// ErrPermissionDenied) with actionable context.
//
// The probe uses a nonsecret canary value and cleans up after itself. It
// never stores or retrieves real credential material.
func (k *KeyringStore) Available() error {
	if k.probeDone {
		return k.probeErr
	}
	k.probeDone = true
	k.probeErr = k.probe()
	return k.probeErr
}

// probe performs a real Set/Get/Delete cycle with a canary value to verify
// the native vault is reachable and usable. The canary uses a unique random
// key per probe — it never overwrites an existing user entry and cleans up
// only its own canary. The canary value is nonsecret.
func (k *KeyringStore) probe() error {
	// Generate a unique random canary key so the probe never collides with
	// or overwrites a real user entry.
	canaryID, err := GenerateInstallationID()
	if err != nil {
		return fmt.Errorf("%w: probe: generate canary ID: %s", ErrUnavailable, err) //nolint:errorlint // sentinel wrapped; original error as context
	}
	canaryKey := "mistral-review/__probe__" + canaryID
	const canaryValue = "mistral-review-availability-probe-nonsecret"

	if err := keyring.Set(k.service, canaryKey, canaryValue); err != nil {
		return classifyKeyringError(err, "probe set")
	}
	got, err := keyring.Get(k.service, canaryKey)
	if err != nil {
		_ = keyring.Delete(k.service, canaryKey)
		return classifyKeyringError(err, "probe get")
	}
	if got != canaryValue {
		_ = keyring.Delete(k.service, canaryKey)
		return fmt.Errorf("%w: probe round-trip mismatch on native vault", ErrCorrupted)
	}
	// Clean up ONLY our own canary — never touch other entries.
	if err := keyring.Delete(k.service, canaryKey); err != nil {
		return classifyKeyringError(err, "probe delete")
	}
	return nil
}

// Get returns the secret stored under key.
func (k *KeyringStore) Get(key string) (string, error) {
	v, err := keyring.Get(k.service, key)
	if err != nil {
		return "", classifyKeyringError(err, "get")
	}
	return v, nil
}

// Set stores value under key. Size limit errors (ErrSetDataTooBig) are
// surfaced with actionable guidance — values are never silently truncated
// or split across entries.
func (k *KeyringStore) Set(key, value string) error {
	if err := keyring.Set(k.service, key, value); err != nil {
		if errors.Is(err, keyring.ErrSetDataTooBig) {
			return fmt.Errorf("%w: credential value of %d bytes exceeds the native vault size limit on this platform (Windows: 2560-byte password limit; macOS: ~3000 bytes combined). Use --credentials-backend file for large credentials, or use a smaller key. The value was NOT truncated or split", ErrTooLarge, len(value))
		}
		return classifyKeyringError(err, "set")
	}
	return nil
}

// Delete removes the entry under key. Deleting an absent key is not an error.
func (k *KeyringStore) Delete(key string) error {
	err := keyring.Delete(k.service, key)
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return classifyKeyringError(err, "delete")
	}
	return nil
}

// classifyKeyringError maps go-keyring errors to vault sentinel errors.
// Matching is done against the lowercased message with lowercased patterns
// to avoid case-sensitivity bugs. Actual error forms per platform:
//   - macOS: "exit status 36" (interaction not allowed / keychain locked),
//     "exit status 51" (auth failed), "User interaction is required"
//   - Windows: "Access is denied." (note: "is" between access and denied)
//   - Linux: "failed to unlock correct collection" (prompt dismissed),
//     "org.freedesktop.DBus.Error..." (no session bus), "Cannot autolaunch D-Bus"
func classifyKeyringError(err error, op string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("%w: %s", ErrNotFound, op)
	}
	if errors.Is(err, keyring.ErrSetDataTooBig) {
		return fmt.Errorf("%w: %s: value exceeds native vault size limit", ErrTooLarge, op)
	}
	msg := strings.ToLower(err.Error())
	switch {
	// Locked: keychain/collection is locked or user interaction was
	// dismissed. macOS exit status 36 = errSecInteractionNotAllowed.
	case strings.Contains(msg, "locked"),
		strings.Contains(msg, "user interaction is required"),
		strings.Contains(msg, "could not unlock"),
		strings.Contains(msg, "failed to unlock"),
		strings.Contains(msg, "exit status 36"),
		strings.Contains(msg, "interaction not allowed"),
		strings.Contains(msg, "prompt dismissed"):
		return fmt.Errorf("%w: %s: %s (unlock the keyring and retry)", ErrLocked, op, err) //nolint:errorlint // sentinel wrapped with %w; original error included as context
	// Permission denied: OS refused access. macOS exit status 51 =
	// errSecAuthFailed. Windows: "Access is denied." (with "is").
	case strings.Contains(msg, "permission"),
		strings.Contains(msg, "access is denied"),
		strings.Contains(msg, "access denied"),
		strings.Contains(msg, "authorization"),
		strings.Contains(msg, "exit status 51"),
		strings.Contains(msg, "auth failed"):
		return fmt.Errorf("%w: %s: %s", ErrPermissionDenied, op, err) //nolint:errorlint // sentinel wrapped with %w; original error included as context
	// Unavailable: no backend reachable. All patterns are lowercased to
	// match against the lowercased message.
	case strings.Contains(msg, "no such host"),
		strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "org.freedesktop.dbus"),
		strings.Contains(msg, "secret service"),
		strings.Contains(msg, "cannot autolaunch"),
		strings.Contains(msg, "dbus"),
		strings.Contains(msg, "no session bus"):
		return fmt.Errorf("%w: %s: %s (no accessible Secret Service daemon; on headless Linux use --credentials-backend file explicitly, or start gnome-keyring-daemon)", ErrUnavailable, op, err) //nolint:errorlint // sentinel wrapped with %w; original error included as context
	default:
		return fmt.Errorf("%w: %s: %s", ErrUnavailable, op, err) //nolint:errorlint // sentinel wrapped with %w; original error included as context
	}
}

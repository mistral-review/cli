package vault

import (
	"errors"
	"strings"
	"testing"

	keyring "github.com/zalando/go-keyring"
)

func TestClassifyKeyringError(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		want    error
		wantNot error
	}{
		{"nil", nil, nil, nil},
		{"not found", keyring.ErrNotFound, ErrNotFound, nil},
		{"size limit", keyring.ErrSetDataTooBig, ErrTooLarge, ErrPermissionDenied},
		// macOS forms
		{"macOS interaction not allowed (exit 36)", errors.New("exit status 36"), ErrLocked, ErrUnavailable},
		{"macOS auth failed (exit 51)", errors.New("exit status 51"), ErrPermissionDenied, ErrUnavailable},
		{"macOS user interaction required", errors.New("User interaction is required"), ErrLocked, ErrUnavailable},
		// Windows forms
		{"Windows access is denied", errors.New("Access is denied."), ErrPermissionDenied, ErrUnavailable},
		// Linux forms
		{"Linux failed to unlock collection", errors.New("failed to unlock correct collection: prompt dismissed"), ErrLocked, ErrUnavailable},
		{"Linux D-Bus error (mixed case)", errors.New("org.freedesktop.DBus.Error.ServiceUnknown: no session bus"), ErrUnavailable, ErrLocked},
		{"Linux cannot autolaunch", errors.New("Cannot autolaunch D-Bus without X11 $DISPLAY"), ErrUnavailable, ErrLocked},
		{"Linux connection refused", errors.New("connection refused"), ErrUnavailable, nil},
		// Generic
		{"generic locked", errors.New("keyring is locked"), ErrLocked, nil},
		{"generic permission", errors.New("permission denied"), ErrPermissionDenied, nil},
		{"unknown error", errors.New("something unexpected happened"), ErrUnavailable, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyKeyringError(tt.err, "test")
			if tt.want == nil {
				if got != nil {
					t.Errorf("classifyKeyringError(%v) = %v, want nil", tt.err, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("classifyKeyringError(%v) = nil, want %v", tt.err, tt.want)
			}
			if !errors.Is(got, tt.want) {
				t.Errorf("classifyKeyringError(%v) = %v, want errors.Is(_, %v)", tt.err, got, tt.want)
			}
			if tt.wantNot != nil && errors.Is(got, tt.wantNot) {
				t.Errorf("classifyKeyringError(%v) = %v, must NOT match %v", tt.err, got, tt.wantNot)
			}
		})
	}
}

func TestKeyringStoreWithMockInit(t *testing.T) {
	// Use go-keyring's in-memory mock provider — no real OS vault access.
	keyring.MockInit()
	defer keyring.MockInit() // reset for other tests

	ks := NewKeyringStore()

	// Round trip through the mock provider.
	if err := ks.Set("test-key", "test-value"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := ks.Get("test-key")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got != "test-value" {
		t.Errorf("Get = %q, want %q", got, "test-value")
	}
	if err := ks.Delete("test-key"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := ks.Get("test-key"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get after Delete should wrap ErrNotFound, got %v", err)
	}
}

func TestKeyringStoreAvailableWithMockInit(t *testing.T) {
	keyring.MockInit()
	ks := NewKeyringStore()
	// The canary probe should succeed with the mock provider.
	if err := ks.Available(); err != nil {
		t.Errorf("Available with MockInit should succeed: %v", err)
	}
	// Verify the canary was cleaned up — a second probe should also succeed.
	ks2 := NewKeyringStore()
	if err := ks2.Available(); err != nil {
		t.Errorf("second Available should also succeed (canary cleaned up): %v", err)
	}
}

func TestKeyringStoreAvailableWithMockError(t *testing.T) {
	keyring.MockInitWithError(errors.New("exit status 36"))
	ks := NewKeyringStore()
	err := ks.Available()
	if err == nil {
		t.Fatal("Available with MockInitWithError should fail")
	}
	if !errors.Is(err, ErrLocked) {
		t.Errorf("Available should wrap ErrLocked for exit status 36, got %v", err)
	}
	keyring.MockInit() // reset
}

func TestKeyringStoreSetOversizeReturnsTooLarge(t *testing.T) {
	// MockInitWithError with ErrSetDataTooBig simulates the native vault
	// rejecting an oversized value.
	keyring.MockInitWithError(keyring.ErrSetDataTooBig)
	defer keyring.MockInit()

	ks := NewKeyringStore()
	err := ks.Set("test-key", "oversized-value")
	if err == nil {
		t.Fatal("expected Set to fail with oversized value")
	}
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("expected ErrTooLarge, got: %v", err)
	}
	if errors.Is(err, ErrPermissionDenied) {
		t.Error("oversize must NOT be classified as permission denied")
	}
	// The error must mention the size limit and the file alternative.
	errMsg := err.Error()
	if !strings.Contains(errMsg, "2560") && !strings.Contains(errMsg, "size limit") {
		t.Errorf("error should mention size limit, got: %s", errMsg)
	}
}

func TestKeyringStoreSetLockedError(t *testing.T) {
	keyring.MockInitWithError(errors.New("exit status 36"))
	defer keyring.MockInit()

	ks := NewKeyringStore()
	err := ks.Set("test-key", "test-value")
	if err == nil {
		t.Fatal("expected Set to fail when keychain is locked")
	}
	if !errors.Is(err, ErrLocked) {
		t.Errorf("expected ErrLocked for exit status 36, got: %v", err)
	}
}

func TestKeyringStoreSetPermissionDenied(t *testing.T) {
	keyring.MockInitWithError(errors.New("Access is denied."))
	defer keyring.MockInit()

	ks := NewKeyringStore()
	err := ks.Set("test-key", "test-value")
	if err == nil {
		t.Fatal("expected Set to fail with access denied")
	}
	if !errors.Is(err, ErrPermissionDenied) {
		t.Errorf("expected ErrPermissionDenied for 'Access is denied.', got: %v", err)
	}
}

func TestKeyringStoreSetUnavailable(t *testing.T) {
	keyring.MockInitWithError(errors.New("org.freedesktop.DBus.Error.ServiceUnknown: no session bus"))
	defer keyring.MockInit()

	ks := NewKeyringStore()
	err := ks.Set("test-key", "test-value")
	if err == nil {
		t.Fatal("expected Set to fail when D-Bus is unavailable")
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("expected ErrUnavailable for D-Bus error, got: %v", err)
	}
}

func TestKeyringStoreDeleteNotFoundIsNil(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockInit()

	ks := NewKeyringStore()
	// Deleting a non-existent key must not be an error.
	if err := ks.Delete("nonexistent-key"); err != nil {
		t.Errorf("Delete of absent key should return nil, got: %v", err)
	}
}

func TestKeyringStoreDeleteLockedError(t *testing.T) {
	keyring.MockInitWithError(errors.New("exit status 36"))
	defer keyring.MockInit()

	ks := NewKeyringStore()
	err := ks.Delete("test-key")
	if err == nil {
		t.Fatal("expected Delete to fail when keychain is locked")
	}
	if !errors.Is(err, ErrLocked) {
		t.Errorf("expected ErrLocked, got: %v", err)
	}
}

package vault

import (
	"fmt"
	"sync"
)

// MockStore is an in-memory Store implementation for tests. It supports
// failure injection on every operation so tests can exercise locked,
// unavailable, permission-denied and corrupted backend paths without a real
// OS vault. It must never be used in production code paths.
type MockStore struct {
	mu      sync.Mutex
	entries map[string]string
	name    string

	// Failure injection: when non-nil, the corresponding operation returns
	// the error instead of performing its normal function.
	GetErr       error
	SetErr       error
	DeleteErr    error
	AvailableErr error

	// SetHook, when non-nil, runs after a successful Set. Tests use it to
	// simulate a crash between the vault write and the metadata persist.
	SetHook func(key, value string)
	// DeleteHook, when non-nil, runs after a successful Delete.
	DeleteHook func(key string)
	// GetHook, when non-nil, runs before a Get. Tests use it to simulate
	// a backend that fails on read-back after a successful write.
	GetHook func(key string) error
}

// NewMockStore returns an empty MockStore with backend name "mock".
func NewMockStore() *MockStore {
	return &MockStore{entries: map[string]string{}, name: "mock"}
}

// NewMockStoreNamed returns an empty MockStore with a custom backend name,
// for tests that simulate a specific native backend (e.g. "keychain").
func NewMockStoreNamed(name string) *MockStore {
	return &MockStore{entries: map[string]string{}, name: name}
}

// BackendName returns the mock backend name.
func (m *MockStore) BackendName() string { return m.name }

// Available returns the injected availability error, or nil.
func (m *MockStore) Available() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.AvailableErr
}

// Get returns the stored value or the injected/lookup error.
func (m *MockStore) Get(key string) (string, error) {
	m.mu.Lock()
	if m.GetHook != nil {
		hook := m.GetHook
		m.mu.Unlock()
		if err := hook(key); err != nil {
			return "", err
		}
		m.mu.Lock()
	}
	if m.GetErr != nil {
		err := m.GetErr
		m.mu.Unlock()
		return "", err
	}
	v, ok := m.entries[key]
	m.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return v, nil
}

// Set stores the value or returns the injected error.
func (m *MockStore) Set(key, value string) error {
	m.mu.Lock()
	if m.SetErr != nil {
		err := m.SetErr
		m.mu.Unlock()
		return err
	}
	m.entries[key] = value
	hook := m.SetHook
	m.mu.Unlock()
	if hook != nil {
		hook(key, value)
	}
	return nil
}

// Delete removes the key or returns the injected error.
func (m *MockStore) Delete(key string) error {
	m.mu.Lock()
	if m.DeleteErr != nil {
		err := m.DeleteErr
		m.mu.Unlock()
		return err
	}
	delete(m.entries, key)
	hook := m.DeleteHook
	m.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	return nil
}

// Entries returns a copy of all stored entries, for test assertions. Keys
// are the full installation-scoped keys.
func (m *MockStore) Entries() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.entries))
	for k, v := range m.entries {
		out[k] = v
	}
	return out
}

// Count returns the number of stored entries.
func (m *MockStore) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

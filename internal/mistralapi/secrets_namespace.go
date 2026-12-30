package mistralapi

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const (
	// WorkspaceSecretNamespaceConfigKey is the non-sensitive State.Config key
	// used by the provisioning package to persist the per-install namespace.
	// It is exported so read-only doctor and uninstall integrations can use the
	// same decoding and validation without duplicating the storage contract.
	WorkspaceSecretNamespaceConfigKey = "workspaceSecretNamespace"
	// WorkspaceSecretNamespaceBytes is the amount of cryptographic randomness
	// in a new namespace (128 bits, encoded as 32 lowercase hex characters).
	WorkspaceSecretNamespaceBytes = 16

	workspaceSecretNamePrefix = "mistral-review-"
)

var (
	workspaceSecretNamespacePattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	workspaceSecretEnvVarPattern    = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
)

// NewWorkspaceSecretNamespace returns an unpredictable per-install namespace.
// The caller must persist it before using it for any remote write.
func NewWorkspaceSecretNamespace() (string, error) {
	buf := make([]byte, WorkspaceSecretNamespaceBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("mistral: generate workspace secret namespace: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// ValidateWorkspaceSecretNamespace fails closed on malformed or corrupted
// persisted namespaces. Namespace tokens are deliberately not secret values.
func ValidateWorkspaceSecretNamespace(namespace string) error {
	if !workspaceSecretNamespacePattern.MatchString(namespace) {
		return fmt.Errorf("mistral: invalid workspace secret namespace: expected exactly 32 lowercase hexadecimal characters")
	}
	return nil
}

// WorkspaceSecretNamespaceFromConfig reads and validates the persisted
// per-install namespace. An absent key returns "" with no error; a present but
// malformed value is corruption and must never be treated as absent.
func WorkspaceSecretNamespaceFromConfig(config map[string]any) (string, error) {
	raw, ok := config[WorkspaceSecretNamespaceConfigKey]
	if !ok || raw == nil {
		return "", nil
	}
	var namespace string
	if value, ok := raw.(string); ok {
		namespace = value
	} else {
		data, err := json.Marshal(raw)
		if err != nil {
			return "", fmt.Errorf("mistral: corrupted %s metadata: cannot decode namespace", WorkspaceSecretNamespaceConfigKey)
		}
		if err := json.Unmarshal(data, &namespace); err != nil {
			return "", fmt.Errorf("mistral: corrupted %s metadata: namespace is not a string", WorkspaceSecretNamespaceConfigKey)
		}
	}
	if err := ValidateWorkspaceSecretNamespace(namespace); err != nil {
		return "", fmt.Errorf("mistral: corrupted %s metadata: %w", WorkspaceSecretNamespaceConfigKey, err)
	}
	return namespace, nil
}

// WorkspaceSecretNamePrefix returns the exact prefix used by one installation.
// Doctor, uninstall and other integrations must use this instead of the legacy
// global mistral-review- prefix when interpreting namespaced resources.
func WorkspaceSecretNamePrefix(namespace string) (string, error) {
	if err := ValidateWorkspaceSecretNamespace(namespace); err != nil {
		return "", err
	}
	return workspaceSecretNamePrefix + namespace + "-", nil
}

// WorkspaceSecretName derives one workspace secret name from the persisted
// per-install namespace and a worker environment variable. It does not use
// config.SecretName: that legacy helper has a global fixed prefix and is only
// suitable for detecting legacy resources during reconciliation.
func WorkspaceSecretName(namespace, envVar string) (string, error) {
	prefix, err := WorkspaceSecretNamePrefix(namespace)
	if err != nil {
		return "", err
	}
	if !workspaceSecretEnvVarPattern.MatchString(envVar) {
		return "", fmt.Errorf("mistral: invalid worker environment variable name %q for a workspace secret", envVar)
	}
	suffix := strings.ToLower(strings.ReplaceAll(envVar, "_", "-"))
	name := prefix + suffix
	if err := ValidateWorkspaceSecretName(name); err != nil {
		return "", fmt.Errorf("mistral: derived workspace secret name for env %s is invalid: %w", envVar, err)
	}
	return name, nil
}

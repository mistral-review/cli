package provision

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/mistralapi"
)

// WorkspaceSecretIntentStatus is the persisted state of a remote mutation.
// Only a successful operation record establishes ownership; an intent never
// does, including after a user reconciles it.
type WorkspaceSecretIntentStatus string

const (
	// SecretIntentInProgress means the intent was persisted before the request
	// and no definitive outcome has been recorded.
	SecretIntentInProgress WorkspaceSecretIntentStatus = "in_progress"
	// SecretIntentRejected means the API definitely rejected the request. It
	// does not establish ownership and a later attempt still needs its normal
	// confirmation gate.
	SecretIntentRejected WorkspaceSecretIntentStatus = "rejected"
	// SecretIntentUncertain means the request may have applied. Retrying or
	// marking the resource owned requires explicit reconciliation.
	SecretIntentUncertain WorkspaceSecretIntentStatus = "uncertain"
)

const (
	secretWriteIntentsConfigKey  = "workspaceSecretWriteIntents"
	secretBindingIntentConfigKey = "workspaceSecretBindingIntent"

	// Exported aliases let read-only integrations identify the storage keys
	// without duplicating strings. ReadWorkspaceSecretMetadata is preferred.
	WorkspaceSecretWriteIntentsConfigKey  = secretWriteIntentsConfigKey
	WorkspaceSecretBindingIntentConfigKey = secretBindingIntentConfigKey
)

// WorkspaceSecretWriteIntent is the non-sensitive intent persisted before one
// workspace-secret PUT. ValueSHA256 identifies the desired value without
// persisting it. An intent is not proof that the remote write happened.
type WorkspaceSecretWriteIntent struct {
	EnvVar      string                      `json:"envVar"`
	SecretName  string                      `json:"secretName"`
	Namespace   string                      `json:"namespace"`
	Kind        SecretOperationKind         `json:"kind"`
	WorkspaceID string                      `json:"workspaceId"`
	ValueSHA256 string                      `json:"valueSha256"`
	Status      WorkspaceSecretIntentStatus `json:"status"`
	At          time.Time                   `json:"at"`
	Attempt     int                         `json:"attempt"`
	Note        string                      `json:"note,omitempty"`
}

// WorkspaceSecretBindingIntent is persisted before a replacing deployment
// PATCH. DeploymentID binds the intent to the verified stable target.
// MergedSHA256 fingerprints the complete expected post-PATCH list,
// including unrelated bindings and unknown fields, so a later read-back can be
// compared without storing any secret value.
type WorkspaceSecretBindingIntent struct {
	Deployment     string                      `json:"deployment"`
	DeploymentID   string                      `json:"deploymentId,omitempty"`
	WorkspaceID    string                      `json:"workspaceId"`
	Namespace      string                      `json:"namespace"`
	BindingsSHA256 string                      `json:"bindingsSha256"`
	MergedSHA256   string                      `json:"mergedSha256"`
	EnvVars        []string                    `json:"envVars"`
	Status         WorkspaceSecretIntentStatus `json:"status"`
	At             time.Time                   `json:"at"`
	Attempt        int                         `json:"attempt"`
	Note           string                      `json:"note,omitempty"`
}

func decodeSecretConfig(values map[string]any, key string, out any) error {
	raw, ok := values[key]
	if !ok || raw == nil {
		return nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("secrets: cannot read %s metadata: %w", key, err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("secrets: the %s metadata is corrupted (%v); refusing to provision or claim ownership — reconcile the state file explicitly", key, err)
	}
	return nil
}

func decodeSecretWriteIntents(values map[string]any) (map[string]WorkspaceSecretWriteIntent, error) {
	intents := map[string]WorkspaceSecretWriteIntent{}
	if err := decodeSecretConfig(values, secretWriteIntentsConfigKey, &intents); err != nil {
		return nil, err
	}
	return intents, nil
}

func decodeSecretBindingIntent(values map[string]any) (*WorkspaceSecretBindingIntent, error) {
	raw, ok := values[secretBindingIntentConfigKey]
	if !ok || raw == nil {
		return nil, nil
	}
	var intent WorkspaceSecretBindingIntent
	if err := decodeSecretConfig(values, secretBindingIntentConfigKey, &intent); err != nil {
		return nil, err
	}
	return &intent, nil
}

func (e *Engine) loadSecretWriteIntents() (map[string]WorkspaceSecretWriteIntent, error) {
	return decodeSecretWriteIntents(e.st.Config)
}

func (e *Engine) loadSecretBindingIntent() (*WorkspaceSecretBindingIntent, error) {
	return decodeSecretBindingIntent(e.st.Config)
}

// saveSecretWriteIntent persists intent before its request. The in-memory
// config is rolled back if the atomic state save fails, so a same-process
// retry cannot mistake an unpersisted intent for a recorded one.
func (e *Engine) saveSecretWriteIntent(intent WorkspaceSecretWriteIntent) error {
	intents, err := e.loadSecretWriteIntents()
	if err != nil {
		return err
	}
	intents[intent.SecretName] = intent
	return e.saveConfigChanges(map[string]any{secretWriteIntentsConfigKey: intents})
}

func (e *Engine) saveSecretBindingIntent(intent WorkspaceSecretBindingIntent) error {
	return e.saveConfigChanges(map[string]any{secretBindingIntentConfigKey: intent})
}

// validateTargetBindings refuses duplicate env vars, reference collisions and
// silent adoption. Existing exact required bindings are accepted only when a
// validated operation/binding record or intent already associates them with
// this installation; unrelated bindings are left untouched by the merge.
func validateTargetBindings(existing []json.RawMessage, required []config.Binding, allowExistingRequired bool) error {
	requiredByEnv := make(map[string]config.Binding, len(required))
	for _, binding := range required {
		if _, duplicate := requiredByEnv[binding.EnvVar]; duplicate {
			return fmt.Errorf("secrets: required env var %s is duplicated; refusing ambiguous bindings", binding.EnvVar)
		}
		requiredByEnv[binding.EnvVar] = binding
	}
	seen := make(map[string]struct{}, len(existing))
	for _, raw := range existing {
		var binding mistralapi.SecretBinding
		if err := json.Unmarshal(raw, &binding); err != nil || binding.EnvVarName == "" || binding.Reference == "" {
			return fmt.Errorf("secrets: the target deployment contains a malformed binding; refusing to replace the list")
		}
		if _, duplicate := seen[binding.EnvVarName]; duplicate {
			return fmt.Errorf("secrets: the target deployment contains duplicate bindings for env %s; refusing to drop one silently", binding.EnvVarName)
		}
		seen[binding.EnvVarName] = struct{}{}
		desired, ownedEnv := requiredByEnv[binding.EnvVarName]
		if !ownedEnv {
			continue
		}
		if binding.Reference != desired.Reference() {
			legacyReference := "secret:workspace:" + config.SecretName(desired.EnvVar)
			if binding.Reference == legacyReference {
				return fmt.Errorf("secrets: legacy binding for env %s points to %q; refusing to overwrite or adopt it automatically. Reconcile the fixed-prefix secret and binding in Studio before rerunning", desired.EnvVar, binding.Reference)
			}
			return fmt.Errorf("secrets: binding collision for env %s: target references %q but this install requires %q; refusing to overwrite another binding", desired.EnvVar, binding.Reference, desired.Reference())
		}
		if !allowExistingRequired {
			return fmt.Errorf("secrets: env %s already references %q but this install has no ownership record; refusing silent adoption. Reconcile the existing binding in Studio before rerunning", desired.EnvVar, binding.Reference)
		}
	}
	return nil
}

// requiredBindingsPresent reports whether every required env var currently
// has its exact desired reference. It is used to detect drift behind an old
// verified record; missing required bindings must be repaired, not skipped.
func requiredBindingsPresent(existing []json.RawMessage, required []config.Binding) (bool, error) {
	current := make(map[string]string, len(existing))
	for _, raw := range existing {
		var binding mistralapi.SecretBinding
		if err := json.Unmarshal(raw, &binding); err != nil || binding.EnvVarName == "" || binding.Reference == "" {
			return false, fmt.Errorf("secrets: the target deployment contains a malformed binding")
		}
		if _, duplicate := current[binding.EnvVarName]; duplicate {
			return false, fmt.Errorf("secrets: the target deployment contains duplicate bindings for env %s", binding.EnvVarName)
		}
		current[binding.EnvVarName] = binding.Reference
	}
	for _, binding := range required {
		if current[binding.EnvVar] != binding.Reference() {
			return false, nil
		}
	}
	return true, nil
}

// bindingsSnapshotFingerprint canonicalizes a complete binding list by env
// var, ignoring object key order, whitespace and list order while preserving
// every unknown field and JSON number. Duplicate or malformed entries fail.
func bindingsSnapshotFingerprint(bindings []json.RawMessage) (string, error) {
	canonical := make([]string, 0, len(bindings))
	seen := map[string]struct{}{}
	for _, raw := range bindings {
		var binding mistralapi.SecretBinding
		if err := json.Unmarshal(raw, &binding); err != nil || binding.EnvVarName == "" || binding.Reference == "" {
			return "", fmt.Errorf("malformed binding entry")
		}
		if _, duplicate := seen[binding.EnvVarName]; duplicate {
			return "", fmt.Errorf("duplicate binding for env %s", binding.EnvVarName)
		}
		seen[binding.EnvVarName] = struct{}{}
		data, err := canonicalJSON(raw)
		if err != nil {
			return "", fmt.Errorf("binding for env %s is malformed: %w", binding.EnvVarName, err)
		}
		canonical = append(canonical, string(data))
	}
	sort.Strings(canonical)
	sum := sha256.Sum256([]byte(strings.Join(canonical, "\n")))
	return hex.EncodeToString(sum[:]), nil
}

func canonicalJSON(raw json.RawMessage) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("multiple JSON values")
		}
		return nil, err
	}
	return json.Marshal(value)
}

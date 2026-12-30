// Automatic workspace secret provisioning (issue #12).
//
// This file is self-contained on purpose: provision.go and state.go are owned
// by another workstream, so typed metadata persists through the non-sensitive
// State.Config map. ReadWorkspaceSecretMetadata is the exported read-only seam
// for doctor, uninstall and other integrations.
//
// Safety model (details: docs/workspace-secrets.md):
//   - Every installation generates and persists an unpredictable namespace
//     before any PUT. Names and bindings derive from that namespace, never
//     from config.SecretName's global fixed prefix.
//   - Legacy fixed-prefix metadata/bindings and reference collisions fail
//     closed. Existing resources are never silently overwritten or adopted.
//   - Every PUT and replacing PATCH has a persisted intent before the request.
//     Successful operations are recorded separately. Timeouts, interruptions,
//     5xx responses and unreadable verification require explicit reconciliation
//     before retry and never mark a resource owned or verified by themselves.
//   - The target deployment name and binding list are checked before mutation.
//     Read-merge-write preserves unrelated bindings and unknown fields.
//   - No value ever appears in errors, logs, UI messages or persisted metadata.
package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/mistralapi"
)

// SecretOperationKind classifies one recorded operation on one workspace
// secret. Only successful operations use these kinds; intents are separate.
type SecretOperationKind string

const (
	SecretOpCreated SecretOperationKind = "created"
	SecretOpUpdated SecretOperationKind = "updated"
)

// WorkspaceSecretOperation is the typed metadata persisted after a successful
// workspace-secret write. It contains no secret value. Namespace must match
// the persisted per-install namespace; legacy records without it are never
// adopted automatically.
type WorkspaceSecretOperation struct {
	EnvVar      string              `json:"envVar"`
	SecretName  string              `json:"secretName"`
	Namespace   string              `json:"namespace,omitempty"`
	Kind        SecretOperationKind `json:"kind"`
	WorkspaceID string              `json:"workspaceId"`
	ValueSHA256 string              `json:"valueSha256"`
	At          time.Time           `json:"at"`
	Attempt     int                 `json:"attempt"`
	Note        string              `json:"note,omitempty"`
}

// WorkspaceSecretBindingRecord records a verified spec.secrets application.
// DeploymentID binds that verification to the stable target, not just its
// mutable name. MergedSHA256 fingerprints the complete verified list, including unrelated
// bindings. Unverified or unreadable outcomes are never saved as records.
// Manual marks a record for required references verified after a user-managed
// Studio binding. It is verification evidence only, never an ownership claim
// or authorization for a replacing PATCH.
type WorkspaceSecretBindingRecord struct {
	Deployment     string    `json:"deployment"`
	DeploymentID   string    `json:"deploymentId,omitempty"`
	WorkspaceID    string    `json:"workspaceId"`
	Namespace      string    `json:"namespace,omitempty"`
	BindingsSHA256 string    `json:"bindingsSha256"`
	MergedSHA256   string    `json:"mergedSha256,omitempty"`
	EnvVars        []string  `json:"envVars"`
	At             time.Time `json:"at"`
	Verified       bool      `json:"verified"`
	Manual         bool      `json:"manual,omitempty"`
	Note           string    `json:"note,omitempty"`
}

// WorkspaceSecretMetadata is the exported, read-only view used by doctor,
// uninstall and integration workstreams. Operations are successful writes;
// intents are ambiguous or rejected attempts and must never be treated as
// ownership. Legacy records can have an empty Namespace and require manual
// reconciliation.
type WorkspaceSecretMetadata struct {
	Namespace     string                                `json:"namespace"`
	Operations    map[string]WorkspaceSecretOperation   `json:"operations"`
	WriteIntents  map[string]WorkspaceSecretWriteIntent `json:"writeIntents"`
	Binding       *WorkspaceSecretBindingRecord         `json:"binding,omitempty"`
	BindingIntent *WorkspaceSecretBindingIntent         `json:"bindingIntent,omitempty"`
}

const (
	secretOpsConfigKey     = "workspaceSecretOperations"
	secretBindingConfigKey = "workspaceSecretBinding"

	WorkspaceSecretOperationsConfigKey = secretOpsConfigKey
	WorkspaceSecretBindingConfigKey    = secretBindingConfigKey
)

// ReadWorkspaceSecretMetadata decodes the State.Config seam without modifying
// it. Malformed JSON fails closed. Namespace validation is performed by
// mistralapi.WorkspaceSecretNamespaceFromConfig; legacy operation records are
// returned for reconciliation rather than silently discarded.
func ReadWorkspaceSecretMetadata(values map[string]any) (WorkspaceSecretMetadata, error) {
	metadata := WorkspaceSecretMetadata{
		Operations:   map[string]WorkspaceSecretOperation{},
		WriteIntents: map[string]WorkspaceSecretWriteIntent{},
	}
	var err error
	metadata.Namespace, err = mistralapi.WorkspaceSecretNamespaceFromConfig(values)
	if err != nil {
		return metadata, err
	}
	metadata.Operations, err = decodeSecretOperations(values)
	if err != nil {
		return metadata, err
	}
	metadata.WriteIntents, err = decodeSecretWriteIntents(values)
	if err != nil {
		return metadata, err
	}
	metadata.Binding, err = decodeSecretBindingRecord(values)
	if err != nil {
		return metadata, err
	}
	metadata.BindingIntent, err = decodeSecretBindingIntent(values)
	if err != nil {
		return metadata, err
	}
	return metadata, nil
}

func decodeSecretOperations(values map[string]any) (map[string]WorkspaceSecretOperation, error) {
	ops := map[string]WorkspaceSecretOperation{}
	if err := decodeSecretConfig(values, secretOpsConfigKey, &ops); err != nil {
		return nil, err
	}
	return ops, nil
}

func decodeSecretBindingRecord(values map[string]any) (*WorkspaceSecretBindingRecord, error) {
	raw, ok := values[secretBindingConfigKey]
	if !ok || raw == nil {
		return nil, nil
	}
	var record WorkspaceSecretBindingRecord
	if err := decodeSecretConfig(values, secretBindingConfigKey, &record); err != nil {
		return nil, err
	}
	return &record, nil
}

func (e *Engine) loadSecretOperations() (map[string]WorkspaceSecretOperation, error) {
	return decodeSecretOperations(e.st.Config)
}

func (e *Engine) loadSecretBindingRecord() (*WorkspaceSecretBindingRecord, error) {
	return decodeSecretBindingRecord(e.st.Config)
}

// saveConfigChanges applies a small State.Config transaction and restores the
// exact in-memory values if persistence fails. This prevents same-process
// retries from treating unpersisted ownership or intent changes as real.
func (e *Engine) saveConfigChanges(set map[string]any, deleteKeys ...string) error {
	if e.st.Config == nil {
		e.st.Config = map[string]any{}
	}
	type previousValue struct {
		value   any
		existed bool
	}
	for _, key := range deleteKeys {
		if _, duplicated := set[key]; duplicated {
			return fmt.Errorf("secrets: invalid internal config transaction for %s", key)
		}
	}
	previous := map[string]previousValue{}
	remember := func(key string) {
		if _, ok := previous[key]; ok {
			return
		}
		value, existed := e.st.Config[key]
		previous[key] = previousValue{value: value, existed: existed}
	}
	for key, value := range set {
		remember(key)
		e.st.Config[key] = value
	}
	for _, key := range deleteKeys {
		remember(key)
		delete(e.st.Config, key)
	}
	if err := e.save(); err != nil {
		for key, old := range previous {
			if old.existed {
				e.st.Config[key] = old.value
			} else {
				delete(e.st.Config, key)
			}
		}
		return err
	}
	return nil
}

// saveSecretOperation records success and clears the corresponding intent in
// one atomic state save. If the save fails, the persisted intent remains and
// blocks silent retry.
func (e *Engine) saveSecretOperation(op WorkspaceSecretOperation) error {
	ops, err := e.loadSecretOperations()
	if err != nil {
		return err
	}
	intents, err := e.loadSecretWriteIntents()
	if err != nil {
		return err
	}
	ops[op.SecretName] = op
	delete(intents, op.SecretName)
	set := map[string]any{secretOpsConfigKey: ops}
	deleteKeys := []string{}
	if len(intents) == 0 {
		deleteKeys = append(deleteKeys, secretWriteIntentsConfigKey)
	} else {
		set[secretWriteIntentsConfigKey] = intents
	}
	return e.saveConfigChanges(set, deleteKeys...)
}

// saveSecretBindingRecord records only a verified binding application and
// clears its intent atomically.
func (e *Engine) saveSecretBindingRecord(record WorkspaceSecretBindingRecord) error {
	return e.saveConfigChanges(
		map[string]any{secretBindingConfigKey: record},
		secretBindingIntentConfigKey,
	)
}

// desiredSecret is one workspace secret the worker needs: its namespaced
// binding and the exact value to write.
type desiredSecret struct {
	binding config.Binding
	value   string
}

// desiredWorkspaceSecrets is kept as a small integration wrapper. New code
// should persist/read the namespace first; an absent namespace is refused.
func (e *Engine) desiredWorkspaceSecrets(workspaceID string) ([]desiredSecret, error) {
	namespace, err := mistralapi.WorkspaceSecretNamespaceFromConfig(e.st.Config)
	if err != nil {
		return nil, err
	}
	if namespace == "" {
		return nil, fmt.Errorf("secrets: per-install workspace secret namespace is not initialized")
	}
	return e.desiredWorkspaceSecretsInNamespace(workspaceID, namespace)
}

// desiredWorkspaceSecretsInNamespace performs every local validation and
// derives names from namespace. It performs no remote call, prompt or state
// mutation, so a newly generated candidate can be validated before persistence.
func (e *Engine) desiredWorkspaceSecretsInNamespace(workspaceID, namespace string) ([]desiredSecret, error) {
	if err := mistralapi.ValidateWorkspaceID(workspaceID); err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	if _, err := mistralapi.WorkspaceSecretNamePrefix(namespace); err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	if e.deps.Mistral == nil || e.deps.Mistral.APIKey == "" {
		return nil, fmt.Errorf("secrets: MISTRAL_API_KEY is not set; refusing to provision")
	}
	if e.st.Resources.DeploymentName == "" {
		return nil, fmt.Errorf("secrets: no deployment name recorded; refusing to guess the target or provision workspace secrets before the deploy step recorded its target")
	}
	if e.creds == nil {
		return nil, fmt.Errorf("secrets: no GitHub App credentials available (run the github_app step first)")
	}
	if e.creds.PEM == "" {
		return nil, fmt.Errorf("secrets: the stored GitHub App private key is empty; refusing to provision")
	}
	appID := e.creds.GitHubAppID
	if appID == 0 {
		appID = e.st.Resources.GitHubAppID
	}
	if appID == 0 {
		return nil, fmt.Errorf("secrets: no GitHub App ID available; refusing to provision")
	}
	answers := e.answers()
	if problems := answers.Validate(); len(problems) > 0 {
		return nil, fmt.Errorf("secrets: the recorded configuration is invalid: %s", strings.Join(problems, "; "))
	}
	botLogin := e.st.Resources.BotLogin
	keyword := e.st.Resources.TriggerKeyword
	if botLogin == "" {
		botLogin = config.BotLogin(e.creds.GitHubAppSlug)
		keyword = config.TriggerKeyword(e.creds.GitHubAppSlug)
	}
	legacyBindings := answers.RequiredBindings(botLogin, keyword)
	if len(legacyBindings) == 0 {
		return nil, fmt.Errorf("secrets: required binding list is empty; refusing an ambiguous replacing PATCH")
	}
	env := answers.WorkerEnv(botLogin, keyword)
	forbidden := []string{e.deps.Mistral.APIKey, e.creds.WebhookSecret, e.creds.ClientSecret}

	out := make([]desiredSecret, 0, len(legacyBindings))
	seenNames := map[string]string{}
	seenEnv := map[string]string{}
	for _, legacy := range legacyBindings {
		name, err := mistralapi.WorkspaceSecretName(namespace, legacy.EnvVar)
		if err != nil {
			return nil, fmt.Errorf("secrets: %w", err)
		}
		binding := config.Binding{EnvVar: legacy.EnvVar, SecretName: name}
		if err := mistralapi.ValidateWorkspaceSecretName(name); err != nil {
			return nil, fmt.Errorf("secrets: %w", err)
		}
		if previous, duplicate := seenNames[name]; duplicate {
			return nil, fmt.Errorf("secrets: env vars %s and %s map to the same secret name %q; refusing ambiguous writes", previous, binding.EnvVar, name)
		}
		if previous, duplicate := seenEnv[binding.EnvVar]; duplicate {
			return nil, fmt.Errorf("secrets: secret names %s and %s map to the same env var %s; refusing ambiguous bindings", previous, name, binding.EnvVar)
		}
		seenNames[name] = binding.EnvVar
		seenEnv[binding.EnvVar] = name

		var value string
		switch binding.EnvVar {
		case config.EnvGitHubAppID:
			value = strconv.FormatInt(appID, 10)
		case config.EnvGitHubAppPrivateKey:
			value = e.creds.PEM
		default:
			configured, ok := env[binding.EnvVar]
			if !ok {
				return nil, fmt.Errorf("secrets: no value available for env var %s (secret %q)", binding.EnvVar, name)
			}
			value = configured
		}
		if value == "" {
			return nil, fmt.Errorf("secrets: refusing to write an empty value for env var %s (secret %q)", binding.EnvVar, name)
		}
		if len(value) > mistralapi.MaxWorkspaceSecretValueBytes {
			return nil, fmt.Errorf("secrets: value for env var %s (secret %q) exceeds the documented %d byte limit", binding.EnvVar, name, mistralapi.MaxWorkspaceSecretValueBytes)
		}
		for _, forbiddenValue := range forbidden {
			if forbiddenValue != "" && value == forbiddenValue {
				return nil, fmt.Errorf("secrets: refusing to bind env var %s (secret %q): its value is a credential that must never be stored as a workspace secret (provisioning key or GitHub App secret)", binding.EnvVar, name)
			}
		}
		out = append(out, desiredSecret{binding: binding, value: value})
	}
	return out, nil
}

func secretValueFingerprint(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func bindingsFingerprint(bindings []config.Binding) string {
	lines := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		lines = append(lines, binding.EnvVar+"="+binding.Reference())
	}
	sort.Strings(lines)
	return secretValueFingerprint(strings.Join(lines, "\n"))
}

func envVarNames(bindings []config.Binding) []string {
	names := make([]string, 0, len(bindings))
	for _, binding := range bindings {
		names = append(names, binding.EnvVar)
	}
	sort.Strings(names)
	return names
}

type pendingSecretWrite struct {
	desired desiredSecret
	kind    SecretOperationKind
}

type uncertainSecretWrite struct {
	write  pendingSecretWrite
	intent WorkspaceSecretWriteIntent
}

func metadataHasResources(metadata WorkspaceSecretMetadata) bool {
	return len(metadata.Operations) != 0 || len(metadata.WriteIntents) != 0 ||
		metadata.Binding != nil || metadata.BindingIntent != nil
}

// validateMetadataNamespace rejects legacy, cross-namespace and malformed
// metadata before any candidate namespace can be persisted or used.
func validateMetadataNamespace(metadata WorkspaceSecretMetadata, namespace string) error {
	for key, op := range metadata.Operations {
		if op.Namespace == "" {
			return fmt.Errorf("secrets: legacy fixed-prefix operation metadata for %q has no per-install namespace; refusing silent adoption — reconcile it in Studio and migrate the state explicitly", key)
		}
		if op.Namespace != namespace {
			return fmt.Errorf("secrets: operation metadata for %q belongs to a different installation namespace; refusing to use it", key)
		}
		if op.SecretName != key || op.EnvVar == "" || op.WorkspaceID == "" || op.ValueSHA256 == "" ||
			(op.Kind != SecretOpCreated && op.Kind != SecretOpUpdated) {
			return fmt.Errorf("secrets: operation metadata for %q is corrupted; refusing to provision", key)
		}
	}
	for key, intent := range metadata.WriteIntents {
		if intent.Namespace == "" {
			return fmt.Errorf("secrets: legacy write intent for %q has no per-install namespace; refusing silent adoption", key)
		}
		if intent.Namespace != namespace {
			return fmt.Errorf("secrets: write intent for %q belongs to a different installation namespace; refusing to use it", key)
		}
		if intent.SecretName != key || intent.EnvVar == "" || intent.WorkspaceID == "" || intent.ValueSHA256 == "" ||
			(intent.Kind != SecretOpCreated && intent.Kind != SecretOpUpdated) ||
			(intent.Status != SecretIntentInProgress && intent.Status != SecretIntentRejected && intent.Status != SecretIntentUncertain) {
			return fmt.Errorf("secrets: write intent for %q is corrupted; refusing to provision", key)
		}
	}
	if metadata.Binding != nil {
		record := metadata.Binding
		if record.Namespace == "" {
			return fmt.Errorf("secrets: legacy binding metadata has no per-install namespace; refusing silent adoption — reconcile the fixed-prefix bindings explicitly")
		}
		if record.Namespace != namespace {
			return fmt.Errorf("secrets: binding metadata belongs to a different installation namespace; refusing to use it")
		}
		if record.Deployment == "" || record.DeploymentID == "" || record.WorkspaceID == "" || record.BindingsSHA256 == "" {
			return fmt.Errorf("secrets: binding metadata is corrupted or lacks a stable deployment ID; refusing to provision")
		}
	}
	if metadata.BindingIntent != nil {
		intent := metadata.BindingIntent
		if intent.Namespace == "" {
			return fmt.Errorf("secrets: legacy binding intent has no per-install namespace; refusing silent adoption")
		}
		if intent.Namespace != namespace {
			return fmt.Errorf("secrets: binding intent belongs to a different installation namespace; refusing to use it")
		}
		if intent.Deployment == "" || intent.DeploymentID == "" || intent.WorkspaceID == "" || intent.BindingsSHA256 == "" || intent.MergedSHA256 == "" ||
			(intent.Status != SecretIntentInProgress && intent.Status != SecretIntentRejected && intent.Status != SecretIntentUncertain) {
			return fmt.Errorf("secrets: binding intent is corrupted; refusing to provision")
		}
	}
	return nil
}

// classifySecretWrites separates normal writes from uncertain intents. An
// update intent legitimately coexists with the previous successful operation;
// a create intent may not. Reconciled intents are forced through one explicit
// retry even when the old fingerprint matches, because the remote outcome of
// the earlier request remains unknown until that new request succeeds.
func classifySecretWrites(
	desired []desiredSecret,
	ops map[string]WorkspaceSecretOperation,
	intents map[string]WorkspaceSecretWriteIntent,
	workspaceID, namespace string,
	reconciled map[string]bool,
) (firstWrites, updates []pendingSecretWrite, uncertain []uncertainSecretWrite, err error) {
	for _, desiredSecret := range desired {
		name := desiredSecret.binding.SecretName
		envVar := desiredSecret.binding.EnvVar
		fingerprint := secretValueFingerprint(desiredSecret.value)
		op, hasOp := ops[name]
		intent, hasIntent := intents[name]
		if hasOp {
			if op.EnvVar != envVar || op.SecretName != name || op.Namespace != namespace || op.WorkspaceID != workspaceID {
				return nil, nil, nil, fmt.Errorf("secrets: recorded operation for %q does not match the desired env, namespace or workspace; refusing to overwrite or adopt it", name)
			}
		}
		if hasIntent {
			if intent.EnvVar != envVar || intent.SecretName != name || intent.Namespace != namespace || intent.WorkspaceID != workspaceID {
				return nil, nil, nil, fmt.Errorf("secrets: write intent for %q does not match the desired env, namespace or workspace; explicit reconciliation is required", name)
			}
			if intent.Kind == SecretOpCreated && hasOp {
				return nil, nil, nil, fmt.Errorf("secrets: create intent for %q coexists with an ownership record; metadata is inconsistent and requires reconciliation", name)
			}
			if intent.Kind == SecretOpUpdated && !hasOp {
				return nil, nil, nil, fmt.Errorf("secrets: update intent for %q has no previous ownership record; refusing to invent ownership", name)
			}
		}
		if hasIntent && intent.Status != SecretIntentRejected {
			pending := pendingSecretWrite{desired: desiredSecret, kind: intent.Kind}
			if reconciled[name] {
				if intent.Kind == SecretOpUpdated {
					updates = append(updates, pending)
				} else {
					firstWrites = append(firstWrites, pending)
				}
			} else {
				uncertain = append(uncertain, uncertainSecretWrite{write: pending, intent: intent})
			}
			continue
		}
		if hasOp {
			if op.ValueSHA256 == fingerprint {
				continue
			}
			updates = append(updates, pendingSecretWrite{desired: desiredSecret, kind: SecretOpUpdated})
		} else {
			firstWrites = append(firstWrites, pendingSecretWrite{desired: desiredSecret, kind: SecretOpCreated})
		}
	}
	return firstWrites, updates, uncertain, nil
}

// provisionWorkspaceSecrets implements issue #12 with per-install names and
// explicit uncertain-write reconciliation. workspaceID is the stable confirmed
// workspace resolved by the caller; it is validated, never guessed here.
func (e *Engine) provisionWorkspaceSecrets(ctx context.Context, workspaceID string) error {
	metadata, err := ReadWorkspaceSecretMetadata(e.st.Config)
	if err != nil {
		return err
	}
	namespace := metadata.Namespace
	generatedNamespace := false
	if namespace == "" {
		if metadataHasResources(metadata) {
			return fmt.Errorf("secrets: legacy or incomplete workspace-secret metadata exists without a per-install namespace; refusing automatic overwrite or adoption. Reconcile the fixed-prefix secrets and bindings in Studio and migrate the state explicitly")
		}
		namespace, err = mistralapi.NewWorkspaceSecretNamespace()
		if err != nil {
			return fmt.Errorf("secrets: %w", err)
		}
		generatedNamespace = true
	}
	if err := validateMetadataNamespace(metadata, namespace); err != nil {
		return err
	}
	desired, err := e.desiredWorkspaceSecretsInNamespace(workspaceID, namespace)
	if err != nil {
		return err
	}
	// Verify a fresh stable target before persisting a new namespace or
	// sending any remote mutation. The helper checks the confirmed local
	// workspace/deployment IDs, a complete deployments-list response, exact
	// ID+name uniqueness, and the documented worker activity fields.
	target, err := e.verifyAutomaticSecretTarget(ctx, workspaceID)
	if err != nil {
		return err
	}
	if generatedNamespace {
		// This save must succeed before any remote mutation. The namespace is
		// non-sensitive and may remain persisted after a later refusal so the
		// user sees stable names across retries.
		if err := e.saveConfigChanges(map[string]any{mistralapi.WorkspaceSecretNamespaceConfigKey: namespace}); err != nil {
			return fmt.Errorf("secrets: cannot persist the per-install namespace before any remote write: %w", err)
		}
	}

	depName := e.st.Resources.DeploymentName
	attempt := e.deps.Store.Step(e.st, StepSecrets).Attempts
	if e.ambiguous(StepSecrets) {
		e.deps.UI.Show(ctx, "A previous secrets attempt ended ambiguously. Recorded successful writes are skipped; every uncertain intent requires explicit reconciliation before any retry, and no intent marks a resource owned or verified.")
	}
	if metadata.Binding != nil {
		if metadata.Binding.Deployment != depName || metadata.Binding.DeploymentID != e.st.Resources.DeploymentID || metadata.Binding.WorkspaceID != workspaceID {
			return fmt.Errorf("secrets: recorded binding target %q/%q/%q does not match the requested deployment %q/%q/workspace %q; refusing to reuse it", metadata.Binding.Deployment, metadata.Binding.DeploymentID, metadata.Binding.WorkspaceID, depName, e.st.Resources.DeploymentID, workspaceID)
		}
		if !metadata.Binding.Verified {
			return fmt.Errorf("secrets: recorded binding for %q is not verified; refusing to claim it is current — reconcile the deployment in Studio", depName)
		}
	}
	if metadata.BindingIntent != nil {
		if metadata.BindingIntent.Deployment != depName || metadata.BindingIntent.DeploymentID != e.st.Resources.DeploymentID || metadata.BindingIntent.WorkspaceID != workspaceID {
			return fmt.Errorf("secrets: binding intent target does not match the requested deployment ID/name/workspace; explicit reconciliation is required")
		}
		if metadata.Binding != nil {
			return fmt.Errorf("secrets: both a binding record and a binding intent exist; metadata is inconsistent and requires reconciliation")
		}
	}

	required := make([]config.Binding, 0, len(desired))
	for _, desiredSecret := range desired {
		required = append(required, desiredSecret.binding)
	}
	bindingFP := bindingsFingerprint(required)
	bindingCurrent := metadata.Binding != nil && metadata.Binding.Verified &&
		metadata.Binding.Deployment == depName && metadata.Binding.DeploymentID == e.st.Resources.DeploymentID && metadata.Binding.WorkspaceID == workspaceID &&
		metadata.Binding.Namespace == namespace && metadata.Binding.BindingsSHA256 == bindingFP
	bindingIntent := metadata.BindingIntent
	activeBindingIntent := bindingIntent != nil && bindingIntent.Status != SecretIntentRejected
	manualBinding := metadata.Binding != nil && metadata.Binding.Manual
	if manualBinding && !bindingCurrent {
		return fmt.Errorf("secrets: the manually verified binding record for %q does not match the current target or required references; refusing automatic replacement or adoption. Reconcile the manual bindings in Studio, then rerun `mistral-review setup`", depName)
	}

	firstWrites, updates, uncertain, err := classifySecretWrites(desired, metadata.Operations, metadata.WriteIntents, workspaceID, namespace, nil)
	if err != nil {
		return err
	}
	// Read and validate the target before any mutation. A failed GET blocks a
	// replacing PATCH; it does not make workspace-scoped value writes unsafe.
	// An already ambiguous operation additionally blocks all retries until the
	// target can be read and explicitly reconciled.
	dep, getErr := e.deps.Mistral.GetDeployment(ctx, depName)
	bindingsKnown := false
	if getErr == nil {
		// The list already proved stable identity for workspace-scoped PUTs.
		// This best-effort detail read may lack newer identity fields, but any
		// concrete ID/name/activity contradiction stops the flow. A full
		// detail identity is mandatory again before PATCH or verification.
		if err := validateAutomaticSecretDeploymentDetail(dep, target, false); err != nil {
			return err
		}
		bindingsKnown = dep.SecretsPresent
		if bindingsKnown {
			allowExisting := metadata.Binding != nil || activeBindingIntent
			if err := validateTargetBindings(dep.Secrets, required, allowExisting); err != nil {
				return fmt.Errorf("secrets: target deployment %q failed the binding safety check: %w", depName, err)
			}
			present, err := requiredBindingsPresent(dep.Secrets, required)
			if err != nil {
				return fmt.Errorf("secrets: target deployment %q failed the binding safety check: %w", depName, err)
			}
			if manualBinding && !present {
				return fmt.Errorf("secrets: manually verified bindings on %q have drifted; refusing to replace them automatically. Restore the exact required references in Studio or reconcile the record explicitly, then rerun `mistral-review setup`", depName)
			}
			if bindingCurrent && !present {
				// The old record is not proof of the current remote state. Repair
				// missing required bindings through the normal confirmed merge.
				bindingCurrent = false
			}
		}
	}
	if (len(uncertain) != 0 || activeBindingIntent) && (getErr != nil || !bindingsKnown) {
		return fmt.Errorf("secrets: a previous write is ambiguous and the target bindings could not be read; no retry was sent. Restore read access and explicitly reconcile deployment %q in Studio before rerunning", depName)
	}

	// Every uncertain secret write gets its own explicit reconciliation gate.
	// Confirmation authorizes one retry; it never marks the secret owned.
	reconciled := map[string]bool{}
	for _, uncertainWrite := range uncertain {
		name := uncertainWrite.write.desired.binding.SecretName
		envVar := uncertainWrite.write.desired.binding.EnvVar
		ok, confirmErr := e.deps.UI.Confirm(ctx, fmt.Sprintf("Reconciliation required for workspace secret %q (env %s) in workspace %s. A previous PUT was interrupted, timed out or returned an uncertain outcome. Verify that exact name and its current version in Studio > Secrets Manager. Confirm only after reconciling it and authorizing ONE new PUT with the currently desired value; this confirmation does not mark the secret owned.", name, envVar, workspaceID))
		if confirmErr != nil {
			return confirmErr
		}
		if !ok {
			return fmt.Errorf("secrets: reconciliation refused for workspace secret %q; no retry was sent and it was not marked owned", name)
		}
		reconciled[name] = true
	}
	if len(reconciled) != 0 {
		firstWrites, updates, uncertain, err = classifySecretWrites(desired, metadata.Operations, metadata.WriteIntents, workspaceID, namespace, reconciled)
		if err != nil {
			return err
		}
		if len(uncertain) != 0 {
			return fmt.Errorf("secrets: internal reconciliation classification left uncertain writes; refusing to continue")
		}
	}

	// A replacing PATCH has the same ambiguous-outcome problem. Reconcile it
	// against a fresh read-back before either recording it or sending a new one.
	if activeBindingIntent {
		currentFP, fingerprintErr := bindingsSnapshotFingerprint(dep.Secrets)
		if fingerprintErr != nil {
			return fmt.Errorf("secrets: cannot reconcile the ambiguous binding PATCH on %q: %w", depName, fingerprintErr)
		}
		matches := currentFP == bindingIntent.MergedSHA256 && bindingFP == bindingIntent.BindingsSHA256
		stateDescription := "the current bindings DIFFER from the persisted intent; a fresh read-merge-write will be required"
		if matches {
			stateDescription = "the current read-back exactly matches the persisted intended binding list; no new PATCH is needed"
		}
		ok, confirmErr := e.deps.UI.Confirm(ctx, fmt.Sprintf("Reconciliation required for deployment binding on %q. A previous replacing PATCH ended ambiguously or could not be verified. %s. Verify the target and every unrelated binding in Studio. Confirm only after reconciling and authorizing either recording the matching read-back as verified or ONE fresh read-merge-write; this does not silently adopt or overwrite bindings.", depName, stateDescription))
		if confirmErr != nil {
			return confirmErr
		}
		if !ok {
			return fmt.Errorf("secrets: binding reconciliation refused for %q; no retry was sent and the binding was not marked verified", depName)
		}
		if matches {
			// Consent can be long-lived. Re-read both identity and the complete
			// binding list before turning an ambiguous intent into a verified
			// record; a stale matching fingerprint is not sufficient.
			freshDep, _, freshErr := e.readAutomaticSecretDeployment(ctx, workspaceID)
			if freshErr != nil {
				return fmt.Errorf("secrets: binding reconciliation target changed or could not be reverified for %q: %w", depName, freshErr)
			}
			if !freshDep.SecretsPresent {
				return fmt.Errorf("secrets: binding reconciliation read-back for %q returned no well-formed bindings list; no verified record was saved", depName)
			}
			freshFP, fingerprintErr := bindingsSnapshotFingerprint(freshDep.Secrets)
			if fingerprintErr != nil {
				return fmt.Errorf("secrets: binding reconciliation read-back for %q is malformed: %w", depName, fingerprintErr)
			}
			if freshFP != bindingIntent.MergedSHA256 || bindingFP != bindingIntent.BindingsSHA256 {
				return fmt.Errorf("secrets: bindings on %q changed during reconciliation consent; no verified record was saved and no PATCH was sent", depName)
			}
			dep = freshDep
			currentFP = freshFP
			record := WorkspaceSecretBindingRecord{
				Deployment:     depName,
				DeploymentID:   e.st.Resources.DeploymentID,
				WorkspaceID:    workspaceID,
				Namespace:      namespace,
				BindingsSHA256: bindingFP,
				MergedSHA256:   currentFP,
				EnvVars:        envVarNames(required),
				At:             e.deps.Now(),
				Verified:       true,
				Note:           "ambiguous PATCH explicitly reconciled; fresh read-back matched the persisted complete intent",
			}
			if err := e.saveSecretBindingRecord(record); err != nil {
				return fmt.Errorf("secrets: reconciled bindings on %q could not be persisted: %w — the intent remains and explicit reconciliation is still required", depName, err)
			}
			metadata.Binding = &record
			bindingCurrent = true
			bindingIntent = nil
			activeBindingIntent = false
		}
	}

	if len(firstWrites) > 0 {
		names := describePendingWrites(firstWrites)
		ok, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Automatic provisioning will write %d workspace secret(s) in workspace %s using this install's unpredictable namespace:\n%s\n\nWriting a name that already exists sets a NEW VERSION. The namespace prevents cross-install collisions by construction, but the documented API still cannot list or read names. Confirm these exact names (Studio > Secrets Manager shows current names).", len(firstWrites), workspaceID, names))
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("secrets: provisioning refused for:\n%s\nNo value was written. Remedy: reconcile the named secrets in Studio > Secrets Manager, then rerun", names)
		}
	}
	if len(updates) > 0 {
		names := describePendingWrites(updates)
		ok, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Workspace secret(s) previously written by this installer now require a new version:\n%s\n\nSetting a new version replaces the value the worker resolves at its next start. %s Confirm these exact names.", names, automaticSecretRestartNotice(depName, target)))
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("secrets: update refused for:\n%s\nNo value was written. Remedy: reconcile the desired values or existing secrets in Studio > Secrets Manager, then rerun", names)
		}
	}

	wrote := false
	queue := make([]pendingSecretWrite, 0, len(firstWrites)+len(updates))
	queue = append(queue, firstWrites...)
	queue = append(queue, updates...)
	if len(queue) > 0 {
		// The first-write/update confirmations may be long-lived. Reverify
		// immediately before the queue, then before every individual PUT so a
		// deleted/recreated same-name worker cannot inherit this install's key.
		if _, err := e.verifyAutomaticSecretTarget(ctx, workspaceID); err != nil {
			return fmt.Errorf("secrets: deployment identity changed before the PUT queue: %w", err)
		}
		if err := e.markRemoteCall(StepSecrets); err != nil {
			return err
		}
		for _, pending := range queue {
			if _, err := e.verifyAutomaticSecretTarget(ctx, workspaceID); err != nil {
				return fmt.Errorf("secrets: deployment identity changed before workspace secret PUT: %w", err)
			}
			name := pending.desired.binding.SecretName
			intent := WorkspaceSecretWriteIntent{
				EnvVar:      pending.desired.binding.EnvVar,
				SecretName:  name,
				Namespace:   namespace,
				Kind:        pending.kind,
				WorkspaceID: workspaceID,
				ValueSHA256: secretValueFingerprint(pending.desired.value),
				Status:      SecretIntentInProgress,
				At:          e.deps.Now(),
				Attempt:     attempt,
				Note:        "intent persisted before the PUT; not ownership",
			}
			if len(reconciled) != 0 && reconciled[name] {
				intent.Note = "explicit reconciliation confirmed; one retry authorized; not ownership"
			}
			if err := e.saveSecretWriteIntent(intent); err != nil {
				return fmt.Errorf("secrets: cannot persist the write intent for %q before the request: %w — no PUT was sent for this operation", name, err)
			}
			if err := e.deps.Mistral.PutWorkspaceSecret(ctx, workspaceID, name, pending.desired.value); err != nil {
				return e.secretWriteFailed(intent, err)
			}
			note := "successful namespaced write; remote existence was not listable; write confirmed by the user"
			if pending.kind == SecretOpUpdated {
				note = "successful new version on a name recorded as owned by this installation; change confirmed by the user"
			}
			op := WorkspaceSecretOperation{
				EnvVar:      pending.desired.binding.EnvVar,
				SecretName:  name,
				Namespace:   namespace,
				Kind:        pending.kind,
				WorkspaceID: workspaceID,
				ValueSHA256: secretValueFingerprint(pending.desired.value),
				At:          e.deps.Now(),
				Attempt:     attempt,
				Note:        note,
			}
			if err := e.saveSecretOperation(op); err != nil {
				return fmt.Errorf("secrets: workspace secret %q was written but its successful operation could not be persisted: %w — the intent remains, ownership was not recorded, and explicit reconciliation is required before retry", name, err)
			}
			wrote = true
			e.log("step %s: wrote workspace secret %s (env %s, %s)", StepSecrets, name, pending.desired.binding.EnvVar, pending.kind)
		}
	}

	if getErr != nil || !bindingsKnown {
		reason := "the existing bindings could not be read"
		if getErr == nil {
			switch {
			case dep.SecretsNull:
				reason = "the existing bindings list is explicitly null and cannot be replaced safely"
			case dep.SecretsMalformed:
				reason = "the existing bindings list is malformed"
			default:
				reason = "the existing bindings list is absent"
			}
		}
		e.deps.UI.Show(ctx, "Secret values were provisioned automatically; only the blocked binding resource falls back to Studio because "+reason+". No current binding state is claimed as verified.")
		return e.manualSecretsInWorkspace(ctx, workspaceID, depName, required, reason)
	}
	if bindingCurrent {
		// A persisted verified record is not proof of current remote state.
		// Re-read identity, activity and the complete list before reporting a
		// no-op; if anything drifted, continue through a fresh confirmed merge.
		freshDep, freshTarget, freshErr := e.readAutomaticSecretDeployment(ctx, workspaceID)
		if freshErr != nil {
			return fmt.Errorf("secrets: could not reverify the recorded binding target %q: %w; rerun `mistral-review setup` after restoring read access", depName, freshErr)
		}
		if !freshDep.SecretsPresent {
			return fmt.Errorf("secrets: current binding read-back for %q returned no well-formed bindings list; no current state was claimed as verified. Restore read access or reconcile the bindings in Studio, then rerun `mistral-review setup`", depName)
		}
		if err := validateTargetBindings(freshDep.Secrets, required, true); err != nil {
			return fmt.Errorf("secrets: current target deployment %q failed the binding safety check: %w", depName, err)
		}
		present, err := requiredBindingsPresent(freshDep.Secrets, required)
		if err != nil {
			return fmt.Errorf("secrets: current target deployment %q failed the binding safety check: %w", depName, err)
		}
		freshFP, err := bindingsSnapshotFingerprint(freshDep.Secrets)
		if err != nil {
			return fmt.Errorf("secrets: current binding list for %q is malformed: %w", depName, err)
		}
		// Automatic records verify the complete merged list. Manual records
		// verify only the required references and never claim ownership of the
		// complete list or its unrelated entries.
		if present && (manualBinding || freshFP == metadata.Binding.MergedSHA256) {
			if err := verifyAutomaticSecretContinuation(freshDep, freshTarget, required); err != nil {
				return err
			}
			switch {
			case manualBinding:
				e.deps.UI.Show(ctx, fmt.Sprintf("Required manually bound references for deployment %q are present in the fresh target read-back and the worker is active and registered; manual origin is preserved and no ownership is claimed.", depName))
			case wrote:
				e.deps.UI.Show(ctx, fmt.Sprintf("Secret value(s) changed; every required binding reference is present and unchanged in the fresh target read-back. %s", automaticSecretRestartNotice(depName, freshDep.DeploymentSummary)))
			default:
				e.deps.UI.Show(ctx, fmt.Sprintf("Required workspace secrets and bindings for deployment %q are already provisioned and present in the fresh target read-back — nothing to do.", depName))
			}
			return nil
		}
		dep = freshDep
		getErr = nil
		bindingsKnown = true
		bindingCurrent = false
	}

	merged := mergeBindings(dep.Secrets, required)
	mergedFP, err := bindingsSnapshotFingerprint(merged)
	if err != nil {
		return fmt.Errorf("secrets: cannot fingerprint the merged bindings for %q: %w", depName, err)
	}
	names := make([]string, 0, len(merged))
	for _, binding := range merged {
		names = append(names, mistralapi.BindingEnvVar(binding))
	}
	ok, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Bind these environment variables on deployment %q: %s. The PATCH replaces the whole spec.secrets list; unrelated existing bindings are preserved unchanged (read-merge-write, unknown fields included). Confirm the target deployment %q?", depName, strings.Join(names, ", "), depName))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("secrets: binding refused by user; no PATCH was sent. Remedy: bind the missing secrets manually in Studio > Deployments > %s", depName)
	}

	// The confirmation may have taken minutes, and the last secret PUT may
	// have changed the remote state. Re-read both the documented list and the
	// detail endpoint now, then merge the latest bindings so unrelated entries
	// added or changed during consent are preserved rather than erased.
	freshDep, freshTarget, freshErr := e.readAutomaticSecretDeployment(ctx, workspaceID)
	if freshErr != nil {
		return fmt.Errorf("secrets: deployment identity or activity changed before the replacing PATCH for %q: %w", depName, freshErr)
	}
	if !freshDep.SecretsPresent {
		return fmt.Errorf("secrets: fresh pre-PATCH read-back for %q returned no well-formed bindings list; no PATCH was sent", depName)
	}
	allowExisting := metadata.Binding != nil || activeBindingIntent
	if err := validateTargetBindings(freshDep.Secrets, required, allowExisting); err != nil {
		return fmt.Errorf("secrets: fresh target deployment %q failed the binding safety check before PATCH: %w", depName, err)
	}
	dep = freshDep
	target = freshTarget
	merged = mergeBindings(dep.Secrets, required)
	mergedFP, err = bindingsSnapshotFingerprint(merged)
	if err != nil {
		return fmt.Errorf("secrets: cannot fingerprint the fresh merged bindings for %q: %w", depName, err)
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Fresh deployment identity verified after consent for %q (stable ID %s); the latest complete binding list will be preserved.", depName, target.ID))

	if err := e.markRemoteCall(StepSecrets); err != nil {
		return err
	}
	bindingIntent = &WorkspaceSecretBindingIntent{
		Deployment:     depName,
		DeploymentID:   e.st.Resources.DeploymentID,
		WorkspaceID:    workspaceID,
		Namespace:      namespace,
		BindingsSHA256: bindingFP,
		MergedSHA256:   mergedFP,
		EnvVars:        envVarNames(required),
		Status:         SecretIntentInProgress,
		At:             e.deps.Now(),
		Attempt:        attempt,
		Note:           "intent persisted before the replacing PATCH; not verified",
	}
	if activeBindingIntent {
		bindingIntent.Note = "ambiguous PATCH explicitly reconciled; one fresh read-merge-write authorized; not verified"
	}
	if err := e.saveSecretBindingIntent(*bindingIntent); err != nil {
		return fmt.Errorf("secrets: cannot persist the binding intent for %q before the request: %w — no PATCH was sent", depName, err)
	}
	// Narrow the final race after the intent save as well. If identity or
	// activity changed, record an uncertain intent rather than sending PATCH.
	if _, err := e.verifyAutomaticSecretTarget(ctx, workspaceID); err != nil {
		return e.bindingWriteFailed(*bindingIntent, fmt.Errorf("final pre-PATCH identity revalidation failed: %w", err))
	}
	if err := e.deps.Mistral.PatchDeploymentSecrets(ctx, depName, merged); err != nil {
		return e.bindingWriteFailed(*bindingIntent, fmt.Errorf("applying the replacing PATCH: %w", err))
	}

	post, postTarget, verifyErr := e.readAutomaticSecretDeployment(ctx, workspaceID)
	if verifyErr != nil {
		return e.bindingWriteFailed(*bindingIntent, fmt.Errorf("post-PATCH read-back failed identity or activity verification: %w", verifyErr))
	}
	if !post.SecretsPresent {
		return e.bindingWriteFailed(*bindingIntent, fmt.Errorf("post-PATCH read-back returned no well-formed bindings list"))
	}
	if err := verifyAppliedBindings(dep.Secrets, post.Secrets, required); err != nil {
		return e.bindingWriteFailed(*bindingIntent, fmt.Errorf("read-back verification failed: %w", err))
	}
	postFP, err := bindingsSnapshotFingerprint(post.Secrets)
	if err != nil {
		return e.bindingWriteFailed(*bindingIntent, fmt.Errorf("post-PATCH binding list is malformed: %w", err))
	}
	if postFP != mergedFP {
		return e.bindingWriteFailed(*bindingIntent, fmt.Errorf("post-PATCH read-back differs from the complete merged list, including unrelated bindings"))
	}
	verificationNote := "replacing PATCH and complete semantic read-back verified"
	activity, _ := assessAutomaticSecretActivity(post.DeploymentSummary)
	if activity.awaitingInitial {
		verificationNote += "; initial zero-worker registration is still pending, no active worker is claimed"
	}
	record := WorkspaceSecretBindingRecord{
		Deployment:     depName,
		DeploymentID:   e.st.Resources.DeploymentID,
		WorkspaceID:    workspaceID,
		Namespace:      namespace,
		BindingsSHA256: bindingFP,
		MergedSHA256:   postFP,
		EnvVars:        envVarNames(required),
		At:             e.deps.Now(),
		Verified:       true,
		Note:           verificationNote,
	}
	if err := e.saveSecretBindingRecord(record); err != nil {
		return fmt.Errorf("secrets: bindings on %q were read back successfully but the verified record could not be persisted: %w — the intent remains and explicit reconciliation is required before retry", depName, err)
	}
	if wrote {
		e.deps.UI.Show(ctx, fmt.Sprintf("Secret value(s) were written. %s", automaticSecretRestartNotice(depName, post.DeploymentSummary)))
	}
	// The verified binding record is deliberately saved before this gate so a
	// pending registration resumes as a read-only no-op, never as a duplicate
	// PUT/PATCH. No success status is emitted while registration is pending.
	if err := verifyAutomaticSecretContinuation(post, postTarget, required); err != nil {
		return err
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Workspace secrets provisioned and the complete binding list was verified on deployment %q; the worker is active and registered.", depName))
	return nil
}

func (e *Engine) secretWriteFailed(intent WorkspaceSecretWriteIntent, writeErr error) error {
	unknown := mistralapi.WorkspaceSecretWriteOutcomeUnknown(writeErr)
	intent.At = e.deps.Now()
	if unknown {
		intent.Status = SecretIntentUncertain
		intent.Note = "outcome uncertain; explicit reconciliation required; not ownership"
	} else {
		intent.Status = SecretIntentRejected
		intent.Note = "request definitely rejected; not ownership"
	}
	if err := e.saveSecretWriteIntent(intent); err != nil {
		return fmt.Errorf("secrets: writing workspace secret %q (env %s) failed: %w — the outcome update could not be persisted: %v; treat the outcome as ambiguous and explicitly reconcile before retry", intent.SecretName, intent.EnvVar, writeErr, err)
	}
	if unknown {
		return fmt.Errorf("secrets: writing workspace secret %q (env %s) failed: %w — outcome ambiguous; no further secret was written, this name was NOT marked owned, and explicit reconciliation is required before any retry", intent.SecretName, intent.EnvVar, writeErr)
	}
	return fmt.Errorf("secrets: writing workspace secret %q (env %s) was rejected: %w — no further secret was written and this name was NOT marked owned. On a 403 the API key needs the Developer workspace role (Studio > Secrets Manager); fix the cause and rerun", intent.SecretName, intent.EnvVar, writeErr)
}

func (e *Engine) bindingWriteFailed(intent WorkspaceSecretBindingIntent, cause error) error {
	intent.Status = SecretIntentUncertain
	intent.At = e.deps.Now()
	intent.Note = "PATCH outcome or verification uncertain; explicit reconciliation required; not verified"
	if err := e.saveSecretBindingIntent(intent); err != nil {
		return fmt.Errorf("secrets: binding operation on %q failed: %w — the uncertain intent could not be updated: %v; explicit reconciliation is required before retry", intent.Deployment, cause, err)
	}
	return fmt.Errorf("secrets: binding operation on %q failed: %w — outcome ambiguous or unverified; the binding was NOT marked verified and explicit reconciliation is required before any retry", intent.Deployment, cause)
}

func describePendingWrites(writes []pendingSecretWrite) string {
	lines := make([]string, 0, len(writes))
	for _, write := range writes {
		lines = append(lines, fmt.Sprintf("- %s (env %s)", write.desired.binding.SecretName, write.desired.binding.EnvVar))
	}
	return strings.Join(lines, "\n")
}

// verifyAutomaticSecretBindings verifies the current required references
// without treating exact matches as ownership. Callers use this only after a
// fresh identity-checked read, an explicit reconciliation, or a manual Studio
// confirmation; the ordinary pre-mutation path still refuses unrecorded
// exact-match adoption through validateTargetBindings' allowExisting flag.
func verifyAutomaticSecretBindings(dep *mistralapi.Deployment, required []config.Binding) error {
	if dep == nil {
		return fmt.Errorf("secrets: deployment detail is empty; required bindings are unverified")
	}
	depName := dep.Name
	if !dep.SecretsPresent {
		return fmt.Errorf("secrets: current bindings for deployment %q are unreadable; restore read access or reconcile them in Studio, then rerun `mistral-review setup`", depName)
	}
	// Exact required references are acceptable here because this is a
	// verification gate, not silent adoption. Conflicting, legacy, duplicate
	// and malformed entries still fail closed.
	if err := validateTargetBindings(dep.Secrets, required, true); err != nil {
		return fmt.Errorf("secrets: current bindings for deployment %q failed verification: %w", depName, err)
	}
	present, err := requiredBindingsPresent(dep.Secrets, required)
	if err != nil {
		return fmt.Errorf("secrets: current bindings for deployment %q failed verification: %w", depName, err)
	}
	if !present {
		return fmt.Errorf("secrets: required bindings are missing or different on deployment %q; add the exact namespaced references in Studio or reconcile them, then rerun `mistral-review setup`", depName)
	}
	return nil
}

// verifyAutomaticSecretContinuation is the common successful-exit gate for
// post-PATCH, no-op and manual-confirmation paths. The caller must supply a
// fresh identity-checked list/detail pair; this function verifies both the
// required bindings and active registration on both responses.
func verifyAutomaticSecretContinuation(dep *mistralapi.Deployment, summary mistralapi.DeploymentSummary, required []config.Binding) error {
	if err := verifyAutomaticSecretBindings(dep, required); err != nil {
		return err
	}
	return verifyAutomaticSecretWorkerContinuation(dep, summary)
}

// verifyAppliedBindings checks required references and semantic preservation
// of every unrelated pre-existing binding, including unknown fields.
func verifyAppliedBindings(pre, post []json.RawMessage, required []config.Binding) error {
	requiredEnv := map[string]config.Binding{}
	for _, binding := range required {
		requiredEnv[binding.EnvVar] = binding
	}
	postByEnv := map[string]json.RawMessage{}
	for _, raw := range post {
		name := mistralapi.BindingEnvVar(raw)
		if name == "" {
			return fmt.Errorf("the read-back contains a malformed binding entry")
		}
		if _, duplicate := postByEnv[name]; duplicate {
			return fmt.Errorf("the read-back contains duplicate bindings for env %s", name)
		}
		postByEnv[name] = raw
	}
	for _, binding := range required {
		raw, ok := postByEnv[binding.EnvVar]
		if !ok {
			return fmt.Errorf("required binding %s is missing from the read-back", binding.EnvVar)
		}
		var got struct {
			Reference string `json:"reference"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			return fmt.Errorf("required binding %s is malformed in the read-back", binding.EnvVar)
		}
		if got.Reference != binding.Reference() {
			return fmt.Errorf("required binding %s has reference %q, expected %q", binding.EnvVar, got.Reference, binding.Reference())
		}
	}
	preSeen := map[string]struct{}{}
	for _, raw := range pre {
		name := mistralapi.BindingEnvVar(raw)
		if name == "" {
			return fmt.Errorf("the pre-PATCH list contains a malformed binding entry")
		}
		if _, duplicate := preSeen[name]; duplicate {
			return fmt.Errorf("the pre-PATCH list contains duplicate bindings for env %s", name)
		}
		preSeen[name] = struct{}{}
		if _, owned := requiredEnv[name]; owned {
			continue
		}
		postRaw, ok := postByEnv[name]
		if !ok {
			return fmt.Errorf("unrelated pre-existing binding %s was lost by the PATCH", name)
		}
		if !jsonSemanticallyEqual(raw, postRaw) {
			return fmt.Errorf("unrelated pre-existing binding %s changed across the PATCH", name)
		}
	}
	return nil
}

func jsonSemanticallyEqual(a, b json.RawMessage) bool {
	var valueA, valueB any
	if err := json.Unmarshal(a, &valueA); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &valueB); err != nil {
		return false
	}
	return reflect.DeepEqual(valueA, valueB)
}

package doctor

import (
	"sort"
	"strconv"
	"strings"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/provision"
)

// Workspace-secret ownership classification (issues #8/#12 integration
// findings).
//
// This file hosts the shared per-record ownership validator for the read-only
// integrations that live in this workstream's scope (doctor and uninstall;
// internal/provision is owned by another workstream, so the helper cannot
// live next to the metadata types). uninstall imports this package and reuse
// the exact same classification, so a record is never counted as owned by one
// integration and as ambiguous by the other.
//
// Safety model: a persisted record is claimed as owned ONLY after every
// per-record check passes — record namespace against the installation
// namespace, map key against the recorded secret name, expected env var and
// its derived name, workspace ID against the confirmed installation
// workspace, and record metadata coherence (kind, fingerprint, status).
// Legacy, mismatched, malformed or unverifiable records are classified
// ambiguous: callers must not claim ownership for them, must not echo their
// content (names, env vars, fingerprints — unvalidated strings can carry
// injected or credential-like data) and must not suggest deleting them.

// RecordRejection categorizes why one persisted workspace-secret record
// cannot be claimed as owned by this installation. The category deliberately
// carries no record content.
type RecordRejection string

const (
	// RecordLegacy marks fixed-prefix era records: the record (or the
	// installation metadata) has no per-install namespace.
	RecordLegacy RecordRejection = "legacy"
	// RecordAmbiguous marks records that cannot be matched to this
	// installation's confirmed identity: a different namespace, a different
	// or unconfirmable workspace, or a different deployment target.
	RecordAmbiguous RecordRejection = "ambiguous"
	// RecordMalformed marks records that fail key/name, env var, kind,
	// fingerprint or status coherence checks.
	RecordMalformed RecordRejection = "malformed"
)

// OwnedSecret is one operation record that passed every per-record ownership
// validation. Name, EnvVar and Kind are safe to display: they were validated
// against the installation namespace, the expected worker env vocabulary and
// the confirmed workspace.
type OwnedSecret struct {
	Name   string
	EnvVar string
	Kind   provision.SecretOperationKind
}

// BindingClassification classifies the persisted binding record.
type BindingClassification struct {
	Present   bool
	Verified  bool            // coherent record explicitly marked verified
	Rejection RecordRejection // set when Present but not claimable ("" when coherent)
}

// BindingIntentClassification classifies the persisted binding intent. An
// intent is never an ownership or verification record, even when coherent.
type BindingIntentClassification struct {
	Present   bool
	Coherent  bool                                  // matches this installation's identity
	Status    provision.WorkspaceSecretIntentStatus // validated status, when coherent
	Rejection RecordRejection                       // set when Present but not coherent
}

// OwnershipReport is the read-only classification of the persisted
// workspace-secret metadata for one installation.
type OwnershipReport struct {
	// Namespace is the validated per-install namespace, or "" when absent or
	// invalid. Never display an unvalidated namespace.
	Namespace string
	// Owned lists the operation records that passed every per-record check.
	Owned []OwnedSecret
	// RejectedOperations counts the operation records that cannot be claimed,
	// by category.
	RejectedOperations map[RecordRejection]int
	// IntentCounts counts the coherence-checked write intents by status.
	// Intents are never ownership records; the counts only describe them.
	IntentCounts map[provision.WorkspaceSecretIntentStatus]int
	// RejectedIntents counts the write intents that failed coherence checks,
	// by category.
	RejectedIntents map[RecordRejection]int
	// Binding classifies the binding record.
	Binding BindingClassification
	// BindingIntent classifies the binding intent.
	BindingIntent BindingIntentClassification
}

// knownWorkerEnvVars mirrors the complete environment-variable vocabulary
// that config.WorkerEnv and config.RequiredBindings can emit for the managed
// worker. A record whose env var is outside this set cannot correspond to a
// secret this installer would write. Keep in sync with internal/config;
// TestKnownWorkerEnvVarsMatchesConfig guards the drift.
var knownWorkerEnvVars = map[string]bool{
	config.EnvTriggerEvents:         true,
	config.EnvTriggerActions:        true,
	config.EnvAllowedRepositories:   true,
	config.EnvAllowedTriggerAuthors: true,
	config.EnvTriggerKeyword:        true,
	config.EnvMistralModel:          true,
	config.EnvReasoningEffort:       true,
	config.EnvReviewMode:            true,
	config.EnvPostInlineComments:    true,
	config.EnvPostSummary:           true,
	config.EnvMaxChangedFiles:       true,
	config.EnvMaxContextFiles:       true,
	config.EnvMaxFileChars:          true,
	config.EnvMaxDiffChars:          true,
	config.EnvMaxFindings:           true,
	config.EnvGitHubAppID:           true,
	config.EnvGitHubAppPrivateKey:   true,
	config.EnvGitHubAppBotLogin:     true,
}

// ClassifyOwnership validates every persisted workspace-secret record against
// the installation identity and returns the classification. It is read-only
// and performs no remote call. workspaceID is the installation's CONFIRMED
// stable workspace ID ("" when none is recorded); deploymentName is the
// recorded worker deployment name ("" when absent). Records that cannot be
// validated against those identities are rejected, never guessed.
func ClassifyOwnership(meta provision.WorkspaceSecretMetadata, workspaceID, deploymentName string) OwnershipReport {
	report := OwnershipReport{
		Namespace:          meta.Namespace,
		RejectedOperations: map[RecordRejection]int{},
		IntentCounts:       map[provision.WorkspaceSecretIntentStatus]int{},
		RejectedIntents:    map[RecordRejection]int{},
	}
	namespaceInvalid := false
	if report.Namespace != "" {
		// Defense in depth: ReadWorkspaceSecretMetadata already refuses an
		// invalid namespace, but an unvalidated namespace must never be
		// displayed or trusted for comparisons.
		if err := mistralapi.ValidateWorkspaceSecretNamespace(report.Namespace); err != nil {
			report.Namespace = ""
			namespaceInvalid = true
		}
	}

	for key, op := range meta.Operations {
		if rejection := classifyOperation(key, op, report.Namespace, namespaceInvalid, workspaceID); rejection != "" {
			report.RejectedOperations[rejection]++
			continue
		}
		report.Owned = append(report.Owned, OwnedSecret{Name: op.SecretName, EnvVar: op.EnvVar, Kind: op.Kind})
	}
	sort.Slice(report.Owned, func(i, j int) bool { return report.Owned[i].Name < report.Owned[j].Name })

	for key, intent := range meta.WriteIntents {
		if rejection := classifyWriteIntent(key, intent, report.Namespace, namespaceInvalid, workspaceID); rejection != "" {
			report.RejectedIntents[rejection]++
			continue
		}
		report.IntentCounts[intent.Status]++
	}

	if meta.Binding != nil {
		report.Binding = classifyBinding(meta.Binding, report.Namespace, namespaceInvalid, workspaceID, deploymentName)
	}
	if meta.BindingIntent != nil {
		report.BindingIntent = classifyBindingIntent(meta.BindingIntent, report.Namespace, namespaceInvalid, workspaceID, deploymentName)
	}
	return report
}

// classifyOperation returns the rejection category for one operation record,
// or "" when the record passed every per-record ownership check.
func classifyOperation(key string, op provision.WorkspaceSecretOperation, namespace string, namespaceInvalid bool, workspaceID string) RecordRejection {
	if namespaceInvalid {
		return RecordMalformed
	}
	if namespace == "" || op.Namespace == "" {
		return RecordLegacy
	}
	if op.Namespace != namespace {
		return RecordAmbiguous
	}
	if workspaceID == "" || op.WorkspaceID == "" {
		// No confirmed installation workspace (or no recorded workspace on
		// the record): coherence cannot be verified, so ownership cannot be
		// claimed. An empty record workspace is additionally incoherent.
		if op.WorkspaceID == "" {
			return RecordMalformed
		}
		return RecordAmbiguous
	}
	if op.WorkspaceID != workspaceID {
		return RecordAmbiguous
	}
	if rejection := classifyNameEnv(key, op.SecretName, op.EnvVar, namespace); rejection != "" {
		return rejection
	}
	if op.Kind != provision.SecretOpCreated && op.Kind != provision.SecretOpUpdated {
		return RecordMalformed
	}
	if strings.TrimSpace(op.ValueSHA256) == "" {
		return RecordMalformed
	}
	return ""
}

// classifyWriteIntent returns the rejection category for one write intent, or
// "" when the intent is coherent with this installation. A coherent intent is
// still never an ownership record.
func classifyWriteIntent(key string, intent provision.WorkspaceSecretWriteIntent, namespace string, namespaceInvalid bool, workspaceID string) RecordRejection {
	if namespaceInvalid {
		return RecordMalformed
	}
	if namespace == "" || intent.Namespace == "" {
		return RecordLegacy
	}
	if intent.Namespace != namespace {
		return RecordAmbiguous
	}
	if intent.WorkspaceID == "" {
		return RecordMalformed
	}
	if workspaceID == "" || intent.WorkspaceID != workspaceID {
		return RecordAmbiguous
	}
	if rejection := classifyNameEnv(key, intent.SecretName, intent.EnvVar, namespace); rejection != "" {
		return rejection
	}
	if intent.Kind != provision.SecretOpCreated && intent.Kind != provision.SecretOpUpdated {
		return RecordMalformed
	}
	if strings.TrimSpace(intent.ValueSHA256) == "" {
		return RecordMalformed
	}
	switch intent.Status {
	case provision.SecretIntentInProgress, provision.SecretIntentRejected, provision.SecretIntentUncertain:
	default:
		return RecordMalformed
	}
	return ""
}

// classifyNameEnv validates the map key against the recorded secret name and
// the recorded name against the expected derivation for the env var in this
// installation's namespace.
func classifyNameEnv(key, secretName, envVar, namespace string) RecordRejection {
	if secretName != key {
		return RecordMalformed
	}
	if envVar == "" || !knownWorkerEnvVars[envVar] {
		return RecordMalformed
	}
	derived, err := mistralapi.WorkspaceSecretName(namespace, envVar)
	if err != nil || derived != secretName {
		return RecordMalformed
	}
	return ""
}

// classifyBinding validates the binding record's coherence with this
// installation. A coherent record still only claims verification when the
// record itself is marked verified.
func classifyBinding(record *provision.WorkspaceSecretBindingRecord, namespace string, namespaceInvalid bool, workspaceID, deploymentName string) BindingClassification {
	class := BindingClassification{Present: true}
	switch {
	case namespaceInvalid:
		class.Rejection = RecordMalformed
	case namespace == "" || record.Namespace == "":
		class.Rejection = RecordLegacy
	case record.Namespace != namespace:
		class.Rejection = RecordAmbiguous
	case record.WorkspaceID == "" || record.Deployment == "" || strings.TrimSpace(record.BindingsSHA256) == "" || len(record.EnvVars) == 0:
		class.Rejection = RecordMalformed
	case workspaceID == "" || record.WorkspaceID != workspaceID:
		class.Rejection = RecordAmbiguous
	case deploymentName == "" || record.Deployment != deploymentName:
		class.Rejection = RecordAmbiguous
	default:
		class.Verified = record.Verified
	}
	return class
}

// classifyBindingIntent validates the binding intent's coherence. A coherent
// intent is reported with its validated status; it remains ambiguous for
// ownership and verification purposes.
func classifyBindingIntent(intent *provision.WorkspaceSecretBindingIntent, namespace string, namespaceInvalid bool, workspaceID, deploymentName string) BindingIntentClassification {
	class := BindingIntentClassification{Present: true}
	switch {
	case namespaceInvalid:
		class.Rejection = RecordMalformed
	case namespace == "" || intent.Namespace == "":
		class.Rejection = RecordLegacy
	case intent.Namespace != namespace:
		class.Rejection = RecordAmbiguous
	case intent.WorkspaceID == "" || intent.Deployment == "" || strings.TrimSpace(intent.BindingsSHA256) == "" || strings.TrimSpace(intent.MergedSHA256) == "":
		class.Rejection = RecordMalformed
	case workspaceID == "" || intent.WorkspaceID != workspaceID:
		class.Rejection = RecordAmbiguous
	case deploymentName == "" || intent.Deployment != deploymentName:
		class.Rejection = RecordAmbiguous
	}
	if class.Rejection != "" {
		return class
	}
	switch intent.Status {
	case provision.SecretIntentInProgress, provision.SecretIntentRejected, provision.SecretIntentUncertain:
		class.Coherent = true
		class.Status = intent.Status
	default:
		class.Rejection = RecordMalformed
	}
	return class
}

// RejectedTotal sums a rejection-category map.
func RejectedTotal(counts map[RecordRejection]int) int {
	total := 0
	for _, n := range counts {
		total += n
	}
	return total
}

// DescribeRejections renders a rejection-category map as a stable
// "category: count" list for display. It contains no record content.
func DescribeRejections(counts map[RecordRejection]int) string {
	parts := make([]string, 0, len(counts))
	for category, n := range counts {
		if n > 0 {
			parts = append(parts, string(category)+": "+strconv.Itoa(n))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

package doctor

import (
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/provision"
)

const (
	testNamespace   = "0123456789abcdef0123456789abcdef"
	testWorkspaceID = "ws-1"
	testDeployment  = "mistral-review-worker"
)

// testOperation builds a fully coherent operation record for envVar.
func testOperation(t *testing.T, envVar string, kind provision.SecretOperationKind) (string, provision.WorkspaceSecretOperation) {
	t.Helper()
	name, err := mistralapi.WorkspaceSecretName(testNamespace, envVar)
	if err != nil {
		t.Fatalf("derive name for %s: %v", envVar, err)
	}
	return name, provision.WorkspaceSecretOperation{
		EnvVar:      envVar,
		SecretName:  name,
		Namespace:   testNamespace,
		Kind:        kind,
		WorkspaceID: testWorkspaceID,
		ValueSHA256: strings.Repeat("ab", 32),
		At:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Attempt:     1,
	}
}

func testMetadata(t *testing.T) provision.WorkspaceSecretMetadata {
	t.Helper()
	name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
	return provision.WorkspaceSecretMetadata{
		Namespace: testNamespace,
		Operations: map[string]provision.WorkspaceSecretOperation{
			name: op,
		},
		WriteIntents: map[string]provision.WorkspaceSecretWriteIntent{},
	}
}

func TestClassifyOwnershipCoherentRecordsAreOwned(t *testing.T) {
	meta := testMetadata(t)
	updatedName, updated := testOperation(t, config.EnvGitHubAppPrivateKey, provision.SecretOpUpdated)
	meta.Operations[updatedName] = updated

	report := ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.Namespace != testNamespace {
		t.Errorf("namespace = %q", report.Namespace)
	}
	if len(report.Owned) != 2 {
		t.Fatalf("owned = %d, want 2 (%+v)", len(report.Owned), report.Owned)
	}
	if RejectedTotal(report.RejectedOperations) != 0 {
		t.Errorf("unexpected rejections: %v", report.RejectedOperations)
	}
	kinds := map[provision.SecretOperationKind]int{}
	for _, owned := range report.Owned {
		kinds[owned.Kind]++
		if owned.Name == "" || owned.EnvVar == "" {
			t.Errorf("owned record missing validated fields: %+v", owned)
		}
	}
	if kinds[provision.SecretOpCreated] != 1 || kinds[provision.SecretOpUpdated] != 1 {
		t.Errorf("created/updated not distinguished: %v", kinds)
	}
}

func TestClassifyOwnershipShortNamespaceNeverPanicsAndWithholds(t *testing.T) {
	// A short namespace must never reach a slicing operation and must never
	// be displayed: the classifier withholds it and rejects every record.
	meta := testMetadata(t)
	meta.Namespace = "short" // invalid: not 32 lowercase hex
	name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
	op.Namespace = "short"
	meta.Operations = map[string]provision.WorkspaceSecretOperation{name: op}

	report := ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.Namespace != "" {
		t.Errorf("invalid namespace must be withheld, got %q", report.Namespace)
	}
	if len(report.Owned) != 0 {
		t.Errorf("no record may be owned under an invalid namespace: %+v", report.Owned)
	}
	if report.RejectedOperations[RecordMalformed] != 1 {
		t.Errorf("rejections = %v, want 1 malformed", report.RejectedOperations)
	}
}

func TestClassifyOwnershipCrossWorkspaceRecordsAreAmbiguous(t *testing.T) {
	meta := testMetadata(t)
	name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
	op.WorkspaceID = "ws-OTHER"
	meta.Operations = map[string]provision.WorkspaceSecretOperation{name: op}

	report := ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if len(report.Owned) != 0 {
		t.Errorf("cross-workspace record must not be owned: %+v", report.Owned)
	}
	if report.RejectedOperations[RecordAmbiguous] != 1 {
		t.Errorf("rejections = %v, want 1 ambiguous", report.RejectedOperations)
	}
}

func TestClassifyOwnershipUnconfirmedWorkspaceIsAmbiguous(t *testing.T) {
	// Records exist but the installation has no confirmed workspace ID:
	// coherence cannot be verified, so nothing is claimable.
	meta := testMetadata(t)
	report := ClassifyOwnership(meta, "", testDeployment)
	if len(report.Owned) != 0 {
		t.Errorf("records without a confirmed workspace must not be owned: %+v", report.Owned)
	}
	if report.RejectedOperations[RecordAmbiguous] != 1 {
		t.Errorf("rejections = %v, want 1 ambiguous", report.RejectedOperations)
	}
}

func TestClassifyOwnershipLegacyRecords(t *testing.T) {
	// Record without a per-install namespace (fixed-prefix era).
	meta := testMetadata(t)
	name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
	op.Namespace = ""
	meta.Operations = map[string]provision.WorkspaceSecretOperation{name: op}
	report := ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.RejectedOperations[RecordLegacy] != 1 || len(report.Owned) != 0 {
		t.Errorf("legacy record handling wrong: owned=%v rejected=%v", report.Owned, report.RejectedOperations)
	}

	// Installation metadata without any namespace: every record is legacy.
	meta2 := testMetadata(t)
	meta2.Namespace = ""
	report2 := ClassifyOwnership(meta2, testWorkspaceID, testDeployment)
	if report2.Namespace != "" {
		t.Errorf("namespace = %q, want empty", report2.Namespace)
	}
	if report2.RejectedOperations[RecordLegacy] != 1 || len(report2.Owned) != 0 {
		t.Errorf("legacy metadata handling wrong: owned=%v rejected=%v", report2.Owned, report2.RejectedOperations)
	}
}

func TestClassifyOwnershipNamespaceMismatchIsAmbiguous(t *testing.T) {
	meta := testMetadata(t)
	name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
	op.Namespace = "ffffffffffffffffffffffffffffffff"
	meta.Operations = map[string]provision.WorkspaceSecretOperation{name: op}
	report := ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.RejectedOperations[RecordAmbiguous] != 1 || len(report.Owned) != 0 {
		t.Errorf("cross-namespace record handling wrong: owned=%v rejected=%v", report.Owned, report.RejectedOperations)
	}
}

func TestClassifyOwnershipMalformedRecords(t *testing.T) {
	// Each case builds one operation record that violates exactly one
	// per-record coherence check; none may be claimed as owned.
	cases := map[string]func(t *testing.T) provision.WorkspaceSecretMetadata{
		"key/name mismatch": func(t *testing.T) provision.WorkspaceSecretMetadata {
			meta := testMetadata(t)
			name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
			delete(meta.Operations, name)
			meta.Operations["mistral-review-"+testNamespace+"-other-name"] = op
			return meta
		},
		"unknown env var": func(t *testing.T) provision.WorkspaceSecretMetadata {
			meta := testMetadata(t)
			name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
			op.EnvVar = "NOT_A_WORKER_ENV"
			meta.Operations[name] = op
			return meta
		},
		"name/env derivation mismatch": func(t *testing.T) provision.WorkspaceSecretMetadata {
			meta := testMetadata(t)
			_, op := testOperation(t, config.EnvGitHubAppPrivateKey, provision.SecretOpCreated)
			// Name derived for GITHUB_APP_ID but env claims the private key.
			op.SecretName = "mistral-review-" + testNamespace + "-github-app-id"
			meta.Operations = map[string]provision.WorkspaceSecretOperation{op.SecretName: op}
			return meta
		},
		"invalid kind": func(t *testing.T) provision.WorkspaceSecretMetadata {
			meta := testMetadata(t)
			name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
			op.Kind = "deleted"
			meta.Operations[name] = op
			return meta
		},
		"empty fingerprint": func(t *testing.T) provision.WorkspaceSecretMetadata {
			meta := testMetadata(t)
			name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
			op.ValueSHA256 = "  "
			meta.Operations[name] = op
			return meta
		},
		"empty record workspace": func(t *testing.T) provision.WorkspaceSecretMetadata {
			meta := testMetadata(t)
			name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
			op.WorkspaceID = ""
			meta.Operations[name] = op
			return meta
		},
		"empty env var": func(t *testing.T) provision.WorkspaceSecretMetadata {
			meta := testMetadata(t)
			name, op := testOperation(t, config.EnvGitHubAppID, provision.SecretOpCreated)
			op.EnvVar = ""
			meta.Operations[name] = op
			return meta
		},
	}
	for label, build := range cases {
		t.Run(label, func(t *testing.T) {
			report := ClassifyOwnership(build(t), testWorkspaceID, testDeployment)
			if len(report.Owned) != 0 {
				t.Errorf("malformed record must not be owned: %+v", report.Owned)
			}
			if report.RejectedOperations[RecordMalformed] != 1 {
				t.Errorf("rejections = %v, want exactly 1 malformed", report.RejectedOperations)
			}
		})
	}
}

func TestClassifyOwnershipIntents(t *testing.T) {
	meta := testMetadata(t)
	intentName, err := mistralapi.WorkspaceSecretName(testNamespace, config.EnvTriggerKeyword)
	if err != nil {
		t.Fatal(err)
	}
	base := provision.WorkspaceSecretWriteIntent{
		EnvVar:      config.EnvTriggerKeyword,
		SecretName:  intentName,
		Namespace:   testNamespace,
		Kind:        provision.SecretOpCreated,
		WorkspaceID: testWorkspaceID,
		ValueSHA256: strings.Repeat("cd", 32),
		Status:      provision.SecretIntentUncertain,
		At:          time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		Attempt:     1,
	}
	meta.WriteIntents[intentName] = base

	report := ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.IntentCounts[provision.SecretIntentUncertain] != 1 {
		t.Errorf("coherent uncertain intent not counted: %v", report.IntentCounts)
	}
	if RejectedTotal(report.RejectedIntents) != 0 {
		t.Errorf("unexpected intent rejections: %v", report.RejectedIntents)
	}

	// Cross-workspace intent: rejected, never counted as this install's.
	crossWorkspace := base
	crossWorkspace.WorkspaceID = "ws-OTHER"
	meta.WriteIntents[intentName] = crossWorkspace
	report = ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.RejectedIntents[RecordAmbiguous] != 1 || len(report.IntentCounts) != 0 {
		t.Errorf("cross-workspace intent handling wrong: counts=%v rejected=%v", report.IntentCounts, report.RejectedIntents)
	}

	// Invalid status: malformed.
	badStatus := base
	badStatus.Status = "applied"
	meta.WriteIntents[intentName] = badStatus
	report = ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.RejectedIntents[RecordMalformed] != 1 {
		t.Errorf("invalid-status intent handling wrong: %v", report.RejectedIntents)
	}

	// Legacy intent (no namespace): rejected as legacy.
	legacy := base
	legacy.Namespace = ""
	meta.WriteIntents[intentName] = legacy
	report = ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.RejectedIntents[RecordLegacy] != 1 {
		t.Errorf("legacy intent handling wrong: %v", report.RejectedIntents)
	}
}

func TestClassifyOwnershipBindingRecord(t *testing.T) {
	coherent := func() *provision.WorkspaceSecretBindingRecord {
		return &provision.WorkspaceSecretBindingRecord{
			Deployment:     testDeployment,
			WorkspaceID:    testWorkspaceID,
			Namespace:      testNamespace,
			BindingsSHA256: strings.Repeat("ef", 32),
			MergedSHA256:   strings.Repeat("01", 32),
			EnvVars:        []string{config.EnvGitHubAppID},
			At:             time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Verified:       true,
		}
	}

	// Coherent and verified: claimable.
	meta := testMetadata(t)
	meta.Binding = coherent()
	report := ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if !report.Binding.Present || !report.Binding.Verified || report.Binding.Rejection != "" {
		t.Errorf("coherent verified binding misclassified: %+v", report.Binding)
	}

	// Coherent but not verified: present, not claimable as verified, no rejection.
	meta.Binding = coherent()
	meta.Binding.Verified = false
	report = ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if !report.Binding.Present || report.Binding.Verified || report.Binding.Rejection != "" {
		t.Errorf("unverified coherent binding misclassified: %+v", report.Binding)
	}

	// Cross-workspace binding record: ambiguous, never displayed as verified.
	meta.Binding = coherent()
	meta.Binding.WorkspaceID = "ws-OTHER"
	report = ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.Binding.Rejection != RecordAmbiguous || report.Binding.Verified {
		t.Errorf("cross-workspace binding misclassified: %+v", report.Binding)
	}

	// Different deployment target: ambiguous.
	meta.Binding = coherent()
	meta.Binding.Deployment = "other-deployment"
	report = ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.Binding.Rejection != RecordAmbiguous {
		t.Errorf("cross-deployment binding misclassified: %+v", report.Binding)
	}

	// Legacy binding record (no namespace): legacy.
	meta.Binding = coherent()
	meta.Binding.Namespace = ""
	report = ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.Binding.Rejection != RecordLegacy {
		t.Errorf("legacy binding misclassified: %+v", report.Binding)
	}

	// Malformed binding record (empty fingerprint): malformed.
	meta.Binding = coherent()
	meta.Binding.BindingsSHA256 = ""
	report = ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.Binding.Rejection != RecordMalformed {
		t.Errorf("malformed binding misclassified: %+v", report.Binding)
	}
}

func TestClassifyOwnershipBindingIntent(t *testing.T) {
	coherent := func() *provision.WorkspaceSecretBindingIntent {
		return &provision.WorkspaceSecretBindingIntent{
			Deployment:     testDeployment,
			WorkspaceID:    testWorkspaceID,
			Namespace:      testNamespace,
			BindingsSHA256: strings.Repeat("ef", 32),
			MergedSHA256:   strings.Repeat("01", 32),
			EnvVars:        []string{config.EnvGitHubAppID},
			Status:         provision.SecretIntentUncertain,
			At:             time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Attempt:        1,
		}
	}

	meta := testMetadata(t)
	meta.BindingIntent = coherent()
	report := ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if !report.BindingIntent.Present || !report.BindingIntent.Coherent || report.BindingIntent.Status != provision.SecretIntentUncertain {
		t.Errorf("coherent binding intent misclassified: %+v", report.BindingIntent)
	}

	meta.BindingIntent = coherent()
	meta.BindingIntent.WorkspaceID = "ws-OTHER"
	report = ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.BindingIntent.Coherent || report.BindingIntent.Rejection != RecordAmbiguous {
		t.Errorf("cross-workspace binding intent misclassified: %+v", report.BindingIntent)
	}

	meta.BindingIntent = coherent()
	meta.BindingIntent.Status = "applied"
	report = ClassifyOwnership(meta, testWorkspaceID, testDeployment)
	if report.BindingIntent.Coherent || report.BindingIntent.Rejection != RecordMalformed {
		t.Errorf("invalid-status binding intent misclassified: %+v", report.BindingIntent)
	}
}

func TestDescribeRejectionsStableAndContentFree(t *testing.T) {
	counts := map[RecordRejection]int{RecordMalformed: 2, RecordLegacy: 1, RecordAmbiguous: 3}
	got := DescribeRejections(counts)
	want := "ambiguous: 3, legacy: 1, malformed: 2"
	if got != want {
		t.Errorf("DescribeRejections = %q, want %q", got, want)
	}
	if RejectedTotal(counts) != 6 {
		t.Errorf("RejectedTotal = %d, want 6", RejectedTotal(counts))
	}
}

// TestKnownWorkerEnvVarsMatchesConfig guards the vocabulary drift between
// this package's known-env set and the bindings config can actually emit.
func TestKnownWorkerEnvVarsMatchesConfig(t *testing.T) {
	a := config.DefaultAnswers()
	a.TriggerEvents = []string{config.EventPullRequest}
	a.TriggerActions = []string{"opened"}
	a.Model = "some-other-model"
	a.ReasoningEffort = "low"
	a.ReviewMode = "security"
	a.PostInlineComments = false
	a.PostSummary = false
	a.MaxChangedFiles = 1
	a.MaxContextFiles = 1
	a.MaxFileChars = 1000
	a.MaxDiffChars = 4000
	a.MaxFindings = 1

	emitted := map[string]bool{}
	for _, binding := range a.RequiredBindings("other-app[bot]", "@other-app") {
		emitted[binding.EnvVar] = true
	}
	if len(emitted) != len(knownWorkerEnvVars) {
		t.Errorf("vocabulary size mismatch: config emits %d, known set has %d\nemitted: %v\nknown: %v",
			len(emitted), len(knownWorkerEnvVars), emitted, knownWorkerEnvVars)
	}
	for envVar := range emitted {
		if !knownWorkerEnvVars[envVar] {
			t.Errorf("config emits %s but the known set does not contain it", envVar)
		}
	}
	for envVar := range knownWorkerEnvVars {
		if !emitted[envVar] {
			t.Errorf("known set contains %s but config never emits it", envVar)
		}
	}
}

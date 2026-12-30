// Automatic workspace secret provisioning (issue #12).
//
// This file is self-contained on purpose: provision.go and state.go are owned
// by another workstream, so everything here lives in new files and persists
// its typed per-operation metadata through the non-sensitive State.Config
// map (seam documented in docs/workspace-secrets.md — no edit to state.go is
// required for it to work).
//
// Safety model (details and verified endpoints: docs/workspace-secrets.md):
//   - Every secret name carries the installation namespace prefix
//     ("mistral-review-", see config.SecretName) and is validated against the
//     documented charset/limits before anything is sent.
//   - The documented API has NO list/read endpoint for workspace secrets
//     (values are write-only), so ownership is tracked locally: each
//     successful write is recorded individually, immediately, with a one-way
//     SHA-256 fingerprint of the value. On resume, a recorded name with a
//     matching fingerprint is skipped without any remote call; a recorded
//     name whose desired value changed is an update of a resource this
//     installer owns and requires an explicit confirmation; an unrecorded
//     name may collide with someone else's secret, so it is written only
//     after an explicit informed confirmation — never silently.
//   - The webhook signing secret and the temporary Mistral provisioning key
//     are never written as workspace secrets (guarded in
//     desiredWorkspaceSecrets).
//   - Bindings are applied with a read-merge-write PATCH that preserves
//     unrelated existing bindings (unknown fields included) and is verified
//     by read-back whenever the best-effort GET contract allows it.
//   - No value ever appears in errors, logs, UI messages or persisted
//     metadata: only names, env var names, fingerprints and timestamps.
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
	"github.com/mistral-review/cli/internal/state"
)

// SecretOperationKind classifies one recorded operation on one workspace
// secret.
type SecretOperationKind string

const (
	// SecretOpCreated records the first write of a name by this installer.
	// Remote existence could not be verified (no documented list endpoint);
	// the write happened behind an explicit user confirmation.
	SecretOpCreated SecretOperationKind = "created"
	// SecretOpUpdated records a new version set on a name this installer
	// already owns (recorded operation with a different value fingerprint).
	SecretOpUpdated SecretOperationKind = "updated"
)

// WorkspaceSecretOperation is the typed per-operation metadata persisted for
// every workspace secret value this installer writes. It contains NO secret
// value: only the secret name, the env var it feeds, a one-way SHA-256
// fingerprint of the value written, the workspace, the outcome and when it
// happened. Low-entropy values (e.g. the GitHub App ID) are already persisted
// in plaintext elsewhere in state.json by design; fingerprinting them adds no
// exposure, and high-entropy values (the PEM) are one-way digests.
type WorkspaceSecretOperation struct {
	EnvVar      string              `json:"envVar"`
	SecretName  string              `json:"secretName"`
	Kind        SecretOperationKind `json:"kind"`
	WorkspaceID string              `json:"workspaceId"`
	ValueSHA256 string              `json:"valueSha256"`
	At          time.Time           `json:"at"`
	Attempt     int                 `json:"attempt"`
	Note        string              `json:"note,omitempty"`
}

// WorkspaceSecretBindingRecord is the typed metadata of one spec.secrets
// binding application on a deployment. BindingsSHA256 fingerprints the
// canonical required-binding list so a resume can skip an unchanged PATCH.
type WorkspaceSecretBindingRecord struct {
	Deployment     string    `json:"deployment"`
	WorkspaceID    string    `json:"workspaceId"`
	BindingsSHA256 string    `json:"bindingsSha256"`
	EnvVars        []string  `json:"envVars"`
	At             time.Time `json:"at"`
	Verified       bool      `json:"verified"`
	Note           string    `json:"note,omitempty"`
}

// State.Config seam keys holding the metadata above. state.go is owned by
// another workstream; these keys need no edit there and round-trip through
// state.json like every other Config entry. See docs/workspace-secrets.md
// for the optional promotion to typed state fields.
const (
	secretOpsConfigKey     = "workspaceSecretOperations"
	secretBindingConfigKey = "workspaceSecretBinding"
)

// secretNamespacePrefix is the installation namespace every provisioned
// secret name must carry (config.SecretName derives names with this prefix).
const secretNamespacePrefix = "mistral-review-"

// secretValueFingerprint returns the one-way SHA-256 hex fingerprint of a
// value. It is used to detect "same value as recorded" on resume without
// persisting the value itself.
func secretValueFingerprint(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// loadSecretOperations reads the recorded per-secret operations from the
// state Config seam. It fails closed on corrupted metadata: treating it as
// "no record" would make the collision gates fire on names this installer
// already owns and could overwrite them.
func (e *Engine) loadSecretOperations() (map[string]WorkspaceSecretOperation, error) {
	ops := map[string]WorkspaceSecretOperation{}
	raw, ok := e.st.Config[secretOpsConfigKey]
	if !ok || raw == nil {
		return ops, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("secrets: cannot read the recorded secret-operations metadata: %w", err)
	}
	if err := json.Unmarshal(data, &ops); err != nil {
		return nil, fmt.Errorf("secrets: the recorded secret-operations metadata in %s is corrupted (%v); refusing to provision — repair or remove the %q key in %s and rerun",
			e.deps.Store.Dir()+"/"+state.StateFile, err, secretOpsConfigKey, e.deps.Store.Dir()+"/"+state.StateFile)
	}
	return ops, nil
}

// saveSecretOperation records one operation and persists the state
// immediately, so a crash afterwards leaves a resumable record.
func (e *Engine) saveSecretOperation(op WorkspaceSecretOperation) error {
	ops, err := e.loadSecretOperations()
	if err != nil {
		return err
	}
	ops[op.SecretName] = op
	e.st.Config[secretOpsConfigKey] = ops
	return e.save()
}

// loadSecretBindingRecord reads the recorded binding application, if any.
// Fail-closed on corrupted metadata, like loadSecretOperations.
func (e *Engine) loadSecretBindingRecord() (*WorkspaceSecretBindingRecord, error) {
	raw, ok := e.st.Config[secretBindingConfigKey]
	if !ok || raw == nil {
		return nil, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("secrets: cannot read the recorded binding metadata: %w", err)
	}
	var rec WorkspaceSecretBindingRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("secrets: the recorded binding metadata in %s is corrupted (%v); refusing to provision — repair or remove the %q key and rerun",
			e.deps.Store.Dir()+"/"+state.StateFile, err, secretBindingConfigKey)
	}
	return &rec, nil
}

// saveSecretBindingRecord records one binding application and persists.
func (e *Engine) saveSecretBindingRecord(rec WorkspaceSecretBindingRecord) error {
	e.st.Config[secretBindingConfigKey] = rec
	return e.save()
}

// desiredSecret is one workspace secret the worker needs: its binding and
// the exact value to write.
type desiredSecret struct {
	binding config.Binding
	value   string
}

// desiredWorkspaceSecrets builds and validates the complete desired set of
// workspace secrets. It performs NO remote call and shows NO prompt: every
// problem is returned before anything is written or confirmed.
func (e *Engine) desiredWorkspaceSecrets(workspaceID string) ([]desiredSecret, error) {
	if err := mistralapi.ValidateWorkspaceID(workspaceID); err != nil {
		return nil, fmt.Errorf("secrets: %w", err)
	}
	if e.deps.Mistral == nil || e.deps.Mistral.APIKey == "" {
		return nil, fmt.Errorf("secrets: MISTRAL_API_KEY is not set; refusing to provision")
	}
	if e.st.Resources.DeploymentName == "" {
		return nil, fmt.Errorf("secrets: no deployment name recorded; refusing to provision workspace secrets before the deploy step recorded its target")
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
	a := e.answers()
	if problems := a.Validate(); len(problems) > 0 {
		return nil, fmt.Errorf("secrets: the recorded configuration is invalid: %s", strings.Join(problems, "; "))
	}
	botLogin := e.st.Resources.BotLogin
	keyword := e.st.Resources.TriggerKeyword
	if botLogin == "" {
		botLogin = config.BotLogin(e.creds.GitHubAppSlug)
		keyword = config.TriggerKeyword(e.creds.GitHubAppSlug)
	}
	bindings := a.RequiredBindings(botLogin, keyword)
	env := a.WorkerEnv(botLogin, keyword)

	// Values that must never be stored as workspace secrets: the temporary
	// Mistral provisioning key and the GitHub App credentials that stay out
	// of the worker (webhook signing secret, client secret). The PEM is
	// deliberately NOT forbidden: it is the GITHUB_APP_PRIVATE_KEY binding.
	forbidden := []string{e.deps.Mistral.APIKey, e.creds.WebhookSecret, e.creds.ClientSecret}

	out := make([]desiredSecret, 0, len(bindings))
	seen := map[string]string{} // secret name -> env var
	for _, b := range bindings {
		if !strings.HasPrefix(b.SecretName, secretNamespacePrefix) {
			return nil, fmt.Errorf("secrets: refusing to write secret %q for env %s: it is outside the installation namespace %q", b.SecretName, b.EnvVar, secretNamespacePrefix)
		}
		if err := mistralapi.ValidateWorkspaceSecretName(b.SecretName); err != nil {
			return nil, fmt.Errorf("secrets: %w", err)
		}
		if prev, dup := seen[b.SecretName]; dup {
			return nil, fmt.Errorf("secrets: env vars %s and %s map to the same secret name %q; refusing ambiguous writes", prev, b.EnvVar, b.SecretName)
		}
		seen[b.SecretName] = b.EnvVar
		var value string
		switch b.EnvVar {
		case config.EnvGitHubAppID:
			value = strconv.FormatInt(appID, 10)
		case config.EnvGitHubAppPrivateKey:
			value = e.creds.PEM
		default:
			v, ok := env[b.EnvVar]
			if !ok {
				return nil, fmt.Errorf("secrets: no value available for env var %s (secret %q)", b.EnvVar, b.SecretName)
			}
			value = v
		}
		if value == "" {
			return nil, fmt.Errorf("secrets: refusing to write an empty value for env var %s (secret %q)", b.EnvVar, b.SecretName)
		}
		if len(value) > mistralapi.MaxWorkspaceSecretValueBytes {
			return nil, fmt.Errorf("secrets: value for env var %s (secret %q) exceeds the documented %d byte limit", b.EnvVar, b.SecretName, mistralapi.MaxWorkspaceSecretValueBytes)
		}
		for _, f := range forbidden {
			if f != "" && value == f {
				return nil, fmt.Errorf("secrets: refusing to bind env var %s (secret %q): its value is a credential that must never be stored as a workspace secret (provisioning key or GitHub App secret)", b.EnvVar, b.SecretName)
			}
		}
		out = append(out, desiredSecret{binding: b, value: value})
	}
	return out, nil
}

// bindingsFingerprint fingerprints the canonical required-binding list
// (env var + reference, sorted) so a resume can detect an unchanged PATCH.
func bindingsFingerprint(bindings []config.Binding) string {
	lines := make([]string, 0, len(bindings))
	for _, b := range bindings {
		lines = append(lines, b.EnvVar+"="+b.Reference())
	}
	sort.Strings(lines)
	return secretValueFingerprint(strings.Join(lines, "\n"))
}

// envVarNames returns the sorted env var names of a binding list.
func envVarNames(bindings []config.Binding) []string {
	names := make([]string, 0, len(bindings))
	for _, b := range bindings {
		names = append(names, b.EnvVar)
	}
	sort.Strings(names)
	return names
}

// pendingSecretWrite is one classified write: a desired secret plus the
// operation kind it will record.
type pendingSecretWrite struct {
	desired desiredSecret
	kind    SecretOperationKind
}

// provisionWorkspaceSecrets implements issue #12: safe automatic provisioning
// of the workspace secrets the worker needs, plus their spec.secrets bindings
// on the recorded deployment.
//
// It is meant to be called from the secrets step, inside
// runStep(ctx, StepSecrets, ...) so the remote-call marker and the ambiguity
// guards apply; it marks StepSecrets itself before the first remote write.
// workspaceID is the stable confirmed workspace ID resolved by the caller
// (issue #11); it is validated for path safety, never guessed here.
//
// Phases:
//  1. fail-fast local validation of every name and value (no remote call,
//     no prompt);
//  2. local classification against the recorded per-operation metadata —
//     when nothing changed, the method returns without any remote call;
//  3. read-only GET of the recorded deployment: an incoherent target name
//     stops everything BEFORE any write;
//  4. explicit confirmation gates, then one PUT per secret that is not
//     already recorded with the same value fingerprint, each recorded
//     individually immediately after success;
//  5. read-merge-write PATCH of spec.secrets preserving unrelated bindings,
//     verified by read-back whenever the best-effort GET allows it.
//
// No secret value ever appears in errors, logs, UI messages or persisted
// metadata. The webhook signing secret and the Mistral provisioning key are
// never written. Deployments are never restarted automatically: after a value
// change the user is told to restart in Studio (a running worker keeps the
// value it started with, per the documented rotation semantics).
func (e *Engine) provisionWorkspaceSecrets(ctx context.Context, workspaceID string) error {
	desired, err := e.desiredWorkspaceSecrets(workspaceID)
	if err != nil {
		return err
	}
	ops, err := e.loadSecretOperations()
	if err != nil {
		return err
	}
	bindingRec, err := e.loadSecretBindingRecord()
	if err != nil {
		return err
	}
	depName := e.st.Resources.DeploymentName
	attempt := e.deps.Store.Step(e.st, StepSecrets).Attempts

	if e.ambiguous(StepSecrets) {
		e.deps.UI.Show(ctx, "A previous secrets attempt ended ambiguously (failed or interrupted after remote calls). Reconciling from the recorded per-operation metadata: secrets with a recorded matching write are skipped without a remote call; every other name requires explicit confirmation again before any write.")
	}

	// Phase 2: local classification.
	var firstWrites, updates []pendingSecretWrite
	for _, d := range desired {
		fp := secretValueFingerprint(d.value)
		if op, ok := ops[d.binding.SecretName]; ok && op.WorkspaceID == workspaceID {
			if op.ValueSHA256 == fp {
				continue // recorded with this exact value: skip, no remote call
			}
			updates = append(updates, pendingSecretWrite{desired: d, kind: SecretOpUpdated})
		} else {
			firstWrites = append(firstWrites, pendingSecretWrite{desired: d, kind: SecretOpCreated})
		}
	}
	required := make([]config.Binding, 0, len(desired))
	for _, d := range desired {
		required = append(required, d.binding)
	}
	bindingFP := bindingsFingerprint(required)
	bindingCurrent := bindingRec != nil && bindingRec.Deployment == depName &&
		bindingRec.WorkspaceID == workspaceID && bindingRec.BindingsSHA256 == bindingFP

	if len(firstWrites) == 0 && len(updates) == 0 && bindingCurrent {
		e.deps.UI.Show(ctx, fmt.Sprintf("Workspace secrets and bindings for deployment %q are already provisioned and unchanged — nothing to do.", depName))
		return nil
	}

	// Phase 3: read-only GET of the recorded deployment. An incoherent
	// target name stops everything before any write; a failed or unreadable
	// GET only blocks the binding phase (values are workspace-scoped).
	dep, getErr := e.deps.Mistral.GetDeployment(ctx, depName)
	bindingsKnown := false
	if getErr == nil {
		if dep.Name != "" && dep.Name != depName {
			return fmt.Errorf("secrets: the deployment read-back names %q but the recorded target is %q; refusing to write anything on an incoherent target — verify the deployment in Studio", dep.Name, depName)
		}
		bindingsKnown = dep.SecretsPresent
	}

	// Phase 4: confirmation gates, then the value writes.
	if len(firstWrites) > 0 {
		names := describePendingWrites(firstWrites)
		ok, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Automatic provisioning will write %d workspace secret(s) in workspace %s:\n%s\n\nWriting a name that already exists sets a NEW VERSION on that secret: the previous value stops resolving, and values are write-only — the documented API offers no way to list or read existing secrets, so the installer cannot verify these names are free. Confirm only if you accept writing these exact names (Studio > Secrets Manager shows the current names).", len(firstWrites), workspaceID, names))
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("secrets: provisioning refused for:\n%s\nNo value was written. Remedy: create, rename or delete the conflicting secrets in Studio > Secrets Manager, then rerun", names)
		}
	}
	if len(updates) > 0 {
		names := describePendingWrites(updates)
		ok, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Workspace secret(s) previously written by this installer now have a different desired value:\n%s\n\nSetting a new version replaces the value the worker resolves at its next start; the running worker keeps the old value until the deployment restarts. Confirm setting new versions on these exact names.", names))
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("secrets: update refused for:\n%s\nNo value was written. Remedy: reconcile the desired values or the existing secrets in Studio > Secrets Manager, then rerun", names)
		}
	}

	wrote := false
	if len(firstWrites)+len(updates) > 0 {
		if err := e.markRemoteCall(StepSecrets); err != nil {
			return err
		}
		queue := make([]pendingSecretWrite, 0, len(firstWrites)+len(updates))
		queue = append(queue, firstWrites...)
		queue = append(queue, updates...)
		for _, w := range queue {
			name := w.desired.binding.SecretName
			if err := e.deps.Mistral.PutWorkspaceSecret(ctx, workspaceID, name, w.desired.value); err != nil {
				return fmt.Errorf("secrets: writing workspace secret %q (env %s) failed: %w — no further secret is written; already-recorded operations are kept so a rerun resumes safely. On a 403 the API key needs the Developer workspace role (Studio > Secrets Manager)", name, w.desired.binding.EnvVar, err)
			}
			note := "remote existence not verifiable (no documented list endpoint); write confirmed by the user"
			if w.kind == SecretOpUpdated {
				note = "new version on a name recorded as owned by this installer; change confirmed by the user"
			}
			op := WorkspaceSecretOperation{
				EnvVar:      w.desired.binding.EnvVar,
				SecretName:  name,
				Kind:        w.kind,
				WorkspaceID: workspaceID,
				ValueSHA256: secretValueFingerprint(w.desired.value),
				At:          e.deps.Now(),
				Attempt:     attempt,
				Note:        note,
			}
			if err := e.saveSecretOperation(op); err != nil {
				return fmt.Errorf("secrets: workspace secret %q was written but its operation could not be persisted: %w — the outcome is ambiguous; reconcile in Studio > Secrets Manager before rerunning", name, err)
			}
			wrote = true
			e.log("step %s: wrote workspace secret %s (env %s, %s)", StepSecrets, name, w.desired.binding.EnvVar, w.kind)
		}
	}

	// Phase 5: bindings.
	if bindingCurrent {
		// References are unchanged; only values moved. Tell the user about
		// the documented restart semantics — never restart automatically.
		if wrote {
			e.deps.UI.Show(ctx, fmt.Sprintf("Secret value(s) changed; the binding list is unchanged. A running worker keeps the value it started with: restart the deployment in Studio (Deployments > %s) so it resolves the new versions. The installer does not restart deployments automatically.", depName))
		}
		return nil
	}
	if getErr != nil || !bindingsKnown {
		// Values are provisioned and recorded above; only the binding is
		// blocked, so the manual fallback covers exactly that resource.
		reason := "the existing bindings could not be read"
		if getErr == nil {
			reason = "the existing bindings list is absent or unreadable"
		}
		e.deps.UI.Show(ctx, "Secret values were provisioned automatically; only the binding falls back to Studio because "+reason+".")
		return e.manualSecrets(ctx, depName, required, reason)
	}

	merged := mergeBindings(dep.Secrets, required)
	names := make([]string, 0, len(merged))
	for _, b := range merged {
		names = append(names, mistralapi.BindingEnvVar(b))
	}
	ok, err := e.deps.UI.Confirm(ctx, fmt.Sprintf("Bind these environment variables on deployment %q: %s. The PATCH replaces the whole spec.secrets list; unrelated existing bindings are preserved unchanged (read-merge-write, unknown fields included). Confirm the target deployment %q?", depName, strings.Join(names, ", "), depName))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("secrets: binding refused by user; no PATCH was sent. Remedy: bind the missing secrets manually in Studio > Deployments > %s", depName)
	}
	if err := e.markRemoteCall(StepSecrets); err != nil {
		return err
	}
	if err := e.deps.Mistral.PatchDeploymentSecrets(ctx, depName, merged); err != nil {
		return fmt.Errorf("secrets: applying the bindings on deployment %q failed: %w", depName, err)
	}

	// Verify by read-back whenever the best-effort GET contract allows it.
	verified := false
	note := ""
	post, vErr := e.deps.Mistral.GetDeployment(ctx, depName)
	switch {
	case vErr != nil:
		note = "post-PATCH read-back failed; bindings applied but not verified"
	case !post.SecretsPresent:
		note = "post-PATCH read-back returned no well-formed bindings list; bindings applied but not verified"
	default:
		if err := verifyAppliedBindings(dep.Secrets, post.Secrets, required); err != nil {
			return fmt.Errorf("secrets: the bindings were sent but the read-back verification failed: %v — check Studio > Deployments > %s before continuing", err, depName)
		}
		verified = true
	}
	rec := WorkspaceSecretBindingRecord{
		Deployment:     depName,
		WorkspaceID:    workspaceID,
		BindingsSHA256: bindingFP,
		EnvVars:        envVarNames(required),
		At:             e.deps.Now(),
		Verified:       verified,
		Note:           note,
	}
	if err := e.saveSecretBindingRecord(rec); err != nil {
		return fmt.Errorf("secrets: the bindings were applied on %q but the operation could not be persisted: %w — the outcome is ambiguous; reconcile before rerunning", depName, err)
	}
	if wrote {
		e.deps.UI.Show(ctx, fmt.Sprintf("Secret value(s) were written. A running worker keeps the value it started with: restart the deployment in Studio (Deployments > %s) so it resolves the new versions. The installer does not restart deployments automatically.", depName))
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Workspace secrets provisioned and bound on deployment %q.", depName))
	return nil
}

// describePendingWrites renders the confirmation-gate list: secret names and
// env vars only, never values.
func describePendingWrites(writes []pendingSecretWrite) string {
	lines := make([]string, 0, len(writes))
	for _, w := range writes {
		lines = append(lines, fmt.Sprintf("- %s (env %s)", w.desired.binding.SecretName, w.desired.binding.EnvVar))
	}
	return strings.Join(lines, "\n")
}

// verifyAppliedBindings checks a post-PATCH read-back: every required
// binding is present with its exact reference, and every UNRELATED
// pre-existing binding survived semantically unchanged (unknown fields
// included). Bindings the installer owns are normalized by the merge, so
// they are checked for presence and reference only.
func verifyAppliedBindings(pre, post []json.RawMessage, required []config.Binding) error {
	requiredEnv := map[string]config.Binding{}
	for _, b := range required {
		requiredEnv[b.EnvVar] = b
	}
	postByEnv := map[string]json.RawMessage{}
	for _, raw := range post {
		name := mistralapi.BindingEnvVar(raw)
		if name == "" {
			return fmt.Errorf("the read-back contains a malformed binding entry")
		}
		postByEnv[name] = raw
	}
	for _, b := range required {
		raw, ok := postByEnv[b.EnvVar]
		if !ok {
			return fmt.Errorf("required binding %s is missing from the read-back", b.EnvVar)
		}
		var got struct {
			Reference string `json:"reference"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			return fmt.Errorf("required binding %s is malformed in the read-back", b.EnvVar)
		}
		if got.Reference != b.Reference() {
			return fmt.Errorf("required binding %s has reference %q, expected %q", b.EnvVar, got.Reference, b.Reference())
		}
	}
	for _, raw := range pre {
		name := mistralapi.BindingEnvVar(raw)
		if name == "" {
			continue // the pre list was validated by GetDeployment; defensive
		}
		if _, owned := requiredEnv[name]; owned {
			continue // installer-owned bindings are normalized by the merge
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

// jsonSemanticallyEqual compares two raw JSON objects by value, so key order
// and whitespace do not matter but every field (known or unknown) does.
func jsonSemanticallyEqual(a, b json.RawMessage) bool {
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

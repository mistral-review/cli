package provision

import (
	"context"
	"fmt"
	"strings"

	"github.com/mistral-review/cli/internal/mistralapi"
)

// automaticSecretActivity describes what the documented worker fields prove
// about a target. awaitingInitial is deliberately different from active: a
// new deployment can need its first secrets and bindings before any worker
// can register and heartbeat.
type automaticSecretActivity struct {
	awaitingInitial bool
}

// workerRegistrationPendingError is a resumable stop, not a successful
// secrets result. The bindings have already been read back when this error is
// produced; only the external worker registration is still missing.
type workerRegistrationPendingError struct {
	deployment string
}

func (e *workerRegistrationPendingError) Error() string {
	return fmt.Sprintf("secrets: deployment %q is pending worker registration; bindings are verified. Setup stops before webhook/trigger creation. After an authorized Studio start/restart, wait for an active registered worker and rerun `mistral-review setup`; the CLI never restarts it", e.deployment)
}

// requireActiveRegisteredWorker separates permission to perform initial
// provisioning from permission to continue setup. A zero-worker deployment is
// eligible for the former, but never for the latter. An active heartbeat is
// accepted as registration evidence; explicit zero or contradictory counts
// are rejected by assessAutomaticSecretActivity.
func requireActiveRegisteredWorker(depName string, d mistralapi.DeploymentSummary) error {
	activity, err := assessAutomaticSecretActivity(d)
	if err != nil {
		return err
	}
	if activity.awaitingInitial || !d.IsActive {
		return &workerRegistrationPendingError{deployment: depName}
	}
	return nil
}

// verifyAutomaticSecretWorkerContinuation checks both sides of the fresh
// list/detail pair. Either side reporting initial registration blocks
// continuation, and concrete contradictions remain failures rather than being
// resolved in favor of the more convenient response.
func verifyAutomaticSecretWorkerContinuation(dep *mistralapi.Deployment, summary mistralapi.DeploymentSummary) error {
	if dep == nil {
		return fmt.Errorf("secrets: deployment detail is empty; active worker registration is unverified")
	}
	depName := summary.Name
	if depName == "" {
		depName = dep.Name
	}
	if err := requireActiveRegisteredWorker(depName, dep.DeploymentSummary); err != nil {
		return err
	}
	return requireActiveRegisteredWorker(depName, summary)
}

// verifyAutomaticSecretTarget re-resolves the recorded deployment through
// the documented deployments list. It never adopts a deployment by name:
// the recorded stable ID, exact name, confirmed workspace and activity state
// must all agree with a fresh, complete response.
func (e *Engine) verifyAutomaticSecretTarget(ctx context.Context, workspaceID string) (mistralapi.DeploymentSummary, error) {
	zero := mistralapi.DeploymentSummary{}
	if e.deps.Mistral == nil || e.deps.Mistral.APIKey == "" {
		return zero, fmt.Errorf("secrets: MISTRAL_API_KEY is not set; refusing automatic deployment verification")
	}
	if err := mistralapi.ValidateWorkspaceID(workspaceID); err != nil {
		return zero, fmt.Errorf("secrets: %w", err)
	}
	if strings.TrimSpace(e.st.WorkspaceID) == "" {
		return zero, fmt.Errorf("secrets: confirmed local workspace ID is missing; refusing automatic secret mutation")
	}
	if e.st.WorkspaceID != workspaceID {
		return zero, fmt.Errorf("secrets: requested workspace id %s does not match the confirmed local workspace id %s; refusing automatic secret mutation", workspaceID, e.st.WorkspaceID)
	}
	deploymentID := e.st.Resources.DeploymentID
	if strings.TrimSpace(deploymentID) == "" {
		return zero, fmt.Errorf("secrets: stable deployment ID is missing from local state; refusing automatic secret mutation rather than adopting a deployment by name")
	}
	deploymentWorkspaceID := e.st.Resources.DeploymentWorkspaceID
	if strings.TrimSpace(deploymentWorkspaceID) == "" {
		return zero, fmt.Errorf("secrets: stable deployment workspace ID is missing from local state; refusing automatic secret mutation")
	}
	if deploymentWorkspaceID != workspaceID {
		return zero, fmt.Errorf("secrets: the worker deployment is recorded in workspace id %s but the confirmed installation workspace is id %s — refusing to write secrets or bindings in a different workspace than the worker", deploymentWorkspaceID, workspaceID)
	}
	deploymentName := e.st.Resources.DeploymentName
	if deploymentName == "" {
		return zero, fmt.Errorf("secrets: no deployment name recorded; refusing to guess the mutation target")
	}

	list, err := e.deps.Mistral.ListAllDeployments(ctx, 10)
	if err != nil {
		return zero, fmt.Errorf("secrets: fresh deployment identity verification failed: %w", err)
	}
	if strings.TrimSpace(list.WorkspaceID) == "" {
		return zero, fmt.Errorf("secrets: fresh deployments list has no workspace_id; refusing automatic secret mutation")
	}
	if list.WorkspaceID != workspaceID {
		return zero, fmt.Errorf("secrets: fresh deployments list is scoped to workspace id %s, not the confirmed workspace id %s; refusing automatic secret mutation in a different workspace", list.WorkspaceID, workspaceID)
	}

	var idMatches []mistralapi.DeploymentSummary
	var nameMatches []mistralapi.DeploymentSummary
	for _, candidate := range list.Deployments {
		if candidate.ID == deploymentID {
			idMatches = append(idMatches, candidate)
		}
		if candidate.Name == deploymentName {
			nameMatches = append(nameMatches, candidate)
		}
	}
	if len(idMatches) == 0 {
		if len(nameMatches) != 0 {
			return zero, fmt.Errorf("secrets: recorded stable deployment ID %s is absent, while deployment name %q now belongs to a different ID; refusing automatic adoption by name", deploymentID, deploymentName)
		}
		return zero, fmt.Errorf("secrets: recorded stable deployment ID %s is absent from the fresh deployments list; refusing automatic secret mutation", deploymentID)
	}
	if len(idMatches) != 1 {
		return zero, fmt.Errorf("secrets: stable deployment ID %s is ambiguous in the fresh deployments list; refusing automatic secret mutation", deploymentID)
	}
	if len(nameMatches) != 1 || nameMatches[0].ID != deploymentID {
		return zero, fmt.Errorf("secrets: deployment name %q is missing, duplicated, or associated with a different stable ID; refusing name-based secret mutation", deploymentName)
	}
	target := idMatches[0]
	if target.Name != deploymentName {
		return zero, fmt.Errorf("secrets: stable deployment ID %s now names %q instead of recorded name %q; refusing to mutate through an unverified name", deploymentID, target.Name, deploymentName)
	}
	if _, err := assessAutomaticSecretActivity(target); err != nil {
		return zero, err
	}
	return target, nil
}

// readAutomaticSecretDeployment performs a fresh list verification followed
// by a detail read. Detail identity and activity are mandatory here, unlike
// the best-effort binding read used before workspace-scoped PUTs.
func (e *Engine) readAutomaticSecretDeployment(ctx context.Context, workspaceID string) (*mistralapi.Deployment, mistralapi.DeploymentSummary, error) {
	summary, err := e.verifyAutomaticSecretTarget(ctx, workspaceID)
	if err != nil {
		return nil, mistralapi.DeploymentSummary{}, err
	}
	dep, err := e.deps.Mistral.GetDeployment(ctx, e.st.Resources.DeploymentName)
	if err != nil {
		return nil, summary, fmt.Errorf("secrets: fresh deployment detail read failed for %q: %w", e.st.Resources.DeploymentName, err)
	}
	if err := validateAutomaticSecretDeploymentDetail(dep, summary, true); err != nil {
		return nil, summary, err
	}
	return dep, summary, nil
}

// validateAutomaticSecretBindingCoherence rejects explicit contradictions
// between the fresh list item and detail response. An omitted list field is
// not evidence and retains the legacy detail-read path; once the list does
// carry secrets, a null, absent, malformed, or different detail list cannot be
// silently replaced. Canonical fingerprints include unknown binding fields.
func validateAutomaticSecretBindingCoherence(dep *mistralapi.Deployment, summary mistralapi.DeploymentSummary) error {
	listExplicit := summary.ManagedSecretsPresent || summary.ManagedSecretsNull
	detailExplicit := dep.SecretsPresent || dep.SecretsNull
	if summary.ManagedSecretsMalformed && detailExplicit {
		return fmt.Errorf("secrets: managed.spec.secrets contradiction for %q: the fresh list is malformed but detail carries bindings", summary.Name)
	}
	if !listExplicit {
		return nil
	}
	if !detailExplicit {
		return fmt.Errorf("secrets: managed.spec.secrets contradiction for %q: the fresh list carries binding state but detail does not", summary.Name)
	}
	if summary.ManagedSecretsNull || dep.SecretsNull {
		if summary.ManagedSecretsNull != dep.SecretsNull {
			return fmt.Errorf("secrets: managed.spec.secrets contradiction for %q: list null=%t, detail null=%t; refusing a replacing PATCH", summary.Name, summary.ManagedSecretsNull, dep.SecretsNull)
		}
		return nil
	}
	listFP, listErr := bindingsSnapshotFingerprint(summary.ManagedSecrets)
	detailFP, detailErr := bindingsSnapshotFingerprint(dep.Secrets)
	if listErr != nil || detailErr != nil {
		//nolint:errorlint // one of listErr/detailErr may be nil here; %w would render %!w(<nil>) and change the message
		return fmt.Errorf("secrets: managed.spec.secrets contradiction for %q: cannot compare malformed binding lists (list: %v; detail: %v)", summary.Name, listErr, detailErr)
	}
	if listFP != detailFP {
		return fmt.Errorf("secrets: managed.spec.secrets contradiction for %q: fresh list and detail contain different binding lists; refusing a replacing PATCH", summary.Name)
	}
	return nil
}

// validateAutomaticSecretDeploymentDetail cross-checks a detail response
// against the fresh list identity. With requireFull=false, an older detail
// response lacking identity fields can still be used for a best-effort
// binding read before PUTs, but any concrete contradiction is refused. A
// replacing PATCH and a verified record always use requireFull=true.
//
// The workspace scope is NOT read from the detail response: the documented
// DeploymentDetailResponse carries no workspace_id — the scope was already
// proven by the fresh list envelope in verifyAutomaticSecretTarget.
func validateAutomaticSecretDeploymentDetail(dep *mistralapi.Deployment, summary mistralapi.DeploymentSummary, requireFull bool) error {
	if dep == nil {
		return fmt.Errorf("secrets: deployment detail response is empty; refusing automatic secret mutation")
	}
	if err := validateAutomaticSecretBindingCoherence(dep, summary); err != nil {
		return err
	}
	if dep.Name != summary.Name {
		return fmt.Errorf("secrets: deployment detail names %q but the fresh verified target is %q (an empty name is unverified); refusing incoherent target", dep.Name, summary.Name)
	}
	if dep.ID != "" && dep.ID != summary.ID {
		return fmt.Errorf("secrets: deployment detail returned stable ID %s but the fresh list verified ID %s for name %q; refusing automatic adoption or mutation", dep.ID, summary.ID, summary.Name)
	}
	if requireFull && dep.ID == "" {
		return fmt.Errorf("secrets: deployment detail has no stable ID; refusing automatic PATCH or verified claim")
	}
	if dep.IsActivePresent && summary.IsActivePresent && dep.IsActive != summary.IsActive {
		return fmt.Errorf("secrets: deployment detail is_active=%t contradicts the fresh list is_active=%t for %q; refusing mutation on an uncertain worker state", dep.IsActive, summary.IsActive, summary.Name)
	}
	if dep.StoppedPresent && summary.StoppedPresent && dep.Stopped != summary.Stopped {
		return fmt.Errorf("secrets: deployment detail managed.stopped=%t contradicts the fresh list managed.stopped=%t for %q; refusing mutation on an uncertain worker state", dep.Stopped, summary.Stopped, summary.Name)
	}
	hasActivityEvidence := dep.IsActivePresent || dep.ManagedPresent || dep.WorkerCountPresent || dep.ActiveWorkerCountPresent
	if requireFull && !dep.IsActivePresent {
		return fmt.Errorf("secrets: deployment detail has no documented is_active field; refusing to claim an active or initial-provisioning state")
	}
	if requireFull || hasActivityEvidence {
		if _, err := assessAutomaticSecretActivity(dep.DeploymentSummary); err != nil {
			return fmt.Errorf("secrets: deployment detail activity check failed for %q: %w", summary.Name, err)
		}
	}
	return nil
}

// assessAutomaticSecretActivity applies the documented distinction between
// liveness and explicit stopped state on a MANAGED deployment. The documented
// schema places the managed service state under "managed": managed.status
// (observed state, phase included) and managed.stopped (the explicit stopped
// flag, a sibling of managed.status, default false). is_active=false alone is
// not enough to reject a new deployment: with a present managed object, zero
// registered and active workers, and no stopped flag, initial secrets may be
// required before the first worker can register. An absent, null or malformed
// managed object fails closed: spec.secrets bindings only exist on managed
// deployments, so the automatic mutation path refuses self-hosted or
// unreadable targets instead of guessing. The managed object must also carry
// its schema-required managed.status as a present, non-null
// DeploymentObservedState object — in the fresh list item and in the detail
// read alike: an absent or malformed status (including a bare "managed": {})
// stops the run before any PUT or PATCH, while an empty status object {} and
// a null phase are accepted (phase is optional and nullable).
func assessAutomaticSecretActivity(d mistralapi.DeploymentSummary) (automaticSecretActivity, error) {
	if !d.IsActivePresent {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment is_active is missing; active state is unverified")
	}
	if d.ManagedMalformed {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment managed state is malformed; active state is unverified")
	}
	if !d.ManagedPresent || d.ManagedNull || !d.ManagedObject {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment has no readable managed state (managed is absent or null); only managed deployments accept spec.secrets bindings — refusing automatic secret mutation")
	}
	if !d.StatusPresent {
		// ManagedDeploymentResponse requires managed.status: an absent
		// status on a managed object is a contract violation, not an
		// optional field, and must never authorize a mutation — not even
		// a zero-worker initial provisioning.
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment managed status is absent; the documented ManagedDeploymentResponse requires a managed.status object — refusing automatic secret mutation")
	}
	if d.StatusMalformed || !d.StatusObject {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment managed status is malformed; active state is unverified")
	}
	if d.StoppedPresent && d.Stopped {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment is explicitly stopped (managed.stopped=true); refusing secret mutation")
	}
	phase := strings.ToLower(strings.TrimSpace(d.StatusPhase))
	if phase == "stopped" || phase == "disabled" {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment reports phase %q; refusing secret mutation on a stopped or disabled target", d.StatusPhase)
	}

	if d.IsActive {
		switch phase {
		case "inactive", "failed", "error", "unhealthy", "terminated":
			return automaticSecretActivity{}, fmt.Errorf("secrets: deployment is_active=true but managed phase is %q; refusing contradictory worker activity", d.StatusPhase)
		}
		// A live heartbeat contradicts zero live/registered workers when
		// those documented counts are explicitly supplied.
		if d.ActiveWorkerCountPresent && d.ActiveWorkerCount == 0 {
			return automaticSecretActivity{}, fmt.Errorf("secrets: deployment is_active=true but active_worker_count=0; refusing incoherent activity state")
		}
		if d.WorkerCountPresent && d.WorkerCount == 0 {
			return automaticSecretActivity{}, fmt.Errorf("secrets: deployment is_active=true but worker_count=0; refusing incoherent activity state")
		}
		return automaticSecretActivity{}, nil
	}

	if d.WorkerCountPresent && d.WorkerCount > 0 {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment has %d registered worker(s) but is_active=false; refusing secret mutation on an inactive registered worker", d.WorkerCount)
	}
	if d.ActiveWorkerCountPresent && d.ActiveWorkerCount != 0 {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment is_active=false but active_worker_count=%d; refusing incoherent activity state", d.ActiveWorkerCount)
	}
	if !d.WorkerCountPresent || d.WorkerCount != 0 || !d.ActiveWorkerCountPresent || d.ActiveWorkerCount != 0 {
		return automaticSecretActivity{}, fmt.Errorf("secrets: inactive deployment has no coherent zero-worker registration evidence (worker_count and active_worker_count); refusing to risk a circular or unverified mutation")
	}
	switch phase {
	case "", "provisioning", "pending", "created", "initializing", "starting":
		// Empty/null phase is valid in the documented observed-state object;
		// non-empty phases are accepted only when compatible with initial
		// registration, while every other phase fails closed.
	default:
		return automaticSecretActivity{}, fmt.Errorf("secrets: zero-worker deployment reports phase %q, not an initial-provisioning phase; refusing to treat an inactive worker as new", d.StatusPhase)
	}
	// managed is present and not stopped (managed.stopped is false or
	// absent — the documented default is false), and both documented counts
	// are explicitly zero: this is a new managed deployment awaiting initial
	// registration, not proof of an active worker.
	return automaticSecretActivity{awaitingInitial: true}, nil
}

// automaticSecretRestartNotice keeps user-facing reporting consistent with
// the verified activity state. In particular, initial zero-worker
// provisioning must not be described as a running worker.
func automaticSecretRestartNotice(depName string, d mistralapi.DeploymentSummary) string {
	activity, err := assessAutomaticSecretActivity(d)
	if err != nil {
		return fmt.Sprintf("Worker activity for deployment %q could not be verified; no running worker is claimed. Check the deployment in Mistral Studio before restarting it.", depName)
	}
	if activity.awaitingInitial {
		return fmt.Sprintf("Deployment %q has zero registered workers and is awaiting initial registration; no active worker is claimed. After the required secrets and bindings are present, start or restart it in Mistral Studio so the worker can read them and register. The installer does not restart deployments automatically.", depName)
	}
	return fmt.Sprintf("A running worker keeps the value it started with: restart the deployment in Studio (Deployments > %s) so it resolves the new versions. The installer does not restart deployments automatically.", depName)
}

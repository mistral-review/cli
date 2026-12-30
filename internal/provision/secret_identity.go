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
		if candidate.WorkspaceID != "" && candidate.WorkspaceID != workspaceID {
			return zero, fmt.Errorf("secrets: deployment %q (id %s) reports workspace id %s instead of confirmed workspace id %s; refusing automatic secret mutation", candidate.Name, candidate.ID, candidate.WorkspaceID, workspaceID)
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
	if err := validateAutomaticSecretDeploymentDetail(dep, summary, workspaceID, true); err != nil {
		return nil, summary, err
	}
	return dep, summary, nil
}

// validateAutomaticSecretDeploymentDetail cross-checks a detail response
// against the fresh list identity. With requireFull=false, an older detail
// response lacking identity fields can still be used for a best-effort
// binding read before PUTs, but any concrete contradiction is refused. A
// replacing PATCH and a verified record always use requireFull=true.
func validateAutomaticSecretDeploymentDetail(dep *mistralapi.Deployment, summary mistralapi.DeploymentSummary, workspaceID string, requireFull bool) error {
	if dep == nil {
		return fmt.Errorf("secrets: deployment detail response is empty; refusing automatic secret mutation")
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
	if dep.WorkspaceID != "" && dep.WorkspaceID != workspaceID {
		return fmt.Errorf("secrets: deployment detail reports workspace id %s instead of confirmed workspace id %s; refusing automatic secret mutation", dep.WorkspaceID, workspaceID)
	}
	hasActivityEvidence := dep.IsActivePresent || dep.StatusPresent || dep.WorkerCountPresent || dep.ActiveWorkerCountPresent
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
// liveness and explicit stopped state. is_active=false alone is not enough
// to reject a new deployment: with a structured status, zero registered and
// active workers, and no stopped flag, initial secrets may be required before
// the first worker can register. Ambiguous or legacy string-only inactive
// states fail closed.
func assessAutomaticSecretActivity(d mistralapi.DeploymentSummary) (automaticSecretActivity, error) {
	if !d.IsActivePresent {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment is_active is missing; active state is unverified")
	}
	if d.StatusMalformed {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment status is malformed; active state is unverified")
	}
	phase := strings.ToLower(strings.TrimSpace(d.StatusPhase))
	if d.StatusStoppedPresent && d.StatusStopped {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment is explicitly stopped (status.stopped=true); refusing secret mutation")
	}
	if phase == "stopped" || phase == "disabled" {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment reports phase %q; refusing secret mutation on a stopped or disabled target", d.StatusPhase)
	}
	if d.StatusPresent && !d.StatusObject && phase != "" && phase != "active" {
		return automaticSecretActivity{}, fmt.Errorf("secrets: deployment reports legacy status %q without the documented structured status; refusing to infer a safe activity state", d.StatusPhase)
	}

	if d.IsActive {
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
	if !d.StatusPresent || !d.StatusObject {
		return automaticSecretActivity{}, fmt.Errorf("secrets: inactive deployment lacks the documented structured status needed to distinguish initial provisioning from a disabled worker")
	}
	if !d.WorkerCountPresent || d.WorkerCount != 0 || !d.ActiveWorkerCountPresent || d.ActiveWorkerCount != 0 {
		return automaticSecretActivity{}, fmt.Errorf("secrets: inactive deployment has no coherent zero-worker registration evidence (worker_count and active_worker_count); refusing to risk a circular or unverified mutation")
	}
	// status.stopped is false or absent (the documented default is false),
	// and both counts are explicitly zero: this is a new deployment awaiting
	// initial registration, not proof of an active worker.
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

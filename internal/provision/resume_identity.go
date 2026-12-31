package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/netutil"
	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/release"
)

// recoveredSecretTarget is a read-only identity candidate. Nothing in this
// structure is written to state until the user has confirmed a newly recovered
// target and the state store has accepted the write.
type recoveredSecretTarget struct {
	workspaceID    string
	workspaceName  string
	organizationID string
	deploymentID   string
	deploymentName string
	recovered      bool
	cli            *preflight.CLITarget
	cliConfigured  bool
}

// ensureAutomaticSecretTarget makes the secrets step independent of whether
// preflight and deploy were completed in an earlier process. In particular, a
// legacy name-only state must not fall straight into the manual PEM-copy flow:
// the API key's complete, cursor-paginated deployment list and a fresh managed
// detail response can recover the stable identity instead.
func (e *Engine) ensureAutomaticSecretTarget(ctx context.Context) (string, error) {
	candidate, err := e.recoverAutomaticSecretTarget(ctx)
	if err != nil {
		return "", err
	}
	if candidate.recovered {
		message := formatRecoveredTargetConfirmation(
			candidate.workspaceName, candidate.workspaceID,
			candidate.deploymentName, candidate.deploymentID,
		)
		if candidate.cli != nil && candidate.cli.WorkspaceID == "" && candidate.workspaceName != "" {
			message += "\nWorkspace name matched the name-only CLI context."
		}
		if !candidate.cliConfigured {
			message += "\nCLI context unavailable; verify the workspace ID above."
		}
		ok, confirmErr := e.deps.UI.Confirm(ctx, message)
		if confirmErr != nil {
			return "", confirmErr
		}
		if !ok {
			return "", fmt.Errorf("secrets: recovered target refused; no secret or binding was changed. Select the correct Mistral workspace/deployment and rerun `mistral-review setup` to retry")
		}
		if err := e.persistRecoveredSecretTarget(ctx, candidate); err != nil {
			return "", err
		}
	}

	if candidate.recovered {
		// Consent and the recovery read may have taken long enough for the
		// deployment to be recreated or for its worker state to change. Re-read
		// both sides after persistence and before entering the mutation flow.
		if _, _, err := e.readAutomaticSecretDeployment(ctx, candidate.workspaceID); err != nil {
			return "", fmt.Errorf("secrets: target revalidation failed before mutation: %w; rerun `mistral-review setup` after reconciling the target", err)
		}
	}
	// Already confirmed installations retain the existing degraded binding
	// fallback: provisionWorkspaceSecrets performs its fresh list/detail reads
	// and can still write workspace-scoped values if only binding reading is
	// unavailable. Newly recovered identities never take that shortcut.
	return candidate.workspaceID, nil
}

// recoverAutomaticSecretTarget performs only GETs and local reads. It returns
// an unambiguous candidate or an actionable refusal; it never chooses between
// duplicate names and never repairs a contradictory saved ID by adopting a
// different resource.
func (e *Engine) recoverAutomaticSecretTarget(ctx context.Context) (*recoveredSecretTarget, error) {
	if e.deps.Mistral == nil || e.deps.Mistral.APIKey == "" {
		return nil, fmt.Errorf("secrets: MISTRAL_API_KEY is not set; export a key for the worker workspace and rerun `mistral-review setup`")
	}

	a := e.answers()
	needsRecovery := e.st.WorkspaceID == "" || e.st.Resources.DeploymentID == "" ||
		e.st.Resources.DeploymentWorkspaceID == "" || e.st.Resources.DeploymentName == ""

	var cli *preflight.CLITarget
	var cliErr error
	cliConfigured := e.deps.Runner != nil
	if cliConfigured {
		cli, cliErr = preflight.MistralTarget(e.deps.Runner)
		if cliErr != nil {
			return nil, fmt.Errorf("secrets: cannot validate the Mistral CLI context during resume (%s); run `mistral login` and `mistral context set`, then rerun `mistral-review setup`", firstLineErr(cliErr))
		}
	}

	list, err := e.deps.Mistral.ListAllDeployments(ctx, 10)
	if err != nil {
		if netutil.IsDNSError(err) {
			// A resolver failure is a network problem, not a key problem:
			// give the concise network error and stay resumable.
			return nil, fmt.Errorf("secrets: cannot reach the Mistral API to resolve the worker: %s; check the network connection and rerun `mistral-review setup` to resume", firstLineErr(err))
		}
		return nil, fmt.Errorf("secrets: could not resolve the worker through the key-scoped deployments API (%s); check MISTRAL_API_KEY and API access, then rerun `mistral-review setup`", firstLineErr(err))
	}
	workspaceID := strings.TrimSpace(list.WorkspaceID)
	if err := mistralapi.ValidateWorkspaceID(workspaceID); err != nil {
		return nil, fmt.Errorf("secrets: the deployments API returned an invalid workspace identity: %w", err)
	}

	var blockRef release.DeploymentRef
	if len(e.st.Resources.DeploymentBlock) != 0 {
		if err := json.Unmarshal(e.st.Resources.DeploymentBlock, &blockRef); err != nil {
			return nil, fmt.Errorf("secrets: the saved deployment target block is unreadable; reconcile state.json or rerun the deploy step explicitly: %w", err)
		}
	}

	// Every saved workspace identifier is evidence, not a hint. A contradiction
	// stops before a candidate is shown or any state is changed.
	for _, check := range []struct{ label, saved string }{
		{"confirmed workspace", e.st.WorkspaceID},
		{"deployment workspace", e.st.Resources.DeploymentWorkspaceID},
		{"deployment block workspace", blockRef.WorkspaceID},
	} {
		if check.saved != "" && check.saved != workspaceID {
			return nil, fmt.Errorf("secrets: saved %s id %s does not match the API key workspace id %s; refusing to switch workspaces silently. Use a key for the recorded workspace or reconcile the target and rerun setup", check.label, check.saved, workspaceID)
		}
	}

	recordedWorkspaceID := firstNonEmpty(e.st.WorkspaceID, e.st.Resources.DeploymentWorkspaceID, blockRef.WorkspaceID)
	recordedOrganizationID := firstNonEmpty(e.st.OrganizationID, blockRef.OrganizationID)
	if cli != nil {
		if cli.WorkspaceID != "" && cli.WorkspaceID != workspaceID {
			return nil, fmt.Errorf("secrets: CLI context targets workspace id %s but MISTRAL_API_KEY acts in workspace id %s; select the same workspace on both sides and rerun setup", cli.WorkspaceID, workspaceID)
		}
		if err := validateRecoveryName("workspace", a.Workspace, cli.WorkspaceName, recordedWorkspaceID, cli.WorkspaceID); err != nil {
			return nil, err
		}
		if cli.OrganizationID != "" && recordedOrganizationID != "" && cli.OrganizationID != recordedOrganizationID {
			return nil, fmt.Errorf("secrets: saved organization id %s does not match CLI organization id %s; refusing to change targets silently", recordedOrganizationID, cli.OrganizationID)
		}
		if err := validateRecoveryName("organization", a.Organization, cli.OrganizationName, recordedOrganizationID, cli.OrganizationID); err != nil {
			return nil, err
		}
	}

	snapshot := deploymentSnapshot{
		ok:          true,
		workspaceID: workspaceID,
		list:        list.Deployments,
		byID:        map[string]mistralapi.DeploymentSummary{},
		byName:      map[string][]mistralapi.DeploymentSummary{},
	}
	for _, deployment := range list.Deployments {
		if deployment.ID != "" {
			snapshot.byID[deployment.ID] = deployment
		}
		if deployment.Name != "" {
			snapshot.byName[deployment.Name] = append(snapshot.byName[deployment.Name], deployment)
		}
	}

	deploymentID := strings.TrimSpace(e.st.Resources.DeploymentID)
	deploymentName := strings.TrimSpace(e.st.Resources.DeploymentName)
	if deploymentID != "" && deploymentName == "" {
		// An ID without its recorded name is an incoherent local target, not
		// a fresh name-only installation. Do not silently repair it into a
		// PATCH endpoint even when the live ID happens to be unique.
		return nil, fmt.Errorf("secrets: saved deployment id %s has no recorded deployment name; refusing to guess the PATCH endpoint. Record the exact name from Mistral Studio > Deployments and rerun setup", deploymentID)
	}
	var summary mistralapi.DeploymentSummary
	if deploymentID != "" {
		candidate, found := snapshot.findByID(deploymentID)
		if !found {
			return nil, fmt.Errorf("secrets: saved deployment id %s is absent from the fresh key-scoped deployments list; refusing to adopt a same-name replacement. Reconcile the deployment in Studio and rerun setup", deploymentID)
		}
		// findByID is backed by a map, so also count the raw list to reject a
		// malformed response containing the same stable ID more than once.
		count := 0
		for _, item := range list.Deployments {
			if item.ID == deploymentID {
				count++
			}
		}
		if count != 1 {
			return nil, fmt.Errorf("secrets: saved deployment id %s is ambiguous in the fresh deployments list; refusing automatic mutation", deploymentID)
		}
		if deploymentName != "" && candidate.Name != deploymentName {
			return nil, fmt.Errorf("secrets: saved deployment id %s now has name %q instead of recorded name %q; refusing silent retargeting. Reconcile the rename in Studio and rerun setup", deploymentID, candidate.Name, deploymentName)
		}
		summary = candidate
	} else {
		var names []string
		if deploymentName != "" {
			// A recorded legacy name is authoritative. Configured defaults and
			// manifest names are fallbacks only for a genuinely fresh state
			// with no recorded name; they must never replace an absent legacy
			// deployment with a different same-install-looking resource.
			names = []string{deploymentName}
		} else {
			names = expectedDeployNames(a, "", e.st.Resources.WorkDir)
			if a.DeploymentName == "" && blockRef.Workflow != "" {
				names = append(names, blockRef.Workflow)
			}
		}
		candidates := matchingDeployments(snapshot, names)
		switch len(candidates) {
		case 0:
			return nil, fmt.Errorf("secrets: no deployment matching recorded/configured name(s) %q was found in workspace id %s; refusing to guess or redeploy. Record the exact Studio deployment name and rerun setup", strings.Join(names, ", "), workspaceID)
		case 1:
			summary = candidates[0]
		default:
			return nil, fmt.Errorf("secrets: several deployments match the recorded/configured names in workspace id %s:%s; refusing silent adoption. Reconcile the duplicate names in Studio and rerun setup", workspaceID, describeCandidates(candidates))
		}
	}
	if strings.TrimSpace(summary.ID) == "" || strings.TrimSpace(summary.Name) == "" {
		return nil, fmt.Errorf("secrets: the matching deployment has no stable id/name pair in the fresh list; refusing to recover an incompletely identified target")
	}
	if _, err := assessAutomaticSecretActivity(summary); err != nil {
		return nil, fmt.Errorf("secrets: matching deployment %q is not eligible for automatic mutation: %w", summary.Name, err)
	}

	var detail *mistralapi.Deployment
	if needsRecovery {
		detail, err = e.deps.Mistral.GetDeployment(ctx, summary.Name)
		if err != nil {
			return nil, fmt.Errorf("secrets: fresh managed detail for deployment %q could not be read (%s); restore API read access and rerun setup", summary.Name, firstLineErr(err))
		}
		if err := validateAutomaticSecretDeploymentDetail(detail, summary, true); err != nil {
			return nil, fmt.Errorf("secrets: fresh managed detail did not validate deployment %q: %w", summary.Name, err)
		}
	}

	organizationID := recordedOrganizationID
	if organizationID == "" && cli != nil {
		organizationID = cli.OrganizationID
	}
	workspaceName := firstNonEmpty(a.Workspace)
	if cli != nil {
		workspaceName = firstNonEmpty(cli.WorkspaceName, workspaceName)
	}
	return &recoveredSecretTarget{
		workspaceID:    workspaceID,
		workspaceName:  workspaceName,
		organizationID: organizationID,
		deploymentID:   summary.ID,
		deploymentName: summary.Name,
		recovered:      needsRecovery,
		cli:            cli,
		cliConfigured:  cliConfigured,
	}, nil
}

func validateRecoveryName(kind, recordedName, currentName, recordedID, currentID string) error {
	recordedName = strings.TrimSpace(recordedName)
	currentName = strings.TrimSpace(currentName)
	if recordedName == "" || currentName == "" || recordedName == currentName {
		return nil
	}
	// A stable ID proves a rename. Without matching IDs on both sides, a name
	// difference can just as easily be a workspace switch and must stop.
	if recordedID != "" && currentID != "" && recordedID == currentID {
		return nil
	}
	return fmt.Errorf("secrets: current CLI %s name %q differs from recorded name %q and stable IDs cannot prove a rename; select the recorded target or explicitly reconfigure it, then rerun setup", kind, currentName, recordedName)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// persistRecoveredSecretTarget saves the confirmed identity before any PUT or
// PATCH. The in-memory changes are rolled back if the atomic state save fails,
// so a same-process retry cannot mistake an unpersisted recovery for confirmed.
func (e *Engine) persistRecoveredSecretTarget(_ context.Context, candidate *recoveredSecretTarget) error {
	oldResources := e.st.Resources
	oldWorkspaceID, oldOrganizationID := e.st.WorkspaceID, e.st.OrganizationID
	e.st.WorkspaceID = candidate.workspaceID
	e.st.Resources.DeploymentWorkspaceID = candidate.workspaceID
	e.st.Resources.DeploymentID = candidate.deploymentID
	e.st.Resources.DeploymentName = candidate.deploymentName
	if candidate.organizationID != "" {
		e.st.OrganizationID = candidate.organizationID
	}
	if oldResources.DeploymentID == "" {
		// Recovering a name-only target explicitly adopts an already existing
		// remote resource; it is not evidence that this installer created it.
		// Preserve that origin even when the legacy state recorded a name.
		e.st.Resources.DeploymentPreexisting = true
	}
	if err := e.save(); err != nil {
		e.st.Resources = oldResources
		e.st.WorkspaceID, e.st.OrganizationID = oldWorkspaceID, oldOrganizationID
		return fmt.Errorf("secrets: confirmed target could not be persisted before mutation: %w; no secret or binding was changed", err)
	}
	return nil
}

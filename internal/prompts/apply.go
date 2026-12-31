package prompts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// DeployFunc runs the worker deployment in workDir and returns the real
// deployment name. It mirrors provision.DeployFunc (the `mistral apps
// deploy` wrapper) so the same production implementation and the same fakes
// serve both.
type DeployFunc func(ctx context.Context, workDir, organization, workspace string, fromDisk bool, log io.Writer) (string, error)

// ConfirmFunc asks an explicit yes/no question whose default is No. Safety
// gates (apply, reset, reconciliation) always use it, never a routine
// confirmer.
type ConfirmFunc func(ctx context.Context, message string) (bool, error)

// ErrDeclined reports an explicit refusal of a billed redeploy consent.
// Nothing was deployed and nothing changed.
type ErrDeclined struct{ Operation string }

func (e *ErrDeclined) Error() string {
	return fmt.Sprintf("prompts %s declined; no deployment was made and no local state changed", e.Operation)
}

// Applier orchestrates `prompts apply` and `prompts reset`: explicit
// informed consent, a billed redeploy of the recorded verified release with
// overlays written into its fresh verified extraction immediately before the
// deploy, and preservation of the last confirmed active set and all drafts
// after declined, failed or interrupted operations.
type Applier struct {
	Store   *Store
	States  *state.Store
	Deploy  DeployFunc
	Confirm ConfirmFunc
	Log     io.Writer
	// FromDisk passes the experimental --from-disk deploy flag, mirroring
	// the setup/update default.
	FromDisk bool
	Now      func() time.Time
}

// stepIDs returns the state step IDs tracking apply/reset ambiguity per
// mode, so an interrupted operation of one mode never blocks the other.
func applyStepID(mode string) string { return "prompts_apply_" + mode }
func resetStepID(mode string) string { return "prompts_reset_" + mode }

// deploymentTarget extracts the confirmed stable target IDs from the
// recorded deployment block. The block was read back from the actually
// deployed mistral.json, so it is the authoritative, non-guessed target.
func deploymentTarget(st *state.State) (org, workspace string, err error) {
	if len(st.Resources.DeploymentBlock) == 0 {
		return "", "", fmt.Errorf("prompts: no deployment target block is recorded from the previous deploy; refusing to guess the target — redeploy manually or rerun setup")
	}
	if err := release.ValidateDeploymentBlock(st.Resources.DeploymentBlock); err != nil {
		return "", "", fmt.Errorf("prompts: the recorded deployment target is incoherent (%w); refusing to guess it — redeploy manually or rerun setup", err)
	}
	var ref release.DeploymentRef
	if err := json.Unmarshal(st.Resources.DeploymentBlock, &ref); err != nil {
		return "", "", fmt.Errorf("prompts: cannot parse the recorded deployment target: %w", err)
	}
	return ref.OrganizationID, ref.WorkspaceID, nil
}

// requireInstallation checks the recorded state supports a prompts
// redeploy: an existing installation, a recorded verified release and a
// coherent deployment target.
func requireInstallation(st *state.State) error {
	if st.Resources.GitHubAppID == 0 {
		return fmt.Errorf("prompts: no existing installation found (run `mistral-review setup` first)")
	}
	if err := RequireRecordedRelease(st); err != nil {
		return err
	}
	_, _, err := deploymentTarget(st)
	return err
}

// checkAmbiguous gates a retry of a previously interrupted apply/reset of
// the same mode and operation: a remote call may have completed without
// being recorded, so an explicit reconciliation confirmation is required
// before any new remote call. It mirrors the provisioning engine's update
// reconciliation gate.
func (a *Applier) checkAmbiguous(ctx context.Context, st *state.State, stepID, operation, mode string) error {
	rec := st.Steps[stepID]
	if rec == nil || !rec.RemoteCalled || rec.Status == state.StatusDone {
		return nil
	}
	ok, err := a.Confirm(ctx, fmt.Sprintf("Reconciliation required for `prompts %s %s`. A previous attempt may have reached the remote deploy and no retry has been sent. Verify the outcome in Mistral Studio > Deployments and reconcile it. Confirm only to authorize ONE retry; this is separate from the billed-deploy confirmation.", operation, mode))
	if err != nil {
		return fmt.Errorf("prompts: reconciliation prompt failed: %w", err)
	}
	if !ok {
		return fmt.Errorf("prompts: reconciliation for `prompts %s %s` refused; no retry was sent. Reconcile the remote outcome in Mistral Studio > Deployments, then rerun the command", operation, mode)
	}
	return nil
}

// markRemoteCall persists the remote-call marker BEFORE the deploy call, so
// a crash or interruption afterwards is treated as ambiguous on the next run.
func (a *Applier) markRemoteCall(st *state.State, stepID string) error {
	rec := st.Steps[stepID]
	if rec == nil {
		rec = &state.StepRecord{}
		st.Steps[stepID] = rec
	}
	rec.Status = state.StatusInProgress
	rec.RemoteCalled = true
	rec.Attempts++
	rec.UpdatedAt = a.now()
	return a.States.Save(st)
}

// markDone records a completed apply/reset step.
func (a *Applier) markDone(st *state.State, stepID string) error {
	rec := st.Steps[stepID]
	if rec == nil {
		rec = &state.StepRecord{}
		st.Steps[stepID] = rec
	}
	rec.Status = state.StatusDone
	rec.UpdatedAt = a.now()
	return a.States.Save(st)
}

func (a *Applier) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// shortHash returns the first 16 hex characters of a SHA256, matching the
// worker's provenance logging (origin plus short normalized hash only).
func shortHash(sha string) string {
	if len(sha) > 16 {
		return sha[:16]
	}
	return sha
}

// Apply deploys the draft of mode as its active overlay: explicit informed
// consent, then a billed redeploy of the recorded verified release with the
// draft written to the mode's exact override path (and the other mode's
// recorded active overlay carried unchanged) in the fresh verified
// extraction, immediately before the deploy. On success the draft becomes
// the recorded active override; on declined, failed or interrupted runs the
// last confirmed active set and every draft are preserved.
func (a *Applier) Apply(ctx context.Context, mode string, out io.Writer) error {
	if !ValidMode(mode) {
		return fmt.Errorf("prompts: unsupported mode %q (expected general or security)", mode)
	}
	st, err := a.States.Load()
	if err != nil {
		return fmt.Errorf("prompts: cannot load state: %w", err)
	}
	if err := requireInstallation(st); err != nil {
		return err
	}
	stepID := applyStepID(mode)
	if err := a.checkAmbiguous(ctx, st, stepID, "apply", mode); err != nil {
		return err
	}
	if !a.Store.DraftExists(mode) {
		return fmt.Errorf("prompts: no %s draft found at %s — run `mistral-review prompts init %s` first", mode, a.Store.DraftPath(mode), mode)
	}
	draftRaw, err := a.Store.ReadDraft(mode)
	if err != nil {
		return fmt.Errorf("prompts: cannot read the %s draft: %w", mode, err)
	}

	// Pre-consent validation against the verified recorded release.
	verifyDir, cleanup, err := ExtractRecordedRelease(st)
	if err != nil {
		return err
	}
	defer cleanup()
	manifest, err := LoadManifest(verifyDir)
	if err != nil {
		return fmt.Errorf("prompts: cannot load the release manifest: %w", err)
	}
	validated, err := ValidateTemplate(draftRaw, a.Store.DraftPath(mode), mode, manifest)
	if err != nil {
		return fmt.Errorf("prompts: the %s draft does not satisfy the contract: %w — fix it and rerun `mistral-review prompts validate %s`", mode, err, mode)
	}
	_, defaultValidated, err := LoadDefault(verifyDir, mode, manifest)
	if err != nil {
		return fmt.Errorf("prompts: cannot read the %s default of the recorded release: %w", mode, err)
	}
	org, workspace, err := deploymentTarget(st)
	if err != nil {
		return err
	}
	version := st.Resources.ReleaseVersion

	otherMode := ModeSecurity
	if mode == ModeSecurity {
		otherMode = ModeGeneral
	}
	otherNote := "no active override"
	if rec := a.Store.Records(st)[otherMode].Active; rec != nil {
		otherNote = "its recorded active overlay is carried unchanged"
	}
	ok, err := a.Confirm(ctx, fmt.Sprintf("Apply the %s prompt draft %s (sha256 %s…) as the deployed override on worker v%s?\n\nThis is a BILLED REDEPLOY of organization %q / workspace %q: the workspace will be charged. The draft is written to %s in the verified release extraction immediately before the deploy. The %s mode is independent: %s. Your draft file is preserved.\n\nConfirm only if you understand the cost and want this exact template deployed.", mode, a.Store.DraftPath(mode), shortHash(validated.SHA256), version, org, workspace, OverridePaths[mode], otherMode, otherNote))
	if err != nil {
		return fmt.Errorf("prompts: consent prompt failed: %w", err)
	}
	if !ok {
		return &ErrDeclined{Operation: "apply " + mode}
	}

	// Consent granted: reload, re-verify prerequisites, and prepare the
	// verified extraction the deploy runs from.
	st, err = a.States.Load()
	if err != nil {
		return fmt.Errorf("prompts: cannot reload state: %w", err)
	}
	if err := requireInstallation(st); err != nil {
		return err
	}
	org, workspace, err = deploymentTarget(st)
	if err != nil {
		return err
	}
	workDir, err := ExtractRecordedReleaseInto(st, a.States.Dir())
	if err != nil {
		return err
	}
	// Reinject the recorded deployment block so the redeploy updates the
	// SAME deployment instead of creating a new one.
	if err := release.ReinjectDeploymentBlock(workDir, st.Resources.DeploymentBlock); err != nil {
		return fmt.Errorf("prompts: refusing to redeploy: %w", err)
	}
	// Write the overlays into the verified extraction immediately before
	// the deploy: this mode's validated draft, the other mode's recorded
	// active overlay carried unchanged.
	if _, err := StageOverlays(st, a.Store, workDir, OverlayPlan{Replace: map[string]string{mode: validated.Text}}); err != nil {
		return err
	}
	if err := a.markRemoteCall(st, stepID); err != nil {
		return fmt.Errorf("prompts: cannot record the deploy attempt: %w", err)
	}
	if a.Log != nil {
		fmt.Fprintf(a.Log, "prompts: deploying worker v%s with the %s overlay (organization %s, workspace %s)...\n", version, mode, org, workspace)
	}
	name, err := a.Deploy(ctx, workDir, org, workspace, a.FromDisk, a.Log)
	if err != nil {
		return fmt.Errorf("prompts: apply %s failed during deploy: %w — the last confirmed active set and all drafts are preserved locally; the remote outcome may be ambiguous: verify it in Mistral Studio > Deployments, then rerun `mistral-review prompts apply %s` (a reconciliation confirmation will be required) or `mistral-review prompts reset %s`", mode, err, mode, mode)
	}

	// Success: record the new active override. Reload first so concurrent
	// state changes are not clobbered.
	st, err = a.States.Load()
	if err != nil {
		return fmt.Errorf("prompts: deployed but cannot reload state to record the active override: %w — the overlay IS deployed; record it with a rerun of `mistral-review prompts apply %s` after inspecting state", err, mode)
	}
	if err := a.Store.WriteActive(mode, []byte(validated.Text)); err != nil {
		return fmt.Errorf("prompts: deployed but cannot store the active overlay copy: %w — the overlay IS deployed; retry `mistral-review prompts apply %s` to record it", err, mode)
	}
	if err := a.Store.SetActiveRecord(st, mode, &ActiveRecord{
		OverridePath:      OverridePaths[mode],
		BaseVersion:       version,
		BaseDefaultSHA256: defaultValidated.SHA256,
		SHA256:            validated.SHA256,
		AppliedAt:         a.now().UTC().Format(time.RFC3339),
	}); err != nil {
		return fmt.Errorf("prompts: deployed but cannot record the active override metadata: %w", err)
	}
	// Persist the deployment block the deploy tool wrote back, when valid.
	if block, blockErr := release.ReadDeploymentBlock(workDir); blockErr == nil && len(block) > 0 && release.ValidateDeploymentBlock(block) == nil {
		st.Resources.DeploymentBlock = block
	}
	if err := a.markDone(st, stepID); err != nil {
		return fmt.Errorf("prompts: deployed but cannot mark the step done: %w", err)
	}
	fmt.Fprintf(out, "Applied the %s prompt override and redeployed worker v%s (deployment %q).\n", mode, version, name)
	fmt.Fprintf(out, "Active override sha256: %s (base worker v%s, default sha256 %s…).\n", validated.SHA256, version, shortHash(defaultValidated.SHA256))
	fmt.Fprintf(out, "Your draft is preserved at %s; `mistral-review prompts show %s --active` displays the deployed template.\n", a.Store.DraftPath(mode), mode)
	return nil
}

// Reset removes only the selected mode's deployed overlay after explicit
// consent and a billed redeploy. The mode's draft and the other mode's
// entire state (draft and active override) remain intact. On declined,
// failed or interrupted runs the last confirmed active set and all drafts
// are preserved.
func (a *Applier) Reset(ctx context.Context, mode string, out io.Writer) error {
	if !ValidMode(mode) {
		return fmt.Errorf("prompts: unsupported mode %q (expected general or security)", mode)
	}
	st, err := a.States.Load()
	if err != nil {
		return fmt.Errorf("prompts: cannot load state: %w", err)
	}
	if err := requireInstallation(st); err != nil {
		return err
	}
	stepID := resetStepID(mode)
	if err := a.checkAmbiguous(ctx, st, stepID, "reset", mode); err != nil {
		return err
	}
	records := a.Store.Records(st)
	if records[mode].Active == nil {
		fmt.Fprintf(out, "No active %s override is recorded; nothing to reset. The %s draft (if any) and the other mode are untouched.\n", mode, mode)
		return nil
	}
	org, workspace, err := deploymentTarget(st)
	if err != nil {
		return err
	}
	version := st.Resources.ReleaseVersion
	otherMode := ModeSecurity
	if mode == ModeSecurity {
		otherMode = ModeGeneral
	}
	ok, err := a.Confirm(ctx, fmt.Sprintf("Reset the deployed %s prompt override on worker v%s?\n\nThis is a BILLED REDEPLOY of organization %q / workspace %q without the %s overlay (%s): the workspace will be charged. Your %s draft at %s is PRESERVED, and the %s mode is independent and untouched.\n\nConfirm only if you understand the cost and want the built-in %s default deployed again.", mode, version, org, workspace, mode, OverridePaths[mode], mode, a.Store.DraftPath(mode), otherMode, mode))
	if err != nil {
		return fmt.Errorf("prompts: consent prompt failed: %w", err)
	}
	if !ok {
		return &ErrDeclined{Operation: "reset " + mode}
	}

	st, err = a.States.Load()
	if err != nil {
		return fmt.Errorf("prompts: cannot reload state: %w", err)
	}
	if err := requireInstallation(st); err != nil {
		return err
	}
	org, workspace, err = deploymentTarget(st)
	if err != nil {
		return err
	}
	workDir, err := ExtractRecordedReleaseInto(st, a.States.Dir())
	if err != nil {
		return err
	}
	if err := release.ReinjectDeploymentBlock(workDir, st.Resources.DeploymentBlock); err != nil {
		return fmt.Errorf("prompts: refusing to redeploy: %w", err)
	}
	// Stage every recorded active overlay EXCEPT the reset mode's.
	if _, err := StageOverlays(st, a.Store, workDir, OverlayPlan{Suppress: map[string]bool{mode: true}}); err != nil {
		return err
	}
	if err := a.markRemoteCall(st, stepID); err != nil {
		return fmt.Errorf("prompts: cannot record the deploy attempt: %w", err)
	}
	if a.Log != nil {
		fmt.Fprintf(a.Log, "prompts: redeploying worker v%s without the %s overlay (organization %s, workspace %s)...\n", version, mode, org, workspace)
	}
	name, err := a.Deploy(ctx, workDir, org, workspace, a.FromDisk, a.Log)
	if err != nil {
		return fmt.Errorf("prompts: reset %s failed during deploy: %w — the last confirmed active set and all drafts are preserved locally; the remote outcome may be ambiguous: verify it in Mistral Studio > Deployments, then rerun `mistral-review prompts reset %s` (a reconciliation confirmation will be required)", mode, err, mode)
	}

	st, err = a.States.Load()
	if err != nil {
		return fmt.Errorf("prompts: reset deployed but cannot reload state: %w — the %s overlay IS removed remotely; rerun `mistral-review prompts reset %s` to record it", err, mode, mode)
	}
	if err := a.Store.RemoveActive(mode); err != nil {
		return fmt.Errorf("prompts: reset deployed but cannot remove the stored active copy: %w", err)
	}
	if err := a.Store.ClearActiveRecord(st, mode); err != nil {
		return fmt.Errorf("prompts: reset deployed but cannot clear the active metadata: %w", err)
	}
	if block, blockErr := release.ReadDeploymentBlock(workDir); blockErr == nil && len(block) > 0 && release.ValidateDeploymentBlock(block) == nil {
		st.Resources.DeploymentBlock = block
	}
	if err := a.markDone(st, stepID); err != nil {
		return fmt.Errorf("prompts: reset deployed but cannot mark the step done: %w", err)
	}
	fmt.Fprintf(out, "Reset the %s prompt override and redeployed worker v%s (deployment %q) with the built-in default.\n", mode, version, name)
	fmt.Fprintf(out, "Your %s draft is preserved at %s; the %s mode is untouched.\n", mode, a.Store.DraftPath(mode), otherMode)
	return nil
}

// IsDeclined reports whether err is an explicit consent refusal.
func IsDeclined(err error) bool {
	var d *ErrDeclined
	return errors.As(err, &d)
}

// Stable Mistral target resolution, revalidation and migration (issues
// #11/#13, key/target preflight of #8).
//
// Two different identity spaces meet in this installer:
//   - the Mistral CLI SESSION target (organization/workspace the
//     `mistral apps deploy` command deploys into — when signed in, the CLI
//     uses the session even if MISTRAL_API_KEY is set);
//   - the API KEY workspace (a key belongs to exactly one workspace; every
//     REST call — webhooks, triggers, secrets, deployment PATCH — acts
//     there).
//
// A coherent installation needs both to be the SAME workspace. This file
// resolves both sides to stable IDs when the live sources allow it, records
// the confirmed IDs in state (state.State.WorkspaceID is the contract the
// automatic secrets provisioning of issue #12 reads), revalidates the
// target on resume before any further provisioning, migrates legacy
// name-only state, and stops — never silently substitutes — when the
// target changed or cannot be verified.
//
// Verification levels, from strongest to weakest:
//   - "id":      stable IDs resolved live and matched (CLI context JSON,
//     deployments API workspace_id, deploy block);
//   - "name":    only display names available; they must match the
//     recorded names, and any mismatch stops the run;
//   - "none":    the live sources are unreachable — the run continues on
//     the previously confirmed target with an explicit note
//     (never a silent substitution, never a guessed ID).
package provision

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/state"
)

// targetSnapshot gathers everything known about the billed target at one
// point in time. It is read-only: building it never mutates state.
type targetSnapshot struct {
	// CLI session side.
	cli    *preflight.CLITarget
	cliErr error

	// API key side.
	keyWorkspaceID string
	keyVerified    bool  // the API answered with a workspace_id
	keyAuthErr     error // 401/403: concrete authentication/permission failure
	keyErr         error // any other failure (unverified, not an auth verdict)

	// Recorded side.
	recOrgName string
	recWsName  string
	recOrgID   string
	recWsID    string
}

// resolveTargetSnapshot reads the live CLI target, the API key workspace
// and the recorded target. Live failures are recorded in the snapshot, not
// returned: callers decide what they mean.
func (e *Engine) resolveTargetSnapshot(ctx context.Context) *targetSnapshot {
	s := &targetSnapshot{}
	a := e.answers()
	s.recOrgName, s.recWsName = a.Organization, a.Workspace
	s.recOrgID, s.recWsID = e.st.OrganizationID, e.st.WorkspaceID

	t, err := preflight.MistralTarget(e.deps.Runner)
	if err != nil {
		s.cliErr = err
	} else {
		s.cli = t
	}

	if e.deps.Mistral != nil && e.deps.Mistral.APIKey != "" {
		id, err := e.deps.Mistral.KeyWorkspaceID(ctx)
		switch {
		case err == nil && id != "":
			s.keyWorkspaceID, s.keyVerified = id, true
		case err == nil:
			s.keyErr = fmt.Errorf("the deployments API returned no workspace_id")
		default:
			var stErr *mistralapi.StatusError
			if errors.As(err, &stErr) && (stErr.Status == 401 || stErr.Status == 403) {
				s.keyAuthErr = err
			} else {
				s.keyErr = err
			}
		}
	}
	return s
}

// noteKeyVerification surfaces what the API key check established, without
// ever failing the run for an unreachable API (only a concrete 401/403 is
// an authentication verdict).
func (e *Engine) noteKeyVerification(ctx context.Context, s *targetSnapshot, stage string) error {
	if s.keyAuthErr != nil {
		return fmt.Errorf("%s: MISTRAL_API_KEY was rejected by the Mistral API (%v): check that the key is valid and holds the required workspace role (see https://console.mistral.ai to create a key), then rerun setup", stage, firstLineErr(s.keyAuthErr))
	}
	switch {
	case s.keyVerified:
		e.deps.UI.Show(ctx, fmt.Sprintf("MISTRAL_API_KEY check: the key acts in workspace id %s (verified via the deployments API).", s.keyWorkspaceID))
	case s.keyErr != nil:
		e.deps.UI.Show(ctx, fmt.Sprintf("Mistral API key workspace could not be verified automatically (%s); continuing on the confirmed target — the API steps will re-verify at call time.", firstLineErr(s.keyErr)))
	default:
		e.deps.UI.Show(ctx, "MISTRAL_API_KEY is not set; the Mistral API steps cannot run yet.")
	}
	return nil
}

// confirmCoherence stops the run when the two identity spaces verifiably
// disagree: the CLI session would deploy the worker into one workspace
// while every API call (webhook, trigger, secrets, bindings) would act in
// another. Returns nil when coherent or when coherence cannot be verified.
func (e *Engine) confirmCoherence(ctx context.Context, s *targetSnapshot, stage string) error {
	if !s.keyVerified || s.cli == nil || !s.cli.HasIDs() {
		return nil // unverifiable: no verdict, no silent substitution either
	}
	if s.cli.WorkspaceID == s.keyWorkspaceID {
		e.deps.UI.Show(ctx, fmt.Sprintf("Target coherence verified: the CLI session and MISTRAL_API_KEY act in the same workspace (id %s).", s.keyWorkspaceID))
		return nil
	}
	return fmt.Errorf("%s: target mismatch — the Mistral CLI session targets workspace %q (id %s) but MISTRAL_API_KEY belongs to workspace id %s. The worker would be deployed in one workspace while webhooks, triggers and secrets are created in another. Select the same workspace on both sides (`mistral context set --workspace <id>` and a key for that workspace) and rerun setup; no resource was created", stage, s.cli.WorkspaceName, s.cli.WorkspaceID, s.keyWorkspaceID)
}

// recordConfirmedIDs persists stable IDs that are verified by a live
// source. State.WorkspaceID is recorded ONLY when the API key workspace is
// verified and matches the CLI session target (or, post-deploy, the deploy
// block) — it is the confirmed common workspace the secrets provisioning
// of issue #12 addresses. Display names alone never populate these fields.
func (e *Engine) recordConfirmedIDs(s *targetSnapshot) (changed bool) {
	if s.cli != nil && s.cli.OrganizationID != "" && e.st.OrganizationID == "" {
		e.st.OrganizationID = s.cli.OrganizationID
		changed = true
	}
	if s.keyVerified && s.cli != nil && s.cli.HasIDs() && s.cli.WorkspaceID == s.keyWorkspaceID && e.st.WorkspaceID == "" {
		e.st.WorkspaceID = s.keyWorkspaceID
		changed = true
	}
	return changed
}

// revalidateTarget re-checks the recorded target against the live sources
// before further provisioning (resume safety: preflight before the GitHub
// App, and again before the billed deploy). It never prompts: a detected
// change or an unverifiable mismatch STOPS the run with an explicit error
// and resets the preflight step so a rerun re-asks the target confirmation.
// A matching target — by ID, or by name when IDs are unavailable — passes
// silently (with a note when the verification level dropped).
func (e *Engine) revalidateTarget(ctx context.Context, stage string) error {
	a := e.answers()
	if a.Organization == "" && a.Workspace == "" && e.st.WorkspaceID == "" && e.st.OrganizationID == "" {
		return nil // nothing recorded yet: nothing to revalidate
	}
	s := e.resolveTargetSnapshot(ctx)
	if err := e.noteKeyVerification(ctx, s, stage); err != nil {
		return err
	}
	if s.cliErr != nil {
		return fmt.Errorf("%s: cannot read the current Mistral CLI target (%v): run `mistral login` and `mistral context set`, then rerun setup", stage, firstLineErr(s.cliErr))
	}
	if err := e.confirmCoherence(ctx, s, stage); err != nil {
		return err
	}

	cliName, cliID := s.cli.WorkspaceName, s.cli.WorkspaceID
	recName, recID := s.recWsName, s.recWsID

	switch {
	case recID != "" && cliID != "":
		// Both sides have stable IDs: match by ID, never by name.
		if cliID == recID {
			if cliName != "" && recName != "" && cliName != recName {
				e.deps.UI.Show(ctx, fmt.Sprintf("Workspace renamed: %q is now %q (same id %s) — continuing on the confirmed target.", recName, cliName, recID))
				a.Organization = s.cli.OrganizationName
				a.Workspace = cliName
				if err := e.saveConfig(); err != nil {
					return err
				}
			}
			if e.recordConfirmedIDs(s) {
				if err := e.save(); err != nil {
					return err
				}
			}
			return nil
		}
		return e.targetChangedError(stage, fmt.Sprintf("the recorded workspace id %s (%q) no longer matches the current CLI target %q (id %s)", recID, recName, cliName, cliID))
	case recID != "" && cliID == "":
		// Recorded ID but the live ID is unavailable: fall back to names,
		// and stop on any name difference (rename or switch — we cannot
		// tell which without IDs).
		if recName != "" && cliName != "" && recName == cliName {
			e.deps.UI.Show(ctx, fmt.Sprintf("Target revalidation: stable IDs unavailable right now (%s); display names match the confirmed target %q (id %s).", verificationDropReason(s), recName, recID))
			return nil
		}
		return e.targetChangedError(stage, fmt.Sprintf("the current CLI target %q differs from the recorded target %q (id %s) and stable IDs could not be revalidated", cliName, recName, recID))
	case recID == "" && cliID != "" && s.keyVerified:
		// Legacy name-only state meeting live IDs for the first time:
		// migrate by matching names, then persist the confirmed IDs
		// without touching completed steps.
		if recName != "" && cliName != "" && recName != cliName {
			return e.targetChangedError(stage, fmt.Sprintf("the current CLI target %q (id %s) differs from the recorded name %q", cliName, cliID, recName))
		}
		if cliID == s.keyWorkspaceID {
			e.st.WorkspaceID = s.keyWorkspaceID
			if s.cli.OrganizationID != "" {
				e.st.OrganizationID = s.cli.OrganizationID
			}
			if err := e.save(); err != nil {
				return err
			}
			e.deps.UI.Show(ctx, fmt.Sprintf("Target migrated to stable IDs: workspace id %s (name %q). Completed steps are preserved.", e.st.WorkspaceID, cliName))
			return nil
		}
		return e.targetChangedError(stage, fmt.Sprintf("the CLI target workspace id %s does not match the MISTRAL_API_KEY workspace id %s", cliID, s.keyWorkspaceID))
	default:
		// Name-only on both sides (degraded sources): names must match.
		if recName != "" && cliName != "" && recName == cliName {
			e.deps.UI.Show(ctx, fmt.Sprintf("Target revalidation: only display names available (%s); they match the recorded target %q.", verificationDropReason(s), recName))
			return nil
		}
		if recName == "" && cliName != "" {
			return nil // nothing recorded to compare against
		}
		return e.targetChangedError(stage, fmt.Sprintf("the current CLI target %q differs from the recorded target %q and no stable IDs are available to disambiguate", cliName, recName))
	}
}

// targetChangedError stops the run on a detected target change and resets
// the preflight step so the rerun re-asks the target confirmation
// explicitly. No remote resource is touched and no target is silently
// substituted.
func (e *Engine) targetChangedError(stage, reason string) error {
	rec := e.deps.Store.Step(e.st, StepPreflight)
	if rec.Status == state.StatusDone {
		rec.Status = state.StatusPending
		rec.Detail = "target changed: explicit re-confirmation required"
		if err := e.deps.Store.Save(e.st); err != nil {
			return fmt.Errorf("%s: %s; and the preflight reset could not be persisted: %v", stage, reason, err)
		}
	}
	return fmt.Errorf("%s: deployment target changed — %s. Refusing to continue on an unconfirmed billed target: rerun `mistral-review setup`; the preflight step was reset and will ask you to confirm the current target explicitly (completed steps are preserved)", stage, reason)
}

// verificationDropReason explains why ID-level revalidation was unavailable.
func verificationDropReason(s *targetSnapshot) string {
	if s.keyErr != nil {
		return "Mistral API unreachable: " + firstLineErr(s.keyErr)
	}
	if !s.keyVerified {
		return "MISTRAL_API_KEY workspace unverified"
	}
	return "the CLI context carried no stable IDs"
}

// confirmPostDeployWorkspace records the workspace identity established by
// a successful deploy and stops the run when the deploy block verifiably
// contradicts the API key workspace. blockWorkspaceID/blockOrganizationID
// come from the deploy tool's mistral.json deployment block (authoritative
// for where the worker actually went).
func (e *Engine) confirmPostDeployWorkspace(ctx context.Context, blockWorkspaceID, blockOrganizationID string) error {
	if blockWorkspaceID == "" {
		return nil
	}
	e.st.Resources.DeploymentWorkspaceID = blockWorkspaceID
	if e.st.OrganizationID == "" && blockOrganizationID != "" {
		e.st.OrganizationID = blockOrganizationID
	}
	s := e.resolveTargetSnapshot(ctx)
	if s.keyVerified {
		switch {
		case s.keyWorkspaceID == blockWorkspaceID:
			if e.st.WorkspaceID == "" {
				e.st.WorkspaceID = s.keyWorkspaceID
				e.deps.UI.Show(ctx, fmt.Sprintf("Workspace identity confirmed: the worker runs in workspace id %s, which MISTRAL_API_KEY acts in — recorded for the secrets step.", e.st.WorkspaceID))
			}
		case e.st.WorkspaceID != "" && e.st.WorkspaceID != blockWorkspaceID:
			return fmt.Errorf("deploy: the worker deployed into workspace id %s but the confirmed installation workspace is id %s — refusing to continue: the API steps would target a different workspace than the worker; reconcile in Mistral Studio and rerun setup", blockWorkspaceID, e.st.WorkspaceID)
		default:
			return fmt.Errorf("deploy: the worker deployed into workspace id %s but MISTRAL_API_KEY belongs to workspace id %s — refusing to create webhooks/triggers/secrets in a different workspace than the worker; use a key for the deploy workspace (or redeploy into the key workspace) and rerun setup", blockWorkspaceID, s.keyWorkspaceID)
		}
	}
	return nil
}

func firstLineErr(err error) string {
	if err == nil {
		return ""
	}
	s := strings.TrimSpace(err.Error())
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

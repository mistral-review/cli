// Deployment identity discovery and ownership reconciliation (issue #13).
//
// The installer never guesses a deployment identity and never adopts or
// overwrites a deployment based solely on a name or a timestamp:
//   - BEFORE the deploy, the deployments visible in the confirmed workspace
//     are listed (when the API cooperates) so a same-name pre-existing
//     deployment is surfaced as a verified candidate instead of being
//     blindly redeployed onto;
//   - AFTER the deploy, the list is taken again and the deployment is
//     matched by exact ID, then by exact name; the created/updated/
//     pre-existing origin is derived from the before/after diff, which
//     removes the routine "did this deploy create a new deployment?"
//     prompt;
//   - when the API is unreachable the snapshot is simply unavailable and
//     the caller falls back to the explicit-confirmation path — the
//     identity is then genuinely ambiguous and the user decides.
package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/netutil"
	"github.com/mistral-review/cli/internal/release"
)

// deploymentSnapshot is the set of deployments visible to the API key in
// the confirmed workspace at one point in time. ok is false when the list
// could not be read: the identity is then UNKNOWN and callers must not
// conclude anything from an empty snapshot.
type deploymentSnapshot struct {
	ok          bool
	workspaceID string
	list        []mistralapi.DeploymentSummary
	byID        map[string]mistralapi.DeploymentSummary
	byName      map[string][]mistralapi.DeploymentSummary // duplicate names stay visible
}

// snapshotDeployments lists every deployment visible to the API key
// (cursor-paginated, bounded). Any failure yields an unavailable snapshot.
func (e *Engine) snapshotDeployments(ctx context.Context) deploymentSnapshot {
	snap := deploymentSnapshot{byID: map[string]mistralapi.DeploymentSummary{}, byName: map[string][]mistralapi.DeploymentSummary{}}
	if e.deps.Mistral == nil || e.deps.Mistral.APIKey == "" {
		return snap
	}
	list, err := e.deps.Mistral.ListAllDeployments(ctx, 10)
	if err != nil {
		if netutil.IsDNSError(err) {
			// A resolver glitch is a network problem, not a key problem:
			// say so once, in network terms, and keep the degraded path.
			e.deps.UI.Show(ctx, "Network note: "+firstLineErr(err)+" — continuing without the deployment snapshot; identity checks will ask explicitly where needed.")
		}
		return snap
	}
	snap.ok = true
	snap.workspaceID = list.WorkspaceID
	snap.list = list.Deployments
	for _, d := range list.Deployments {
		if d.ID != "" {
			snap.byID[d.ID] = d
		}
		if d.Name != "" {
			snap.byName[d.Name] = append(snap.byName[d.Name], d)
		}
	}
	return snap
}

// findByID returns the deployment with this exact stable ID.
func (s deploymentSnapshot) findByID(id string) (mistralapi.DeploymentSummary, bool) {
	d, ok := s.byID[id]
	return d, ok
}

// findByName returns the deployments with this exact name (several when
// duplicate names exist — callers must treat that as ambiguous).
func (s deploymentSnapshot) findByName(name string) []mistralapi.DeploymentSummary {
	return s.byName[name]
}

// newSince returns the deployments present in after but absent from before
// (by stable ID, then by name for ID-less entries).
func (s deploymentSnapshot) newSince(before deploymentSnapshot) []mistralapi.DeploymentSummary {
	var out []mistralapi.DeploymentSummary
	for _, d := range s.list {
		if d.ID != "" {
			if _, existed := before.byID[d.ID]; existed {
				continue
			}
		} else if d.Name != "" {
			if len(before.byName[d.Name]) > 0 {
				continue
			}
		}
		out = append(out, d)
	}
	return out
}

// describe renders one verified candidate for display: name, stable ID and
// creation time — never a secret, never a guess.
func describeDeployment(d mistralapi.DeploymentSummary) string {
	parts := []string{fmt.Sprintf("%q", d.Name)}
	if d.ID != "" {
		parts = append(parts, "id "+d.ID)
	}
	if d.CreatedAt != "" {
		parts = append(parts, "created "+d.CreatedAt)
	}
	return strings.Join(parts, ", ")
}

// describeCandidates renders a bounded candidate list for an ambiguous
// choice, so the user picks among verified resources instead of typing
// arbitrary text.
func describeCandidates(candidates []mistralapi.DeploymentSummary) string {
	const maxShown = 10
	var b strings.Builder
	for i, d := range candidates {
		if i >= maxShown {
			fmt.Fprintf(&b, "\n  ... and %d more (list truncated)", len(candidates)-maxShown)
			break
		}
		fmt.Fprintf(&b, "\n  - %s", describeDeployment(d))
	}
	return b.String()
}

// reconcileDeployedDeployment determines the identity and origin of the
// deployment a successful deploy produced, from the before/after snapshots
// and the name parsed from the deploy output. It returns ok=false when the
// identity cannot be determined automatically — the caller then falls back
// to the explicit-confirmation path (genuinely ambiguous case).
//
// Origin semantics: "created" (absent before, present after), "updated"
// (present before and after — the deploy updated an existing deployment),
// "preexisting" (present before; recorded when the installer did not
// create it). On a redeploy of an already-recorded deployment the recorded
// origin is preserved by the caller and this function is not consulted for
// origin.
type deploymentIdentity struct {
	ok        bool
	name      string
	id        string
	origin    string                         // "created" | "updated" | "preexisting"
	ambiguous []mistralapi.DeploymentSummary // verified candidates when the match is ambiguous
}

func reconcileDeployedDeployment(before, after deploymentSnapshot, parsedName, recordedName, recordedID string) deploymentIdentity {
	if !after.ok {
		return deploymentIdentity{}
	}
	// 1. Exact stable ID match (recorded from a previous run).
	if recordedID != "" {
		if d, found := after.findByID(recordedID); found {
			origin := "updated"
			if _, existed := before.findByID(recordedID); !existed && before.ok {
				origin = "created"
			}
			return deploymentIdentity{ok: true, name: d.Name, id: d.ID, origin: origin}
		}
		// The recorded ID is gone from the workspace: do not silently
		// re-target a name.
		return deploymentIdentity{ambiguous: after.list}
	}
	// 2. Exact name match (parsed from the deploy output or recorded).
	name := parsedName
	if name == "" {
		name = recordedName
	}
	if name != "" {
		matches := after.findByName(name)
		switch len(matches) {
		case 0:
			// The deploy succeeded but no deployment with that name is
			// visible: identity unknown, fall back.
			return deploymentIdentity{}
		case 1:
			d := matches[0]
			origin := "created"
			if before.ok && len(before.findByName(name)) > 0 {
				origin = "updated"
			}
			return deploymentIdentity{ok: true, name: d.Name, id: d.ID, origin: origin}
		default:
			// Duplicate names: genuinely ambiguous, show verified
			// candidates instead of picking one.
			return deploymentIdentity{ambiguous: matches}
		}
	}
	// 3. No name at all: exactly one NEW deployment appeared during our
	// deploy call — likely ours, but not proven: surface it as a verified
	// candidate for explicit confirmation.
	if before.ok {
		fresh := after.newSince(before)
		if len(fresh) == 1 {
			return deploymentIdentity{ambiguous: fresh}
		}
		if len(fresh) > 1 {
			return deploymentIdentity{ambiguous: fresh}
		}
	}
	return deploymentIdentity{}
}

// expectedDeployNames returns the deployment names this installation could
// produce, most specific first: the recorded name, the configured name, and
// the app name of the extracted mistral.json (the CLI defaults the app name
// from it). Used to surface same-name pre-existing deployments before a
// deploy — never to adopt one automatically.
func expectedDeployNames(a *config.Answers, recordedName, workDir string) []string {
	var names []string
	seen := map[string]bool{}
	add := func(n string) {
		n = strings.TrimSpace(n)
		if n != "" && !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	add(recordedName)
	if a != nil {
		add(a.DeploymentName)
	}
	if workDir != "" {
		//nolint:gosec // G304: path is the deployment work directory joined with the constant manifest file name
		if data, err := os.ReadFile(filepath.Join(workDir, release.ManifestFile)); err == nil {
			var m struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(data, &m) == nil {
				add(m.Name)
			}
		}
	}
	return names
}

// matchingDeployments returns the snapshot entries whose name exactly
// matches one of the expected names (duplicate names all included).
func matchingDeployments(snap deploymentSnapshot, names []string) []mistralapi.DeploymentSummary {
	var out []mistralapi.DeploymentSummary
	seen := map[string]bool{}
	for _, name := range names {
		for _, d := range snap.findByName(name) {
			key := d.ID + "|" + d.Name
			if !seen[key] {
				seen[key] = true
				out = append(out, d)
			}
		}
	}
	return out
}

// recordReconciledIdentity persists an identity that was verified
// automatically against the deployments API. On a first deploy the origin
// comes from the before/after diff; on a redeploy the recorded origin flag
// is preserved and a name difference is adopted only when the stable ID
// proves it is the same deployment (a rename), never on a name alone.
func (e *Engine) recordReconciledIdentity(ctx context.Context, ident deploymentIdentity, firstDeploy bool) {
	if firstDeploy {
		e.st.Resources.DeploymentName = ident.name
		if ident.id != "" {
			e.st.Resources.DeploymentID = ident.id
		}
		e.st.Resources.DeploymentPreexisting = ident.origin != "created"
		e.deps.UI.Show(ctx, fmt.Sprintf("Deployment identity verified via the API: %q (id %s) — origin: %s. Recorded automatically; no manual name entry was needed.", ident.name, ident.id, ident.origin))
		return
	}
	// Redeploy of an already-recorded deployment.
	if ident.id != "" && e.st.Resources.DeploymentID != "" && ident.id == e.st.Resources.DeploymentID {
		// Same stable ID: a name difference is a RENAME of the same
		// deployment — adopt the current name for further API calls.
		if ident.name != "" && ident.name != e.st.Resources.DeploymentName {
			e.deps.UI.Show(ctx, fmt.Sprintf("Deployment renamed: %q is now %q (same id %s) — updating the recorded name.", e.st.Resources.DeploymentName, ident.name, ident.id))
			e.st.Resources.DeploymentName = ident.name
		}
	} else if ident.name != "" && ident.name != e.st.Resources.DeploymentName {
		e.deps.UI.Show(ctx, fmt.Sprintf("Warning: the API reports deployment %q but the recorded deployment is %q; keeping the recorded identity — verify the target in Studio.", ident.name, e.st.Resources.DeploymentName))
	}
	if e.st.Resources.DeploymentID == "" && ident.id != "" {
		e.st.Resources.DeploymentID = ident.id
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Redeploy verified via the API against deployment %q (id %s).", e.st.Resources.DeploymentName, e.st.Resources.DeploymentID))
}

// recordReusedDeployment records an existing deployment the user chose to
// reuse instead of redeploying, always as pre-existing (adoption is never
// recorded as a creation). verifiedWorkspaceID is the top-level workspace_id
// from the same documented list response that supplied the candidate; it is
// not inferred from the deployment name, and the documented list items carry
// no workspace_id of their own.
func (e *Engine) recordReusedDeployment(ctx context.Context, d mistralapi.DeploymentSummary, verifiedWorkspaceID string) error {
	if verifiedWorkspaceID == "" {
		return fmt.Errorf("deploy: the verified deployment list has no workspace_id; refusing to record an incompletely identified reuse")
	}
	if e.st.WorkspaceID != "" && e.st.WorkspaceID != verifiedWorkspaceID {
		return fmt.Errorf("deploy: reused deployment workspace id %s does not match the confirmed local workspace id %s; refusing to change targets", verifiedWorkspaceID, e.st.WorkspaceID)
	}
	if e.st.Resources.DeploymentWorkspaceID != "" && e.st.Resources.DeploymentWorkspaceID != verifiedWorkspaceID {
		return fmt.Errorf("deploy: recorded deployment workspace id %s does not match the verified reuse workspace id %s; refusing to change targets", e.st.Resources.DeploymentWorkspaceID, verifiedWorkspaceID)
	}
	e.st.Resources.DeploymentName = d.Name
	if d.ID != "" {
		e.st.Resources.DeploymentID = d.ID
	}
	e.st.Resources.DeploymentWorkspaceID = verifiedWorkspaceID
	e.st.Resources.DeploymentPreexisting = true
	if err := e.save(); err != nil {
		return err
	}
	e.deps.UI.Show(ctx, fmt.Sprintf("Reusing the existing deployment %q (id %s, workspace id %s), recorded as pre-existing; no redeploy was performed.", d.Name, d.ID, verifiedWorkspaceID))
	return nil
}

// pickVerifiedCandidate asks the user to choose one of the verified
// candidates by its exact stable ID (or exact name when the entries carry
// no ID) from the list shown above — never by arbitrary free text.
func (e *Engine) pickVerifiedCandidate(ctx context.Context, candidates []mistralapi.DeploymentSummary) (mistralapi.DeploymentSummary, bool, error) {
	answer, err := e.deps.UI.Ask(ctx, "Enter the exact deployment ID of the candidate to record from the list above (leave empty to stop):", "")
	if err != nil {
		return mistralapi.DeploymentSummary{}, false, err
	}
	choice := strings.TrimSpace(answer)
	if choice == "" {
		return mistralapi.DeploymentSummary{}, false, nil
	}
	hasIDs := false
	for _, d := range candidates {
		if d.ID != "" {
			hasIDs = true
			break
		}
	}
	for _, d := range candidates {
		if hasIDs && d.ID != "" && d.ID == choice {
			return d, true, nil
		}
		if !hasIDs && d.Name == choice {
			return d, true, nil
		}
	}
	return mistralapi.DeploymentSummary{}, false, fmt.Errorf("deploy: %q is not among the verified candidates shown; stopping without recording anything", choice)
}

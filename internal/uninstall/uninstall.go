// Package uninstall inventories the resources of an installation, asks for an
// explicit confirmation, preserves pre-existing or shared resources, cleans
// the local state, and documents the manual remote deletions.
//
// The installer deliberately calls NO delete API endpoint: none is part of
// the documented contract verified for this release. Remote deletion is a
// guided manual checklist (GitHub settings pages and Mistral Studio sections).
package uninstall

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mistral-review/cli/internal/doctor"
	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/state"
)

// Resource is one inventoried resource.
type Resource struct {
	Name       string
	Identifier string
	Origin     string // "created by installer", "updated by installer (…)", "pre-existing (preserved)", "shared (preserved)", "ambiguous (manual verification required)", "local"
	Action     string
}

// Deps groups the uninstall dependencies.
type Deps struct {
	Store *state.Store
	// Credentials is the installation-scoped credential store. When set,
	// uninstall deletes this installation's vault entries after the existing
	// confirmation. When nil, only the legacy credentials.json is removed
	// (via Store.Wipe).
	Credentials *state.CredentialStore
	GitHub      *github.Client
	UI          UI
}

// UI is the interaction surface for uninstall.
type UI interface {
	Confirm(ctx context.Context, message string) (bool, error)
	Ask(ctx context.Context, prompt, defaultValue string) (string, error)
	Show(ctx context.Context, message string)
}

// Options configures an uninstall run.
type Options struct {
	Yes       bool // skip the typed confirmation (still prints the inventory)
	KeepLocal bool // keep the local state directory
}

// Inventory builds the resource list from the persisted state.
func Inventory(st *state.State, githubClient *github.Client) []Resource {
	res := st.Resources
	var out []Resource
	origin := func(preexisting bool) string {
		if preexisting {
			return "pre-existing (preserved)"
		}
		return "created by installer"
	}
	if res.GitHubAppID != 0 {
		out = append(out, Resource{
			Name:       "GitHub App",
			Identifier: fmt.Sprintf("%s (id %d)", res.GitHubAppSlug, res.GitHubAppID),
			Origin:     origin(res.GitHubAppPreexisting),
			Action:     "manual: GitHub > Settings > Applications > GitHub Apps > " + res.GitHubAppSlug + " > Delete (and revoke the installation)",
		})
	}
	if res.InstallationID != 0 {
		out = append(out, Resource{
			Name:       "GitHub App installation",
			Identifier: fmt.Sprintf("id %d", res.InstallationID),
			Origin:     "created by installer",
			Action:     "manual: revoke at " + githubClient.InstallationsURL(),
		})
	}
	if res.DeploymentName != "" {
		out = append(out, Resource{
			Name:       "Mistral worker deployment",
			Identifier: res.DeploymentName,
			Origin:     origin(res.DeploymentPreexisting),
			Action:     "manual: Mistral Studio > Deployments > " + res.DeploymentName,
		})
	}
	if res.WebhookID != "" {
		out = append(out, Resource{
			Name:       "Mistral webhook",
			Identifier: res.WebhookID,
			Origin:     origin(res.WebhookPreexisting),
			Action:     "manual: Mistral Studio > Webhooks (delete the trigger first if you use the API later)",
		})
	}
	if res.TriggerID != "" {
		out = append(out, Resource{
			Name:       "Mistral trigger",
			Identifier: res.TriggerID,
			Origin:     origin(res.TriggerPreexisting),
			Action:     "manual: Mistral Studio > Triggers",
		})
	}
	// Workspace secrets inventory (issue #12): use the persisted per-install
	// metadata instead of global-name assumptions, and claim ownership only
	// for records that pass the shared per-record validation (record
	// namespace, key/name, expected env, workspace ID and metadata coherence
	// — see doctor.ClassifyOwnership). Intents and legacy, mismatched,
	// malformed or unverifiable records stay in an ambiguous/manual-
	// verification bucket: their content is withheld and no deletion is
	// suggested for them.
	meta, metaErr := provision.ReadWorkspaceSecretMetadata(st.Config)
	switch {
	case metaErr != nil:
		out = append(out, Resource{
			Name:       "Workspace secrets",
			Identifier: "metadata corrupted: " + firstLineUninstall(metaErr.Error()),
			Origin:     "ambiguous (manual verification required)",
			Action:     "manual: reconcile the state file, then verify exact secret names in Mistral Studio > Secrets Manager before deleting anything",
		})
	case meta.Namespace == "" && len(meta.Operations) == 0 && len(meta.WriteIntents) == 0 && meta.Binding == nil && meta.BindingIntent == nil:
		// No automatic provisioning metadata: legacy manual install.
		out = append(out, Resource{
			Name:       "Workspace secrets",
			Identifier: "mistral-review-* (created manually in Secrets Manager; no per-install namespace recorded)",
			Origin:     "shared (preserved)",
			Action:     "manual: Mistral Studio > Secrets Manager — delete only the secrets you created for this installation",
		})
	default:
		class := doctor.ClassifyOwnership(meta, st.WorkspaceID, st.Resources.DeploymentName)
		if class.Namespace == "" {
			// Legacy fixed-prefix metadata (or an invalid namespace, which
			// the classifier withholds): no record is claimable and no
			// record content is displayed.
			out = append(out, Resource{
				Name:       "Workspace secrets (legacy)",
				Identifier: fmt.Sprintf("fixed-prefix records without a valid per-install namespace (%d operation record(s), %d write intent(s)); none claimed as owned", len(meta.Operations), len(meta.WriteIntents)),
				Origin:     "ambiguous (manual verification required)",
				Action:     "manual: verify ownership in Mistral Studio > Secrets Manager before changing anything; legacy records are never adopted and no deletion is suggested by this inventory",
			})
		} else {
			// Owned operations: the names passed per-record validation, so
			// they are safe to display. The origin distinguishes created
			// from updated so an update record is never mislabeled as a
			// creation.
			for _, owned := range class.Owned {
				origin := "created by installer"
				if owned.Kind == provision.SecretOpUpdated {
					origin = "updated by installer (new version of an installer-owned name)"
				}
				out = append(out, Resource{
					Name:       "Workspace secret",
					Identifier: fmt.Sprintf("%s (env %s, %s)", owned.Name, owned.EnvVar, owned.Kind),
					Origin:     origin,
					Action:     "manual: Mistral Studio > Secrets Manager > " + owned.Name + " — verify the exact name and ownership before deleting",
				})
			}
			// Rejected operation records: aggregated, content withheld, no
			// deletion suggested.
			if n := doctor.RejectedTotal(class.RejectedOperations); n > 0 {
				out = append(out, Resource{
					Name:       "Workspace secret records (not validated)",
					Identifier: fmt.Sprintf("%d operation record(s) failed ownership validation (%s); names withheld", n, doctor.DescribeRejections(class.RejectedOperations)),
					Origin:     "ambiguous (manual verification required)",
					Action:     "manual: verify the current secrets in Mistral Studio > Secrets Manager; unvalidated records are not claimed as owned and no deletion is suggested by this inventory",
				})
			}
			// Coherent write intents: aggregated by status, names withheld.
			// Intents are never ownership records.
			if len(class.IntentCounts) > 0 {
				parts := make([]string, 0, len(class.IntentCounts))
				for _, status := range []provision.WorkspaceSecretIntentStatus{provision.SecretIntentUncertain, provision.SecretIntentInProgress, provision.SecretIntentRejected} {
					if count := class.IntentCounts[status]; count > 0 {
						parts = append(parts, fmt.Sprintf("%d %s", count, status))
					}
				}
				out = append(out, Resource{
					Name:       "Workspace secret write intents (ambiguous)",
					Identifier: strings.Join(parts, ", ") + "; names withheld",
					Origin:     "ambiguous (manual verification required)",
					Action:     "manual: a previous write may have applied; verify the current secrets and versions in Mistral Studio > Secrets Manager — intents are never ownership records and no deletion is suggested by this inventory",
				})
			}
			if n := doctor.RejectedTotal(class.RejectedIntents); n > 0 {
				out = append(out, Resource{
					Name:       "Workspace secret write intents (not validated)",
					Identifier: fmt.Sprintf("%d intent record(s) failed coherence validation (%s); names withheld", n, doctor.DescribeRejections(class.RejectedIntents)),
					Origin:     "ambiguous (manual verification required)",
					Action:     "manual: verify the current secrets in Mistral Studio > Secrets Manager; unvalidated intents are not claimed and no deletion is suggested by this inventory",
				})
			}
			if class.BindingIntent.Present {
				identifier := "binding intent record failed coherence validation (" + string(class.BindingIntent.Rejection) + "); details withheld"
				if class.BindingIntent.Coherent {
					identifier = fmt.Sprintf("ambiguous binding intent (status %s) for the recorded deployment", class.BindingIntent.Status)
				}
				out = append(out, Resource{
					Name:       "Workspace secret binding (ambiguous intent)",
					Identifier: identifier,
					Origin:     "ambiguous (manual verification required)",
					Action:     "manual: verify the deployment bindings in Mistral Studio > Deployments before changing anything — an intent is not proof and no change is suggested by this inventory",
				})
			}
		}
	}
	out = append(out, Resource{
		Name:       "Local state directory",
		Identifier: "",
		Origin:     "local",
		Action:     "removed by this command after confirmation (unless --keep-local)",
	})
	return out
}

// firstLineUninstall truncates an error to its first line, bounded, for
// display in the inventory.
func firstLineUninstall(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// installerWrittenOrigin reports whether an origin labels a resource as
// written by this installer (created, or updated as a new version of an
// installer-owned name). Only those resources go on the manual remote
// checklist; ambiguous origins never do.
func installerWrittenOrigin(origin string) bool {
	return strings.HasPrefix(origin, "created by installer") || strings.HasPrefix(origin, "updated by installer")
}

// Run performs the uninstall flow. It makes no remote call at all.
func Run(ctx context.Context, deps Deps, opts Options, out io.Writer) error {
	st, err := deps.Store.Load()
	if err != nil {
		return fmt.Errorf("uninstall: no local installation found (%w)", err)
	}
	inventory := Inventory(st, deps.GitHub)

	fmt.Fprintln(out, "Uninstall inventory")
	fmt.Fprintln(out, "===================")
	for _, r := range inventory {
		id := r.Identifier
		if id == "" {
			id = deps.Store.Dir()
		}
		fmt.Fprintf(out, "- %s: %s [%s]\n    %s\n", r.Name, id, r.Origin, r.Action)
	}
	// Show the vault credential entries that will be deleted (this
	// installation's scope only).
	if deps.Credentials != nil {
		if meta, metaErr := deps.Credentials.ReadCredentialMetadata(); metaErr == nil && meta.Backend != "" {
			fmt.Fprintf(out, "- Vault credentials: backend %q, installation %s [local]\n    deleted by this command after confirmation (this installation's entries only)\n", meta.Backend, meta.InstallationID)
		}
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Pre-existing and shared resources are PRESERVED. Remote resources are NOT deleted")
	fmt.Fprintln(out, "automatically: no delete API endpoint is part of the verified contract, so the")
	fmt.Fprintln(out, "manual actions above are the supported path.")

	if !opts.Yes {
		slug := st.Resources.GitHubAppSlug
		prompt := fmt.Sprintf("Type the GitHub App slug (%s) to confirm the LOCAL uninstall", slug)
		answer, err := deps.UI.Ask(ctx, prompt, "")
		if err != nil {
			return err
		}
		if strings.TrimSpace(answer) != slug {
			fmt.Fprintln(out, "Confirmation mismatch. Nothing was changed.")
			return fmt.Errorf("uninstall aborted: confirmation mismatch")
		}
		ok, err := deps.UI.Confirm(ctx, "Remove the local state directory "+deps.Store.Dir()+" and this installation's vault credential entries (credentials included)?")
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintln(out, "Local cleanup refused. Nothing was changed.")
			return fmt.Errorf("uninstall aborted: local cleanup refused")
		}
	}

	if !opts.KeepLocal {
		// Delete this installation's vault entries BEFORE wiping the local
		// state directory: the vault entries are scoped to this installation
		// ID and must not outlive the uninstall. Only entries under this
		// installation's namespace are touched; other installations sharing
		// the same backend are unaffected.
		if deps.Credentials != nil {
			recovered, err := deps.Credentials.DeleteCredentialsRecovery()
			if err != nil {
				return fmt.Errorf("uninstall: could not delete vault entries for installation %s: %w — the local state directory was NOT wiped; resolve the vault backend issue and rerun uninstall", deps.Credentials.InstallationID(), err)
			}
			if recovered {
				fmt.Fprintln(out, "WARNING: the vault file was corrupted and could not be read. The corrupted file was removed without individual entry verification. Any credentials it contained are destroyed.")
				fmt.Fprintln(out, "Vault credential file removed (corrupted, backend: "+deps.Credentials.BackendName()+").")
			} else {
				fmt.Fprintln(out, "Vault credential entries for this installation deleted (backend: "+deps.Credentials.BackendName()+").")
			}
		}
		if err := deps.Store.Wipe(); err != nil {
			return err
		}
		if _, err := os.Stat(deps.Store.Dir()); err == nil {
			fmt.Fprintln(out, "Installation files removed (state, credentials, downloaded releases).")
			fmt.Fprintln(out, "The directory "+deps.Store.Dir()+" was KEPT because it contains files that do not belong to this installation — they were preserved.")
		} else {
			fmt.Fprintln(out, "Local state directory removed (state, credentials, downloaded releases).")
		}
	} else {
		fmt.Fprintln(out, "Local state directory kept (--keep-local).")
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Remaining manual steps (remote resources are still present):")
	for _, r := range inventory {
		if installerWrittenOrigin(r.Origin) {
			fmt.Fprintf(out, "- %s: %s\n", r.Name, r.Action)
		}
	}
	return nil
}

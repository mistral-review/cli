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

	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/state"
)

// Resource is one inventoried resource.
type Resource struct {
	Name       string
	Identifier string
	Origin     string // "created by installer", "pre-existing (preserved)", "shared (preserved)", "local"
	Action     string
}

// Deps groups the uninstall dependencies.
type Deps struct {
	Store  *state.Store
	GitHub *github.Client
	UI     UI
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
	out = append(out, Resource{
		Name:       "Workspace secrets",
		Identifier: "mistral-review-* (created manually in Secrets Manager)",
		Origin:     "shared (preserved)",
		Action:     "manual: Mistral Studio > Secrets Manager — delete only the secrets you created for this installation",
	})
	out = append(out, Resource{
		Name:       "Local state directory",
		Identifier: "",
		Origin:     "local",
		Action:     "removed by this command after confirmation (unless --keep-local)",
	})
	return out
}

// Run performs the uninstall flow. It makes no remote call at all.
func Run(ctx context.Context, deps Deps, opts Options, out io.Writer) error {
	st, err := deps.Store.Load()
	if err != nil {
		return fmt.Errorf("uninstall: no local installation found (%v)", err)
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
		ok, err := deps.UI.Confirm(ctx, "Remove the local state directory "+deps.Store.Dir()+" (credentials included)?")
		if err != nil {
			return err
		}
		if !ok {
			fmt.Fprintln(out, "Local cleanup refused. Nothing was changed.")
			return fmt.Errorf("uninstall aborted: local cleanup refused")
		}
	}

	if !opts.KeepLocal {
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
		if strings.HasPrefix(r.Origin, "created by installer") {
			fmt.Fprintf(out, "- %s: %s\n", r.Name, r.Action)
		}
	}
	return nil
}

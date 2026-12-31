// Package doctor runs read-only diagnostics over an existing installation:
// rights, worker, bindings, webhook and trigger. It never displays secret
// values and never modifies any resource: every remote call it makes is a
// GET, and local checks only read files.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/vault"
)

// Status is one diagnostic result.
type Status string

const (
	StatusOK   Status = "OK"
	StatusWarn Status = "WARN"
	StatusFail Status = "FAIL"
)

// Check is one diagnostic line.
type Check struct {
	Name   string
	Status Status
	Detail string
	Hint   string
}

// Report is the full diagnostic output.
type Report struct {
	Checks []Check
}

// OK reports whether no check failed.
func (r *Report) OK() bool {
	for _, c := range r.Checks {
		if c.Status == StatusFail {
			return false
		}
	}
	return true
}

// Deps groups the doctor dependencies.
type Deps struct {
	Store *state.Store
	// Credentials is the installation-scoped credential store. When nil,
	// doctor falls back to reading the legacy credentials.json file.
	Credentials *state.CredentialStore
	Runner      preflight.Runner
	GitHub      *github.Client
	Mistral     *mistralapi.Client
	Now         func() time.Time
}

// Run performs every read-only check and returns the report. Secret values
// are never included in the report.
func Run(ctx context.Context, deps Deps) *Report {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	r := &Report{}
	add := func(name string, status Status, detail, hint string) {
		r.Checks = append(r.Checks, Check{Name: name, Status: status, Detail: detail, Hint: hint})
	}

	// --- Local state -------------------------------------------------------
	st, err := deps.Store.Load()
	if err != nil {
		add("local state", StatusFail, err.Error(), "run `mistral-review setup` first")
		return r
	}
	add("local state", StatusOK, "state file present (format v"+fmt.Sprint(st.FormatVersion)+")", "")

	// --- Credentials (vault backend health, no secret values) ---------------
	var creds *state.Credentials
	if deps.Credentials != nil {
		meta, metaErr := deps.Credentials.ReadCredentialMetadata()
		switch {
		case metaErr != nil:
			add("credentials", StatusFail, "credential metadata unreadable: "+firstLine(metaErr.Error()), "rerun setup to recreate the GitHub App credentials")
		case meta.Backend == "":
			if meta.LegacyPresent {
				add("credentials", StatusWarn, "legacy credentials.json present but not yet migrated to a vault backend", "rerun `mistral-review setup` to migrate credentials into the vault")
			} else if meta.InstallationID != "" {
				// Installation ID exists but no backend recorded — interrupted
				// setup. Vault entries may exist under this ID.
				add("credentials", StatusFail, fmt.Sprintf("interrupted setup: installation ID %s is recorded but no credential backend — vault entries may be orphaned", meta.InstallationID), "rerun `mistral-review setup` to complete credential storage, or run `mistral-review uninstall` to clean up")
			} else {
				add("credentials", StatusFail, "no credentials configured — setup has not created a GitHub App yet", "run `mistral-review setup` to create the GitHub App and store its credentials")
			}
		default:
			// P2: Check state directory mismatch BEFORE probing the vault.
			// A moved installation must be reported as a mismatch on the
			// credentials line, not as healthy.
			mismatchErr := deps.Credentials.CheckStateDirectoryMismatch()
			if mismatchErr != nil {
				var mismatch *state.StateDirectoryMismatchError
				if errors.As(mismatchErr, &mismatch) {
					add("credentials", StatusFail, fmt.Sprintf("state directory mismatch: recorded for %q but current directory resolves to %q — the installation may have been moved or copied", mismatch.RecordedDir, mismatch.CurrentDir), "restore the original --home path, or if this is a legitimate move, rerun with --adopt-state-dir")
				} else {
					add("credentials", StatusFail, "cannot verify state directory identity: "+firstLine(mismatchErr.Error()), "resolve the state directory issue and rerun doctor")
				}
			} else {
				// Use ProbeCredentials for full failure-mode distinction.
				status := deps.Credentials.ProbeCredentials()
				switch {
				case status.Error != nil && status.NotFound:
					add("credentials", StatusFail, fmt.Sprintf("vault backend %q is reachable but credential entries are missing for installation %s", meta.Backend, meta.InstallationID), "rerun setup to recreate the GitHub App credentials")
				case status.Error != nil && errors.Is(status.Error, vault.ErrLocked):
					add("credentials", StatusFail, fmt.Sprintf("vault backend %q is LOCKED: %s", meta.Backend, firstLine(status.Error.Error())), "unlock the keyring (macOS: Keychain Access; Linux: gnome-keyring-daemon) and rerun doctor")
				case status.Error != nil && errors.Is(status.Error, vault.ErrUnavailable):
					add("credentials", StatusFail, fmt.Sprintf("vault backend %q is UNAVAILABLE: %s", meta.Backend, firstLine(status.Error.Error())), "restore backend access or explicitly select --credentials-backend file")
				case status.Error != nil && errors.Is(status.Error, vault.ErrPermissionDenied):
					add("credentials", StatusFail, fmt.Sprintf("vault backend %q DENIED permission: %s", meta.Backend, firstLine(status.Error.Error())), "check OS keychain/credential-manager permissions")
				case status.Error != nil && errors.Is(status.Error, vault.ErrCorrupted):
					add("credentials", StatusFail, fmt.Sprintf("vault backend %q has CORRUPTED entries: %s", meta.Backend, firstLine(status.Error.Error())), "rerun setup to recreate the GitHub App credentials; do not reuse corrupted entries")
				case status.Error != nil:
					add("credentials", StatusFail, fmt.Sprintf("vault backend %q error: %s", meta.Backend, firstLine(status.Error.Error())), "resolve the backend issue and rerun doctor")
				case status.Present:
					// For the file backend, also verify file permissions.
					if meta.Backend == "file" {
						vaultPath := filepath.Join(deps.Store.Dir(), state.VaultFile)
						if permErr := state.CheckFilePermissions(vaultPath); permErr != nil {
							add("credentials", StatusWarn, fmt.Sprintf("vault file %s permissions are not user-only: %s", vaultPath, firstLine(permErr.Error())), "restore user-only permissions (0600 / user-only DACL) on "+vaultPath)
						} else {
							detail := fmt.Sprintf("vault backend %q healthy; credentials present for installation %s, user-only file permissions (values not displayed)", meta.Backend, meta.InstallationID)
							if meta.MigratedAt != "" {
								detail += "; migrated from legacy credentials.json at " + meta.MigratedAt
							}
							add("credentials", StatusOK, detail, "")
						}
					} else {
						detail := fmt.Sprintf("vault backend %q healthy; credentials present for installation %s (values not displayed)", meta.Backend, meta.InstallationID)
						if meta.MigratedAt != "" {
							detail += "; migrated from legacy credentials.json at " + meta.MigratedAt
						}
						add("credentials", StatusOK, detail, "")
					}
					if meta.LegacyPresent {
						add("credentials", StatusWarn, "legacy credentials.json still present (migration may be incomplete)", "verify the vault contents, then remove the legacy file manually")
					}
				}
			} // end else (no mismatch)
		}
		// Load credentials for the GitHub JWT checks below.
		if loaded, loadErr := deps.Credentials.LoadCredentials(); loadErr == nil {
			creds = loaded
		}
	} else {
		// Legacy path: read credentials.json directly.
		loaded, err := deps.Store.LoadCredentials()
		if err != nil {
			// Distinguish "no credentials ever created" (fresh install or
			// incomplete setup) from "existing file is unreadable" (corrupt
			// or permission-denied). The recovery guidance differs.
			credPath := filepath.Join(deps.Store.Dir(), state.CredentialsFile)
			if _, statErr := os.Stat(credPath); os.IsNotExist(statErr) {
				add("credentials", StatusFail, "no credentials found — setup has not created a GitHub App yet", "run `mistral-review setup` to create the GitHub App and store its credentials")
			} else {
				add("credentials", StatusFail, "existing credentials file is unreadable: "+firstLine(err.Error()), "fix the file permissions or remove the corrupted file, then rerun `mistral-review setup`")
			}
		} else {
			creds = loaded
			credPath := filepath.Join(deps.Store.Dir(), state.CredentialsFile)
			permErr := state.CheckFilePermissions(credPath)
			if creds.GitHubAppID == 0 || creds.PEM == "" || creds.WebhookSecret == "" {
				add("credentials", StatusFail, "credentials file is missing required fields", "rerun the github_app step")
			} else if permErr != nil {
				add("credentials", StatusWarn, "credentials file permissions are not user-only: "+firstLine(permErr.Error()), "restore user-only permissions on "+credPath)
			} else {
				add("credentials", StatusOK, "credentials present in legacy credentials.json, user-only permissions (values not displayed)", "rerun `mistral-review setup` to migrate credentials into a vault backend")
			}
		}
	}

	// --- Tools and rights (read-only) --------------------------------------
	toolsOK := true
	for _, check := range preflight.Tools(deps.Runner) {
		if !check.OK {
			toolsOK = false
			add("tool "+check.Name, StatusFail, "missing", check.Hint)
		}
	}
	if toolsOK {
		add("tools", StatusOK, "mistral CLI present (the only tool the installer runs; GitHub steps run in the browser)", "")
	}
	if check, _ := preflight.MistralAuth(deps.Runner); check.OK {
		add("mistral auth", StatusOK, check.Detail, "")
	} else {
		add("mistral auth", StatusFail, "not authenticated", check.Hint)
	}
	if preflight.MistralAPIKeyPresent() {
		add("mistral api key", StatusOK, "MISTRAL_API_KEY is set (value not displayed)", "")
	} else {
		add("mistral api key", StatusFail, "MISTRAL_API_KEY is not set", "export MISTRAL_API_KEY from Mistral Console")
	}

	// --- Release integrity (local, read-only) -------------------------------
	if st.Resources.ArchivePath != "" {
		if err := release.VerifyArchive(st.Resources.ArchivePath, st.Resources.ReleaseSHA256); err != nil {
			add("release archive", StatusFail, err.Error(), "rerun `mistral-review update` to fetch a clean archive")
		} else {
			add("release archive", StatusOK, "SHA256 matches the recorded checksum ("+st.Resources.ReleaseVersion+")", "")
		}
	} else {
		add("release archive", StatusWarn, "no archive path recorded", "")
	}
	if st.Resources.WorkDir != "" {
		if _, err := os.Stat(filepath.Join(st.Resources.WorkDir, release.ManifestFile)); err != nil {
			add("work directory", StatusFail, "mistral.json missing from "+st.Resources.WorkDir, "rerun `mistral-review update`")
		} else {
			add("work directory", StatusOK, st.Resources.WorkDir, "")
		}
	}

	// --- Worker version (recorded vs verified, issue #17) -------------------
	// The recorded version comes from local state only. The Mistral
	// deployments API does not expose the deployed worker version in its
	// documented response schema, so the actual remote version CANNOT be
	// verified from the available read-only APIs. This check never claims
	// otherwise: it reports the recorded version and states explicitly that
	// the remote version is unverified.
	switch st.Resources.ReleaseVersion {
	case "":
		add("worker version", StatusWarn, "no worker version recorded in local state", "run `mistral-review setup` first")
	default:
		detail := "recorded worker version v" + st.Resources.ReleaseVersion + " (from local state; the actual remote deployment version is NOT verifiable from the available Mistral API — verify in Studio > Deployments)"
		if st.Resources.DeploymentName != "" && deps.Mistral != nil && deps.Mistral.APIKey != "" {
			// The deployment is reachable (checked below), but reachability
			// does not verify the version: the API response carries no
			// version field. Say so honestly.
			detail = "recorded worker version v" + st.Resources.ReleaseVersion + " (local state). Deployment " + st.Resources.DeploymentName + " is checked separately below; the Mistral API does not expose the deployed worker version, so the remote version remains UNVERIFIED — confirm it in Studio > Deployments"
			add("worker version", StatusWarn, detail, "the recorded version proves what was last deployed by this CLI, not what currently runs remotely")
		} else {
			add("worker version", StatusOK, detail, "")
		}
	}

	// --- Worker deployment and bindings (read-only GETs) --------------------
	if st.Resources.DeploymentName != "" && deps.Mistral != nil && deps.Mistral.APIKey != "" {
		dep, err := deps.Mistral.GetDeployment(ctx, st.Resources.DeploymentName)
		if err != nil {
			add("worker deployment", StatusWarn, "could not read deployment "+st.Resources.DeploymentName+" (GET endpoint unverified): "+firstLine(err.Error()), "check Studio > Deployments manually")
		} else if !dep.SecretsPresent {
			add("worker deployment", StatusWarn, "deployment "+st.Resources.DeploymentName+" reachable but its bindings list is absent or unreadable", "check Studio > Deployments manually")
		} else {
			names := make([]string, 0, len(dep.Secrets))
			for _, b := range dep.Secrets {
				names = append(names, mistralapi.BindingEnvVar(b))
			}
			add("worker deployment", StatusOK, fmt.Sprintf("%s reachable; bound env vars: %s (values are write-only)", st.Resources.DeploymentName, strings.Join(names, ", ")), "")
		}
	} else {
		add("worker deployment", StatusWarn, "no deployment name recorded", "")
	}

	// --- Webhook and trigger ------------------------------------------------
	if st.Resources.WebhookID == "" {
		add("webhook", StatusFail, "no webhook id recorded", "rerun setup")
	} else {
		add("webhook", StatusOK, "webhook id "+st.Resources.WebhookID+" recorded; url "+st.Resources.WebhookURL, "verify the URL in Studio > Webhooks (GET /v1/webhooks/<id> is not part of the verified contract)")
	}
	if st.Resources.TriggerID == "" {
		add("trigger", StatusFail, "no trigger id recorded", "rerun setup")
	} else if deps.Mistral != nil && deps.Mistral.APIKey != "" {
		events, err := deps.Mistral.TriggerEvents(ctx, st.Resources.TriggerID)
		if err != nil {
			add("trigger", StatusWarn, "could not read trigger events: "+firstLine(err.Error()), "check Studio > Triggers manually")
		} else if len(events) == 0 {
			add("trigger", StatusWarn, "trigger "+st.Resources.TriggerID+" has no recorded event yet", "mention the bot on a test pull request")
		} else {
			last := events[len(events)-1]
			add("trigger", StatusOK, fmt.Sprintf("trigger %s: %d event(s), latest status %s (%s)", st.Resources.TriggerID, len(events), last.Status, last.CreatedAt), "")
		}
	}

	// --- GitHub side (read-only GETs with the app JWT) ----------------------
	if creds != nil && creds.PEM != "" && creds.GitHubAppID != 0 && deps.GitHub != nil {
		jwt, err := github.SignAppJWT([]byte(creds.PEM), creds.GitHubAppID, deps.Now())
		if err != nil {
			add("github app jwt", StatusFail, "could not sign an app JWT from the stored PEM: "+firstLine(err.Error()), "the PEM may be corrupted; rerun the github_app step")
		} else {
			add("github app jwt", StatusOK, "app JWT signed from the stored PEM (proves the key is usable)", "")
			hook, err := deps.GitHub.GetHookConfig(ctx, jwt)
			if err != nil {
				add("github webhook config", StatusWarn, "could not read the app webhook config: "+firstLine(err.Error()), "check the App settings page manually")
			} else {
				if st.Resources.WebhookURL != "" && hook.URL != st.Resources.WebhookURL {
					add("github webhook config", StatusFail, "webhook URL mismatch: GitHub has "+hook.URL+", state has "+st.Resources.WebhookURL, "update the App webhook URL (setup step hook_url)")
				} else if hook.ContentType != "json" {
					add("github webhook config", StatusWarn, "webhook content type is "+hook.ContentType+", expected json", "set the content type to json in the App settings")
				} else {
					add("github webhook config", StatusOK, "webhook URL matches the Mistral webhook; content type json (secret is masked by GitHub and never compared)", "")
				}
			}
			installations, err := deps.GitHub.ListInstallations(ctx, jwt)
			if err != nil {
				add("github installation", StatusWarn, "could not list installations: "+firstLine(err.Error()), "check GitHub > Settings > Applications")
			} else if len(installations) == 0 {
				add("github installation", StatusFail, "the app has no installation", "install the app on the selected repositories")
			} else {
				add("github installation", StatusOK, fmt.Sprintf("%d installation(s) visible", len(installations)), "")
			}
		}
	}

	// --- Configuration coherence ---------------------------------------------
	if st.Resources.GitHubAppSlug != "" {
		wantLogin := config.BotLogin(st.Resources.GitHubAppSlug)
		if st.Resources.BotLogin != "" && st.Resources.BotLogin != wantLogin {
			add("bot login", StatusWarn, "recorded bot login "+st.Resources.BotLogin+" differs from derived "+wantLogin, "check GITHUB_APP_BOT_LOGIN binding")
		} else {
			add("bot login", StatusOK, wantLogin, "")
		}
	}

	// --- Workspace secrets inventory (issue #12) ----------------------------
	// Read-only view of the per-install namespaced secret metadata. Ownership
	// is claimed ONLY for records that pass per-record validation (namespace,
	// key/name, expected env, workspace ID and metadata coherence — see
	// ClassifyOwnership). Legacy, mismatched, malformed or unverifiable
	// records are reported as ambiguous without echoing their content and are
	// never counted as owned. No value is ever displayed.
	if meta, metaErr := provision.ReadWorkspaceSecretMetadata(st.Config); metaErr != nil {
		add("workspace secrets", StatusFail, "workspace secret metadata is corrupted: "+firstLine(metaErr.Error()), "reconcile the state file explicitly before rerunning setup")
	} else if meta.Namespace == "" && len(meta.Operations) == 0 && len(meta.WriteIntents) == 0 && meta.Binding == nil && meta.BindingIntent == nil {
		// No workspace secret metadata at all: either a legacy manual
		// install or a setup that has not reached the secrets step yet.
		if st.Resources.DeploymentName != "" {
			add("workspace secrets", StatusWarn, "no automatic workspace secret metadata recorded (legacy manual install or secrets step not yet run)", "rerun `mistral-review setup` to provision secrets automatically with a per-install namespace")
		}
	} else {
		class := ClassifyOwnership(meta, st.WorkspaceID, st.Resources.DeploymentName)
		if class.Namespace == "" {
			// Legacy fixed-prefix metadata (or an invalid namespace, which
			// ClassifyOwnership withholds): no record is claimable and no
			// record content is displayed.
			bindingNote := ""
			if meta.Binding != nil {
				bindingNote = ", binding record present"
			}
			if meta.BindingIntent != nil {
				bindingNote += ", binding intent present"
			}
			add("workspace secrets", StatusWarn, fmt.Sprintf("legacy workspace-secret metadata without a valid per-install namespace (%d operation record(s), %d write intent(s)%s); no record is claimed as owned and no record content is displayed", len(meta.Operations), len(meta.WriteIntents), bindingNote), "reconcile the fixed-prefix secrets and bindings in Studio > Secrets Manager / Deployments and migrate the state explicitly")
		} else {
			switch {
			case len(class.Owned) > 0:
				created, updated := 0, 0
				for _, owned := range class.Owned {
					if owned.Kind == provision.SecretOpUpdated {
						updated++
					} else {
						created++
					}
				}
				// The full namespace is displayed (it is deliberately not a
				// secret); it is never sliced, so short or malformed
				// namespaces cannot panic or be misread.
				add("workspace secrets", StatusOK, fmt.Sprintf("per-install namespace %s recorded; %d owned secret record(s) passed per-record validation (%d created, %d updated)", class.Namespace, len(class.Owned), created, updated), "")
			case len(meta.Operations) == 0 && len(meta.WriteIntents) == 0 && meta.Binding == nil && meta.BindingIntent == nil:
				add("workspace secrets", StatusWarn, fmt.Sprintf("per-install namespace %s is recorded but no secret operation is recorded yet", class.Namespace), "rerun `mistral-review setup` to complete the secrets step")
			}
			if n := RejectedTotal(class.RejectedOperations); n > 0 {
				add("workspace secrets", StatusWarn, fmt.Sprintf("%d operation record(s) failed ownership validation (%s); not claimed as owned and their content is withheld", n, DescribeRejections(class.RejectedOperations)), "verify the exact names in Studio > Secrets Manager and reconcile the state explicitly; no deletion is suggested for unvalidated records")
			}
			// Coherent write intents are described by status only; they are
			// never ownership records. Rejected intents are counted without
			// content.
			for _, status := range []provision.WorkspaceSecretIntentStatus{provision.SecretIntentUncertain, provision.SecretIntentInProgress, provision.SecretIntentRejected} {
				if count := class.IntentCounts[status]; count > 0 {
					switch status {
					case provision.SecretIntentRejected:
						add("workspace secrets", StatusWarn, fmt.Sprintf("%d rejected write intent(s): the API definitely refused; not owned", count), "fix the cause (e.g. Developer workspace role) and rerun setup")
					default:
						add("workspace secrets", StatusWarn, fmt.Sprintf("%d %s write intent(s): a previous PUT may have applied; not marked owned", count, status), "verify the exact secret names in Studio > Secrets Manager, then rerun setup to reconcile explicitly")
					}
				}
			}
			if n := RejectedTotal(class.RejectedIntents); n > 0 {
				add("workspace secrets", StatusWarn, fmt.Sprintf("%d write intent record(s) failed coherence validation (%s); not claimed and their content is withheld", n, DescribeRejections(class.RejectedIntents)), "verify the current secrets in Studio > Secrets Manager and reconcile the state explicitly")
			}
			// Binding record status, gated on coherence validation.
			switch {
			case class.Binding.Rejection != "":
				add("workspace secret bindings", StatusWarn, fmt.Sprintf("binding record failed coherence validation (%s); not claimed and its content is withheld", class.Binding.Rejection), "verify the deployment bindings in Studio > Deployments and reconcile the state explicitly")
			case class.Binding.Present && class.Binding.Verified:
				add("workspace secret bindings", StatusOK, fmt.Sprintf("verified binding record for deployment %q (%d env vars); namespace, workspace and deployment coherence validated", st.Resources.DeploymentName, len(meta.Binding.EnvVars)), "")
			case class.Binding.Present:
				add("workspace secret bindings", StatusWarn, fmt.Sprintf("binding record for deployment %q is NOT verified", st.Resources.DeploymentName), "reconcile the deployment bindings in Studio > Deployments")
			}
			if class.BindingIntent.Present {
				if class.BindingIntent.Coherent {
					add("workspace secret bindings", StatusWarn, fmt.Sprintf("ambiguous binding intent (status %s) for the recorded deployment: a previous PATCH may have applied", class.BindingIntent.Status), "verify the deployment bindings in Studio, then rerun setup to reconcile explicitly")
				} else {
					add("workspace secret bindings", StatusWarn, fmt.Sprintf("binding intent record failed coherence validation (%s); not claimed and its content is withheld", class.BindingIntent.Rejection), "verify the deployment bindings in Studio > Deployments and reconcile the state explicitly")
				}
			}
		}
	}

	// --- Target and deployment identity (issues #11/#13) ---------------------
	// Recorded stable IDs vs the live CLI target and the API key workspace.
	// Read-only: one CLI context read and at most one GET to the
	// deployments list. Unverifiable sources produce WARN notes, never
	// failures and never guesses.
	recOrgName, recWsName := answerString(st, "organization"), answerString(st, "workspace")
	switch {
	case st.WorkspaceID != "":
		add("target identity", StatusOK, "confirmed workspace id "+st.WorkspaceID+" recorded (organization id "+st.OrganizationID+")", "")
	case recWsName != "":
		add("target identity", StatusWarn, "target recorded by display name only ("+recWsName+"): no stable workspace ID, so a rename cannot be detected automatically", "rerun `mistral-review setup` to migrate the target to stable IDs (completed steps are preserved)")
	}
	if st.WorkspaceID != "" && deps.Mistral != nil && deps.Mistral.APIKey != "" {
		keyID, err := deps.Mistral.KeyWorkspaceID(ctx)
		switch {
		case err == nil && keyID != "" && keyID != st.WorkspaceID:
			add("target identity", StatusFail, "MISTRAL_API_KEY now acts in workspace id "+keyID+" but the installation is recorded in workspace id "+st.WorkspaceID, "restore the original key, or rerun setup to re-confirm the target explicitly")
		case err == nil && keyID == st.WorkspaceID:
			add("target identity", StatusOK, "MISTRAL_API_KEY still acts in the recorded workspace id "+keyID, "")
		case err == nil:
			add("target identity", StatusWarn, "the deployments API returned no workspace_id; the key workspace is unverified", "check the key in Mistral Console")
		default:
			add("target identity", StatusWarn, "the key workspace could not be verified: "+firstLine(err.Error()), "check MISTRAL_API_KEY and the network")
		}
	}
	if recWsName != "" || recOrgName != "" {
		if t, err := preflight.MistralTarget(deps.Runner); err == nil && t != nil {
			if recWsName != "" && t.WorkspaceName != "" && t.WorkspaceName != recWsName {
				add("target identity", StatusWarn, "the current CLI target workspace is "+t.WorkspaceName+" but the recorded target is "+recWsName+" (renamed or switched context)", "rerun `mistral-review setup` to re-confirm the target explicitly")
			}
			if recOrgName != "" && t.OrganizationName != "" && t.OrganizationName != recOrgName {
				add("target identity", StatusWarn, "the current CLI target organization is "+t.OrganizationName+" but the recorded organization is "+recOrgName, "rerun `mistral-review setup` to re-confirm the target explicitly")
			}
		}
	}
	switch {
	case st.Resources.DeploymentID != "":
		add("deployment identity", StatusOK, "deployment "+st.Resources.DeploymentName+" recorded with stable id "+st.Resources.DeploymentID, "")
	case st.Resources.DeploymentName != "":
		add("deployment identity", StatusWarn, "deployment "+st.Resources.DeploymentName+" recorded by name only (no stable id)", "rerun setup with a reachable deployments API to record the stable ID automatically")
	}
	return r
}

// answerString reads one string answer from the persisted config
// defensively (the answers are stored as a JSON object on disk).
func answerString(st *state.State, key string) string {
	answers, ok := st.Config["answers"].(map[string]any)
	if !ok {
		return ""
	}
	s, _ := answers[key].(string)
	return s
}

// Write renders the report as text. It contains no secret values by
// construction: checks only ever include identifiers, URLs and statuses.
func (r *Report) Write(w io.Writer) {
	for _, c := range r.Checks {
		fmt.Fprintf(w, "[%-4s] %s", c.Status, c.Name)
		if c.Detail != "" {
			fmt.Fprintf(w, ": %s", c.Detail)
		}
		fmt.Fprintln(w)
		if c.Hint != "" {
			fmt.Fprintf(w, "       hint: %s\n", c.Hint)
		}
	}
	if r.OK() {
		fmt.Fprintln(w, "\nNo failing check. WARN lines deserve a manual look.")
	} else {
		fmt.Fprintln(w, "\nSome checks FAILED; read the hints above. Doctor modified nothing.")
	}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

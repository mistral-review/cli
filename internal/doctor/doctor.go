// Package doctor runs read-only diagnostics over an existing installation:
// rights, worker, bindings, webhook and trigger. It never displays secret
// values and never modifies any resource: every remote call it makes is a
// GET, and local checks only read files.
package doctor

import (
	"context"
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
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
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
	Store   *state.Store
	Runner  preflight.Runner
	GitHub  *github.Client
	Mistral *mistralapi.Client
	Now     func() time.Time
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

	creds, err := deps.Store.LoadCredentials()
	if err != nil {
		add("credentials", StatusFail, "credentials file unreadable", "rerun setup to recreate the GitHub App credentials")
	} else {
		info, statErr := os.Stat(filepath.Join(deps.Store.Dir(), state.CredentialsFile))
		permOK := statErr == nil && info.Mode().Perm() == 0o600
		if creds.GitHubAppID == 0 || creds.PEM == "" || creds.WebhookSecret == "" {
			add("credentials", StatusFail, "credentials file is missing required fields", "rerun the github_app step")
		} else if !permOK {
			add("credentials", StatusWarn, "credentials file permissions are not 0600", "run: chmod 600 "+filepath.Join(deps.Store.Dir(), state.CredentialsFile))
		} else {
			add("credentials", StatusOK, "credentials present, permissions 0600 (values not displayed)", "")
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

	// --- Worker deployment and bindings (read-only GETs) --------------------
	if st.Resources.DeploymentName != "" && deps.Mistral.APIKey != "" {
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
	} else if deps.Mistral.APIKey != "" {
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
	if creds != nil && creds.PEM != "" && creds.GitHubAppID != 0 {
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
	return r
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

package doctor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/mistralapi"
	"github.com/mistral-review/cli/internal/state"
)

// identityRunner answers the CLI context read with a configurable output.
type identityRunner struct {
	contextJSON  string
	contextHuman string
}

func (r identityRunner) LookPath(file string) (string, error) { return "/bin/" + file, nil }
func (r identityRunner) Output(name string, args ...string) (string, error) {
	key := name + " " + strings.Join(args, " ")
	switch key {
	case "mistral whoami --json":
		return `{"signedIn":true,"expired":false,"apiKeySet":true}`, nil
	case "mistral context show --json":
		if r.contextJSON == "" {
			return "", fmt.Errorf("unexpected command: %s", key)
		}
		return r.contextJSON, nil
	case "mistral context show":
		if r.contextHuman == "" {
			return "", fmt.Errorf("unexpected command: %s", key)
		}
		return r.contextHuman, nil
	default:
		return "version 1.0", nil
	}
}

// identityFixture builds a store with a crafted state and a Mistral client
// whose deployments-list answer is configurable.
type identityFixture struct {
	store *state.Store
	run   func(t *testing.T, runner identityRunner, listStatus int, listBody string) *Report
}

func newIdentityFixture(t *testing.T, mutate func(*state.State)) *identityFixture {
	t.Helper()
	dir := t.TempDir()
	store := state.NewStore(filepath.Join(dir, "home"))
	st := state.NewState(time.Now())
	st.Resources.DeploymentName = "mistral-review-worker"
	if mutate != nil {
		mutate(st)
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCredentials(&state.Credentials{GitHubAppID: 42, GitHubAppSlug: "my-app", PEM: "not-a-real-pem", WebhookSecret: "x", ClientSecret: "y"}); err != nil {
		t.Fatal(err)
	}
	return &identityFixture{
		store: store,
		run: func(t *testing.T, runner identityRunner, listStatus int, listBody string) *Report {
			t.Helper()
			mux := http.NewServeMux()
			mux.HandleFunc("/v1/workflows/deployments", func(w http.ResponseWriter, r *http.Request) {
				if listStatus != 200 {
					w.WriteHeader(listStatus)
					fmt.Fprint(w, `{"error":"boom"}`)
					return
				}
				fmt.Fprint(w, listBody)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			c := mistralapi.NewClient("test-key")
			c.BaseURL = srv.URL
			c.HTTP = srv.Client()
			return Run(context.Background(), Deps{Store: store, Runner: runner, Mistral: c})
		},
	}
}

func findCheck(r *Report, name string) []Check {
	var out []Check
	for _, c := range r.Checks {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

func TestDoctorTargetNameOnlyWarns(t *testing.T) {
	f := newIdentityFixture(t, func(st *state.State) {
		st.Config["answers"] = map[string]any{"organization": "My Org", "workspace": "Default Workspace"}
	})
	report := f.run(t, identityRunner{contextHuman: "-  Organization: My Org | Workspace: Default Workspace\n"}, 404, "")
	checks := findCheck(report, "target identity")
	if len(checks) == 0 {
		t.Fatal("expected a target identity check")
	}
	found := false
	for _, c := range checks {
		if c.Status == StatusWarn && strings.Contains(c.Detail, "display name only") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a name-only WARN, got %+v", checks)
	}
}

func TestDoctorTargetIDMatchKeyOK(t *testing.T) {
	f := newIdentityFixture(t, func(st *state.State) {
		st.WorkspaceID = "ws-1"
		st.OrganizationID = "org-1"
		st.Config["answers"] = map[string]any{"organization": "My Org", "workspace": "Default Workspace"}
	})
	report := f.run(t, identityRunner{contextHuman: "-  Organization: My Org | Workspace: Default Workspace\n"}, 200,
		`{"deployments": [], "next_cursor": null, "workspace_id": "ws-1"}`)
	for _, c := range findCheck(report, "target identity") {
		if c.Status == StatusFail {
			t.Errorf("unexpected FAIL: %+v", c)
		}
	}
	found := false
	for _, c := range findCheck(report, "target identity") {
		if strings.Contains(c.Detail, "still acts in the recorded workspace") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a key-match OK, got %+v", findCheck(report, "target identity"))
	}
}

func TestDoctorTargetKeyWorkspaceChangedFails(t *testing.T) {
	f := newIdentityFixture(t, func(st *state.State) {
		st.WorkspaceID = "ws-1"
		st.Config["answers"] = map[string]any{"organization": "My Org", "workspace": "Default Workspace"}
	})
	report := f.run(t, identityRunner{contextHuman: "-  Organization: My Org | Workspace: Default Workspace\n"}, 200,
		`{"deployments": [], "next_cursor": null, "workspace_id": "ws-OTHER"}`)
	found := false
	for _, c := range findCheck(report, "target identity") {
		if c.Status == StatusFail && strings.Contains(c.Detail, "ws-OTHER") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a key-workspace-changed FAIL, got %+v", findCheck(report, "target identity"))
	}
	if report.OK() {
		t.Error("report must not be OK when the key acts in a different workspace")
	}
}

func TestDoctorTargetKeyUnverifiableWarns(t *testing.T) {
	f := newIdentityFixture(t, func(st *state.State) {
		st.WorkspaceID = "ws-1"
		st.Config["answers"] = map[string]any{"organization": "My Org", "workspace": "Default Workspace"}
	})
	report := f.run(t, identityRunner{contextHuman: "-  Organization: My Org | Workspace: Default Workspace\n"}, 404, "")
	found := false
	for _, c := range findCheck(report, "target identity") {
		if c.Status == StatusWarn && strings.Contains(c.Detail, "could not be verified") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected an unverifiable WARN, got %+v", findCheck(report, "target identity"))
	}
	for _, c := range findCheck(report, "target identity") {
		if c.Status == StatusFail {
			t.Errorf("an unreachable API must not FAIL the check: %+v", c)
		}
	}
}

func TestDoctorTargetRenamedWarns(t *testing.T) {
	f := newIdentityFixture(t, func(st *state.State) {
		st.Config["answers"] = map[string]any{"organization": "My Org", "workspace": "Old Name"}
	})
	// The CLI context now shows a different workspace name (renamed or
	// switched context) while the recording holds the old name.
	report := f.run(t, identityRunner{contextHuman: "-  Organization: My Org | Workspace: New Name\n"}, 404, "")
	found := false
	for _, c := range findCheck(report, "target identity") {
		if c.Status == StatusWarn && strings.Contains(c.Detail, "New Name") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a rename WARN, got %+v", findCheck(report, "target identity"))
	}
}

func TestDoctorDeploymentIdentityLevels(t *testing.T) {
	// Name-only recording warns; a stable ID is OK.
	f := newIdentityFixture(t, nil)
	report := f.run(t, identityRunner{}, 404, "")
	found := false
	for _, c := range findCheck(report, "deployment identity") {
		if c.Status == StatusWarn && strings.Contains(c.Detail, "name only") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a name-only deployment WARN, got %+v", findCheck(report, "deployment identity"))
	}

	f2 := newIdentityFixture(t, func(st *state.State) {
		st.Resources.DeploymentID = "dep-1"
	})
	report2 := f2.run(t, identityRunner{}, 404, "")
	found = false
	for _, c := range findCheck(report2, "deployment identity") {
		if c.Status == StatusOK && strings.Contains(c.Detail, "dep-1") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a stable-ID deployment OK, got %+v", findCheck(report2, "deployment identity"))
	}
}

package preflight

import (
	"strings"
	"testing"
)

// targetRunner is a Runner stub keyed on the exact command line.
type targetRunner struct {
	outputs map[string]string
	errs    map[string]error
}

func (f *targetRunner) LookPath(file string) (string, error) { return "/bin/" + file, nil }
func (f *targetRunner) Output(name string, args ...string) (string, error) {
	key := name + " " + strings.Join(args, " ")
	if err, ok := f.errs[key]; ok {
		return "", err
	}
	if out, ok := f.outputs[key]; ok {
		return out, nil
	}
	return "", errUnexpectedCommand(key)
}

type unexpectedCommandError string

func (e unexpectedCommandError) Error() string { return "unexpected command: " + string(e) }
func errUnexpectedCommand(key string) error    { return unexpectedCommandError(key) }

func TestParseContextJSONShapes(t *testing.T) {
	// Synthetic shapes the defensive parser accepts — NOT a verified schema
	// of `mistral context show --json` (which cannot be exercised without
	// real credentials).
	cases := []struct {
		name      string
		in        string
		wantOrg   string
		wantOrgID string
		wantWs    string
		wantWsID  string
		ok        bool
	}{
		{"nested objects with ids", `{"organization": {"id": "o1", "name": "My Org"}, "workspace": {"id": "w1", "name": "Default Workspace"}}`, "My Org", "o1", "Default Workspace", "w1", true},
		{"plain string names", `{"organization": "My Org", "workspace": "Default Workspace"}`, "My Org", "", "Default Workspace", "", true},
		{"flat id and name fields", `{"organizationId": "o1", "organizationName": "My Org", "workspaceId": "w1", "workspaceName": "Ws"}`, "My Org", "o1", "Ws", "w1", true},
		{"nested under context", `{"context": {"organization": {"id": "o1", "name": "Org"}, "workspace": {"id": "w1", "name": "Ws"}}}`, "Org", "o1", "Ws", "w1", true},
		{"snake_case flat", `{"organization_id": "o1", "organization_name": "Org", "workspace_id": "w1", "workspace_name": "Ws"}`, "Org", "o1", "Ws", "w1", true},
		{"missing workspace", `{"organization": {"id": "o1", "name": "Org"}}`, "", "", "", "", false},
		{"not json", `version 1.0`, "", "", "", "", false},
		{"json array", `[1,2,3]`, "", "", "", "", false},
		{"empty object", `{}`, "", "", "", "", false},
		{"null ids are not ids", `{"organization": {"id": null, "name": "Org"}, "workspace": {"id": null, "name": "Ws"}}`, "Org", "", "Ws", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseContextJSON([]byte(tc.in))
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if !ok {
				return
			}
			if got.OrganizationName != tc.wantOrg || got.OrganizationID != tc.wantOrgID || got.WorkspaceName != tc.wantWs || got.WorkspaceID != tc.wantWsID {
				t.Errorf("got %+v", got)
			}
		})
	}
}

func TestMistralTargetPrefersJSON(t *testing.T) {
	r := &targetRunner{outputs: map[string]string{
		"mistral context show --json": `{"organization": {"id": "o1", "name": "My Org"}, "workspace": {"id": "w1", "name": "Renamed Workspace"}}`,
		"mistral context show":        "-  Organization: My Org | Workspace: Default Workspace\n",
	}}
	target, err := MistralTarget(r)
	if err != nil {
		t.Fatal(err)
	}
	if !target.HasIDs() {
		t.Errorf("expected IDs from the JSON output: %+v", target)
	}
	if target.WorkspaceName != "Renamed Workspace" || target.WorkspaceID != "w1" {
		t.Errorf("got %+v", target)
	}
}

func TestMistralTargetFallsBackToHumanParse(t *testing.T) {
	// The JSON output is unparseable (older CLI or stub): the human-readable
	// parse must still deliver the names, with no IDs (unverified).
	r := &targetRunner{outputs: map[string]string{
		"mistral context show --json": `version 1.0`,
		"mistral context show":        "-  Organization: My Org | Workspace: Default Workspace\n",
	}}
	target, err := MistralTarget(r)
	if err != nil {
		t.Fatal(err)
	}
	if target.HasIDs() {
		t.Errorf("fallback must not invent IDs: %+v", target)
	}
	if target.OrganizationName != "My Org" || target.WorkspaceName != "Default Workspace" {
		t.Errorf("got %+v", target)
	}
}

func TestMistralTargetJSONCommandFailureFallsBack(t *testing.T) {
	r := &targetRunner{
		outputs: map[string]string{"mistral context show": "-  Organization: My Org | Workspace: Default Workspace\n"},
		errs:    map[string]error{"mistral context show --json": errUnexpectedCommand("mistral context show --json")},
	}
	target, err := MistralTarget(r)
	if err != nil {
		t.Fatal(err)
	}
	if target.OrganizationName != "My Org" || target.WorkspaceName != "Default Workspace" {
		t.Errorf("got %+v", target)
	}
}

func TestMistralTargetUnparseableEverywhere(t *testing.T) {
	r := &targetRunner{outputs: map[string]string{
		"mistral context show --json": `version 1.0`,
		"mistral context show":        `version 1.0`,
	}}
	if _, err := MistralTarget(r); err == nil {
		t.Fatal("expected an error when no parse succeeds")
	}
}

const deployHelpFixture = `DESCRIPTION
  Deploy the app

USAGE
  mistral apps deploy [flags]

FLAGS
  --organization string    Deploy into this organization, by id or name.
  --workspace string       Deploy into this workspace, by id or name.
  --json                   App only: print the result as JSON
  --from-disk              Upload the working directory and deploy that. Experimental.
`

func TestDeployCapabilitiesOfVerified(t *testing.T) {
	r := &targetRunner{outputs: map[string]string{"mistral apps deploy --help": deployHelpFixture}}
	c := DeployCapabilitiesOf(r)
	if !c.Verified || !c.FromDisk || !c.JSON || !c.OrganizationFlag || !c.WorkspaceFlag {
		t.Errorf("got %+v", c)
	}
	if err := c.Require(true); err != nil {
		t.Errorf("Require: %v", err)
	}
}

func TestDeployCapabilitiesOfMissingFromDisk(t *testing.T) {
	r := &targetRunner{outputs: map[string]string{
		"mistral apps deploy --help": strings.Replace(deployHelpFixture, "  --from-disk              Upload the working directory and deploy that. Experimental.\n", "", 1),
	}}
	c := DeployCapabilitiesOf(r)
	if !c.Verified {
		t.Fatal("help parsed but FromDisk absent must still be Verified")
	}
	if err := c.Require(true); err == nil || !strings.Contains(err.Error(), "--from-disk") {
		t.Errorf("expected a --from-disk error, got %v", err)
	}
	if err := c.Require(false); err != nil {
		t.Errorf("without fromDisk the requirement must pass: %v", err)
	}
}

func TestDeployCapabilitiesOfUnverified(t *testing.T) {
	// A stub answer that is not a recognizable help text must be UNVERIFIED,
	// not "all flags missing".
	r := &targetRunner{outputs: map[string]string{"mistral apps deploy --help": "version 1.0"}}
	c := DeployCapabilitiesOf(r)
	if c.Verified {
		t.Errorf("stub help must be unverified: %+v", c)
	}
	if err := c.Require(true); err != nil {
		t.Errorf("unverified capabilities must not be reported missing: %v", err)
	}
}

func TestDeployCapabilitiesOfHelpFailure(t *testing.T) {
	r := &targetRunner{errs: map[string]error{"mistral apps deploy --help": errUnexpectedCommand("help")}}
	c := DeployCapabilitiesOf(r)
	if c.Verified {
		t.Errorf("failed help must be unverified: %+v", c)
	}
}

package preflight

import (
	"fmt"
	"strings"
	"testing"
)

type fakeRunner struct {
	paths   map[string]string
	outputs map[string]string
	errs    map[string]error
}

func (f *fakeRunner) LookPath(file string) (string, error) {
	if p, ok := f.paths[file]; ok {
		return p, nil
	}
	return "", fmt.Errorf("not found: %s", file)
}

func (f *fakeRunner) Output(name string, args ...string) (string, error) {
	key := name + " " + strings.Join(args, " ")
	if err, ok := f.errs[key]; ok {
		return "", err
	}
	if out, ok := f.outputs[key]; ok {
		return out, nil
	}
	return "", fmt.Errorf("unexpected command: %s", key)
}

func goodRunner() *fakeRunner {
	return &fakeRunner{
		paths: map[string]string{"gh": "/bin/gh", "mistral": "/bin/mistral", "git": "/bin/git", "curl": "/bin/curl"},
		errs:  map[string]error{},
		outputs: map[string]string{
			"gh --version":          "gh version 2.40.0",
			"mistral --version":     "mistral 0.26.1",
			"git --version":         "git version 2.43.0",
			"curl --version":        "curl 8.4.0",
			"gh auth status":        "github.com\n  ✓ Logged in to github.com account octocat (keyring)\n  - Active account: true\n  - Token: gho_****\n",
			"mistral whoami --json": `{"signedIn":true,"credential":"session","expired":false,"email":"a@b.c","userId":"u","apiKeySet":false}`,
			"mistral context show":  "-  Organization: My Org | Workspace: Default Workspace\n",
		},
	}
}

func TestToolsAllPresent(t *testing.T) {
	checks := Tools(goodRunner())
	if len(checks) != len(RequiredTools) {
		t.Fatalf("got %d checks", len(checks))
	}
	for _, c := range checks {
		if !c.OK {
			t.Errorf("tool %s should be OK: %+v", c.Name, c)
		}
	}
}

func TestToolsMissing(t *testing.T) {
	r := goodRunner()
	delete(r.paths, "mistral")
	checks := Tools(r)
	for _, c := range checks {
		if c.Name == "mistral" && c.OK {
			t.Error("mistral should be reported missing")
		}
		if c.Name == "mistral" && !strings.Contains(c.Hint, "mistral login") {
			t.Errorf("missing hint for mistral: %q", c.Hint)
		}
	}
}

func TestMistralAuthParsing(t *testing.T) {
	check, whoami := MistralAuth(goodRunner())
	if !check.OK {
		t.Fatalf("auth should be OK: %+v", check)
	}
	if whoami == nil || !whoami.SignedIn || whoami.Expired {
		t.Errorf("unexpected whoami: %+v", whoami)
	}
	if whoami.APIKeySet {
		t.Error("apiKeySet should be false in fixture")
	}
}

func TestMistralAuthExpired(t *testing.T) {
	r := goodRunner()
	r.outputs["mistral whoami --json"] = `{"signedIn":true,"expired":true,"apiKeySet":false}`
	check, _ := MistralAuth(r)
	if check.OK {
		t.Error("expired session should fail")
	}
}

func TestMistralContextParsing(t *testing.T) {
	org, workspace, err := MistralContext(goodRunner())
	if err != nil {
		t.Fatal(err)
	}
	if org != "My Org" || workspace != "Default Workspace" {
		t.Errorf("got org=%q workspace=%q", org, workspace)
	}
}

func TestMissingRightsMentionsStudio(t *testing.T) {
	joined := strings.Join(MissingRights(), "\n")
	for _, want := range []string{"GitHub", "Mistral", "Secrets Manager", "MISTRAL_API_KEY"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing rights text should mention %q", want)
		}
	}
}

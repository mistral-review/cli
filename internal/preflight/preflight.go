// Package preflight checks the tools and authenticated sessions the
// installer really requires. All checks are read-only.
package preflight

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

// Runner abstracts command execution so tests can substitute fakes.
type Runner interface {
	LookPath(file string) (string, error)
	Output(name string, args ...string) (string, error)
}

// ExecRunner runs real commands.
type ExecRunner struct{}

// LookPath implements Runner.
func (ExecRunner) LookPath(file string) (string, error) { return exec.LookPath(file) }

// Output implements Runner. It returns stdout; on failure the error carries
// stderr, truncated.
func (ExecRunner) Output(name string, args ...string) (string, error) {
	//nolint:gosec // G204: Runner abstracts exec.Command so tests can substitute fakes; production callers pass fixed binary names as separate argv entries (no shell)
	cmd := exec.Command(name, args...)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return stdout.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, msg)
	}
	return stdout.String(), nil
}

// Check is the result of one read-only verification.
type Check struct {
	Name   string
	OK     bool
	Detail string
	Hint   string
}

// RequiredTools are the executables the installer actually runs: the
// Mistral CLI (deploy, whoami, context show). GitHub steps run in the user's
// browser and the GitHub API calls use the App JWT over HTTPS — gh, git and
// curl are NOT required and are deliberately not checked (checking unused
// tools would block installations for no reason).
var RequiredTools = []string{"mistral"}

// Tools checks that every required tool is on PATH and reports its version.
func Tools(r Runner) []Check {
	checks := make([]Check, 0, len(RequiredTools))
	for _, tool := range RequiredTools {
		path, err := r.LookPath(tool)
		if err != nil {
			checks = append(checks, Check{
				Name: tool,
				OK:   false,
				Hint: installHint(tool),
			})
			continue
		}
		version, err := r.Output(tool, "--version")
		detail := firstLine(version)
		if err != nil {
			detail = path
		}
		checks = append(checks, Check{Name: tool, OK: true, Detail: detail})
	}
	return checks
}

func installHint(tool string) string {
	switch tool {
	case "mistral":
		return "install the Mistral CLI with: curl -fsSL https://mistral.ai/cli/install.sh | bash, then run: mistral login"
	default:
		return "install " + tool
	}
}

// MistralWhoami mirrors the JSON returned by `mistral whoami --json`.
type MistralWhoami struct {
	SignedIn   bool   `json:"signedIn"`
	Credential string `json:"credential"`
	Expired    bool   `json:"expired"`
	Email      string `json:"email"`
	UserID     string `json:"userId"`
	APIKeySet  bool   `json:"apiKeySet"`
}

// MistralAuth runs `mistral whoami --json` and parses the session state.
func MistralAuth(r Runner) (Check, *MistralWhoami) {
	out, err := r.Output("mistral", "whoami", "--json")
	if err != nil {
		return Check{
			Name: "mistral whoami",
			OK:   false,
			Hint: "run: mistral login (or mistral login --api-key - on a machine without a browser)",
		}, nil
	}
	var w MistralWhoami
	if err := json.Unmarshal([]byte(out), &w); err != nil {
		return Check{Name: "mistral whoami", OK: false, Detail: "unparseable output", Hint: "upgrade the Mistral CLI and retry"}, nil
	}
	switch {
	case !w.SignedIn:
		return Check{Name: "mistral whoami", OK: false, Hint: "run: mistral login"}, &w
	case w.Expired:
		return Check{Name: "mistral whoami", OK: false, Hint: "session expired; run: mistral login"}, &w
	default:
		detail := "signed in"
		if w.Email != "" {
			detail += " as " + w.Email
		}
		return Check{Name: "mistral whoami", OK: true, Detail: detail}, &w
	}
}

var contextPattern = regexp.MustCompile(`Organization:\s*(.+?)\s*\|\s*Workspace:\s*(.+)`)

// MistralContext runs `mistral context show` and extracts the current
// organization and workspace names.
func MistralContext(r Runner) (org, workspace string, err error) {
	out, err := r.Output("mistral", "context", "show")
	if err != nil {
		return "", "", fmt.Errorf("mistral context show: %w", err)
	}
	m := contextPattern.FindStringSubmatch(out)
	if m == nil {
		return "", "", fmt.Errorf("mistral context show: could not parse output %q", firstLine(out))
	}
	return strings.TrimSpace(m[1]), strings.TrimSpace(m[2]), nil
}

// MistralAPIKeyPresent reports whether MISTRAL_API_KEY is set in the
// environment. The value itself is never returned or logged: the documented
// Mistral API calls need it as a Bearer token, and a `mistral login` session
// does not necessarily provide it.
func MistralAPIKeyPresent() bool {
	return os.Getenv("MISTRAL_API_KEY") != ""
}

// MissingRights explains the rights the installer cannot verify itself and
// the Studio steps that may be required. It is shown during preflight.
func MissingRights() []string {
	return []string{
		"GitHub: your account must be allowed to create GitHub Apps. On an organization, an owner may need to allow app creation in the org settings.",
		"GitHub: you must be able to install the app on the selected repositories (organization installations may require an owner approval).",
		"Mistral: the target workspace needs access to Workflows, managed deployments, Webhooks, Triggers and Secrets Manager; the workspace is billed for model usage.",
		"Mistral: API calls (webhook, trigger, secret bindings, automatic workspace-secret writes) require MISTRAL_API_KEY; create a key in Mistral Console if it is absent. A `mistral login` session alone may not be enough. The key can be exported in the environment or, on an interactive terminal, collected once through the CLI's hidden local prompt before either UI starts; non-terminal input refuses that prompt and automation must provide the key through the environment.",
		"Mistral Studio manual steps: installing the GitHub App in the browser always remains manual. Creating workspace secrets in Secrets Manager is automated only when a confirmed stable workspace ID is recorded (per-install namespace, explicit confirmation of the exact names); without one — and for legacy fixed-prefix secrets — the installer guides you through the manual Studio flow and never adopts or overwrites existing secrets silently.",
	}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

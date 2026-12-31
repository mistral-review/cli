// Real deployment helpers: the DeployFunc wrapping `mistral apps deploy` and
// the OS browser opener.
//
// Issue #11/#13 hardening implemented here (signature of ExecDeploy is
// unchanged so existing wirings keep compiling):
//   - stdout and stderr are captured SEPARATELY (CombinedOutput used to mix
//     progress lines into the JSON document and break parsing);
//   - failures surface a structured *DeployError built from an allowlist of
//     safe JSON fields (error.code, error.exitCode, error.message), bounded
//     and never containing raw subprocess output;
//   - the deployment name parser accepts a JSON document, JSON values mixed
//     with progress lines, and the modules array shape — without ever
//     mistaking a module name for the deployment name.
//
// The raw command output is deliberately NEVER logged or returned: it may
// contain secret values.
package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
)

// DeployError is a structured `mistral apps deploy` failure. Only allowlisted
// fields of the CLI's JSON error object are carried; raw stdout/stderr are
// never included (they may contain secrets). Errors that carry no structured
// fields still tell the user how to inspect the output locally.
type DeployError struct {
	// Stage names the failing phase ("deploy").
	Stage string
	// Code is the structured error.code field when present.
	Code string
	// ExitCode is the structured error.exitCode field when present (0 when
	// absent — distinct from a real exit code 0, which cannot fail).
	ExitCode int
	// Message is the structured error.message field, bounded to 300 chars.
	Message string
	// StdoutLen / StderrLen are the captured byte counts, safe metadata that
	// tells the user output exists without revealing it.
	StdoutLen int
	StderrLen int
	// Err is the underlying run error.
	Err error
}

func (e *DeployError) Error() string {
	var b strings.Builder
	b.WriteString("mistral apps deploy failed")
	if e.ExitCode != 0 {
		fmt.Fprintf(&b, ": exit status %d", e.ExitCode)
	} else if e.Err != nil {
		fmt.Fprintf(&b, ": %v", e.Err)
	}
	if e.Code != "" {
		fmt.Fprintf(&b, " (code %q)", e.Code)
	}
	if e.Message != "" {
		fmt.Fprintf(&b, ": %s", e.Message)
	}
	b.WriteString(" — raw output withheld: it may contain secrets; rerun the command manually in the release directory to inspect it")
	return b.String()
}

func (e *DeployError) Unwrap() error { return e.Err }

// Recovery returns a concrete, honest recovery action for this failure. It
// never claims a cause that the structured fields do not support.
func (e *DeployError) Recovery() string {
	msg := strings.ToLower(e.Message)
	switch {
	case strings.Contains(msg, "no workspace matching") || strings.Contains(msg, "no organization matching"):
		// The observed exit-7 failure of issue #11: a stale display name
		// after a workspace rename.
		return "the deploy target name looks stale (workspace or organization renamed?): rerun `mistral-review setup` to revalidate the target against live IDs, or select the current target with `mistral context set`, then retry"
	case strings.Contains(msg, "unauthorized") || strings.Contains(msg, "authentication") || strings.Contains(msg, "not logged in") || strings.Contains(msg, "api key"):
		return "check the Mistral authentication: run `mistral login` (deploy uses the CLI session) and verify MISTRAL_API_KEY for the API calls, then rerun setup"
	case e.ExitCode != 0:
		return "rerun the deploy command manually in the release directory to see the full error, check `mistral apps logs` for build logs, then rerun `mistral-review setup` (completed steps are skipped)"
	default:
		return "rerun the deploy command manually in the release directory to inspect the output, then rerun `mistral-review setup`"
	}
}

// maxStructuredMessage bounds the allowlisted error.message field.
const maxStructuredMessage = 300

// ExecDeploy returns a DeployFunc that runs `mistral apps deploy` in the
// extracted release directory. With fromDisk it adds the experimental
// --from-disk flag (the extracted archive has no git remote). The deployment
// name is parsed defensively from the --json stdout; an empty name is
// returned as "" and the caller must reconcile or ask the user — never
// guess it.
func ExecDeploy(ctx context.Context, workDir, organization, workspace string, fromDisk bool, log io.Writer) (string, error) {
	args := buildDeployArgs(organization, workspace, fromDisk)
	//nolint:gosec // G204: fixed "mistral" binary invoked without a shell; arguments travel as separate argv entries
	cmd := exec.CommandContext(ctx, "mistral", args...)
	cmd.Dir = workDir
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if log != nil {
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintf(log, "$ mistral %s\n", strings.Join(args, " "))
	}
	name, err := parseDeployResult([]byte(stdout.String()), []byte(stderr.String()), runErr)
	if err != nil {
		return "", err
	}
	if log != nil && name != "" {
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintf(log, "deploy output reports deployment name %q\n", name)
	}
	return name, nil
}

// buildDeployArgs constructs the argument array (IDs or names are both
// accepted by the official CLI: "Deploy into this organization, by id or
// name").
func buildDeployArgs(organization, workspace string, fromDisk bool) []string {
	args := []string{"apps", "deploy", "--organization", organization, "--workspace", workspace, "--json"}
	if fromDisk {
		args = append(args, "--from-disk")
	}
	return args
}

// parseDeployResult is the pure core of ExecDeploy: given the separately
// captured stdout/stderr and the run error, it returns the discovered
// deployment name or a structured *DeployError. It never returns raw
// subprocess output.
func parseDeployResult(stdout, stderr []byte, runErr error) (string, error) {
	if runErr != nil {
		depErr := &DeployError{
			Stage:     "deploy",
			StdoutLen: len(stdout),
			StderrLen: len(stderr),
			Err:       runErr,
		}
		// The structured error object may be on stdout (--json result) or
		// on stderr (progress channel); try stdout first, then stderr.
		if code, exitCode, message, ok := findStructuredError(stdout); ok {
			depErr.Code, depErr.ExitCode, depErr.Message = code, exitCode, message
		} else if code, exitCode, message, ok := findStructuredError(stderr); ok {
			depErr.Code, depErr.ExitCode, depErr.Message = code, exitCode, message
		}
		return "", depErr
	}
	return scanDeploymentName(stdout), nil
}

// findStructuredError extracts the allowlisted fields of the CLI's JSON
// error object from a byte stream that may mix progress lines with JSON
// values. It returns ok=false when no structured error object is present.
func findStructuredError(data []byte) (code string, exitCode int, message string, ok bool) {
	for _, doc := range scanJSONValues(data) {
		obj, isObj := doc.(map[string]any)
		if !isObj {
			continue
		}
		rawErr, found := obj["error"]
		if !found {
			continue
		}
		errObj, isObj := rawErr.(map[string]any)
		if !isObj {
			continue
		}
		ok = true
		code, _ = errObj["code"].(string)
		switch v := errObj["exitCode"].(type) {
		case float64:
			exitCode = int(v)
		case string:
			//nolint:errcheck,gosec // best-effort parse of the external CLI error JSON; a malformed exitCode string keeps the zero value, same as an absent field
			fmt.Sscanf(v, "%d", &exitCode)
		}
		if m, isStr := errObj["message"].(string); isStr {
			message = m
			if len(message) > maxStructuredMessage {
				message = message[:maxStructuredMessage]
			}
		}
		return code, exitCode, message, ok
	}
	return "", 0, "", false
}

// scanJSONValues yields every JSON value embedded in data: the whole
// document when it is pure JSON, otherwise each line that independently
// parses as JSON (progress lines are skipped). This handles the observed
// "JSON result mixed with progress/stderr" failure of issue #13.
func scanJSONValues(data []byte) []any {
	var out []any
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil
	}
	var whole any
	if err := json.Unmarshal([]byte(trimmed), &whole); err == nil {
		return []any{whole}
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || (line[0] != '{' && line[0] != '[') {
			continue
		}
		var v any
		if err := json.Unmarshal([]byte(line), &v); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// scanDeploymentName finds the deployment name in the deploy stdout,
// accepting a pure JSON document or JSON values mixed with progress lines.
func scanDeploymentName(stdout []byte) string {
	for _, doc := range scanJSONValues(stdout) {
		if name := findName(doc); name != "" {
			return name
		}
	}
	return ""
}

// findName extracts a deployment name from a parsed JSON value. The exact
// schema is not part of the verified contract, so several common shapes are
// tried. A module's bare "name" (e.g. "worker" inside the modules array) is
// NEVER returned as the deployment name: only deployment-specific keys are
// accepted inside module entries, and the generic "name" key only at the
// document root.
func findName(v any) string {
	return findNameDepth(v, true)
}

// findNameDepth extracts a deployment name. allowGenericName controls whether
// the generic "name" key is accepted at this level: it is true at the document
// root and inside the explicitly recursed containers (deployment, app,
// result, data), and false inside module entries, where "name" is the module
// name (e.g. "worker") and must never be mistaken for the deployment name.
func findNameDepth(v any, allowGenericName bool) string {
	switch t := v.(type) {
	case map[string]any:
		for _, key := range []string{"deployment_name", "deploymentName"} {
			if s, ok := t[key].(string); ok && s != "" {
				return s
			}
		}
		if d, ok := t["deployment"]; ok {
			switch dd := d.(type) {
			case string:
				if dd != "" {
					return dd
				}
			case map[string]any:
				if s := findNameDepth(dd, true); s != "" {
					return s
				}
			}
		}
		for _, key := range []string{"app_name", "appName"} {
			if s, ok := t[key].(string); ok && s != "" {
				return s
			}
		}
		if a, ok := t["app"]; ok {
			switch aa := a.(type) {
			case string:
				if aa != "" {
					return aa
				}
			case map[string]any:
				if s := findNameDepth(aa, true); s != "" {
					return s
				}
			}
		}
		if modules, ok := t["modules"].([]any); ok {
			for _, item := range modules {
				if s := findModuleDeploymentName(item); s != "" {
					return s
				}
			}
		}
		for _, key := range []string{"result", "data"} {
			if inner, ok := t[key]; ok {
				if s := findNameDepth(inner, true); s != "" {
					return s
				}
			}
		}
		if allowGenericName {
			if s, ok := t["name"].(string); ok && s != "" {
				return s
			}
		}
	case []any:
		for _, item := range t {
			if s := findNameDepth(item, allowGenericName); s != "" {
				return s
			}
		}
	}
	return ""
}

// findModuleDeploymentName extracts a deployment name from one entry of the
// modules array. The entry's own "name" is the MODULE name (e.g. "worker")
// and is deliberately not considered.
func findModuleDeploymentName(item any) string {
	obj, ok := item.(map[string]any)
	if !ok {
		return ""
	}
	for _, key := range []string{"deployment_name", "deploymentName", "deployment", "app_name", "appName", "app"} {
		switch v := obj[key].(type) {
		case string:
			if v != "" {
				return v
			}
		case map[string]any:
			// The value of a deployment-ish key inside a module entry is a
			// deployment object: its generic "name" is the deployment name.
			if s := findNameDepth(v, true); s != "" {
				return s
			}
		}
	}
	return ""
}

// OpenBrowser returns a function that opens a URL in the user's default
// browser, or nil when no opener is known for this platform.
func OpenBrowser() func(url string) error {
	switch runtime.GOOS {
	case "darwin":
		//nolint:gosec // G204: fixed opener binary without a shell; url is the loopback assistant address built by this CLI (opener guard tests)
		return func(url string) error { return exec.Command("open", url).Start() }
	case "windows":
		//nolint:gosec // G204: fixed opener binary without a shell; url is the loopback assistant address built by this CLI (opener guard tests)
		return func(url string) error { return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start() }
	default:
		//nolint:gosec // G204: fixed opener binary without a shell; url is the loopback assistant address built by this CLI (opener guard tests)
		return func(url string) error { return exec.Command("xdg-open", url).Start() }
	}
}

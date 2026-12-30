// Real deployment helpers: the DeployFunc wrapping `mistral apps deploy` and
// the OS browser opener.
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

// ExecDeploy returns a DeployFunc that runs `mistral apps deploy` in the
// extracted release directory. With fromDisk it adds the experimental
// --from-disk flag (the extracted archive has no git remote). The deployment
// name is parsed defensively from the --json output; an empty name is
// returned as "" and the caller must ask the user — never guess it.
//
// The raw command output is deliberately NEVER logged or returned: it may
// contain secret values.
func ExecDeploy(ctx context.Context, workDir, organization, workspace string, fromDisk bool, log io.Writer) (string, error) {
	args := []string{"apps", "deploy", "--organization", organization, "--workspace", workspace, "--json"}
	if fromDisk {
		args = append(args, "--from-disk")
	}
	cmd := exec.CommandContext(ctx, "mistral", args...)
	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()
	if log != nil {
		fmt.Fprintf(log, "$ mistral %s\n", strings.Join(args, " "))
	}
	if err != nil {
		return "", fmt.Errorf("mistral apps deploy failed: %w (raw output withheld: it may contain secrets; rerun the command manually in %s to inspect it)", err, workDir)
	}
	name := parseDeploymentName(out)
	if log != nil && name != "" {
		fmt.Fprintf(log, "deploy output reports deployment name %q\n", name)
	}
	return name, nil
}

// parseDeploymentName extracts a deployment name from the JSON output of
// `mistral apps deploy --json`. The exact schema is not part of the verified
// contract, so several common shapes are tried.
func parseDeploymentName(out []byte) string {
	var raw any
	if err := json.Unmarshal(out, &raw); err != nil {
		return ""
	}
	return findName(raw)
}

func findName(v any) string {
	switch t := v.(type) {
	case map[string]any:
		for _, key := range []string{"deployment_name", "deploymentName", "name"} {
			if s, ok := t[key].(string); ok && s != "" {
				return s
			}
		}
		for _, key := range []string{"deployment", "app", "result"} {
			if inner, ok := t[key]; ok {
				if s := findName(inner); s != "" {
					return s
				}
			}
		}
	case []any:
		for _, item := range t {
			if s := findName(item); s != "" {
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
		return func(url string) error { return exec.Command("open", url).Start() }
	case "windows":
		return func(url string) error { return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start() }
	default:
		return func(url string) error { return exec.Command("xdg-open", url).Start() }
	}
}

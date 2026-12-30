package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mistral-review/cli/internal/terminalui"
)

// keyCreationURL is the Mistral Console page where a provisioning API key is
// created. Verified reachable (HTTP 200, routes to the Console login).
const keyCreationURL = "https://console.mistral.ai/api-keys"

// promptHiddenKey is a test seam over terminalui.UI.Hidden (package-level,
// like newRunner and deployFunc).
var promptHiddenKey = func(ctx context.Context, ui *terminalui.UI, prompt string) (string, error) {
	return ui.Hidden(ctx, prompt)
}

// printSetupBriefing explains, before any prompt or resource creation, the
// two authentication mechanisms, the separate runtime credentials, the
// workspace billing and the provisioning key lifetime (issue #8).
func printSetupBriefing(w io.Writer, uiMode string) {
	fmt.Fprintln(w, "Mistral Review · Setup")
	fmt.Fprintln(w, "======================")
	fmt.Fprintln(w, "")
	if uiMode == "terminal" {
		fmt.Fprintln(w, "Interaction mode: terminal (--ui terminal). Prompts happen here; the browser is used")
		fmt.Fprintln(w, "only for GitHub App registration/installation and Mistral Studio steps, which print")
		fmt.Fprintln(w, "copyable URLs. The alternative is --ui web (guided wizard in the browser).")
	} else {
		fmt.Fprintln(w, "Interaction mode: web (--ui web, the default). A guided wizard runs in your browser")
		fmt.Fprintln(w, "on the loopback assistant (127.0.0.1 only). The alternative is --ui terminal")
		fmt.Fprintln(w, "(prompts here; browser only for GitHub/Studio steps).")
	}
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Two authentications are involved, plus separate runtime credentials:")
	fmt.Fprintln(w, "  1. Mistral CLI session (`mistral login`) — identifies your organization and workspace")
	fmt.Fprintln(w, "     and runs the deployment (`mistral apps deploy`).")
	fmt.Fprintf(w, "  2. Temporary provisioning API key (MISTRAL_API_KEY) — authorizes only the installer's\n")
	fmt.Fprintf(w, "     management calls (webhook, trigger, workspace-secret writes and bindings) as a\n")
	fmt.Fprintf(w, "     Bearer token; a login session alone may not provide it. Create one at %s\n", keyCreationURL)
	fmt.Fprintln(w, "     for the target workspace, with permission to manage webhooks, triggers and")
	fmt.Fprintln(w, "     deployment bindings.")
	fmt.Fprintln(w, "  Runtime credentials are separate and use two distinct authentications:")
	fmt.Fprintln(w, "  - GitHub App authentication (the worker's GitHub API calls) uses the GitHub App ID and")
	fmt.Fprintln(w, "    private key you bind as workspace secrets in Studio.")
	fmt.Fprintln(w, "  - The managed Mistral runtime (the worker's Mistral model calls) authenticates with the")
	fmt.Fprintln(w, "    workspace's own runtime identity (a platform-mounted service-account token where the")
	fmt.Fprintln(w, "    platform provides one) — not with the GitHub App secrets.")
	fmt.Fprintln(w, "  The provisioning key is never sent to the worker, the project landing page, or any")
	fmt.Fprintln(w, "  central service, and neither runtime authentication uses it.")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Billing: the target workspace is billed for Mistral runtime usage. Reviews are opt-in:")
	fmt.Fprintln(w, "mention-only (the default) spends model calls only when an authorized author explicitly")
	fmt.Fprintln(w, "asks; automatic pull-request reviews (offered later during configuration, off by")
	fmt.Fprintln(w, "default) trigger a model call per matching event and can substantially increase cost.")
	fmt.Fprintln(w, "Runtime usage may be billed to the workspace even though the provisioning key is")
	fmt.Fprintln(w, "temporary — never assume runtime is free.")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Key lifetime: the key is read from the environment or asked once, hidden, and kept only")
	fmt.Fprintln(w, "in this process's memory — never written to state, credentials, logs or the deployed")
	fmt.Fprintln(w, "environment. Later management commands (update) may require a new key. After setup you")
	fmt.Fprintln(w, "can revoke a setup-only key in Console; verify first that the workspace does not rely")
	fmt.Fprintln(w, "on it (neither the GitHub App authentication nor the managed Mistral runtime uses this")
	fmt.Fprintln(w, "key).")
	fmt.Fprintln(w, "")
}

// ensureProvisioningKey makes sure a provisioning API key is available for
// the Mistral management calls. When MISTRAL_API_KEY is absent it asks once
// on the local terminal with hidden input — before either interaction mode
// (web or terminal) starts, and never through a browser form. The key is
// held only in this process's environment (memory): it is never persisted,
// logged or echoed. The returned cleanup clears it when we set it.
func ensureProvisioningKey(ctx context.Context, ui *terminalui.UI, stdout, stderr io.Writer) (cleanup func(), err error) {
	if os.Getenv("MISTRAL_API_KEY") != "" {
		fmt.Fprintln(stdout, "MISTRAL_API_KEY is set (value never displayed; held in memory only for the provisioning calls).")
		return func() {}, nil
	}
	fmt.Fprintln(stdout, "MISTRAL_API_KEY is not set. The provisioning API calls (webhook, trigger, secret")
	fmt.Fprintf(stdout, "bindings) need a temporary key. Create one at %s (target workspace,\n", keyCreationURL)
	fmt.Fprintln(stdout, "permission to manage webhooks, triggers and deployment bindings).")
	key, err := promptHiddenKey(ctx, ui, "Paste the temporary provisioning key (input is hidden):")
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		fmt.Fprintf(stderr, "Set MISTRAL_API_KEY in the environment and rerun, e.g.:\n")
		fmt.Fprintf(stderr, "  export MISTRAL_API_KEY='...'    # bash/zsh\n")
		fmt.Fprintf(stderr, "  $env:MISTRAL_API_KEY='...'      # PowerShell\n")
		fmt.Fprintf(stderr, "Automation: provide the key through the environment; it is never echoed, logged or persisted.\n")
		return nil, fmt.Errorf("MISTRAL_API_KEY is required for the Mistral API calls")
	}
	if strings.TrimSpace(key) == "" {
		fmt.Fprintf(stderr, "error: empty key provided\n")
		return nil, fmt.Errorf("MISTRAL_API_KEY is required for the Mistral API calls (empty key provided)")
	}
	if err := os.Setenv("MISTRAL_API_KEY", key); err != nil {
		return nil, fmt.Errorf("could not hold the key in memory: %w", err)
	}
	fmt.Fprintln(stdout, "Key received. It is held only in this process's memory (never written to disk, state")
	fmt.Fprintln(stdout, "or logs) and is cleared when the command exits.")
	return func() { os.Unsetenv("MISTRAL_API_KEY") }, nil
}

// printKeyFootnotes reminds, at the end of a setup or update run, how the
// provisioning key lifetime works and how to clean up a shell-exported key.
func printKeyFootnotes(w io.Writer) {
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Key lifetime: the provisioning key lived only in this process's memory. If you exported")
	fmt.Fprintln(w, "MISTRAL_API_KEY in your shell, clean it up when done:")
	fmt.Fprintln(w, "  bash/zsh:   unset MISTRAL_API_KEY")
	fmt.Fprintln(w, "  fish:       set -e MISTRAL_API_KEY")
	fmt.Fprintln(w, "  PowerShell: Remove-Item Env:MISTRAL_API_KEY")
	fmt.Fprintln(w, "  cmd:        set MISTRAL_API_KEY=")
	fmt.Fprintf(w, "You can revoke a setup-only key at %s after verifying the workspace does not\n", keyCreationURL)
	fmt.Fprintln(w, "rely on it; neither the GitHub App authentication (worker -> GitHub) nor the managed")
	fmt.Fprintln(w, "Mistral runtime (worker -> Mistral models) uses this key. Later management commands")
	fmt.Fprintln(w, "(update) may require a new key.")
}

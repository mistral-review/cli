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

// printSetupBriefing is the plain-writer compatibility wrapper used by
// package tests and small embedders. The command itself uses the detected
// terminal UI directly so color and width are preserved.
func printSetupBriefing(w io.Writer, uiMode string, verbose ...bool) {
	ui := terminalui.New(strings.NewReader(""), w)
	if len(verbose) != 0 {
		ui.SetVerbose(verbose[0])
	}
	ui.SetupBriefing(uiMode, keyCreationURL)
}

// ensureProvisioningKey makes sure a provisioning API key is available for
// the Mistral management calls. When MISTRAL_API_KEY is absent it asks once
// on the local terminal with hidden input — before either interaction mode
// (web or terminal) starts, and never through a browser form. The key is
// held only in this process's environment (memory): it is never persisted,
// logged or echoed. The returned cleanup clears it when we set it.
func ensureProvisioningKey(ctx context.Context, ui *terminalui.UI, stdout, stderr io.Writer) (cleanup func(), err error) {
	if os.Getenv("MISTRAL_API_KEY") != "" {
		ui.PrintField("Key", "MISTRAL_API_KEY is set; value never displayed; memory only")
		if ui.Verbose() {
			ui.PrintMuted("The environment key is used only for provisioning calls and is left unchanged on exit.")
		}
		return func() {}, nil
	}

	ui.PrintField("Key", "create one at "+keyCreationURL+"; memory only, never stored or logged")
	if ui.Verbose() {
		ui.PrintMuted("Use a key for the target workspace with permission to manage webhooks, triggers, deployment bindings and workspace secrets. A Mistral CLI login session alone may not provide this key.")
	}
	key, err := promptHiddenKey(ctx, ui, "Provisioning key (hidden):")
	if err != nil {
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintf(stderr, "Key error: %v\n", err)
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintln(stderr, "Set MISTRAL_API_KEY in the environment and rerun:")
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintln(stderr, "  export MISTRAL_API_KEY='...'    # bash/zsh")
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintln(stderr, "  $env:MISTRAL_API_KEY='...'      # PowerShell")
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintln(stderr, "Automation: use the environment; secrets are never echoed, logged or persisted.")
		return nil, fmt.Errorf("MISTRAL_API_KEY is required for the Mistral API calls")
	}
	if strings.TrimSpace(key) == "" {
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintln(stderr, "Key error: empty value; provide MISTRAL_API_KEY or rerun the hidden prompt.")
		return nil, fmt.Errorf("MISTRAL_API_KEY is required for the Mistral API calls (empty key provided)")
	}
	if err := os.Setenv("MISTRAL_API_KEY", key); err != nil {
		return nil, fmt.Errorf("could not hold the key in memory: %w", err)
	}
	//nolint:errcheck // constant valid key name; a failure would only leave the key in this process env until it exits right after
	return func() { os.Unsetenv("MISTRAL_API_KEY") }, nil
}

// printKeyFootnotes is the plain-writer wrapper for the compact key reminder.
// Verbose mode retains the full shell cleanup and authentication details.
func printKeyFootnotes(w io.Writer, verbose ...bool) {
	ui := terminalui.New(strings.NewReader(""), w)
	printKeyFootnotesWithUI(ui, len(verbose) != 0 && verbose[0])
}

func printKeyFootnotesWithUI(ui *terminalui.UI, verbose bool) {
	if verbose {
		ui.PrintMuted("Key lifetime: the provisioning key lived only in this process's memory. If you exported MISTRAL_API_KEY in your shell, clean it up when done:")
		ui.PrintMuted("  bash/zsh: unset MISTRAL_API_KEY  |  fish: set -e MISTRAL_API_KEY")
		ui.PrintMuted("  PowerShell: Remove-Item Env:MISTRAL_API_KEY  |  cmd: set MISTRAL_API_KEY=")
		ui.PrintMuted("You can revoke a setup-only key at " + keyCreationURL + " after verifying the workspace does not rely on it.")
		ui.PrintMuted("GitHub App authentication (worker -> GitHub) and the managed Mistral runtime identity (worker -> Mistral models) are separate from this key; later management commands may require a new key. Runtime usage can still be billed to the workspace.")
		return
	}
	ui.PrintField("Key", "memory only; unset MISTRAL_API_KEY when done")
}

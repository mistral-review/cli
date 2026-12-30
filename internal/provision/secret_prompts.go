package provision

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/mistralapi"
)

// secretPromptColumnBudget is the width used for the ordinary six-secret
// prompt. Name fallback never truncates a name: an unusually long name is left
// intact for the terminal to wrap rather than making it impossible to verify.
const secretPromptColumnBudget = 80

// formatRecoveredTargetConfirmation describes the exact recovered target and
// the limited purpose of the consent. The prefix is also the fake-UI and PTY
// driver's stable marker for this gate.
func formatRecoveredTargetConfirmation(workspaceName, workspaceID, deploymentName, deploymentID string) string {
	workspace := fmt.Sprintf("Target workspace id %s", workspaceID)
	if strings.TrimSpace(workspaceName) != "" {
		workspace = fmt.Sprintf("Target workspace %q (id %s)", workspaceName, workspaceID)
	}
	return strings.Join([]string{
		"Confirm the deployment target:",
		workspace,
		fmt.Sprintf("Target deployment %q (id %s)", deploymentName, deploymentID),
		"Purpose: write and bind this installation's workspace secrets.",
		"No redeploy or GitHub App changes will be made.",
	}, "\n")
}

// formatFirstWriteConfirmation builds the first-write gate without looking at
// any desired secret value. In the normal namespaced case, the exact common
// prefix is printed once and each suffix is printed beside its env var. If any
// name does not have that prefix, every full name is printed instead; this
// fallback is deliberately all-or-nothing so a partial compaction cannot make
// an arbitrary name ambiguous.
func formatFirstWriteConfirmation(workspaceID, namespace string, writes []pendingSecretWrite) string {
	noun := "secrets"
	if len(writes) == 1 {
		noun = "secret"
	}
	lines := []string{
		fmt.Sprintf("Automatic provisioning will write %d workspace %s in workspace %s", len(writes), noun, workspaceID),
	}

	prefix, suffixes, compact := compactSecretNameSuffixes(writes, namespace)
	if compact {
		lines = append(lines,
			"Namespace prefix: "+prefix,
			"Full name = namespace prefix + suffix:",
		)
		for i, write := range writes {
			lines = append(lines, secretPromptEntryLines(suffixes[i], write.desired.binding.EnvVar)...)
		}
	} else {
		lines = append(lines, "Full names:")
		for _, write := range writes {
			lines = append(lines, secretPromptEntryLines(write.desired.binding.SecretName, write.desired.binding.EnvVar)...)
		}
	}

	lines = append(lines,
		"If a name already exists, writing it creates a new version.",
		"Check exact names in Studio > Secrets Manager.",
		"If anything is unexpected, choose No; nothing is written.",
	)
	return strings.Join(lines, "\n")
}

// compactSecretNameSuffixes returns suffixes only when every actual name has
// the exact prefix derived from namespace. It uses the recorded name, not a
// name regenerated from the env var, so custom but valid names remain
// recoverable as prefix+suffix.
func compactSecretNameSuffixes(writes []pendingSecretWrite, namespace string) (prefix string, suffixes []string, ok bool) {
	prefix, err := mistralapi.WorkspaceSecretNamePrefix(namespace)
	if err != nil || len(writes) == 0 {
		return "", nil, false
	}
	suffixes = make([]string, len(writes))
	for i, write := range writes {
		name := write.desired.binding.SecretName
		if !strings.HasPrefix(name, prefix) || len(name) == len(prefix) {
			return "", nil, false
		}
		suffixes[i] = name[len(prefix):]
	}
	return prefix, suffixes, true
}

// secretPromptEntryLines keeps ordinary entries on one line. For an unusually
// long entry, the name and env var are separated rather than truncating either
// one; the terminal remains responsible for wrapping an overlong name itself.
func secretPromptEntryLines(name, envVar string) []string {
	line := fmt.Sprintf("  %s (%s)", name, envVar)
	if len(line) <= secretPromptColumnBudget {
		return []string{line}
	}
	return []string{
		fmt.Sprintf("  %s", name),
		fmt.Sprintf("  env %s", envVar),
	}
}

// formatBindingConfirmation lists only the desired env vars. merged is used
// solely to count unrelated entries; raw references, unknown fields and secret
// names are never rendered. The caller has already validated the binding list
// before reaching this gate.
func formatBindingConfirmation(deploymentName string, desired []config.Binding, merged []json.RawMessage) string {
	desiredEnv := make(map[string]struct{}, len(desired))
	envNames := make([]string, 0, len(desired))
	for _, binding := range desired {
		if _, seen := desiredEnv[binding.EnvVar]; seen {
			continue
		}
		desiredEnv[binding.EnvVar] = struct{}{}
		envNames = append(envNames, binding.EnvVar)
	}

	unrelated := 0
	for _, raw := range merged {
		envVar := mistralapi.BindingEnvVar(raw)
		if _, owned := desiredEnv[envVar]; !owned {
			unrelated++
		}
	}
	noun := "bindings"
	if unrelated == 1 {
		noun = "binding"
	}

	lines := []string{
		fmt.Sprintf("Bind these environment variables on deployment %q:", deploymentName),
	}
	lines = append(lines, wrapSecretPromptWords(strings.Join(envNames, ", "), "  ")...)
	lines = append(lines,
		fmt.Sprintf("%d unrelated existing %s will be preserved.", unrelated, noun),
		"Confirm this deployment and binding update?",
	)
	return strings.Join(lines, "\n")
}

// wrapSecretPromptWords wraps a compact env-var list at the prompt budget.
// Env vars are copyable tokens, so an exceptional overlong token is kept
// intact instead of being silently shortened.
func wrapSecretPromptWords(text, indent string) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	width := secretPromptColumnBudget
	lines := []string{}
	current := indent
	for _, word := range words {
		if current != indent && len(current)+1+len(word) <= width {
			current += " " + word
			continue
		}
		if current != indent {
			lines = append(lines, current)
			current = indent
		}
		current += word
	}
	if current != indent {
		lines = append(lines, current)
	}
	return lines
}

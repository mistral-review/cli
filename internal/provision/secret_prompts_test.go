package provision

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mistral-review/cli/internal/config"
	"github.com/mistral-review/cli/internal/mistralapi"
)

const (
	secretPromptTestNamespace = "0123456789abcdef0123456789abcdef"
	secretPromptTestValue     = "secret-prompt-test-value-must-not-be-visible"
)

var secretPromptTestEnvVars = []string{
	"GITHUB_APP_ID",
	"GITHUB_APP_PRIVATE_KEY",
	"ALLOWED_REPOSITORIES",
	"ALLOWED_TRIGGER_AUTHORS",
	"GITHUB_APP_BOT_LOGIN",
	"TRIGGER_KEYWORD",
}

func secretPromptTestWrites(t *testing.T, names []string, envVars []string) []pendingSecretWrite {
	t.Helper()
	if len(names) != len(envVars) {
		t.Fatalf("names/env vars length mismatch: %d/%d", len(names), len(envVars))
	}
	writes := make([]pendingSecretWrite, len(names))
	for i := range names {
		writes[i] = pendingSecretWrite{desired: desiredSecret{
			binding: config.Binding{EnvVar: envVars[i], SecretName: names[i]},
			value:   secretPromptTestValue + "-" + envVars[i],
		}}
	}
	return writes
}

func secretPromptTestStandardWrites(t *testing.T) ([]pendingSecretWrite, string) {
	t.Helper()
	prefix, err := mistralapi.WorkspaceSecretNamePrefix(secretPromptTestNamespace)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(secretPromptTestEnvVars))
	for i, envVar := range secretPromptTestEnvVars {
		name, err := mistralapi.WorkspaceSecretName(secretPromptTestNamespace, envVar)
		if err != nil {
			t.Fatal(err)
		}
		names[i] = name
	}
	return secretPromptTestWrites(t, names, secretPromptTestEnvVars), prefix
}

func secretPromptTestRecoverCompactName(t *testing.T, output, prefix, envVar string) string {
	t.Helper()
	suffixMarker := " (" + envVar + ")"
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, "  ") || !strings.HasSuffix(line, suffixMarker) {
			continue
		}
		suffix := strings.TrimSuffix(strings.TrimPrefix(line, "  "), suffixMarker)
		return prefix + suffix
	}
	t.Fatalf("no compact entry for %s in output:\n%s", envVar, output)
	return ""
}

func assertSecretPromptBudget(t *testing.T, output string, maxLines int) {
	t.Helper()
	lines := strings.Split(output, "\n")
	if len(lines) > maxLines {
		t.Errorf("prompt has %d lines, want at most %d:\n%s", len(lines), maxLines, output)
	}
	for i, line := range lines {
		if width := utf8.RuneCountInString(line); width > secretPromptColumnBudget {
			t.Errorf("line %d has %d columns, want at most %d: %q", i+1, width, secretPromptColumnBudget, line)
		}
	}
}

func assertSecretPromptNotVisible(t *testing.T, output string, values ...string) {
	t.Helper()
	for _, value := range values {
		if value != "" && strings.Contains(output, value) {
			t.Errorf("prompt exposed %q:\n%s", value, output)
		}
	}
}

func TestSecretPromptsFirstWriteCompactNamesRecoverExactly(t *testing.T) {
	writes, prefix := secretPromptTestStandardWrites(t)
	output := formatFirstWriteConfirmation("ws-e2e", secretPromptTestNamespace, writes)

	if !strings.Contains(output, "Automatic provisioning will write") {
		t.Error("first-write fake-UI marker is missing")
	}
	if !strings.Contains(output, "workspace ws-e2e") {
		t.Error("workspace ID is missing")
	}
	if got := strings.Count(output, prefix); got != 1 {
		t.Errorf("namespace prefix appears %d times, want exactly once:\n%s", got, output)
	}
	if !strings.Contains(output, "If a name already exists, writing it creates a new version.") {
		t.Error("new-version warning is missing")
	}
	if !strings.Contains(output, "choose No; nothing is written") {
		t.Error("safe refusal instructions are missing")
	}
	for i, write := range writes {
		recovered := secretPromptTestRecoverCompactName(t, output, prefix, write.desired.binding.EnvVar)
		if recovered != write.desired.binding.SecretName {
			t.Errorf("entry %d recovered as %q, want %q", i, recovered, write.desired.binding.SecretName)
		}
		assertSecretPromptNotVisible(t, output, write.desired.value)
	}
	assertSecretPromptNotVisible(t, output, "PATCH", "HTTP", "spec.secrets")
	assertSecretPromptBudget(t, output, 12)
	t.Logf("first-write sample:\n%s", output)
}

func TestSecretPromptsFirstWriteCompactUsesRecordedArbitrarySuffix(t *testing.T) {
	writes, prefix := secretPromptTestStandardWrites(t)
	writes[0].desired.binding.SecretName = prefix + "custom-id-suffix"
	output := formatFirstWriteConfirmation("ws-e2e", secretPromptTestNamespace, writes)
	recovered := secretPromptTestRecoverCompactName(t, output, prefix, writes[0].desired.binding.EnvVar)
	if recovered != writes[0].desired.binding.SecretName {
		t.Errorf("custom suffix recovered as %q, want %q", recovered, writes[0].desired.binding.SecretName)
	}
	assertSecretPromptNotVisible(t, output, writes[0].desired.value)
}

func TestSecretPromptsFirstWriteFallbackPreservesArbitraryFullNames(t *testing.T) {
	prefix, err := mistralapi.WorkspaceSecretNamePrefix(secretPromptTestNamespace)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{
		"arbitrary-alpha",
		prefix + "arbitrary-beta",
		"another-namespace-gamma",
	}
	envVars := []string{"ENV_ALPHA", "ENV_BETA", "ENV_GAMMA"}
	writes := secretPromptTestWrites(t, names, envVars)
	output := formatFirstWriteConfirmation("ws-test", secretPromptTestNamespace, writes)

	if !strings.Contains(output, "Full names:") || strings.Contains(output, "Namespace prefix:") {
		t.Errorf("mixed prefixes did not use the all-full-name fallback:\n%s", output)
	}
	for i, name := range names {
		if !strings.Contains(output, name) {
			t.Errorf("full arbitrary name %q was lost:\n%s", name, output)
		}
		if !strings.Contains(output, envVars[i]) {
			t.Errorf("env var %q was lost:\n%s", envVars[i], output)
		}
		assertSecretPromptNotVisible(t, output, writes[i].desired.value)
	}
	assertSecretPromptBudget(t, output, 12)
}

func TestSecretPromptsFirstWriteFallbackDoesNotTruncateLongNames(t *testing.T) {
	longName := "arbitrary-" + strings.Repeat("x", 120)
	writes := secretPromptTestWrites(t, []string{longName}, []string{"ENV_LONG"})
	output := formatFirstWriteConfirmation("ws-test", "invalid-namespace", writes)
	if !strings.Contains(output, longName) {
		t.Errorf("long fallback name was truncated:\n%s", output)
	}
	assertSecretPromptNotVisible(t, output, writes[0].desired.value)
}

func TestSecretPromptsBindingShowsDesiredEnvAndPreservationCountOnly(t *testing.T) {
	desired := make([]config.Binding, len(secretPromptTestEnvVars))
	merged := make([]json.RawMessage, 0, len(desired)+2)
	for i, envVar := range secretPromptTestEnvVars {
		desired[i] = config.Binding{EnvVar: envVar, SecretName: "desired-secret-name-" + envVar}
		merged = append(merged, mistralapi.NewBinding(envVar, desired[i].Reference()))
	}
	merged = append(merged,
		json.RawMessage(`{"env_var_name":"UNRELATED_ONE","reference":"secret:workspace:payload-one","extra":{"token":"payload-must-not-be-visible"}}`),
		json.RawMessage(`{"env_var_name":"UNRELATED_TWO","reference":"secret:workspace:payload-two","extra":"keep-me"}`),
	)
	output := formatBindingConfirmation("mistral-review-worker", desired, merged)

	if !strings.Contains(output, "Bind these environment variables on deployment") {
		t.Error("binding fake-UI marker is missing")
	}
	if !strings.Contains(output, `"mistral-review-worker"`) {
		t.Error("deployment name is missing")
	}
	if !strings.Contains(output, "2 unrelated existing bindings will be preserved.") {
		t.Errorf("unrelated preservation count is missing:\n%s", output)
	}
	for _, binding := range desired {
		if !strings.Contains(output, binding.EnvVar) {
			t.Errorf("desired env var %s is missing", binding.EnvVar)
		}
		assertSecretPromptNotVisible(t, output, binding.SecretName, binding.Reference())
	}
	assertSecretPromptNotVisible(t, output,
		"UNRELATED_ONE", "UNRELATED_TWO", "payload-one", "payload-two",
		"payload-must-not-be-visible", "keep-me", "spec.secrets", "PATCH", "HTTP",
	)
	assertSecretPromptBudget(t, output, 12)
	t.Logf("binding sample:\n%s", output)
}

func TestSecretPromptsRecoveredTargetReadableAndFallback(t *testing.T) {
	output := formatRecoveredTargetConfirmation(
		"E2E Workspace", "ws-e2e", "mistral-review-worker", "dep-e2e",
	)
	for _, want := range []string{
		"Confirm the deployment target:",
		`Target workspace "E2E Workspace" (id ws-e2e)`,
		`Target deployment "mistral-review-worker" (id dep-e2e)`,
		"Purpose: write and bind this installation's workspace secrets.",
		"No redeploy or GitHub App changes will be made.",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("recovered-target prompt missing %q:\n%s", want, output)
		}
	}
	assertSecretPromptNotVisible(t, output, "HTTP", "PATCH", "Mistral API", "Recovered target confirmed and persisted")
	assertSecretPromptBudget(t, output, 12)

	fallback := formatRecoveredTargetConfirmation("", "ws-e2e", "worker", "dep-e2e")
	if !strings.Contains(fallback, "Target workspace id ws-e2e") || strings.Contains(fallback, `workspace ""`) {
		t.Errorf("empty workspace name did not use the ID fallback:\n%s", fallback)
	}
	t.Logf("recovered-target sample:\n%s", output)
}

func TestSecretPromptsMarkersDriveFakeUI(t *testing.T) {
	writes, _ := secretPromptTestStandardWrites(t)
	desired := []config.Binding{{EnvVar: "GITHUB_APP_ID", SecretName: "desired-name"}}
	tests := []struct {
		name    string
		marker  string
		message string
	}{
		{
			name:    "recovered target",
			marker:  "Confirm the deployment target",
			message: formatRecoveredTargetConfirmation("workspace", "ws-test", "worker", "dep-test"),
		},
		{
			name:    "first write",
			marker:  "Automatic provisioning will write",
			message: formatFirstWriteConfirmation("ws-test", secretPromptTestNamespace, writes),
		},
		{
			name:    "binding",
			marker:  "Bind these environment variables on deployment",
			message: formatBindingConfirmation("worker", desired, nil),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ui := &fakeUI{confirmAnswers: map[string]bool{test.marker: false}}
			ok, err := ui.Confirm(context.Background(), test.message)
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				t.Error("fake UI did not apply the marker's refusal answer")
			}
			if len(ui.confirmCalls) != 1 || ui.confirmCalls[0] != test.message {
				t.Errorf("fake UI received unexpected calls: %v", ui.confirmCalls)
			}
		})
	}
}

func TestSecretPromptsBindingSingularPreservationCount(t *testing.T) {
	desired := []config.Binding{{EnvVar: "DESIRED", SecretName: "desired-name"}}
	merged := []json.RawMessage{
		mistralapi.NewBinding("DESIRED", desired[0].Reference()),
		mistralapi.NewBinding("UNRELATED", "secret:workspace:unrelated-name"),
	}
	output := formatBindingConfirmation("worker", desired, merged)
	if !strings.Contains(output, "1 unrelated existing binding will be preserved.") {
		t.Errorf("singular preservation count is incorrect:\n%s", output)
	}
	assertSecretPromptNotVisible(t, output, "UNRELATED", "unrelated-name")
}

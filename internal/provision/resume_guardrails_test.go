package provision

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/config"
)

const (
	resumeGuardrailLegacyName     = "legacy-worker-exact"
	resumeGuardrailUnrelatedEnv   = "EXISTING_VAR"
	resumeGuardrailUnrelatedRef   = "secret:workspace:existing-secret"
	resumeGuardrailBindingConfirm = "Bind these environment variables"
)

func prepareResumeGuardrailLegacyEngine(t *testing.T, h *secretsHarness, eng *Engine, answers config.Answers, workDir string) {
	t.Helper()
	st := eng.State()
	st.WorkspaceID = ""
	st.Resources.DeploymentID = ""
	st.Resources.DeploymentWorkspaceID = ""
	st.Resources.DeploymentName = resumeGuardrailLegacyName
	st.Resources.WorkDir = workDir
	st.Config["answers"] = answersConfigMap(t, answers)
	if err := h.store.Save(st); err != nil {
		t.Fatalf("save legacy guardrail state: %v", err)
	}
	eng.answersCache = nil
}

func TestResumeGuardrailsRecordedLegacyNameIsNotReplaceable(t *testing.T) {
	tests := []struct {
		name            string
		configuredName  string
		manifestDefault bool
	}{
		{name: "configured or default answer", configuredName: testDeployment},
		{name: "manifest default", configuredName: "configured-absent", manifestDefault: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h, eng, deployCalls := newLegacyResumeEngine(t)
			answers := defaultSecretsAnswers()
			answers.DeploymentName = tc.configuredName
			workDir := ""
			if tc.manifestDefault {
				workDir = t.TempDir()
				manifest := []byte(`{"name":` + strconv.Quote(testDeployment) + `}`)
				if err := os.WriteFile(filepath.Join(workDir, "mistral.json"), manifest, 0o600); err != nil {
					t.Fatalf("write synthetic manifest: %v", err)
				}
			}
			prepareResumeGuardrailLegacyEngine(t, h, eng, answers, workDir)

			err := runStepSecrets(t, h, eng)
			if err == nil {
				t.Error("absent recorded legacy name was silently replaced by another deployment")
			} else if !strings.Contains(err.Error(), resumeGuardrailLegacyName) {
				t.Errorf("refusal does not identify the recorded exact name %q: %v", resumeGuardrailLegacyName, err)
			}
			assertNoRecoveryMutations(t, h)
			if *deployCalls != 0 {
				t.Errorf("absent recorded name triggered %d redeploys", *deployCalls)
			}
			if strings.Contains(h.ui.allOutput(), "Confirm the deployment target: Recovered") {
				t.Error("a different deployment was presented for recovery confirmation")
			}
			st, loadErr := h.store.Load()
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if st.Resources.DeploymentName != resumeGuardrailLegacyName || st.Resources.DeploymentID != "" ||
				st.Resources.DeploymentWorkspaceID != "" || st.WorkspaceID != "" {
				t.Errorf("name-only legacy target was replaced or persisted: name=%q id=%q deploymentWorkspace=%q workspace=%q",
					st.Resources.DeploymentName, st.Resources.DeploymentID, st.Resources.DeploymentWorkspaceID, st.WorkspaceID)
			}
		})
	}
}

type resumeGuardrailConfirmUI struct {
	*fakeUI
	onConfirm func(string)
}

func (u *resumeGuardrailConfirmUI) Confirm(ctx context.Context, message string) (bool, error) {
	if u.onConfirm != nil {
		u.onConfirm(message)
	}
	return u.fakeUI.Confirm(ctx, message)
}

func resumeGuardrailJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal synthetic deployment response: %v", err)
	}
	return string(data)
}

func resumeGuardrailBindings() []any {
	return []any{map[string]any{
		"env_var_name": resumeGuardrailUnrelatedEnv,
		"reference":    resumeGuardrailUnrelatedRef,
		"extra":        "keep-me",
	}}
}

func resumeGuardrailDeploymentView(secrets any) map[string]any {
	return map[string]any{
		"id":                  testDeploymentID,
		"name":                testDeployment,
		"is_active":           false,
		"worker_count":        0,
		"active_worker_count": 0,
		"managed": map[string]any{
			"service_id": "svc-1",
			"name":       testDeployment,
			"spec": map[string]any{
				"type":    "workflows_worker",
				"secrets": secrets,
			},
			"status":  map[string]any{"phase": "provisioning"},
			"stopped": false,
		},
		"workers": []any{},
	}
}

func resumeGuardrailPatchEnvVars(patch map[string]any) []string {
	spec, ok := patch["spec"].(map[string]any)
	if !ok {
		return nil
	}
	entries, ok := spec["secrets"].([]any)
	if !ok {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		data, err := json.Marshal(entry)
		if err != nil {
			continue
		}
		var binding struct {
			EnvVar string `json:"env_var_name"`
		}
		if json.Unmarshal(data, &binding) == nil && binding.EnvVar != "" {
			names = append(names, binding.EnvVar)
		}
	}
	return names
}

func TestResumeGuardrailsListDetailSecretsContradictionBlocksPatch(t *testing.T) {
	tests := []struct {
		name         string
		afterConsent bool
	}{
		{name: "present on initial detail read"},
		{name: "injected after binding confirmation", afterConsent: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newSecretsHarness(t, true)
			listBody := resumeGuardrailJSON(t, map[string]any{
				"deployments":  []any{resumeGuardrailDeploymentView(resumeGuardrailBindings())},
				"next_cursor":  nil,
				"workspace_id": testWorkspaceID,
			})
			nonemptyDetail := resumeGuardrailJSON(t, resumeGuardrailDeploymentView(resumeGuardrailBindings()))
			nullDetail := resumeGuardrailJSON(t, resumeGuardrailDeploymentView(nil))
			h.fs.listBody = listBody
			h.fs.getBody = nullDetail
			if tc.afterConsent {
				h.fs.getBody = nonemptyDetail
			}

			consentReached := false
			contradictionInjected := false
			h.deps.UI = &resumeGuardrailConfirmUI{fakeUI: h.ui, onConfirm: func(message string) {
				if !strings.Contains(message, resumeGuardrailBindingConfirm) {
					return
				}
				consentReached = true
				if tc.afterConsent && !contradictionInjected {
					contradictionInjected = true
					h.fs.mu.Lock()
					h.fs.getBody = nullDetail
					h.fs.mu.Unlock()
				}
			}}
			eng := h.newEngine(t, defaultSecretsAnswers())
			err := h.runSecretsStep(t, eng)

			if tc.afterConsent {
				if !consentReached || !contradictionInjected {
					t.Fatal("test did not reach the post-confirmation contradiction point")
				}
				if got := len(h.fs.puts()); got != len(expectedSecretNames) {
					t.Errorf("PUT count = %d, want %d before the post-confirmation contradiction", got, len(expectedSecretNames))
				}
			}
			if err == nil {
				t.Errorf("list/detail managed.spec.secrets contradiction returned nil instead of an explicit refusal (PUTs=%d PATCHes=%d manual fallbacks=%d)",
					len(h.fs.puts()), len(h.fs.patches()), len(h.ui.manuals))
			}
			for index, patch := range h.fs.patches() {
				names := resumeGuardrailPatchEnvVars(patch)
				preserved := false
				for _, name := range names {
					if name == resumeGuardrailUnrelatedEnv {
						preserved = true
					}
				}
				t.Errorf("contradiction permitted replacing PATCH %d with bindings %v (unrelated %s preserved=%t); want zero PATCHes",
					index, names, resumeGuardrailUnrelatedEnv, preserved)
			}
			metadata := loadSecretsMetadataFromStore(t, h.store)
			if metadata.Binding != nil && metadata.Binding.Verified {
				t.Errorf("contradictory binding state was recorded as verified: %+v", metadata.Binding)
			}
			if strings.Contains(h.ui.allOutput(), "complete binding list was verified") {
				t.Error("contradictory binding state was reported as verified")
			}
		})
	}
}

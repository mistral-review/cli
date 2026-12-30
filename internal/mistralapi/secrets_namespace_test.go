package mistralapi

import (
	"strings"
	"testing"
)

const testWorkspaceSecretNamespace = "0123456789abcdef0123456789abcdef"

func TestNewWorkspaceSecretNamespaceIsPersistentShapeAndUnique(t *testing.T) {
	first, err := NewWorkspaceSecretNamespace()
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewWorkspaceSecretNamespace()
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateWorkspaceSecretNamespace(first); err != nil {
		t.Fatalf("generated namespace is invalid: %v", err)
	}
	if len(first) != 32 {
		t.Fatalf("namespace length = %d, want 32", len(first))
	}
	if first == second {
		t.Fatal("two independently generated namespaces must not collide")
	}
}

func TestWorkspaceSecretNamespaceFromConfig(t *testing.T) {
	if namespace, err := WorkspaceSecretNamespaceFromConfig(map[string]any{}); err != nil || namespace != "" {
		t.Fatalf("absent namespace = %q, %v; want empty, nil", namespace, err)
	}
	config := map[string]any{WorkspaceSecretNamespaceConfigKey: testWorkspaceSecretNamespace}
	if namespace, err := WorkspaceSecretNamespaceFromConfig(config); err != nil || namespace != testWorkspaceSecretNamespace {
		t.Fatalf("valid namespace = %q, %v", namespace, err)
	}
	for _, raw := range []any{42, true, "", "ABC", strings.Repeat("a", 31), strings.Repeat("g", 32)} {
		if _, err := WorkspaceSecretNamespaceFromConfig(map[string]any{WorkspaceSecretNamespaceConfigKey: raw}); err == nil {
			t.Errorf("corrupted namespace %#v was accepted", raw)
		}
	}
}

func TestWorkspaceSecretNameUsesPerInstallNamespace(t *testing.T) {
	otherNamespace := "fedcba9876543210fedcba9876543210"
	first, err := WorkspaceSecretName(testWorkspaceSecretNamespace, "GITHUB_APP_PRIVATE_KEY")
	if err != nil {
		t.Fatal(err)
	}
	want := "mistral-review-" + testWorkspaceSecretNamespace + "-github-app-private-key"
	if first != want {
		t.Fatalf("name = %q, want %q", first, want)
	}
	second, err := WorkspaceSecretName(otherNamespace, "GITHUB_APP_PRIVATE_KEY")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("different installations derived the same secret name")
	}
	prefix, err := WorkspaceSecretNamePrefix(testWorkspaceSecretNamespace)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first, prefix) {
		t.Fatalf("name %q does not carry prefix %q", first, prefix)
	}
}

func TestWorkspaceSecretNameFailsClosed(t *testing.T) {
	for _, envVar := range []string{"", "lower", "1STARTS_WITH_DIGIT", "WITH-DASH", "WITH SPACE", strings.Repeat("A", 300)} {
		if _, err := WorkspaceSecretName(testWorkspaceSecretNamespace, envVar); err == nil {
			t.Errorf("invalid env var %q was accepted", envVar)
		}
	}
	if _, err := WorkspaceSecretName("not-a-namespace", "GITHUB_APP_ID"); err == nil {
		t.Error("invalid namespace was accepted")
	}
}

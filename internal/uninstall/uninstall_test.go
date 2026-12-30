package uninstall

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/state"
)

type fakeUI struct {
	askAnswer     string
	confirmAnswer bool
	shown         []string
}

func (f *fakeUI) Confirm(ctx context.Context, message string) (bool, error) {
	return f.confirmAnswer, nil
}
func (f *fakeUI) Ask(ctx context.Context, prompt, defaultValue string) (string, error) {
	return f.askAnswer, nil
}
func (f *fakeUI) Show(ctx context.Context, message string) {
	f.shown = append(f.shown, message)
}

func setupStore(t *testing.T) *state.Store {
	t.Helper()
	store := state.NewStore(filepath.Join(t.TempDir(), "home"))
	st := state.NewState(time.Now())
	st.Resources = state.Resources{
		GitHubAppID:    42,
		GitHubAppSlug:  "my-app",
		InstallationID: 7,
		DeploymentName: "mistral-review-worker",
		WebhookID:      "wh-1",
		WebhookURL:     "https://hooks.example/wh-1",
		TriggerID:      "tr-1",
		// A pre-existing webhook must be preserved.
		WebhookPreexisting: true,
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCredentials(&state.Credentials{
		GitHubAppID:   42,
		GitHubAppSlug: "my-app",
		ClientSecret:  "client-secret-value",
		WebhookSecret: "webhook-secret-value",
		PEM:           "pem-value",
	}); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestUninstallNoInstallation(t *testing.T) {
	store := state.NewStore(t.TempDir())
	err := Run(context.Background(), Deps{Store: store, GitHub: github.NewClient(), UI: &fakeUI{}}, Options{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "no local installation") {
		t.Fatalf("expected no-installation error, got %v", err)
	}
}

func TestUninstallRequiresConfirmation(t *testing.T) {
	store := setupStore(t)
	ui := &fakeUI{askAnswer: "wrong-slug", confirmAnswer: true}
	var out bytes.Buffer
	err := Run(context.Background(), Deps{Store: store, GitHub: github.NewClient(), UI: ui}, Options{}, &out)
	if err == nil {
		t.Fatal("expected abort on confirmation mismatch")
	}
	if !store.Exists() {
		t.Error("state must survive an aborted uninstall")
	}
	if !strings.Contains(out.String(), "Nothing was changed") {
		t.Errorf("output should state nothing changed:\n%s", out.String())
	}
}

func TestUninstallRefusedCleanup(t *testing.T) {
	store := setupStore(t)
	ui := &fakeUI{askAnswer: "my-app", confirmAnswer: false}
	var out bytes.Buffer
	err := Run(context.Background(), Deps{Store: store, GitHub: github.NewClient(), UI: ui}, Options{}, &out)
	if err == nil {
		t.Fatal("expected abort on refused cleanup")
	}
	if !store.Exists() {
		t.Error("state must survive a refused cleanup")
	}
}

func TestUninstallHappyPath(t *testing.T) {
	store := setupStore(t)

	// A recording server proves uninstall makes zero remote calls.
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	ghClient := github.NewClient()
	ghClient.APIBase = srv.URL
	ghClient.WebBase = srv.URL
	ghClient.HTTP = srv.Client()

	ui := &fakeUI{askAnswer: "my-app", confirmAnswer: true}
	var out bytes.Buffer
	err := Run(context.Background(), Deps{Store: store, GitHub: ghClient, UI: ui}, Options{}, &out)
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}

	// Local state wiped.
	if store.Exists() {
		t.Error("state directory should be removed")
	}
	if _, err := os.Stat(store.Dir()); !os.IsNotExist(err) {
		t.Error("store directory should be gone")
	}

	// Zero remote calls.
	mu.Lock()
	n := len(requests)
	mu.Unlock()
	if n != 0 {
		t.Errorf("uninstall made %d remote calls: %v", n, requests)
	}

	// Inventory + manual checklist printed, pre-existing preserved.
	text := out.String()
	for _, want := range []string{
		"Uninstall inventory",
		"GitHub App",
		"my-app",
		"Mistral webhook",
		"pre-existing (preserved)",
		"PRESERVED",
		"manual:",
		"Secrets Manager",
		"Local state directory removed",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output missing %q:\n%s", want, text)
		}
	}
	// No secret values in the output.
	for _, secret := range []string{"client-secret-value", "webhook-secret-value", "pem-value"} {
		if strings.Contains(text, secret) {
			t.Errorf("output leaks %q", secret)
		}
	}
}

func TestUninstallYesFlagSkipsTyping(t *testing.T) {
	store := setupStore(t)
	ui := &fakeUI{askAnswer: "", confirmAnswer: false} // would abort if asked
	var out bytes.Buffer
	err := Run(context.Background(), Deps{Store: store, GitHub: github.NewClient(), UI: ui}, Options{Yes: true}, &out)
	if err != nil {
		t.Fatalf("uninstall --yes: %v", err)
	}
	if store.Exists() {
		t.Error("state should be removed with --yes")
	}
}

func TestUninstallKeepLocal(t *testing.T) {
	store := setupStore(t)
	ui := &fakeUI{askAnswer: "my-app", confirmAnswer: true}
	var out bytes.Buffer
	err := Run(context.Background(), Deps{Store: store, GitHub: github.NewClient(), UI: ui}, Options{KeepLocal: true}, &out)
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if !store.Exists() {
		t.Error("state should be kept with --keep-local")
	}
	if !strings.Contains(out.String(), "--keep-local") {
		t.Errorf("output should mention --keep-local:\n%s", out.String())
	}
}

func TestInventoryMarksPreexisting(t *testing.T) {
	store := setupStore(t)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	inv := Inventory(st, github.NewClient())
	var webhook *Resource
	for i := range inv {
		if inv[i].Name == "Mistral webhook" {
			webhook = &inv[i]
		}
	}
	if webhook == nil {
		t.Fatal("webhook missing from inventory")
	}
	if webhook.Origin != "pre-existing (preserved)" {
		t.Errorf("webhook origin = %q", webhook.Origin)
	}
	var app *Resource
	for i := range inv {
		if inv[i].Name == "GitHub App" {
			app = &inv[i]
		}
	}
	if app == nil || app.Origin != "created by installer" {
		t.Errorf("app origin = %+v", app)
	}
}

func TestInventoryNamespacedWorkspaceSecrets(t *testing.T) {
	store := setupStore(t)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	// Seed namespaced workspace-secret metadata (issue #12): one successful
	// operation and one uncertain intent.
	st.Config["workspaceSecretNamespace"] = "0123456789abcdef0123456789abcdef"
	st.Config["workspaceSecretOperations"] = map[string]any{
		"mistral-review-0123456789abcdef0123456789abcdef-github-app-id": map[string]any{
			"envVar":      "GITHUB_APP_ID",
			"secretName":  "mistral-review-0123456789abcdef0123456789abcdef-github-app-id",
			"namespace":   "0123456789abcdef0123456789abcdef",
			"kind":        "created",
			"workspaceId": "ws-1",
			"valueSha256": "abc123",
			"at":          "2026-01-01T00:00:00Z",
			"attempt":     1,
		},
	}
	st.Config["workspaceSecretWriteIntents"] = map[string]any{
		"mistral-review-0123456789abcdef0123456789abcdef-trigger-keyword": map[string]any{
			"envVar":      "TRIGGER_KEYWORD",
			"secretName":  "mistral-review-0123456789abcdef0123456789abcdef-trigger-keyword",
			"namespace":   "0123456789abcdef0123456789abcdef",
			"kind":        "created",
			"workspaceId": "ws-1",
			"valueSha256": "def456",
			"status":      "uncertain",
			"at":          "2026-01-01T00:00:00Z",
			"attempt":     1,
		},
	}

	inv := Inventory(st, github.NewClient())

	// The successful operation must appear as installer-created.
	var foundOp *Resource
	for i := range inv {
		if strings.Contains(inv[i].Identifier, "github-app-id") {
			foundOp = &inv[i]
		}
	}
	if foundOp == nil {
		t.Fatal("namespaced secret operation missing from inventory")
	}
	if foundOp.Origin != "created by installer" {
		t.Errorf("operation origin = %q, want created by installer", foundOp.Origin)
	}
	if !strings.Contains(foundOp.Identifier, "mistral-review-0123456789abcdef0123456789abcdef-github-app-id") {
		t.Errorf("operation identifier missing the namespaced name: %q", foundOp.Identifier)
	}

	// The uncertain intent must appear as ambiguous, never as owned.
	var foundIntent *Resource
	for i := range inv {
		if strings.Contains(inv[i].Identifier, "trigger-keyword") {
			foundIntent = &inv[i]
		}
	}
	if foundIntent == nil {
		t.Fatal("uncertain intent missing from inventory")
	}
	if !strings.Contains(foundIntent.Origin, "ambiguous") {
		t.Errorf("intent origin = %q, want ambiguous", foundIntent.Origin)
	}

	// The legacy global-name placeholder must NOT appear when namespaced
	// metadata exists.
	for _, r := range inv {
		if strings.Contains(r.Identifier, "mistral-review-* (created manually") {
			t.Error("legacy global-name placeholder must not appear when namespaced metadata exists")
		}
	}
}

func TestInventoryLegacyWorkspaceSecrets(t *testing.T) {
	store := setupStore(t)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	// No workspace-secret metadata at all: legacy manual install.
	inv := Inventory(st, github.NewClient())
	var found *Resource
	for i := range inv {
		if inv[i].Name == "Workspace secrets" {
			found = &inv[i]
		}
	}
	if found == nil {
		t.Fatal("workspace secrets missing from legacy inventory")
	}
	if !strings.Contains(found.Identifier, "mistral-review-*") {
		t.Errorf("legacy inventory should reference the manual fixed-prefix secrets: %q", found.Identifier)
	}
}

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
	// operation and one uncertain intent, both written against the confirmed
	// workspace this installation records.
	st.WorkspaceID = "ws-1"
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

	// The uncertain intent must appear as an aggregated ambiguous item,
	// never as owned, and its name must be withheld.
	var foundIntent *Resource
	for i := range inv {
		if strings.Contains(inv[i].Name, "write intents") {
			foundIntent = &inv[i]
		}
	}
	if foundIntent == nil {
		t.Fatal("uncertain intent missing from inventory")
	}
	if !strings.Contains(foundIntent.Origin, "ambiguous") {
		t.Errorf("intent origin = %q, want ambiguous", foundIntent.Origin)
	}
	if !strings.Contains(foundIntent.Identifier, "uncertain") {
		t.Errorf("intent identifier should aggregate the status: %q", foundIntent.Identifier)
	}
	if strings.Contains(foundIntent.Identifier, "trigger-keyword") {
		t.Errorf("ambiguous intent name must be withheld: %q", foundIntent.Identifier)
	}
	if strings.Contains(foundIntent.Action, "deleting") {
		t.Errorf("ambiguous intent action must not suggest deletion: %q", foundIntent.Action)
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

// seedNamespacedMetadata writes one coherent operation record (created kind)
// plus an optional mutation, against the confirmed workspace ws-1.
func seedNamespacedMetadata(t *testing.T, st *state.State, mutate func(op map[string]any)) {
	t.Helper()
	st.WorkspaceID = "ws-1"
	st.Config["workspaceSecretNamespace"] = "0123456789abcdef0123456789abcdef"
	op := map[string]any{
		"envVar":      "GITHUB_APP_ID",
		"secretName":  "mistral-review-0123456789abcdef0123456789abcdef-github-app-id",
		"namespace":   "0123456789abcdef0123456789abcdef",
		"kind":        "created",
		"workspaceId": "ws-1",
		"valueSha256": "abc123",
		"at":          "2026-01-01T00:00:00Z",
		"attempt":     1,
	}
	if mutate != nil {
		mutate(op)
	}
	st.Config["workspaceSecretOperations"] = map[string]any{
		"mistral-review-0123456789abcdef0123456789abcdef-github-app-id": op,
	}
}

// TestInventoryCrossWorkspaceRecordNotOwned verifies the #8/#12 integration
// fix: a record written against another workspace is never labeled as
// installer-written, never echoed, and never put on the deletion checklist.
func TestInventoryCrossWorkspaceRecordNotOwned(t *testing.T) {
	store := setupStore(t)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	seedNamespacedMetadata(t, st, func(op map[string]any) {
		op["workspaceId"] = "ws-OTHER"
	})

	inv := Inventory(st, github.NewClient())
	for _, r := range inv {
		if strings.Contains(r.Identifier, "github-app-id") {
			t.Errorf("cross-workspace record content must be withheld: %+v", r)
		}
		if installerWrittenOrigin(r.Origin) && strings.Contains(r.Name, "Workspace secret") {
			t.Errorf("cross-workspace record must not be labeled installer-written: %+v", r)
		}
	}
	var found *Resource
	for i := range inv {
		if strings.Contains(inv[i].Name, "not validated") {
			found = &inv[i]
		}
	}
	if found == nil {
		t.Fatal("cross-workspace record must surface as a not-validated aggregate")
	}
	if !strings.Contains(found.Origin, "ambiguous") {
		t.Errorf("origin = %q, want ambiguous", found.Origin)
	}
	if !strings.Contains(found.Identifier, "ambiguous: 1") {
		t.Errorf("identifier should categorize the rejection: %q", found.Identifier)
	}
	if strings.Contains(found.Action, "deleting") {
		t.Errorf("action must not suggest deletion: %q", found.Action)
	}
}

// TestInventoryLegacyOperationRecordNotOwned verifies that an operation
// record without a per-install namespace is never counted as owned, even
// when the installation metadata carries a valid namespace.
func TestInventoryLegacyOperationRecordNotOwned(t *testing.T) {
	store := setupStore(t)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.WorkspaceID = "ws-1"
	st.Config["workspaceSecretNamespace"] = "0123456789abcdef0123456789abcdef"
	// Fixed-prefix era record: no namespace field on the record itself.
	st.Config["workspaceSecretOperations"] = map[string]any{
		"mistral-review-github-app-id": map[string]any{
			"envVar":      "GITHUB_APP_ID",
			"secretName":  "mistral-review-github-app-id",
			"kind":        "created",
			"workspaceId": "ws-1",
			"valueSha256": "abc123",
			"at":          "2026-01-01T00:00:00Z",
			"attempt":     1,
		},
	}

	inv := Inventory(st, github.NewClient())
	for _, r := range inv {
		if installerWrittenOrigin(r.Origin) && strings.Contains(r.Name, "Workspace secret") {
			t.Errorf("legacy record must not be labeled installer-written: %+v", r)
		}
		if strings.Contains(r.Identifier, "mistral-review-github-app-id") {
			t.Errorf("legacy record content must be withheld: %+v", r)
		}
	}
	var found *Resource
	for i := range inv {
		if strings.Contains(inv[i].Name, "not validated") {
			found = &inv[i]
		}
	}
	if found == nil || !strings.Contains(found.Identifier, "legacy: 1") {
		t.Errorf("legacy record must surface as a legacy rejection: %+v", found)
	}
}

// TestInventoryUpdatedRecordOriginDistinguishesUpdate verifies the
// update-vs-created finding: an updated record is labeled as an update, not
// as a creation, and still reaches the manual checklist.
func TestInventoryUpdatedRecordOriginDistinguishesUpdate(t *testing.T) {
	store := setupStore(t)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	seedNamespacedMetadata(t, st, func(op map[string]any) {
		op["kind"] = "updated"
	})

	inv := Inventory(st, github.NewClient())
	var found *Resource
	for i := range inv {
		if strings.Contains(inv[i].Identifier, "github-app-id") {
			found = &inv[i]
		}
	}
	if found == nil {
		t.Fatal("updated operation missing from inventory")
	}
	if !strings.HasPrefix(found.Origin, "updated by installer") {
		t.Errorf("updated record origin = %q, want an updated-by-installer label", found.Origin)
	}
	if strings.HasPrefix(found.Origin, "created by installer") {
		t.Errorf("updated record must not be labeled as created: %q", found.Origin)
	}
	if !installerWrittenOrigin(found.Origin) {
		t.Errorf("updated record must stay on the manual checklist: %q", found.Origin)
	}
}

// TestInventoryShortNamespaceFailsSafely verifies the namespace[:8]
// finding on the uninstall side: a short namespace fails closed as corrupted
// metadata, without panicking or slicing.
func TestInventoryShortNamespaceFailsSafely(t *testing.T) {
	store := setupStore(t)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Config["workspaceSecretNamespace"] = "short"

	inv := Inventory(st, github.NewClient())
	var found *Resource
	for i := range inv {
		if inv[i].Name == "Workspace secrets" {
			found = &inv[i]
		}
	}
	if found == nil {
		t.Fatal("corrupted metadata must surface in the inventory")
	}
	if !strings.Contains(found.Identifier, "corrupted") {
		t.Errorf("short namespace must be reported as corrupted: %q", found.Identifier)
	}
	if !strings.Contains(found.Origin, "ambiguous") {
		t.Errorf("corrupted metadata origin = %q, want ambiguous", found.Origin)
	}
}

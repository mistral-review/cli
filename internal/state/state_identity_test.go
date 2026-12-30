package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestStateStableIDFieldsRoundTrip proves the confirmed stable target IDs
// (issue #11/#13) and the deployment identity fields persist and reload.
func TestStateStableIDFieldsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "home"))
	st := NewState(time.Now())
	st.OrganizationID = "org-1"
	st.WorkspaceID = "ws-1" // the confirmed workspace the secrets step (#12) reads
	st.Resources.DeploymentID = "dep-1"
	st.Resources.DeploymentWorkspaceID = "ws-1"
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	back, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if back.OrganizationID != "org-1" || back.WorkspaceID != "ws-1" {
		t.Errorf("stable IDs did not round-trip: %+v", back)
	}
	if back.Resources.DeploymentID != "dep-1" || back.Resources.DeploymentWorkspaceID != "ws-1" {
		t.Errorf("deployment identity did not round-trip: %+v", back.Resources)
	}
}

// TestStateLegacyNameOnlyLoadsWithEmptyIDs proves a v0.1.0 state file
// (names only, no stable ID fields) loads cleanly with empty IDs — the
// name-only migration starts from this shape and must never invent IDs.
func TestStateLegacyNameOnlyLoadsWithEmptyIDs(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "home"))
	legacy := `{
	  "formatVersion": 1,
	  "createdAt": "2026-01-01T00:00:00Z",
	  "updatedAt": "2026-01-01T00:00:00Z",
	  "steps": {},
	  "config": {"answers": {"organization": "My Org", "workspace": "Default Workspace"}},
	  "resources": {"deploymentName": "mistral-review-worker"}
	}`
	if err := os.MkdirAll(store.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.Dir(), StateFile), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Load()
	if err != nil {
		t.Fatalf("legacy state must load: %v", err)
	}
	if st.WorkspaceID != "" || st.OrganizationID != "" {
		t.Errorf("legacy state must load with EMPTY stable IDs (never guessed): %+v", st)
	}
	if st.Resources.DeploymentID != "" || st.Resources.DeploymentWorkspaceID != "" {
		t.Errorf("legacy deployment identity must be empty: %+v", st.Resources)
	}
	if st.Resources.DeploymentName != "mistral-review-worker" {
		t.Errorf("legacy fields must be preserved: %+v", st.Resources)
	}
}

// TestStateStableIDsOmittedWhenEmpty proves the new fields stay out of
// state.json when unconfirmed (omitempty), so legacy-shaped files are not
// polluted with empty markers.
func TestStateStableIDsOmittedWhenEmpty(t *testing.T) {
	st := NewState(time.Now())
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"workspaceId", "organizationId", "deploymentId", "deploymentWorkspaceId"} {
		if strings.Contains(string(data), unwanted) {
			t.Errorf("empty field %q must be omitted from state.json: %s", unwanted, data)
		}
	}
}

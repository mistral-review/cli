package directdeploy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/release"
)

// TestNewDeploymentBlockRoundTrip proves the constructed block satisfies the
// EXISTING release contract end to end: it validates, reinjects into a fresh
// manifest, reads back JSON-equal, is idempotent on re-run, and refuses to
// overwrite a different recorded block. A missing block is never guessed, so
// a resumed deploy without a recorded binding cannot silently create a
// duplicate deployment.
func TestNewDeploymentBlockRoundTrip(t *testing.T) {
	t.Parallel()
	block, err := NewDeploymentBlock("org-fake-1", "ws-fake-1", fakeDeployName)
	if err != nil {
		t.Fatalf("NewDeploymentBlock: %v", err)
	}

	// The block carries exactly the three documented keys.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(block, &keys); err != nil {
		t.Fatalf("block not an object: %v", err)
	}
	if len(keys) != 3 {
		t.Errorf("block has %d keys, want exactly 3: %s", len(keys), block)
	}
	for _, k := range []string{"organizationId", "workspaceId", "workflow"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("block missing key %q: %s", k, block)
		}
	}

	// It satisfies the existing validator.
	if err := release.ValidateDeploymentBlock(block); err != nil {
		t.Fatalf("constructed block fails release.ValidateDeploymentBlock: %v", err)
	}

	// Reinject into a fresh extraction manifest, as the update path does.
	dir := t.TempDir()
	manifest := filepath.Join(dir, release.ManifestFile)
	if err := os.WriteFile(manifest, []byte("{\n  \"schemaVersion\": 4,\n  \"kind\": \"app\"\n}\n"), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	if err := release.ReinjectDeploymentBlock(dir, block); err != nil {
		t.Fatalf("ReinjectDeploymentBlock: %v", err)
	}

	// It reads back JSON-equal through the existing reader.
	back, err := release.ReadDeploymentBlock(dir)
	if err != nil {
		t.Fatalf("ReadDeploymentBlock: %v", err)
	}
	var a, b any
	if err := json.Unmarshal(back, &a); err != nil {
		t.Fatalf("read-back block invalid: %v", err)
	}
	if err := json.Unmarshal(block, &b); err != nil {
		t.Fatalf("constructed block invalid: %v", err)
	}
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	if string(aj) != string(bj) {
		t.Errorf("read-back block %s differs from constructed %s", aj, bj)
	}

	// The other manifest fields are untouched.
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var full map[string]json.RawMessage
	if err := json.Unmarshal(data, &full); err != nil {
		t.Fatalf("manifest invalid: %v", err)
	}
	if _, ok := full["schemaVersion"]; !ok {
		t.Errorf("schemaVersion lost during reinjection: %s", data)
	}
	if _, ok := full["kind"]; !ok {
		t.Errorf("kind lost during reinjection: %s", data)
	}

	// Idempotent re-run with the same block.
	if err := release.ReinjectDeploymentBlock(dir, block); err != nil {
		t.Errorf("idempotent re-reinjection refused: %v", err)
	}

	// A DIFFERENT block is refused: an incoherent target is never overwritten.
	other, err := NewDeploymentBlock("org-fake-9", "ws-fake-OTHER", fakeDeployName)
	if err != nil {
		t.Fatalf("NewDeploymentBlock (other): %v", err)
	}
	if err := release.ReinjectDeploymentBlock(dir, other); err == nil {
		t.Errorf("different block overwrote the recorded target")
	} else if !strings.Contains(err.Error(), "DIFFERENT") {
		t.Errorf("refusal error %q does not explain the incoherent target", err.Error())
	}
}

func TestNewDeploymentBlockRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		org, ws, wf string
	}{
		{"empty organizationId", "", "ws-fake-1", fakeDeployName},
		{"empty workspaceId", "org-fake-1", "", fakeDeployName},
		{"empty workflow", "org-fake-1", "ws-fake-1", ""},
		{"all empty", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewDeploymentBlock(tc.org, tc.ws, tc.wf); err == nil {
				t.Errorf("accepted org=%q ws=%q wf=%q", tc.org, tc.ws, tc.wf)
			}
		})
	}
}

package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/prompts"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/securefs"
)

// promptTestManifest is the strict version-1 prompt manifest used by the
// fake release archives of these tests.
const promptTestManifest = `{
  "schemaVersion": 1,
  "maxChars": 100000,
  "modes": {
    "general": {
      "default": "prompts/review.md",
      "override": "prompts/custom/review.md",
      "placeholders": ["REVIEW_MODE", "BOT_NAME"]
    },
    "security": {
      "default": "prompts/security.md",
      "override": "prompts/custom/security.md",
      "placeholders": ["REVIEW_MODE", "BOT_NAME"]
    }
  }
}
`

const (
	promptGeneralDefaultV010 = "# General default v0.1.0\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	promptGeneralDefaultV011 = "# General default v0.1.1\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	promptSecurityDefault    = "# Security default\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
)

// promptArchive builds a fake worker release archive that carries the prompt
// contract files (defaults + manifest) for one version.
func promptArchive(t *testing.T, version, generalDefault, manifest string) []byte {
	t.Helper()
	files := map[string]string{
		"mistral.json":          testManifest,
		"apps/worker/main.py":   "print('v" + version + "')",
		"prompts/manifest.json": manifest,
		"prompts/review.md":     generalDefault,
		"prompts/security.md":   promptSecurityDefault,
	}
	return buildArchive(t, files)
}

// newPromptUpdateHarness builds the standard provisioning harness but serves
// prompt-carrying release archives and wires the overlay carrier.
func newPromptUpdateHarness(t *testing.T, manifestV011 string) *harness {
	t.Helper()
	h := newHarness(t)

	// Replace the release fetcher with one serving prompt-carrying archives.
	rMux := http.NewServeMux()
	for _, spec := range []struct {
		version        string
		generalDefault string
		manifest       string
	}{
		{"0.1.0", promptGeneralDefaultV010, promptTestManifest},
		{"0.1.1", promptGeneralDefaultV011, manifestV011},
	} {
		spec := spec
		archive := promptArchive(t, spec.version, spec.generalDefault, spec.manifest)
		sum := sha256.Sum256(archive)
		rMux.HandleFunc("/v"+spec.version+"/"+release.ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), release.AssetName(spec.version))
		})
		rMux.HandleFunc("/v"+spec.version+"/"+release.AssetName(spec.version), func(w http.ResponseWriter, r *http.Request) {
			w.Write(archive)
		})
	}
	srv := httptest.NewServer(rMux)
	t.Cleanup(srv.Close)
	h.deps.Release = release.Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	h.deps.PromptOverlays = prompts.NewCarrier(prompts.NewStore(h.store))
	return h
}

// recordActiveOverlay simulates a previously confirmed active override in
// the prompt store (as `prompts apply` would have recorded it). The store
// directory is created through securefs.PrepareDir when absent so it carries
// a protected user-only DACL on Windows.
func recordActiveOverlay(t *testing.T, h *harness, mode, content, baseVersion, baseDefault string) {
	t.Helper()
	if err := securefs.PrepareDir(h.store.Dir()); err != nil {
		t.Fatalf("prepare store dir: %v", err)
	}
	ps := prompts.NewStore(h.store)
	if err := ps.WriteActive(mode, []byte(content)); err != nil {
		t.Fatalf("write active copy: %v", err)
	}
	st, err := h.store.LoadOrNew()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	if err := ps.SetActiveRecord(st, mode, &prompts.ActiveRecord{
		OverridePath:      prompts.OverridePaths[mode],
		BaseVersion:       baseVersion,
		BaseDefaultSHA256: baseDefault,
		SHA256:            hex.EncodeToString(sum[:]),
		AppliedAt:         time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
}

// recordDraft simulates an existing user draft with its metadata.
func recordDraft(t *testing.T, h *harness, mode, content, baseVersion, baseDefault string) {
	t.Helper()
	if err := securefs.PrepareDir(h.store.Dir()); err != nil {
		t.Fatalf("prepare store dir: %v", err)
	}
	ps := prompts.NewStore(h.store)
	if err := ps.WriteNewDraft(mode, []byte(content)); err != nil {
		t.Fatalf("write draft: %v", err)
	}
	st, err := h.store.LoadOrNew()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	if err := ps.SetDraftRecord(st, mode, &prompts.DraftRecord{
		Path:              ps.DraftPath(mode),
		BaseVersion:       baseVersion,
		BaseDefaultSHA256: baseDefault,
		SHA256:            hex.EncodeToString(sum[:]),
		UpdatedAt:         time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
}

func TestUpdateCarriesActiveOverlaysForwardNeverDrafts(t *testing.T) {
	h := newPromptUpdateHarness(t, promptTestManifest)
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	defaultSHA010 := sha256Hex(promptGeneralDefaultV010)

	// A confirmed active general overlay and an unrelated draft exist.
	activeContent := "# Custom general\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	recordActiveOverlay(t, h, prompts.ModeGeneral, activeContent, "0.1.0", defaultSHA010)
	draftContent := "# Draft work in progress\nMode {{REVIEW_MODE}}.\n"
	recordDraft(t, h, prompts.ModeGeneral, draftContent, "0.1.0", defaultSHA010)

	deploysBefore := len(h.fs.deployCalls)
	if err := runUpdateVersion(h, "0.1.1"); err != nil {
		t.Fatalf("update: %v", err)
	}
	if len(h.fs.deployCalls) != deploysBefore+1 {
		t.Fatalf("deploy calls = %d, want %d", len(h.fs.deployCalls), deploysBefore+1)
	}

	// The update deploy ran from the fresh v0.1.1 extraction with the
	// active overlay written at the exact contract path...
	call := h.fs.deployCalls[len(h.fs.deployCalls)-1]
	overlayPath := filepath.Join(call.workDir, "prompts", "custom", "review.md")
	data, err := os.ReadFile(overlayPath)
	if err != nil || string(data) != activeContent {
		t.Errorf("carried overlay = %q, %v", data, err)
	}
	// ...and the draft was NOT carried.
	if strings.Contains(string(data), "Draft work in progress") {
		t.Error("draft content was carried into the update deploy")
	}
	if _, err := os.Lstat(filepath.Join(call.workDir, "prompts", "custom", "security.md")); !os.IsNotExist(err) {
		t.Errorf("security overlay written although none is active: %v", err)
	}

	// The active overlay's recorded base moved to the new release and its
	// new default hash; the draft's base is untouched.
	st, err := h.store.LoadOrNew()
	if err != nil {
		t.Fatal(err)
	}
	records, err := prompts.NewStore(h.store).Records(st)
	if err != nil {
		t.Fatal(err)
	}
	active := records[prompts.ModeGeneral].Active
	if active == nil {
		t.Fatal("active record lost during update")
	}
	if active.BaseVersion != "0.1.1" || active.BaseDefaultSHA256 != sha256Hex(promptGeneralDefaultV011) {
		t.Errorf("active base not refreshed to v0.1.1: %+v", active)
	}
	if active.SHA256 != sha256Hex(activeContent) {
		t.Errorf("active content hash changed: %+v", active)
	}
	draft := records[prompts.ModeGeneral].Draft
	if draft == nil || draft.BaseVersion != "0.1.0" || draft.BaseDefaultSHA256 != defaultSHA010 {
		t.Errorf("draft base modified by update: %+v", draft)
	}
	draftData, err := os.ReadFile(prompts.NewStore(h.store).DraftPath(prompts.ModeGeneral))
	if err != nil || string(draftData) != draftContent {
		t.Errorf("draft file changed during update: %q, %v", draftData, err)
	}
	if st.Resources.ReleaseVersion != "0.1.1" {
		t.Errorf("release version = %q", st.Resources.ReleaseVersion)
	}
}

func TestUpdateFailsBeforeDeployWhenActiveOverlayInvalidAgainstNewRelease(t *testing.T) {
	// The v0.1.1 archive declares a smaller maxChars, so the previously
	// valid active overlay fails revalidation against the new release.
	smallManifest := strings.Replace(promptTestManifest, "100000", "50", 1)
	h := newPromptUpdateHarness(t, smallManifest)
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	defaultSHA010 := sha256Hex(promptGeneralDefaultV010)
	activeContent := "# Custom general\n" + strings.Repeat("x", 200) + "\nMode {{REVIEW_MODE}}.\n"
	recordActiveOverlay(t, h, prompts.ModeGeneral, activeContent, "0.1.0", defaultSHA010)
	draftContent := "# Draft\nMode {{REVIEW_MODE}}.\n"
	recordDraft(t, h, prompts.ModeGeneral, draftContent, "0.1.0", defaultSHA010)

	deploysBefore := len(h.fs.deployCalls)
	err := runUpdateVersion(h, "0.1.1")
	if err == nil || !strings.Contains(err.Error(), "refusing to deploy") {
		t.Fatalf("expected a pre-deploy refusal, got %v", err)
	}
	if len(h.fs.deployCalls) != deploysBefore {
		t.Fatalf("deploy called despite failed overlay revalidation: %d calls", len(h.fs.deployCalls))
	}

	// The last confirmed active set and the draft are preserved; the update
	// stays an interrupted target on the OLD active release.
	st, loadErr := h.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if st.Resources.ReleaseVersion != "0.1.0" || st.Resources.PendingReleaseVersion != "0.1.1" {
		t.Errorf("active/pending = %q/%q, want 0.1.0/0.1.1", st.Resources.ReleaseVersion, st.Resources.PendingReleaseVersion)
	}
	records, err := prompts.NewStore(h.store).Records(st)
	if err != nil {
		t.Fatal(err)
	}
	active := records[prompts.ModeGeneral].Active
	if active == nil || active.BaseVersion != "0.1.0" || active.SHA256 != sha256Hex(activeContent) {
		t.Errorf("active record changed after failed update: %+v", active)
	}
	copyData, err := os.ReadFile(prompts.NewStore(h.store).ActivePath(prompts.ModeGeneral))
	if err != nil || string(copyData) != activeContent {
		t.Errorf("active copy changed after failed update: %q, %v", copyData, err)
	}
	draftData, err := os.ReadFile(prompts.NewStore(h.store).DraftPath(prompts.ModeGeneral))
	if err != nil || string(draftData) != draftContent {
		t.Errorf("draft changed after failed update: %q, %v", draftData, err)
	}
}

func TestUpdateDeployFailurePreservesActiveSetAndBase(t *testing.T) {
	h := newPromptUpdateHarness(t, promptTestManifest)
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	defaultSHA010 := sha256Hex(promptGeneralDefaultV010)
	activeContent := "# Custom general\nMode {{REVIEW_MODE}}.\n"
	recordActiveOverlay(t, h, prompts.ModeGeneral, activeContent, "0.1.0", defaultSHA010)

	// Make the update deploy fail.
	originalDeploy := h.deps.Deploy
	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		return "", fmt.Errorf("fake deploy failure")
	}
	defer func() { h.deps.Deploy = originalDeploy }()

	err := runUpdateVersion(h, "0.1.1")
	if err == nil {
		t.Fatal("expected the update deploy to fail")
	}
	st, loadErr := h.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	// The active release is unchanged and the active overlay keeps its old
	// base metadata (Committed never ran).
	if st.Resources.ReleaseVersion != "0.1.0" {
		t.Errorf("active release changed after failed deploy: %q", st.Resources.ReleaseVersion)
	}
	records, err := prompts.NewStore(h.store).Records(st)
	if err != nil {
		t.Fatal(err)
	}
	active := records[prompts.ModeGeneral].Active
	if active == nil || active.BaseVersion != "0.1.0" || active.BaseDefaultSHA256 != defaultSHA010 {
		t.Errorf("active base changed after failed deploy: %+v", active)
	}
	copyData, err := os.ReadFile(prompts.NewStore(h.store).ActivePath(prompts.ModeGeneral))
	if err != nil || string(copyData) != activeContent {
		t.Errorf("active copy changed after failed deploy: %q, %v", copyData, err)
	}
}

func TestSetupDeployCarriesPreexistingActiveOverlays(t *testing.T) {
	// A state that already records an active overlay (e.g. a re-run setup
	// on an existing installation) carries it into the setup deploy too.
	h := newPromptUpdateHarness(t, promptTestManifest)
	defaultSHA010 := sha256Hex(promptGeneralDefaultV010)
	activeContent := "# Custom general\nMode {{REVIEW_MODE}}.\n"
	recordActiveOverlay(t, h, prompts.ModeGeneral, activeContent, "0.1.0", defaultSHA010)

	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if len(h.fs.deployCalls) != 1 {
		t.Fatalf("deploy calls = %d", len(h.fs.deployCalls))
	}
	call := h.fs.deployCalls[0]
	data, err := os.ReadFile(filepath.Join(call.workDir, "prompts", "custom", "review.md"))
	if err != nil || string(data) != activeContent {
		t.Errorf("setup deploy overlay = %q, %v", data, err)
	}
}

func TestNilCarrierLeavesDeploysUntouched(t *testing.T) {
	// The standard harness (no carrier) deploys archives without any
	// prompts/custom content, proving the hook is opt-in.
	h := newHarness(t)
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	call := h.fs.deployCalls[0]
	if _, err := os.Lstat(filepath.Join(call.workDir, "prompts", "custom")); !os.IsNotExist(err) {
		t.Errorf("prompts/custom exists without a carrier: %v", err)
	}
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

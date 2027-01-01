package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// extractFakeRelease extracts a fake archive with prompt files into a temp
// dir and returns the work dir.
func extractFakeRelease(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := newStateDir(t)
	archive := buildArchive(t, files)
	archivePath := filepath.Join(dir, "release.tar.gz")
	if err := os.WriteFile(archivePath, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(dir, "work")
	if err := release.ExtractVerified(archivePath, sha256Sum(archive), workDir); err != nil {
		t.Fatalf("extract: %v", err)
	}
	return workDir
}

func TestStageOverlaysWritesExactPathsOnly(t *testing.T) {
	workDir := extractFakeRelease(t, promptArchiveFiles(testGeneralDefault, testSecurityDefault, canonicalManifest))
	dir := newStateDir(t)
	store := state.NewStore(dir)
	st := state.NewState(time.Now())
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	ps := NewStore(store)

	// Record an active general overlay and a draft for both modes.
	activeContent := "# Custom general\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	if err := ps.WriteActive(ModeGeneral, []byte(activeContent)); err != nil {
		t.Fatal(err)
	}
	if err := ps.SetActiveRecord(st, ModeGeneral, &ActiveRecord{
		OverridePath:      OverridePaths[ModeGeneral],
		BaseVersion:       "0.1.0",
		BaseDefaultSHA256: strings.Repeat("a", 64),
		SHA256:            TemplateSHA256(activeContent),
		AppliedAt:         ps.nowRFC3339(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := ps.WriteNewDraft(ModeSecurity, []byte("# Security draft\n")); err != nil {
		t.Fatal(err)
	}

	// Stage with no plan: the recorded active general overlay is written at
	// its exact contract path; the security draft is NOT written (drafts are
	// never staged); no other file appears.
	if _, err := StageOverlays(st, ps, workDir, OverlayPlan{}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(workDir, "prompts", "custom", "review.md"))
	if err != nil || string(data) != activeContent {
		t.Errorf("general overlay = %q, %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(workDir, "prompts", "custom", "security.md")); !os.IsNotExist(err) {
		t.Errorf("security overlay unexpectedly written (drafts must never stage): %v", err)
	}
	// The defaults are untouched.
	def, err := os.ReadFile(filepath.Join(workDir, "prompts", "review.md"))
	if err != nil || string(def) != testGeneralDefault {
		t.Errorf("default modified: %q %v", def, err)
	}

	// Replace: the apply case writes the replacement content at the exact
	// path, normalized.
	replaced := "# New draft\r\nMode {{REVIEW_MODE}}.\r\n"
	if _, err := StageOverlays(st, ps, workDir, OverlayPlan{Replace: map[string]string{ModeGeneral: NormalizeTemplate(replaced)}}); err != nil {
		t.Fatalf("stage replace: %v", err)
	}
	data, err = os.ReadFile(filepath.Join(workDir, "prompts", "custom", "review.md"))
	if err != nil || string(data) != NormalizeTemplate(replaced) {
		t.Errorf("replaced overlay = %q, %v", data, err)
	}

	// Suppress: the reset case writes nothing for the suppressed mode.
	if _, err := StageOverlays(st, ps, workDir, OverlayPlan{Suppress: map[string]bool{ModeGeneral: true}}); err != nil {
		t.Fatalf("stage suppress: %v", err)
	}
	// Suppress does not delete an existing file (the fresh extraction never
	// has one); verify on a fresh extraction instead.
	freshDir := extractFakeRelease(t, promptArchiveFiles(testGeneralDefault, testSecurityDefault, canonicalManifest))
	if _, err := StageOverlays(st, ps, freshDir, OverlayPlan{Suppress: map[string]bool{ModeGeneral: true}}); err != nil {
		t.Fatalf("stage suppress fresh: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(freshDir, "prompts", "custom", "review.md")); !os.IsNotExist(err) {
		t.Errorf("suppressed overlay written on fresh extraction: %v", err)
	}
}

func TestStageOverlaysFailsClosed(t *testing.T) {
	dir := newStateDir(t)
	store := state.NewStore(dir)
	st := state.NewState(time.Now())
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	ps := NewStore(store)

	t.Run("recorded active overlay with missing store copy", func(t *testing.T) {
		workDir := extractFakeRelease(t, promptArchiveFiles(testGeneralDefault, testSecurityDefault, canonicalManifest))
		if err := ps.SetActiveRecord(st, ModeGeneral, &ActiveRecord{
			OverridePath:      OverridePaths[ModeGeneral],
			BaseVersion:       "0.1.0",
			BaseDefaultSHA256: strings.Repeat("a", 64),
			SHA256:            strings.Repeat("b", 64),
			AppliedAt:         ps.nowRFC3339(),
		}); err != nil {
			t.Fatal(err)
		}
		// No WriteActive: the copy is missing.
		if _, err := StageOverlays(st, ps, workDir, OverlayPlan{}); err == nil || !strings.Contains(err.Error(), "cannot be read") {
			t.Errorf("missing active copy not refused: %v", err)
		}
		// Nothing was written.
		if _, err := os.Lstat(filepath.Join(workDir, "prompts", "custom", "review.md")); !os.IsNotExist(err) {
			t.Errorf("overlay written despite failure: %v", err)
		}
	})

	t.Run("recorded active overlay invalid against the release manifest", func(t *testing.T) {
		// Fresh state: clear the previous record.
		st2 := state.NewState(time.Now())
		if err := store.Save(st2); err != nil {
			t.Fatal(err)
		}
		if err := ps.WriteActive(ModeGeneral, []byte("{{ UNKNOWN }}\n")); err != nil {
			t.Fatal(err)
		}
		if err := ps.SetActiveRecord(st2, ModeGeneral, &ActiveRecord{
			OverridePath:      OverridePaths[ModeGeneral],
			BaseVersion:       "0.1.0",
			BaseDefaultSHA256: strings.Repeat("a", 64),
			SHA256:            strings.Repeat("b", 64),
			AppliedAt:         ps.nowRFC3339(),
		}); err != nil {
			t.Fatal(err)
		}
		workDir := extractFakeRelease(t, promptArchiveFiles(testGeneralDefault, testSecurityDefault, canonicalManifest))
		if _, err := StageOverlays(st2, ps, workDir, OverlayPlan{}); err == nil || !strings.Contains(err.Error(), "no longer satisfies") {
			t.Errorf("invalid active overlay not refused: %v", err)
		}
	})

	t.Run("replaced content invalid against the manifest", func(t *testing.T) {
		st3 := state.NewState(time.Now())
		if err := store.Save(st3); err != nil {
			t.Fatal(err)
		}
		workDir := extractFakeRelease(t, promptArchiveFiles(testGeneralDefault, testSecurityDefault, canonicalManifest))
		if _, err := StageOverlays(st3, ps, workDir, OverlayPlan{Replace: map[string]string{ModeGeneral: "{{review_mode}}\n"}}); err == nil {
			t.Error("invalid replacement content staged")
		}
	})

	t.Run("release without a valid manifest", func(t *testing.T) {
		st4 := state.NewState(time.Now())
		if err := store.Save(st4); err != nil {
			t.Fatal(err)
		}
		workDir := extractFakeRelease(t, map[string]string{
			"mistral.json":          testAppManifest,
			"prompts/manifest.json": `{"schemaVersion": 2}`,
			"prompts/review.md":     testGeneralDefault,
		})
		if _, err := StageOverlays(st4, ps, workDir, OverlayPlan{}); err == nil {
			t.Error("invalid manifest accepted")
		}
	})
}

func TestCarrierCarryAndCommitted(t *testing.T) {
	dir := newStateDir(t)
	store := state.NewStore(dir)
	st := state.NewState(time.Now())
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	ps := NewStore(store)
	carrier := NewCarrier(ps)

	// No active overlays: no-op, even with a broken work dir.
	if err := carrier.Carry(st, filepath.Join(dir, "nonexistent"), "0.1.0"); err != nil {
		t.Errorf("carry with no overlays: %v", err)
	}
	if err := carrier.Committed(st, filepath.Join(dir, "nonexistent"), "0.1.0"); err != nil {
		t.Errorf("committed with no overlays: %v", err)
	}

	// Record an active general overlay.
	activeContent := "# Custom general\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	if err := ps.WriteActive(ModeGeneral, []byte(activeContent)); err != nil {
		t.Fatal(err)
	}
	if err := ps.SetActiveRecord(st, ModeGeneral, &ActiveRecord{
		OverridePath:      OverridePaths[ModeGeneral],
		BaseVersion:       "0.1.0",
		BaseDefaultSHA256: TemplateSHA256(testGeneralDefault),
		SHA256:            TemplateSHA256(activeContent),
		AppliedAt:         ps.nowRFC3339(),
	}); err != nil {
		t.Fatal(err)
	}
	// A draft exists too and must never be carried.
	if err := ps.WriteNewDraft(ModeGeneral, []byte("# Draft edit\n")); err != nil {
		t.Fatal(err)
	}
	if err := ps.SetDraftRecord(st, ModeGeneral, &DraftRecord{
		Path:              ps.DraftPath(ModeGeneral),
		BaseVersion:       "0.1.0",
		BaseDefaultSHA256: TemplateSHA256(testGeneralDefault),
		SHA256:            TemplateSHA256("# Draft edit\n"),
		UpdatedAt:         ps.nowRFC3339(),
	}); err != nil {
		t.Fatal(err)
	}

	// Carry into the NEW release extraction (v0.1.1 with a different
	// default): the active overlay is written, the draft is not.
	newDefault := "# General default v0.1.1\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	workDir := extractFakeRelease(t, promptArchiveFiles(newDefault, testSecurityDefault, canonicalManifest))
	if err := carrier.Carry(st, workDir, "0.1.1"); err != nil {
		t.Fatalf("carry: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(workDir, "prompts", "custom", "review.md"))
	if err != nil || string(data) != activeContent {
		t.Errorf("carried overlay = %q, %v", data, err)
	}
	if strings.Contains(string(data), "Draft edit") {
		t.Error("draft content was carried")
	}

	// Committed refreshes the active base metadata to the new release and
	// its default hash; the draft record keeps its original base.
	if err := carrier.Committed(st, workDir, "0.1.1"); err != nil {
		t.Fatalf("committed: %v", err)
	}
	records, err := ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	active := records[ModeGeneral].Active
	if active == nil || active.BaseVersion != "0.1.1" || active.BaseDefaultSHA256 != TemplateSHA256(newDefault) {
		t.Errorf("active base not refreshed: %+v", active)
	}
	if active.SHA256 != TemplateSHA256(activeContent) {
		t.Errorf("active content hash changed: %+v", active)
	}
	draft := records[ModeGeneral].Draft
	if draft == nil || draft.BaseVersion != "0.1.0" || draft.BaseDefaultSHA256 != TemplateSHA256(testGeneralDefault) {
		t.Errorf("draft base was modified by commit: %+v", draft)
	}
}

func TestCarrierCarryFailsBeforeDeployOnInvalidOverlay(t *testing.T) {
	dir := newStateDir(t)
	store := state.NewStore(dir)
	st := state.NewState(time.Now())
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	ps := NewStore(store)
	carrier := NewCarrier(ps)

	// An active overlay valid under a large maxChars...
	longContent := "# Custom\n" + strings.Repeat("x", 200) + "\n"
	if err := ps.WriteActive(ModeGeneral, []byte(longContent)); err != nil {
		t.Fatal(err)
	}
	if err := ps.SetActiveRecord(st, ModeGeneral, &ActiveRecord{
		OverridePath:      OverridePaths[ModeGeneral],
		BaseVersion:       "0.1.0",
		BaseDefaultSHA256: strings.Repeat("a", 64),
		SHA256:            TemplateSHA256(longContent),
		AppliedAt:         ps.nowRFC3339(),
	}); err != nil {
		t.Fatal(err)
	}

	// ...but the new release declares a smaller maxChars: revalidation fails.
	smallManifest := strings.Replace(canonicalManifest, "100000", "50", 1)
	workDir := extractFakeRelease(t, promptArchiveFiles(testGeneralDefault, testSecurityDefault, smallManifest))
	if err := carrier.Carry(st, workDir, "0.1.1"); err == nil || !strings.Contains(err.Error(), "revalidation") {
		t.Fatalf("carry should fail revalidation against the new release: %v", err)
	}
	// Nothing was written into the extraction.
	if _, err := os.Lstat(filepath.Join(workDir, "prompts", "custom", "review.md")); !os.IsNotExist(err) {
		t.Errorf("overlay written despite failed revalidation: %v", err)
	}
	// The recorded active set is untouched.
	records, err := ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	if records[ModeGeneral].Active == nil || records[ModeGeneral].Active.BaseVersion != "0.1.0" {
		t.Errorf("active record modified by failed carry: %+v", records[ModeGeneral].Active)
	}
}

// Review follow-up A: with no active overlay recorded, Carry must remove
// stale overlay files left in a reused work directory (a failed apply may
// have left an unconfirmed draft there) WITHOUT requiring the release's
// prompt manifest — older releases may not carry prompts/manifest.json at
// all, and the no-active branch must not newly depend on one.
func TestCarrierCarryNoActiveCleansStaleOverlaysWithoutManifest(t *testing.T) {
	dir := newStateDir(t)
	store := state.NewStore(dir)
	st := state.NewState(time.Now())
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	carrier := NewCarrier(NewStore(store))

	// Work dir of an OLDER release: mistral.json only, NO prompts/manifest.json.
	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "mistral.json"), []byte(`{"schemaVersion":4}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Stale unconfirmed overlay files at both exact contract paths.
	for _, mode := range Modes {
		path := filepath.Join(workDir, OverridePaths[mode])
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("# Unconfirmed draft\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := carrier.Carry(st, workDir, "0.1.0"); err != nil {
		t.Fatalf("carry with no active overlays must not require a prompt manifest: %v", err)
	}
	for _, mode := range Modes {
		if _, err := os.Lstat(filepath.Join(workDir, OverridePaths[mode])); !os.IsNotExist(err) {
			t.Errorf("stale overlay %s not removed by carry: %v", OverridePaths[mode], err)
		}
	}

	// A work dir without any prompts directory at all is also fine.
	emptyDir := filepath.Join(dir, "empty-work")
	if err := os.MkdirAll(emptyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := carrier.Carry(st, emptyDir, "0.1.0"); err != nil {
		t.Errorf("carry into a manifest-less, overlay-less work dir: %v", err)
	}
}

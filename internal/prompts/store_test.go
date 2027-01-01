package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/state"
)

func TestStoreDraftLifecycleAndModeIndependence(t *testing.T) {
	dir := newStateDir(t)
	store := state.NewStore(dir)
	st := state.NewState(time.Now())
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	ps := NewStore(store)
	ps.SetNow(func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) })

	// Draft paths follow the contract: <home>/prompts/<mode>.md.
	if got := ps.DraftPath(ModeGeneral); got != filepath.Join(dir, "prompts", "general.md") {
		t.Errorf("general draft path = %q", got)
	}
	if got := ps.DraftPath(ModeSecurity); got != filepath.Join(dir, "prompts", "security.md") {
		t.Errorf("security draft path = %q", got)
	}

	// init writes the draft and refuses to overwrite it.
	if err := ps.WriteNewDraft(ModeGeneral, []byte(testGeneralDefault)); err != nil {
		t.Fatalf("write draft: %v", err)
	}
	if err := ps.WriteNewDraft(ModeGeneral, []byte("other")); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("overwrite not refused: %v", err)
	}
	// The refused overwrite did not change the content.
	data, err := ps.ReadDraft(ModeGeneral)
	if err != nil || string(data) != testGeneralDefault {
		t.Errorf("draft content changed after refused overwrite: %q %v", data, err)
	}
	// Modes are independent.
	if ps.DraftExists(ModeSecurity) {
		t.Error("security draft exists before init")
	}
	if err := ps.WriteNewDraft(ModeSecurity, []byte(testSecurityDefault)); err != nil {
		t.Fatalf("write security draft: %v", err)
	}

	// Metadata round-trips through Config["promptOverrides"].
	rec := &DraftRecord{
		Path:              ps.DraftPath(ModeGeneral),
		BaseVersion:       "0.1.0",
		BaseDefaultSHA256: strings.Repeat("a", 64),
		SHA256:            strings.Repeat("b", 64),
		UpdatedAt:         ps.nowRFC3339(),
	}
	if err := ps.SetDraftRecord(st, ModeGeneral, rec); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	records, err := ps.Records(loaded)
	if err != nil {
		t.Fatal(err)
	}
	got := records[ModeGeneral].Draft
	if got == nil || got.BaseVersion != "0.1.0" || got.BaseDefaultSHA256 != strings.Repeat("a", 64) || got.SHA256 != strings.Repeat("b", 64) {
		t.Errorf("draft record round-trip mismatch: %+v", got)
	}
	if records[ModeSecurity].Draft != nil {
		t.Error("security draft record leaked into general record")
	}
	// The raw Config key is present under the documented name.
	if _, ok := loaded.Config[ConfigKeyPromptOverrides]; !ok {
		t.Error("Config[promptOverrides] missing after save")
	}

	// Active copies: write, read, remove; clearing the record preserves the
	// draft record and the other mode.
	if err := ps.WriteActive(ModeGeneral, []byte("# Active\n")); err != nil {
		t.Fatalf("write active: %v", err)
	}
	if err := ps.SetActiveRecord(st, ModeGeneral, &ActiveRecord{
		OverridePath:      OverridePaths[ModeGeneral],
		BaseVersion:       "0.1.0",
		BaseDefaultSHA256: strings.Repeat("a", 64),
		SHA256:            strings.Repeat("c", 64),
		AppliedAt:         ps.nowRFC3339(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := ps.SetActiveRecord(st, ModeSecurity, &ActiveRecord{
		OverridePath:      OverridePaths[ModeSecurity],
		BaseVersion:       "0.1.0",
		BaseDefaultSHA256: strings.Repeat("d", 64),
		SHA256:            strings.Repeat("e", 64),
		AppliedAt:         ps.nowRFC3339(),
	}); err != nil {
		t.Fatal(err)
	}
	activeData, err := ps.ReadActive(ModeGeneral)
	if err != nil || string(activeData) != "# Active\n" {
		t.Errorf("active copy read: %q %v", activeData, err)
	}
	if err := ps.ClearActiveRecord(st, ModeGeneral); err != nil {
		t.Fatal(err)
	}
	records, err = ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	if records[ModeGeneral].Active != nil {
		t.Error("general active record not cleared")
	}
	if records[ModeGeneral].Draft == nil {
		t.Error("general draft record lost when clearing active")
	}
	if records[ModeSecurity].Active == nil {
		t.Error("security active record lost when clearing general")
	}
	if err := ps.RemoveActive(ModeGeneral); err != nil {
		t.Fatal(err)
	}
	if ps.ActiveCopyExists(ModeGeneral) {
		t.Error("active copy still exists after remove")
	}
	// Removing a missing copy is not an error.
	if err := ps.RemoveActive(ModeGeneral); err != nil {
		t.Errorf("remove missing active copy: %v", err)
	}
}

func TestStoreRefusesSymlinks(t *testing.T) {
	dir := newStateDir(t)
	store := state.NewStore(dir)
	st := state.NewState(time.Now())
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	ps := NewStore(store)

	// A symlinked draft is refused on read.
	target := filepath.Join(dir, "target.md")
	if err := os.WriteFile(target, []byte("# T\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "prompts"), 0o700); err != nil {
		t.Fatal(err)
	}
	linkPath := ps.DraftPath(ModeGeneral)
	if err := os.Symlink(target, linkPath); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if _, err := ps.ReadDraft(ModeGeneral); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("symlinked draft not refused: %v", err)
	}
	// WriteNewDraft refuses to overwrite the existing (symlink) path.
	if err := ps.WriteNewDraft(ModeGeneral, []byte("x")); err == nil {
		t.Error("WriteNewDraft overwrote an existing symlink path")
	}
}

func TestStoreIgnoresOrphanFilesWithoutMetadata(t *testing.T) {
	// Fail-closed: files under the prompt store without a Config record are
	// invisible to Records, so a wiped state never resurrects overlays.
	dir := newStateDir(t)
	store := state.NewStore(dir)
	st := state.NewState(time.Now())
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	ps := NewStore(store)
	if err := ps.WriteNewDraft(ModeGeneral, []byte("# Orphan\n")); err != nil {
		t.Fatal(err)
	}
	if err := ps.WriteActive(ModeGeneral, []byte("# Orphan active\n")); err != nil {
		t.Fatal(err)
	}
	records, err := ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 0 {
		t.Errorf("orphan files produced metadata records: %+v", records)
	}
}

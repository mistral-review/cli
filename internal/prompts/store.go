package prompts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/mistral-review/cli/internal/state"
)

// ConfigKeyPromptOverrides is the state.json Config key holding the prompt
// override metadata (Config["promptOverrides"]). It is the authoritative
// record of every draft and active override: base upstream version, base
// default SHA256 and content SHA256 per mode. Files under the prompt store
// without a matching metadata record are ignored (fail-closed), so a wiped
// or fresh state never resurrects orphaned overlays.
const ConfigKeyPromptOverrides = "promptOverrides"

// draftsDir is the prompt store subdirectory holding the user-editable
// drafts (<home>/prompts/<mode>.md).
const draftsDir = "prompts"

// activeDir is the prompt store subdirectory holding the last confirmed
// active overlay copies (<home>/prompts/active/<mode>.md). These copies are
// what updates carry forward; the release work directory is replaced on every
// fetch and is never the source of truth.
const activeDir = "active"

// DraftRecord is the recorded metadata of one mode's draft.
type DraftRecord struct {
	Path              string `json:"path"`
	BaseVersion       string `json:"baseVersion"`
	BaseDefaultSHA256 string `json:"baseDefaultSha256"`
	SHA256            string `json:"sha256"`
	UpdatedAt         string `json:"updatedAt"`
}

// ActiveRecord is the recorded metadata of one mode's deployed override.
type ActiveRecord struct {
	OverridePath      string `json:"overridePath"`
	BaseVersion       string `json:"baseVersion"`
	BaseDefaultSHA256 string `json:"baseDefaultSha256"`
	SHA256            string `json:"sha256"`
	AppliedAt         string `json:"appliedAt"`
}

// ModeRecords groups the draft and active records of one mode.
type ModeRecords struct {
	Draft  *DraftRecord  `json:"draft,omitempty"`
	Active *ActiveRecord `json:"active,omitempty"`
}

// Store is the prompt store: draft files, last-confirmed active overlay
// copies, and the Config["promptOverrides"] metadata inside state.json.
type Store struct {
	state *state.Store
	now   func() time.Time
}

// NewStore returns a prompt Store rooted at the given state store.
func NewStore(st *state.Store) *Store {
	return &Store{state: st, now: time.Now}
}

// SetNow overrides the clock (used by tests).
func (s *Store) SetNow(now func() time.Time) { s.now = now }

// Dir returns the state directory the store is rooted at.
func (s *Store) Dir() string { return s.state.Dir() }

// DraftPath returns the draft file path of a mode
// (<home>/prompts/<mode>.md).
func (s *Store) DraftPath(mode string) string {
	return filepath.Join(s.state.Dir(), draftsDir, mode+".md")
}

// ActivePath returns the last-confirmed active overlay copy path of a mode
// (<home>/prompts/active/<mode>.md).
func (s *Store) ActivePath(mode string) string {
	return filepath.Join(s.state.Dir(), draftsDir, activeDir, mode+".md")
}

// Records reads the Config["promptOverrides"] metadata from st. It is
// strict (review finding 4): unreadable or malformed metadata is an error,
// never silently treated as empty — a dropped record would make an update
// deploy without a confirmed override or a read command report altered
// content. Unknown mode keys and record fields that contradict the contract
// are refused with an actionable repair message.
func (s *Store) Records(st *state.State) (map[string]ModeRecords, error) {
	out := map[string]ModeRecords{}
	raw, ok := st.Config[ConfigKeyPromptOverrides]
	if !ok || raw == nil {
		return out, nil
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("prompts: cannot read the prompt override metadata in state.json Config[%q]: %w — repair the metadata before running prompts commands or an update", ConfigKeyPromptOverrides, err)
	}
	var decoded map[string]ModeRecords
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil, fmt.Errorf("prompts: the prompt override metadata in state.json Config[%q] is malformed: %w — repair it before running prompts commands or an update; nothing was deployed or dropped silently", ConfigKeyPromptOverrides, err)
	}
	for mode, rec := range decoded {
		if !ValidMode(mode) {
			return nil, fmt.Errorf("prompts: the prompt override metadata records an unknown mode %q — repair state.json Config[%q] before running prompts commands or an update", mode, ConfigKeyPromptOverrides)
		}
		if err := validateModeRecords(mode, rec); err != nil {
			return nil, err
		}
		out[mode] = rec
	}
	return out, nil
}

// validateModeRecords refuses record fields that contradict the contract.
func validateModeRecords(mode string, rec ModeRecords) error {
	if rec.Active != nil {
		a := rec.Active
		if a.OverridePath != OverridePaths[mode] {
			return fmt.Errorf("prompts: the active %s override metadata records the path %q instead of the contract path %q — repair state.json before running prompts commands or an update", mode, a.OverridePath, OverridePaths[mode])
		}
		if a.BaseVersion == "" || !isSHA256Hex(a.BaseDefaultSHA256) || !isSHA256Hex(a.SHA256) {
			return fmt.Errorf("prompts: the active %s override metadata is incomplete (baseVersion, baseDefaultSha256 and sha256 are required) — repair state.json before running prompts commands or an update", mode)
		}
	}
	if rec.Draft != nil {
		d := rec.Draft
		if d.Path == "" || d.BaseVersion == "" || !isSHA256Hex(d.BaseDefaultSHA256) || !isSHA256Hex(d.SHA256) {
			return fmt.Errorf("prompts: the %s draft metadata is incomplete (path, baseVersion, baseDefaultSha256 and sha256 are required) — repair state.json before running prompts commands or an update", mode)
		}
	}
	return nil
}

// isSHA256Hex reports whether s is a 64-character hexadecimal SHA256.
func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		switch {
		case '0' <= c && c <= '9':
		case 'a' <= c && c <= 'f':
		case 'A' <= c && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// VerifyActiveHash checks that the stored active overlay copy of mode still
// matches the SHA256 recorded in its metadata (review finding 4). The hash is
// computed over the normalized content exactly like the hash recorded at
// apply time. A mismatch means the copy was altered after the last confirmed
// apply: every consumer must refuse instead of deploying or reporting it.
func VerifyActiveHash(mode string, rec *ActiveRecord, raw []byte) error {
	got := TemplateSHA256(NormalizeTemplate(string(raw)))
	if got != rec.SHA256 {
		return fmt.Errorf("prompts: the stored active %s overlay no longer matches its recorded sha256 %s… (content hash %s…) — the copy was altered after the last confirmed apply; restore it from the draft and re-apply, or repair state.json, before running prompts commands or an update", mode, shortHash(rec.SHA256), shortHash(got))
	}
	return nil
}

// writeRecords persists the records map into st.Config (in memory; the
// caller saves the state).
func (s *Store) writeRecords(st *state.State, records map[string]ModeRecords) error {
	if st.Config == nil {
		st.Config = map[string]any{}
	}
	if len(records) == 0 {
		delete(st.Config, ConfigKeyPromptOverrides)
		return nil
	}
	data, err := json.Marshal(records)
	if err != nil {
		return fmt.Errorf("prompts: marshal metadata: %w", err)
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("prompts: encode metadata: %w", err)
	}
	st.Config[ConfigKeyPromptOverrides] = raw
	return nil
}

// SetDraftRecord records the draft metadata of mode in st.Config.
func (s *Store) SetDraftRecord(st *state.State, mode string, rec *DraftRecord) error {
	records, err := s.Records(st)
	if err != nil {
		return err
	}
	entry := records[mode]
	entry.Draft = rec
	records[mode] = entry
	return s.writeRecords(st, records)
}

// SetActiveRecord records the active override metadata of mode in st.Config.
func (s *Store) SetActiveRecord(st *state.State, mode string, rec *ActiveRecord) error {
	records, err := s.Records(st)
	if err != nil {
		return err
	}
	entry := records[mode]
	entry.Active = rec
	records[mode] = entry
	return s.writeRecords(st, records)
}

// ClearActiveRecord removes the active override metadata of mode from
// st.Config, preserving the draft record and the other mode.
func (s *Store) ClearActiveRecord(st *state.State, mode string) error {
	records, err := s.Records(st)
	if err != nil {
		return err
	}
	entry := records[mode]
	entry.Active = nil
	if entry.Draft == nil {
		delete(records, mode)
	} else {
		records[mode] = entry
	}
	return s.writeRecords(st, records)
}

// DraftExists reports whether a draft file is present for mode.
func (s *Store) DraftExists(mode string) bool {
	_, err := os.Lstat(s.DraftPath(mode))
	return err == nil
}

// ReadDraft reads the draft file of mode as a regular, non-symlink file.
func (s *Store) ReadDraft(mode string) ([]byte, error) {
	return ReadRegularFile(s.DraftPath(mode), s.DraftPath(mode))
}

// ReadActive reads the last-confirmed active overlay copy of mode as a
// regular, non-symlink file.
func (s *Store) ReadActive(mode string) ([]byte, error) {
	return ReadRegularFile(s.ActivePath(mode), s.ActivePath(mode))
}

// ActiveCopyExists reports whether an active overlay copy is present.
func (s *Store) ActiveCopyExists(mode string) bool {
	_, err := os.Lstat(s.ActivePath(mode))
	return err == nil
}

// prepareStoreDir verifies the state directory is usable for prompt file
// writes (user-only, not a symlink) and creates the prompts subdirectory.
// A pre-existing directory is only ever verified, never re-permissioned.
func (s *Store) prepareStoreDir() error {
	dir := s.state.Dir()
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("prompts: cannot inspect state directory %s: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("prompts: refusing state directory %q: it is a symlink", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("prompts: refusing state directory %q: not a directory", dir)
	}
	if err := state.CheckDirPermissions(dir); err != nil {
		return fmt.Errorf("prompts: refusing state directory %q: %w", dir, err)
	}
	promptsDir := filepath.Join(dir, draftsDir)
	if pinfo, perr := os.Lstat(promptsDir); perr == nil {
		if pinfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("prompts: refusing prompts directory %q: it is a symlink", promptsDir)
		}
		if !pinfo.IsDir() {
			return fmt.Errorf("prompts: refusing prompts path %q: not a directory", promptsDir)
		}
	} else if os.IsNotExist(perr) {
		if err := os.MkdirAll(promptsDir, 0o700); err != nil {
			return fmt.Errorf("prompts: create %s: %w", promptsDir, err)
		}
	} else {
		return fmt.Errorf("prompts: cannot inspect %s: %w", promptsDir, perr)
	}
	return nil
}

// WriteNewDraft creates the draft file of mode with content, refusing to
// overwrite any existing path (init contract). The file is created 0600
// inside the user-only store.
func (s *Store) WriteNewDraft(mode string, content []byte) error {
	if err := s.prepareStoreDir(); err != nil {
		return err
	}
	path := s.DraftPath(mode)
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("prompts: a draft already exists at %s; refusing to overwrite it (edit it directly or remove it first)", path)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("prompts: cannot inspect %s: %w", path, err)
	}
	//nolint:gosec // G304: path is the store directory joined with the constant drafts subdirectory and mode file name, and O_EXCL refuses any existing path
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("prompts: create draft %s: %w", path, err)
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return fmt.Errorf("prompts: write draft %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("prompts: close draft %s: %w", path, err)
	}
	return nil
}

// WriteActive stores content as the last-confirmed active overlay copy of
// mode, atomically (temp file + rename). An existing symlink at the target
// is refused, never followed.
func (s *Store) WriteActive(mode string, content []byte) error {
	if err := s.prepareStoreDir(); err != nil {
		return err
	}
	activeDirPath := filepath.Join(s.state.Dir(), draftsDir, activeDir)
	if info, err := os.Lstat(activeDirPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("prompts: refusing active directory %q: it is a symlink", activeDirPath)
		}
		if !info.IsDir() {
			return fmt.Errorf("prompts: refusing active path %q: not a directory", activeDirPath)
		}
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(activeDirPath, 0o700); err != nil {
			return fmt.Errorf("prompts: create %s: %w", activeDirPath, err)
		}
	} else {
		return fmt.Errorf("prompts: cannot inspect %s: %w", activeDirPath, err)
	}
	path := s.ActivePath(mode)
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("prompts: refusing active copy %q: it is a symlink", path)
	}
	tmp, err := os.CreateTemp(activeDirPath, ".tmp-active-*")
	if err != nil {
		return fmt.Errorf("prompts: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("prompts: write temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("prompts: close temp file: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("prompts: secure temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("prompts: rename into %s: %w", path, err)
	}
	return nil
}

// RemoveActive removes the last-confirmed active overlay copy of mode. A
// missing file is not an error.
func (s *Store) RemoveActive(mode string) error {
	path := s.ActivePath(mode)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("prompts: remove active copy %s: %w", path, err)
	}
	return nil
}

// nowRFC3339 returns the current time formatted for metadata records.
func (s *Store) nowRFC3339() string {
	return s.now().UTC().Format(time.RFC3339)
}

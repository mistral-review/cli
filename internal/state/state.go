// Package state persists the local provisioning state of the mistral-review
// installer. Two files live under the store directory:
//
//   - state.json: non-sensitive progress, answers and resource identifiers.
//   - credentials.json: GitHub App credentials (PEM, secrets). Never logged,
//     never written into the release directory, never committed.
//
// Both are written atomically with 0600 permissions inside a 0700 directory.
// On Windows, the equivalent guarantee is a user-only ACL on each file and
// on the store directory.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mistral-review/cli/internal/securefs"
)

const (
	// FormatVersion is the on-disk format version of state.json.
	FormatVersion = 1

	// StateFile is the name of the non-sensitive state file.
	StateFile = "state.json"
	// CredentialsFile is the name of the legacy sensitive credentials file.
	CredentialsFile = "credentials.json"
	// VaultFile is the name of the file-backed vault store (explicit
	// restricted-file fallback backend). Distinct from the legacy
	// CredentialsFile so migration can safely read the legacy file, write
	// the vault file, verify, and only then remove the legacy file.
	VaultFile = "vault-credentials.json"
)

// Step status values.
const (
	StatusPending       = "pending"
	StatusInProgress    = "in_progress"
	StatusDone          = "done"
	StatusFailed        = "failed"
	StatusWaitingManual = "waiting_manual"
	StatusSkipped       = "skipped"
)

// StepRecord describes the progress of a single provisioning step.
type StepRecord struct {
	Status   string `json:"status"`
	Detail   string `json:"detail,omitempty"` // non-sensitive, redacted by the caller
	Attempts int    `json:"attempts"`
	// RemoteCalled records that this attempt reached (or was about to reach)
	// a remote side effect. It is persisted BEFORE the call so that a crash
	// or an interruption afterwards is treated as ambiguous on resume: the
	// remote resource may exist even though the installer never recorded it.
	RemoteCalled bool      `json:"remoteCalled,omitempty"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// Resources holds the identifiers of every remote resource the installer
// created or reused. Identifiers are not secrets, but they are kept out of
// Git: this file lives only in the local store directory.
type Resources struct {
	ReleaseVersion string `json:"releaseVersion,omitempty"`
	ReleaseSHA256  string `json:"releaseSha256,omitempty"`
	ArchivePath    string `json:"archivePath,omitempty"`
	WorkDir        string `json:"workDir,omitempty"`
	// PendingReleaseVersion records the target of an interrupted update. It
	// is deliberately separate from ReleaseVersion, which remains the last
	// successfully deployed version until the deploy step commits a staged
	// release. A resume must reuse this target rather than discover or pin a
	// different version on top of an unresolved attempt.
	PendingReleaseVersion string `json:"pendingReleaseVersion,omitempty"`

	GitHubAppID          int64  `json:"githubAppId,omitempty"`
	GitHubAppSlug        string `json:"githubAppSlug,omitempty"`
	GitHubAppPreexisting bool   `json:"githubAppPreexisting,omitempty"`
	BotLogin             string `json:"botLogin,omitempty"`
	TriggerKeyword       string `json:"triggerKeyword,omitempty"`
	InstallationID       int64  `json:"installationId,omitempty"`

	DeploymentName        string `json:"deploymentName,omitempty"`
	DeploymentPreexisting bool   `json:"deploymentPreexisting,omitempty"`
	// DeploymentID is the stable deployment identifier read back from the
	// deployments API after a successful deploy (issue #13). It is the
	// authoritative handle for reconciliation: names can be renamed, IDs
	// cannot. Empty when the API could not be read (legacy or degraded
	// installs) — never guessed.
	DeploymentID string `json:"deploymentId,omitempty"`
	// DeploymentWorkspaceID is the stable workspace identifier the worker
	// deployment actually lives in, taken from the deploy tool's mistral.json
	// deployment block or the deployments API. Empty when unverified.
	DeploymentWorkspaceID string `json:"deploymentWorkspaceId,omitempty"`
	// DeploymentBlock is the complete, real `deployment` block read back from
	// the deployed mistral.json after a successful deploy. It is persisted
	// here — outside the release work directory, which a future update
	// replaces — and reinjected exclusively into a clean extraction on
	// update. It carries target identifiers only, never credential values.
	DeploymentBlock json.RawMessage `json:"deploymentBlock,omitempty"`

	WebhookID          string `json:"webhookId,omitempty"`
	WebhookURL         string `json:"webhookUrl,omitempty"`
	WebhookPreexisting bool   `json:"webhookPreexisting,omitempty"`

	TriggerID          string `json:"triggerId,omitempty"`
	TriggerPreexisting bool   `json:"triggerPreexisting,omitempty"`

	FirstReviewTested bool   `json:"firstReviewTested,omitempty"`
	FirstReviewDetail string `json:"firstReviewDetail,omitempty"`
}

// State is the root of state.json. It must never contain credential values.
type State struct {
	FormatVersion int                    `json:"formatVersion"`
	CreatedAt     time.Time              `json:"createdAt"`
	UpdatedAt     time.Time              `json:"updatedAt"`
	Steps         map[string]*StepRecord `json:"steps"`
	// Config holds the non-sensitive setup answers (owner, triggers, model,
	// budgets, Mistral target names). Credential values never appear here.
	Config    map[string]any `json:"config,omitempty"`
	Resources Resources      `json:"resources"`

	// OrganizationID and WorkspaceID are the CONFIRMED stable identifiers of
	// the billed Mistral target (issues #11/#13). They are recorded only when
	// verified against a live source (the CLI context JSON, the deployments
	// API workspace_id, or the deploy tool's mistral.json deployment block);
	// display names alone never populate them. WorkspaceID is the workspace
	// the provisioning API key is confirmed to act in AND the worker is
	// confirmed to run in — the automatic secrets provisioning (issue #12)
	// reads it to address PUT /v1/secrets/workspaces/{workspace_id}/{name}.
	// Empty on legacy name-only state: consumers must treat it as unverified
	// and fall back safely, never guess it.
	OrganizationID string `json:"organizationId,omitempty"`
	WorkspaceID    string `json:"workspaceId,omitempty"`
}

// Credentials holds the GitHub App credentials returned by the manifest code
// conversion. The Mistral API key is deliberately NOT stored here: it is read
// from the MISTRAL_API_KEY environment variable at call time.
type Credentials struct {
	GitHubAppID   int64  `json:"githubAppId"`
	GitHubAppSlug string `json:"githubAppSlug"`
	ClientID      string `json:"clientId"`
	ClientSecret  string `json:"clientSecret"`
	WebhookSecret string `json:"webhookSecret"`
	PEM           string `json:"pem"`
}

// SecretValues returns every credential value, for redaction purposes.
func (c *Credentials) SecretValues() []string {
	if c == nil {
		return nil
	}
	return []string{c.ClientSecret, c.WebhookSecret, c.PEM}
}

// Store reads and writes the local state directory. The mutex keeps readers
// and writers using the same Store from contending for Windows file handles
// during atomic replacement; the temp-file rename still protects other readers
// from observing partial contents.
type Store struct {
	mu  sync.RWMutex
	dir string
	now func() time.Time
}

// NewStore returns a Store rooted at dir.
func NewStore(dir string) *Store {
	return &Store{dir: dir, now: time.Now}
}

// DefaultDir returns $MISTRAL_REVIEW_HOME when set, otherwise ~/.mistral-review.
func DefaultDir() (string, error) {
	if dir := os.Getenv("MISTRAL_REVIEW_HOME"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("state: cannot resolve home directory: %w", err)
	}
	return filepath.Join(home, ".mistral-review"), nil
}

// Dir returns the store directory.
func (s *Store) Dir() string { return s.dir }

// SetNow overrides the clock (used by tests).
func (s *Store) SetNow(now func() time.Time) { s.now = now }

// Exists reports whether a state file is present.
func (s *Store) Exists() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, err := os.Stat(filepath.Join(s.dir, StateFile))
	return err == nil
}

// HasCredentials reports whether a credentials file is present.
func (s *Store) HasCredentials() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, err := os.Stat(filepath.Join(s.dir, CredentialsFile))
	return err == nil
}

// NewState returns a fresh, empty State.
func NewState(now time.Time) *State {
	return &State{
		FormatVersion: FormatVersion,
		CreatedAt:     now,
		UpdatedAt:     now,
		Steps:         map[string]*StepRecord{},
		Config:        map[string]any{},
	}
}

// Load reads state.json. It returns os.ErrNotExist (wrapped) when absent.
func (s *Store) Load() (*State, error) {
	path := filepath.Join(s.dir, StateFile)
	s.mu.RLock()
	// securefs.ReadFile opens with delete sharing on Windows and
	// securefs.AtomicRename replaces via POSIX semantics, so a concurrent
	// rename over state.json does not fail while a reader holds it open.
	data, err := securefs.ReadFile(path)
	s.mu.RUnlock()
	if err != nil {
		return nil, fmt.Errorf("state: read %s: %w", path, err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("state: parse %s: %w", path, err)
	}
	if st.FormatVersion != FormatVersion {
		return nil, fmt.Errorf("state: unsupported format version %d (expected %d)", st.FormatVersion, FormatVersion)
	}
	if st.Steps == nil {
		st.Steps = map[string]*StepRecord{}
	}
	if st.Config == nil {
		st.Config = map[string]any{}
	}
	return &st, nil
}

// LoadOrNew returns the persisted state, or a fresh one when none exists.
func (s *Store) LoadOrNew() (*State, error) {
	st, err := s.Load()
	if err == nil {
		return st, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return NewState(s.now()), nil
	}
	return nil, err
}

// Save writes state.json atomically with user-only permissions.
func (s *Store) Save(st *State) error {
	st.UpdatedAt = s.now()
	return s.writeJSON(StateFile, st)
}

// LoadCredentials reads credentials.json. It returns os.ErrNotExist (wrapped)
// when absent.
func (s *Store) LoadCredentials() (*Credentials, error) {
	path := filepath.Join(s.dir, CredentialsFile)
	s.mu.RLock()
	// securefs.ReadFile opens with delete sharing on Windows and
	// securefs.AtomicRename replaces via POSIX semantics, so a concurrent
	// rename over credentials.json does not fail while a reader holds it open.
	data, err := securefs.ReadFile(path)
	s.mu.RUnlock()
	if err != nil {
		return nil, fmt.Errorf("state: read %s: %w", path, err)
	}
	var c Credentials
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("state: parse %s: %w", path, err)
	}
	return &c, nil
}

// SaveCredentials writes credentials.json atomically with user-only permissions.
func (s *Store) SaveCredentials(c *Credentials) error {
	return s.writeJSON(CredentialsFile, c)
}

// Step returns the record for id, creating a pending one when absent.
func (s *Store) Step(st *State, id string) *StepRecord {
	rec, ok := st.Steps[id]
	if !ok {
		rec = &StepRecord{Status: StatusPending, UpdatedAt: s.now()}
		st.Steps[id] = rec
	}
	return rec
}

// MarkStep updates a step record and persists the state. Marking a step
// in_progress starts a new attempt: the remote-call marker of the previous
// attempt is cleared (the engine captures it beforehand for its duplicate
// guards).
func (s *Store) MarkStep(st *State, id, status, detail string) error {
	rec := s.Step(st, id)
	rec.Status = status
	rec.Detail = detail
	rec.UpdatedAt = s.now()
	if status == StatusInProgress {
		rec.Attempts++
		rec.RemoteCalled = false
	}
	return s.Save(st)
}

// archiveGlob matches the downloaded worker archives inside
// releases/archives (mirrors release.AssetPrefix + "_<version>.tar.gz";
// kept local so the state package stays dependency-free).
const archiveGlob = "mistral-review-workflow_*.tar.gz"

// versionDirPattern matches the extraction directory names under
// releases/work (mirrors the release version forms: a stable X.Y.Z or an
// exact prerelease X.Y.Z-suffix such as 0.3.0-rc.1).
var versionDirPattern = regexp.MustCompile(`^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

// Wipe removes only the files that belong to the installation and preserves
// every third-party file, including behind symlinks: a symlinked entry is
// removed as a link, never through its target. Dangerous store directories
// (filesystem root, the user's home directory, an empty path) are refused.
//
// Removed when present: state.json, credentials.json (legacy), vault-credentials.json
// (file vault backend), .tmp-* temp files,
// releases/archives/mistral-review-workflow_*.tar.gz and the version-shaped
// releases/work/<X.Y.Z> extraction directories. The directories themselves
// are removed only when they end up empty (os.Remove, never RemoveAll on the
// store root), so a store directory holding third-party files survives.
func (s *Store) Wipe() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := refuseDangerousDir(s.dir, "wipe"); err != nil {
		return err
	}
	if _, err := os.Lstat(s.dir); err != nil {
		if os.IsNotExist(err) {
			return nil // nothing to wipe
		}
		return fmt.Errorf("state: wipe %s: %w", s.dir, err)
	}
	var errs []string
	removeFile := func(path string) {
		// os.Remove deletes a symlink itself, never its target.
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Sprintf("%s: %v", path, err))
		}
	}
	removeFile(filepath.Join(s.dir, StateFile))
	removeFile(filepath.Join(s.dir, CredentialsFile))
	removeFile(filepath.Join(s.dir, VaultFile))
	if matches, err := filepath.Glob(filepath.Join(s.dir, ".tmp-*")); err == nil {
		for _, m := range matches {
			removeFile(m)
		}
	}
	archivesDir := filepath.Join(s.dir, "releases", "archives")
	if matches, err := filepath.Glob(filepath.Join(archivesDir, archiveGlob)); err == nil {
		for _, m := range matches {
			removeFile(m)
		}
	}
	workRoot := filepath.Join(s.dir, "releases", "work")
	if entries, err := os.ReadDir(workRoot); err == nil {
		for _, e := range entries {
			if !versionDirPattern.MatchString(e.Name()) {
				continue // third-party entry: preserved
			}
			path := filepath.Join(workRoot, e.Name())
			// Lstat: a symlinked work dir is removed as a link, never followed.
			if info, lerr := os.Lstat(path); lerr == nil && info.IsDir() {
				if rerr := os.RemoveAll(path); rerr != nil {
					errs = append(errs, fmt.Sprintf("%s: %v", path, rerr))
				}
			} else {
				removeFile(path)
			}
		}
	}
	// Remove the directories only when empty; a non-empty directory holds
	// third-party content and is preserved. os.Remove fails on non-empty
	// directories, which is exactly the desired behavior.
	for _, dir := range []string{archivesDir, workRoot, filepath.Join(s.dir, "releases"), s.dir} {
		_ = os.Remove(dir)
	}
	if len(errs) > 0 {
		return fmt.Errorf("state: wipe %s: %s", s.dir, strings.Join(errs, "; "))
	}
	return nil
}

// refuseDangerousDir refuses store directories whose use would be catastrophic
// or ambiguous: the empty path, the filesystem root and the user's home
// directory (also after resolving symlinks). op names the calling operation in
// the error messages ("wipe", "write").
func refuseDangerousDir(dir, op string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("state: %s: refusing an empty store directory path", op)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("state: %s: resolve store directory %q: %w", op, dir, err)
	}
	candidates := []string{abs}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		candidates = append(candidates, resolved)
	}
	home, _ := os.UserHomeDir()
	homeAbs := ""
	if home != "" {
		homeAbs, _ = filepath.Abs(home)
	}
	for _, c := range candidates {
		vol := filepath.VolumeName(c)
		if c == string(filepath.Separator) || c == vol+string(filepath.Separator) {
			return fmt.Errorf("state: %s: refusing the filesystem root %q as store directory", op, c)
		}
		if homeAbs != "" && c == homeAbs {
			return fmt.Errorf("state: %s: refusing the home directory %q as store directory; point --home at a dedicated subdirectory", op, c)
		}
	}
	return nil
}

func (s *Store) writeJSON(name string, v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.prepareDir(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("state: marshal %s: %w", name, err)
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(s.dir, ".tmp-"+name+"-*")
	if err != nil {
		return fmt.Errorf("state: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	//nolint:errcheck // best-effort cleanup of the temp file; after a successful rename it no longer exists
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		//nolint:errcheck,gosec // error path: the write error is the one reported; this close is best-effort
		tmp.Close()
		return fmt.Errorf("state: write temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("state: close temp file: %w", err)
	}
	if err := secureFile(tmpName); err != nil {
		return fmt.Errorf("state: secure temp file: %w", err)
	}
	if err := securefs.AtomicRename(tmpName, filepath.Join(s.dir, name)); err != nil {
		return fmt.Errorf("state: rename into %s: %w", name, err)
	}
	return nil
}

// prepareDir makes sure the store directory exists and is user-only before any
// file is written. Because --home is user-customizable, a pre-existing
// directory is only ever VERIFIED, never modified: its permissions or ACLs are
// never replaced, since it may be a shared or third-party folder. A directory
// the tool creates itself is created 0700 and secured. Dangerous targets (empty
// path, filesystem root, the user's home directory, a symlink) are refused
// before any modification, with an explicit error pointing at a dedicated
// directory.
func (s *Store) prepareDir() error {
	if err := refuseDangerousDir(s.dir, "write"); err != nil {
		return err
	}
	info, err := os.Lstat(s.dir)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("state: refusing store directory %q: it is a symlink; point --home at a dedicated real directory", s.dir)
		}
		if !info.IsDir() {
			return fmt.Errorf("state: refusing store directory %q: not a directory", s.dir)
		}
	case os.IsNotExist(err):
		if err := os.MkdirAll(s.dir, 0o700); err != nil {
			return fmt.Errorf("state: create dir %s: %w", s.dir, err)
		}
		if err := secureDir(s.dir); err != nil {
			return fmt.Errorf("state: secure dir %s: %w", s.dir, err)
		}
	default:
		return fmt.Errorf("state: inspect store directory %s: %w", s.dir, err)
	}
	// Verify only: a pre-existing directory is used when it is already
	// user-only and refused otherwise — its rights are never replaced.
	if err := CheckDirPermissions(s.dir); err != nil {
		return fmt.Errorf("state: refusing store directory %q: %w; point --home at a dedicated directory with user-only permissions", s.dir, err)
	}
	return nil
}

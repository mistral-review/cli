package prompts

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// WorkDirForVersion returns the standard extraction directory of a worker
// release version inside the state directory (mirrors release.Fetcher.Fetch,
// which extracts into <destDir>/work/<version> with destDir =
// <stateDir>/releases).
func WorkDirForVersion(stateDir, version string) string {
	return filepath.Join(stateDir, "releases", "work", version)
}

// RequireRecordedRelease checks that st records a complete verified release
// (version, archive SHA256 and archive path) and returns an actionable error
// otherwise. The prompts commands only ever read defaults and the manifest
// from such a SHA256-verified archive.
func RequireRecordedRelease(st *state.State) error {
	if st.Resources.ReleaseVersion == "" || st.Resources.ReleaseSHA256 == "" || st.Resources.ArchivePath == "" {
		return fmt.Errorf("prompts: no verified worker release is recorded in the local state (run `mistral-review setup` first)")
	}
	return nil
}

// ExtractRecordedRelease re-verifies the recorded release archive against its
// recorded SHA256 and extracts it fresh into a new temporary directory. It is
// the read path of the read-only prompts commands (show, init, validate,
// diff): defaults and prompts/manifest.json come only from this verified
// extraction, never from a mutable work directory. The caller must invoke the
// returned cleanup.
func ExtractRecordedRelease(st *state.State) (workDir string, cleanup func(), err error) {
	if err := RequireRecordedRelease(st); err != nil {
		return "", nil, err
	}
	tmp, err := os.MkdirTemp("", "mistral-review-prompts-verify-*")
	if err != nil {
		return "", nil, fmt.Errorf("prompts: create verification directory: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(tmp) }
	if err := release.ExtractVerified(st.Resources.ArchivePath, st.Resources.ReleaseSHA256, tmp); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("prompts: the recorded worker release archive failed re-verification: %w — recovery: run `mistral-review update --release-version %s`, which re-verifies the recorded archive (re-fetching it when missing or corrupt) and then redeploys worker v%s after explicit billed-deploy consent", err, st.Resources.ReleaseVersion, st.Resources.ReleaseVersion)
	}
	return tmp, cleanup, nil
}

// ExtractRecordedReleaseInto re-verifies the recorded release archive and
// extracts it fresh into the STANDARD work directory of its version (the
// directory a deploy runs from and state.Resources.WorkDir points at). It is
// the write path of apply/reset: overlays are written into this verified
// extraction immediately before the deploy operation.
func ExtractRecordedReleaseInto(st *state.State, stateDir string) (workDir string, err error) {
	if err := RequireRecordedRelease(st); err != nil {
		return "", err
	}
	workDir = WorkDirForVersion(stateDir, st.Resources.ReleaseVersion)
	if err := release.ExtractVerified(st.Resources.ArchivePath, st.Resources.ReleaseSHA256, workDir); err != nil {
		return "", fmt.Errorf("prompts: the recorded worker release archive failed re-verification: %w — recovery: run `mistral-review update --release-version %s`, which re-verifies the recorded archive (re-fetching it when missing or corrupt) and then redeploys worker v%s after explicit billed-deploy consent", err, st.Resources.ReleaseVersion, st.Resources.ReleaseVersion)
	}
	return workDir, nil
}

// OverlayPlan describes which overlays StageOverlays writes into a verified
// extraction.
type OverlayPlan struct {
	// Suppress lists modes whose recorded active overlay must NOT be
	// written (prompts reset of that mode).
	Suppress map[string]bool
	// Replace provides validated, normalized content that overrides the
	// recorded active overlay of a mode (prompts apply of that mode: the
	// draft being deployed).
	Replace map[string]string
}

// StageOverlays writes overlay files into the verified extraction at workDir,
// at the exact contract override paths (prompts/custom/review.md and
// prompts/custom/security.md) and nowhere else. Every written overlay is
// validated against the release's own manifest first; a recorded active
// overlay whose store copy is missing or invalid fails the staging (fail
// closed) rather than being silently dropped. Drafts are never read here.
//
// It returns the manifest of the release, which callers use for metadata
// recording.
func StageOverlays(st *state.State, store *Store, workDir string, plan OverlayPlan) (*Manifest, error) {
	manifest, err := LoadManifest(workDir)
	if err != nil {
		return nil, fmt.Errorf("prompts: cannot load the release manifest: %w", err)
	}
	records, err := store.Records(st)
	if err != nil {
		return nil, err
	}
	for _, mode := range Modes {
		if plan.Suppress[mode] {
			// The reset mode ships the built-in default: remove any stale
			// overlay file so a reused extraction can never keep shipping
			// it (review finding 2, defense in depth — apply/reset already
			// extract fresh).
			if err := removeOverlayFile(workDir, OverridePaths[mode]); err != nil {
				return nil, err
			}
			continue
		}
		var content string
		source := OverridePaths[mode]
		if replaced, ok := plan.Replace[mode]; ok {
			content = replaced
		} else if rec := records[mode].Active; rec != nil {
			raw, err := store.ReadActive(mode)
			if err != nil {
				return nil, fmt.Errorf("prompts: the recorded active %s overlay cannot be read from the prompt store: %w — the last confirmed active set is preserved; restore the copy or run `mistral-review prompts reset %s`", mode, err, mode)
			}
			validated, err := ValidateTemplate(raw, store.ActivePath(mode), mode, manifest)
			if err != nil {
				return nil, fmt.Errorf("prompts: the recorded active %s overlay no longer satisfies the release contract: %w — the last confirmed active set is preserved; fix the draft and re-apply, or run `mistral-review prompts reset %s`", mode, err, mode)
			}
			// The stored copy must still match the SHA256 recorded at the
			// last confirmed apply (review finding 4): altered content is
			// refused, never deployed or reported.
			if err := VerifyActiveHash(mode, rec, raw); err != nil {
				return nil, fmt.Errorf("prompts: refusing to stage the %s overlay: %w", mode, err)
			}
			content = validated.Text
			source = store.ActivePath(mode)
		} else {
			// No overlay for this mode: remove any stale file so a reused
			// extraction can never ship an unconfirmed draft (review
			// finding 2, defense in depth).
			if err := removeOverlayFile(workDir, OverridePaths[mode]); err != nil {
				return nil, err
			}
			continue
		}
		// Defense in depth: re-validate whatever is about to be written,
		// including replaced (draft) content.
		validated, err := ValidateTemplate([]byte(content), source, mode, manifest)
		if err != nil {
			return nil, fmt.Errorf("prompts: refusing to stage the %s overlay: %w", mode, err)
		}
		if err := writeOverlayFile(workDir, OverridePaths[mode], validated.Text); err != nil {
			return nil, err
		}
	}
	return manifest, nil
}

// writeOverlayFile writes content to the exact override path inside the
// verified extraction, atomically (temp file + rename), refusing symlinks.
// relPath must be one of the contract OverridePaths constants.
func writeOverlayFile(workDir, relPath, content string) error {
	target := filepath.Join(workDir, relPath)
	// Refuse symlinked parents inside the extraction.
	for _, dir := range []string{filepath.Join(workDir, "prompts"), filepath.Join(workDir, "prompts", "custom")} {
		if info, err := os.Lstat(dir); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("prompts: refusing overlay directory %q: it is a symlink", dir)
			}
			if !info.IsDir() {
				return fmt.Errorf("prompts: refusing overlay path %q: not a directory", dir)
			}
		}
	}
	if info, err := os.Lstat(target); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("prompts: refusing overlay target %q: it is a symlink", target)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("prompts: refusing overlay target %q: not a regular file", target)
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return fmt.Errorf("prompts: create overlay directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".tmp-overlay-*")
	if err != nil {
		return fmt.Errorf("prompts: create overlay temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("prompts: write overlay temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("prompts: close overlay temp file: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("prompts: secure overlay temp file: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("prompts: rename overlay into %s: %w", target, err)
	}
	return nil
}

// removeOverlayFile removes the overlay file at the exact contract path from
// the extraction when present, so a reused work directory can never ship a
// stale or unconfirmed overlay (review finding 2). A symlink at the path is
// removed as a link (never its target); other non-regular files are refused.
func removeOverlayFile(workDir, relPath string) error {
	target := filepath.Join(workDir, relPath)
	info, err := os.Lstat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("prompts: cannot inspect overlay path %q: %w", target, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || info.Mode().IsRegular() {
		if err := os.Remove(target); err != nil {
			return fmt.Errorf("prompts: cannot remove stale overlay %q: %w", target, err)
		}
		return nil
	}
	return fmt.Errorf("prompts: refusing overlay path %q: not a regular file", target)
}

// Carrier carries the recorded active prompt overlays across worker
// updates and records the new upstream base after a successful deploy. It
// implements the provision.OverlayCarrier interface; the provisioning engine
// calls Carry immediately before a deploy (after consent) and Committed
// after a successful deploy. Drafts are never carried.
type Carrier struct {
	Store *Store
}

// NewCarrier returns a Carrier over the given prompt store.
func NewCarrier(store *Store) *Carrier {
	return &Carrier{Store: store}
}

// hasActiveOverlays reports whether any mode records an active override.
func (c *Carrier) hasActiveOverlays(st *state.State) (bool, error) {
	records, err := c.Store.Records(st)
	if err != nil {
		return false, err
	}
	for _, mode := range Modes {
		if records[mode].Active != nil {
			return true, nil
		}
	}
	return false, nil
}

// Carry writes every recorded active overlay into the verified extraction at
// workDir, revalidating each against that release's own manifest. It runs
// after the deploy consent and immediately before the deploy operation. A
// validation, read, hash or metadata failure aborts the deploy BEFORE any
// remote call; the last confirmed active set and all drafts are preserved.
// When no active overlay is recorded it removes any stale overlay file at
// the exact contract paths (a reused work directory may still carry an
// unconfirmed draft from a failed apply) without loading the release
// manifest, then returns.
func (c *Carrier) Carry(st *state.State, workDir, version string) error {
	active, err := c.hasActiveOverlays(st)
	if err != nil {
		return fmt.Errorf("active prompt overlay metadata cannot be read: %w — the deploy is refused before any remote call", err)
	}
	if !active {
		// Review follow-up A: setup can reuse a work directory when the
		// release step is already done (runStep skips it), and a failed
		// prompts apply may have left an unconfirmed draft overlay there.
		// Remove both exact override paths so a resumed setup can never
		// deploy an unconfirmed draft. Do NOT call StageOverlays here: it
		// loads the release's prompt manifest, which older releases may not
		// carry — the no-active branch must not newly require one.
		if workDir == "" {
			return nil
		}
		for _, mode := range Modes {
			if err := removeOverlayFile(workDir, OverridePaths[mode]); err != nil {
				return fmt.Errorf("prompt overlay cleanup before deploy failed: %w — the deploy is refused before any remote call", err)
			}
		}
		return nil
	}
	if _, err := StageOverlays(st, c.Store, workDir, OverlayPlan{}); err != nil {
		return fmt.Errorf("active prompt overlays failed revalidation against worker v%s: %w", version, err)
	}
	return nil
}

// Committed records version as the new upstream base of every active
// overlay after a successful deploy, refreshing baseVersion and
// baseDefaultSha256 from the defaults of the release extracted at workDir.
// It mutates st.Config in memory; the caller persists the state. The overlay
// content itself is unchanged by an update.
func (c *Carrier) Committed(st *state.State, workDir, version string) error {
	active, err := c.hasActiveOverlays(st)
	if err != nil {
		return fmt.Errorf("prompts: active overlay metadata cannot be read after the deploy: %w", err)
	}
	if !active {
		return nil
	}
	manifest, err := LoadManifest(workDir)
	if err != nil {
		return fmt.Errorf("prompts: cannot load the release manifest: %w", err)
	}
	records, err := c.Store.Records(st)
	if err != nil {
		return err
	}
	for _, mode := range Modes {
		rec := records[mode].Active
		if rec == nil {
			continue
		}
		_, validated, err := LoadDefault(workDir, mode, manifest)
		if err != nil {
			return fmt.Errorf("prompts: cannot read the %s default of worker v%s: %w", mode, version, err)
		}
		updated := *rec
		updated.BaseVersion = version
		updated.BaseDefaultSHA256 = validated.SHA256
		if err := c.Store.SetActiveRecord(st, mode, &updated); err != nil {
			return err
		}
	}
	return nil
}

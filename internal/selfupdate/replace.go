package selfupdate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// verifyTimeout bounds the execution of the newly installed binary during
// the post-stage version check.
const verifyTimeout = 60 * time.Second

// replaceExecutable stages the new binary next to target, verifies the
// staged copy BEFORE touching the target, then replaces the target.
//
// On Unix the replacement is a single rename(2) over the target: POSIX
// rename atomically swaps the directory entry, so there is no window where
// the target path is missing.
//
// On Windows a running executable cannot be overwritten but can be renamed
// within the same volume, so the current binary is renamed aside first and
// the staged binary is renamed into place; any failure rolls the previous
// binary back. The old image is removed best-effort afterwards; when the
// updater itself runs from that image the removal fails and the leftover is
// reported instead of being forced — no elevation is ever attempted.
//
// targetBefore must be the target's os.FileInfo captured BEFORE the
// download started; if the target changed in the meantime the replacement
// is refused.
func replaceExecutable(ctx context.Context, target, newBinary, wantVersion string, targetBefore os.FileInfo, stderr io.Writer) error {
	dir := filepath.Dir(target)
	suffix, err := randomSuffix()
	if err != nil {
		return fmt.Errorf("self-update: %w", err)
	}

	// The staged file must be executable on Windows, where executability
	// is tied to the .exe extension rather than permission bits.
	stageExt := ""
	if runtime.GOOS == "windows" {
		stageExt = ".exe"
	}
	staged := filepath.Join(dir, ".mistral-review.new."+suffix+stageExt)
	backup := filepath.Join(dir, ".mistral-review.old."+suffix)

	mode, err := replacementMode(target, newBinary)
	if err != nil {
		return fmt.Errorf("self-update: %w", err)
	}

	// Stage next to the target (same volume, so the final rename is
	// atomic) with O_EXCL so a pre-existing file at the staging path is
	// never overwritten. The target itself is untouched at this point.
	if err := copyFileExclusive(staged, newBinary, mode); err != nil {
		return fmt.Errorf("self-update: stage the new binary next to %s: %w", target, err)
	}
	//nolint:errcheck // best-effort cleanup; no-op once the staged file has been renamed
	defer os.Remove(staged)

	// Verify the STAGED binary before the target is touched: if the new
	// binary does not run or reports the wrong version, the installed
	// binary stays untouched and no rollback is needed.
	if err := verifyVersion(ctx, staged, wantVersion); err != nil {
		return fmt.Errorf("self-update: the staged binary failed verification: %w (the installed binary was not touched)", err)
	}

	// Refuse to replace a target that changed since the update started
	// (another process updated it, or it was modified on disk).
	targetAfter, err := statStable(target)
	if err != nil {
		return fmt.Errorf("self-update: stat target %s before replacement: %w (the staged binary was verified but the target cannot be checked; nothing was changed)", target, err)
	}
	if !sameFileVersion(targetBefore, targetAfter) {
		return fmt.Errorf("self-update: %s changed during the update; refusing to replace it (rerun the command)", target)
	}

	if runtime.GOOS == "windows" {
		return replaceLockedWindows(target, staged, backup, stderr)
	}
	return replaceAtomicUnix(target, staged)
}

// statStable captures file identity eagerly through an open handle. On
// Windows os.Stat loads the volume and file index lazily in os.SameFile,
// which can then inspect a different file if the path was replaced. The
// handle is closed before returning so the caller can rename the target.
func statStable(name string) (os.FileInfo, error) {
	//nolint:gosec // G304: name is the installed binary path resolved by the caller from the local install location
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	info, statErr := f.Stat()
	closeErr := f.Close()
	if statErr != nil {
		return nil, statErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return info, nil
}

// sameFileVersion reports whether two FileInfo values describe the same
// unmodified file: same identity (inode on Unix, file index on Windows),
// same size and same modification time.
func sameFileVersion(before, after os.FileInfo) bool {
	if !os.SameFile(before, after) {
		return false
	}
	return before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

// replaceAtomicUnix replaces target with staged in a single atomic rename.
// POSIX rename(2) atomically swaps the directory entry, so there is no
// window where target is missing — unlike a two-step move-aside-then-move.
func replaceAtomicUnix(target, staged string) error {
	if err := os.Rename(staged, target); err != nil {
		return fmt.Errorf("self-update: install failed: %w (the previous binary was not touched)", err)
	}
	return nil
}

// replaceLockedWindows replaces target with staged on Windows, where a
// running executable cannot be overwritten but can be renamed within the
// same volume. The current binary is renamed aside, the staged binary is
// renamed into place, and any failure rolls the previous binary back.
func replaceLockedWindows(target, staged, backup string, stderr io.Writer) error {
	if err := os.Rename(target, backup); err != nil {
		return fmt.Errorf("self-update: cannot move the current binary aside: %w (close any running mistral-review processes and retry, or rerun the installer; nothing was changed)", err)
	}
	if err := os.Rename(staged, target); err != nil {
		if rb := os.Rename(backup, target); rb != nil {
			return fmt.Errorf("self-update: install failed: %w; rollback also failed: %w — the previous binary is preserved at %s", err, rb, backup)
		}
		return fmt.Errorf("self-update: install failed: %w (the previous binary was restored)", err)
	}
	// Success. Removing the previous binary is best-effort: on Windows the
	// updater's own running image cannot be deleted until the process exits.
	if err := os.Remove(backup); err != nil {
		//nolint:errcheck // best-effort terminal output; a failed write has no alternate reporting channel
		fmt.Fprintf(stderr, "self-update: note: the previous binary is kept at %s (it could not be removed yet: %v); delete it manually once this process has exited.\n", backup, err)
	}
	return nil
}

// replacementMode picks the file mode for the staged binary: the existing
// target's mode when it is executable (preserving local permission
// choices), otherwise the new binary's mode, falling back to 0755 when the
// archive carried no executable bit (zip archives frequently do not).
func replacementMode(target, newBinary string) (os.FileMode, error) {
	if info, err := os.Stat(target); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
		return info.Mode().Perm(), nil
	}
	info, err := os.Stat(newBinary)
	if err != nil {
		return 0, fmt.Errorf("stat the new binary: %w", err)
	}
	mode := info.Mode().Perm()
	if mode&0o111 == 0 {
		mode = 0o755
	}
	return mode, nil
}

// copyFileExclusive copies src to dst with an exact mode (the umask must
// not strip bits the archive carried). O_EXCL guarantees a pre-existing
// file at dst — planted by an attacker racing the random suffix, for
// instance — is never overwritten; the copy fails instead.
func copyFileExclusive(dst, src string, mode os.FileMode) error {
	//nolint:gosec // G304: src is the staged update binary inside the updater own temp directory
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	//nolint:errcheck // read-only source file; a close error carries no actionable information
	defer in.Close()
	//nolint:gosec // G304: dst is the staging path next to the install target, opened with O_EXCL so a pre-existing file is never overwritten
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		//nolint:errcheck,gosec // error path: the copy error is reported and the partial file removed; this close is best-effort
		out.Close()
		//nolint:errcheck,gosec // best-effort removal of the partial staging file on the error path
		os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		//nolint:errcheck,gosec // best-effort removal of the staging file after the close error is reported
		os.Remove(dst)
		return err
	}
	return os.Chmod(dst, mode)
}

// verifyVersion executes the staged binary with the `version` argument and
// requires it to exit successfully and report exactly wantVersion on the
// first output line, in the form "mistral-review X.Y.Z" (a CRLF line
// ending is accepted). A substring match is deliberately not used: it
// would accept "mistral-review 11.2.3" when 1.2.3 was expected.
//
// The subprocess environment is filtered so no Mistral or GitHub
// credentials present in the updater's environment leak into the newly
// downloaded binary.
func verifyVersion(ctx context.Context, binary, wantVersion string) error {
	vctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	cmd := exec.CommandContext(vctx, binary, "version")
	cmd.Env = filteredEnv()
	out, err := cmd.Output()
	if err != nil {
		if errors.Is(vctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("running %q version timed out after %s", binary, verifyTimeout)
		}
		return fmt.Errorf("running the new binary: %w", err)
	}
	line, _, _ := strings.Cut(string(out), "\n")
	line = strings.TrimSuffix(line, "\r") // tolerate CRLF output
	expected := "mistral-review " + wantVersion
	if line != expected {
		return fmt.Errorf("the new binary reports an unexpected version: expected first line %q, got %q", expected, line)
	}
	return nil
}

// filteredEnv returns the process environment minus anything that looks
// like a credential, so the verified subprocess never receives Mistral or
// GitHub tokens, API keys or passwords that happen to be set in the
// updater's environment.
func filteredEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(key)
		if strings.Contains(upper, "MISTRAL") ||
			strings.Contains(upper, "GITHUB") ||
			strings.Contains(upper, "TOKEN") ||
			strings.Contains(upper, "SECRET") ||
			strings.Contains(upper, "PASSWORD") ||
			strings.Contains(upper, "API_KEY") ||
			strings.Contains(upper, "APIKEY") ||
			strings.Contains(upper, "CREDENTIAL") {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// randomSuffix returns a random hex suffix for staging file names.
func randomSuffix() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("random suffix: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

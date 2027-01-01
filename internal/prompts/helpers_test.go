package prompts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/securefs"
	"github.com/mistral-review/cli/internal/state"
)

// canonicalManifest is the strict version-1 prompt manifest, byte-identical
// in shape to the workflow contract's prompts/manifest.json at the approved
// SHA (also copied in testdata/manifest.json).
const canonicalManifest = `{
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

const testAppManifest = `{"schemaVersion":4,"kind":"app","name":"mistral-review","modules":[{"type":"app","name":"worker","path":"apps/worker"}]}`

const (
	testGeneralDefault  = "# General default\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	testSecurityDefault = "# Security default\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
)

// buildArchive builds an in-memory tar.gz from name->content entries.
func buildArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		if strings.HasSuffix(name, "/") {
			if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o700}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// promptArchiveFiles returns the standard fake release archive content with
// the prompt contract files.
func promptArchiveFiles(generalDefault, securityDefault, manifest string) map[string]string {
	return map[string]string{
		"mistral.json":          testAppManifest,
		"apps/worker/main.py":   "print('worker')",
		"prompts/manifest.json": manifest,
		"prompts/review.md":     generalDefault,
		"prompts/security.md":   securityDefault,
	}
}

// writeRecordedRelease writes a fake release archive into the state dir's
// releases/archives and returns its path and SHA256.
func writeRecordedRelease(t *testing.T, stateDir, version string, files map[string]string) (archivePath, sha string) {
	t.Helper()
	archive := buildArchive(t, files)
	sum := sha256.Sum256(archive)
	sha = hex.EncodeToString(sum[:])
	archivesDir := filepath.Join(stateDir, "releases", "archives")
	if err := os.MkdirAll(archivesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	archivePath = filepath.Join(archivesDir, release.AssetName(version))
	if err := os.WriteFile(archivePath, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	return archivePath, sha
}

// newStateDir returns a fresh user-only state directory created through the
// repository's securefs helper: on Unix it is 0700, on Windows it carries a
// protected user-only DACL. Pre-creating the directory with plain
// os.MkdirAll/os.Chmod leaves an inherited DACL on Windows, which the state
// store and prompt store correctly refuse.
func newStateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "home")
	if err := securefs.PrepareDir(dir); err != nil {
		t.Fatalf("prepare state dir: %v", err)
	}
	return dir
}

// newPromptTestState creates a state store in the given dir with a recorded
// installation: GitHub App, recorded verified release and a coherent
// deployment block.
func newPromptTestState(t *testing.T, dir, version, archivePath, sha string) (*state.Store, *state.State) {
	t.Helper()
	store := state.NewStore(dir)
	st := state.NewState(time.Now())
	st.Resources.GitHubAppID = 42
	st.Resources.GitHubAppSlug = "my-app"
	st.Resources.DeploymentName = "mistral-review-worker"
	st.Resources.ReleaseVersion = version
	st.Resources.ReleaseSHA256 = sha
	st.Resources.ArchivePath = archivePath
	st.Resources.WorkDir = WorkDirForVersion(dir, version)
	st.Resources.DeploymentBlock = json.RawMessage(`{"organizationId":"org-1","workspaceId":"ws-1","workflow":"mistral-review-worker"}`)
	if err := store.Save(st); err != nil {
		t.Fatalf("save state: %v", err)
	}
	return store, st
}

// fakeDeploy records deploy calls and can be failed.
type fakeDeploy struct {
	calls   []deployCall
	failErr error
	name    string
}

type deployCall struct {
	workDir     string
	org         string
	workspace   string
	fromDisk    bool
	overlayData map[string]string // relPath -> content read at call time
}

func (f *fakeDeploy) fn(t *testing.T) DeployFunc {
	return func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		call := deployCall{workDir: workDir, org: org, workspace: workspace, fromDisk: fromDisk, overlayData: map[string]string{}}
		for _, mode := range Modes {
			data, err := os.ReadFile(filepath.Join(workDir, OverridePaths[mode]))
			if err == nil {
				call.overlayData[OverridePaths[mode]] = string(data)
			}
		}
		f.calls = append(f.calls, call)
		if f.failErr != nil {
			return "", f.failErr
		}
		name := f.name
		if name == "" {
			name = "mistral-review-worker"
		}
		return name, nil
	}
}

// fakeConfirm answers consent prompts with a fixed value and records them.
type fakeConfirm struct {
	answer bool
	calls  []string
	err    error
}

func (f *fakeConfirm) fn() ConfirmFunc {
	return func(ctx context.Context, message string) (bool, error) {
		f.calls = append(f.calls, message)
		if f.err != nil {
			return false, f.err
		}
		return f.answer, nil
	}
}

// sha256Sum returns the hex SHA256 of data.
func sha256Sum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

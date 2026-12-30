package release

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestFetchAgainstRealDistArtifacts runs the Fetcher against the REAL worker
// release artifacts produced by the neighboring workflow repository
// (../workflow/dist/{checksums.txt,mistral-review-workflow_0.1.0.tar.gz}),
// served over httptest exactly like the GitHub Releases download URLs.
//
// The neighboring repository is NOT a mandatory dependency: when the dist
// directory is absent (CI, standalone clone), the test skips cleanly.
func TestFetchAgainstRealDistArtifacts(t *testing.T) {
	distDir := workflowDistDir(t)
	checksumsPath := filepath.Join(distDir, ChecksumsFile)
	archivePath := filepath.Join(distDir, AssetName("0.1.0"))
	checksumsData, err := os.ReadFile(checksumsPath)
	if err != nil {
		t.Skipf("real dist artifacts not available (%v); skipping — they are optional outside the full workspace", err)
	}
	archiveData, err := os.ReadFile(archivePath)
	if err != nil {
		t.Skipf("real dist archive not available (%v); skipping", err)
	}

	// Serve the artifacts at the exact paths the Fetcher requests.
	mux := http.NewServeMux()
	mux.HandleFunc("/v0.1.0/"+ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
		w.Write(checksumsData)
	})
	mux.HandleFunc("/v0.1.0/"+AssetName("0.1.0"), func(w http.ResponseWriter, r *http.Request) {
		w.Write(archiveData)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	art, err := f.Fetch(context.Background(), "0.1.0", t.TempDir())
	if err != nil {
		t.Fatalf("fetch against real dist artifacts: %v", err)
	}

	// The verified SHA256 must be the one published in dist/checksums.txt.
	want := parseChecksums(string(checksumsData))[AssetName("0.1.0")]
	if want == "" {
		t.Fatalf("dist/checksums.txt has no entry for %s", AssetName("0.1.0"))
	}
	if art.SHA256 != want {
		t.Errorf("SHA256 = %s, want the published %s", art.SHA256, want)
	}

	// Contract checks on the real artifact.
	if art.Manifest.Name != "mistral-review" {
		t.Errorf("manifest name = %q", art.Manifest.Name)
	}
	if art.Manifest.Deployment != nil {
		t.Errorf("real archive must not carry a personal deployment target: %+v", art.Manifest.Deployment)
	}
	if _, err := os.Stat(filepath.Join(art.WorkDir, ManifestFile)); err != nil {
		t.Errorf("mistral.json not extracted at the archive root: %v", err)
	}

	// The extracted worker must be the fail-closed build: empty allowlists
	// refuse every event (this is what the installer's mandatory allowlist
	// bindings compensate for).
	filtersPath := filepath.Join(art.WorkDir, "apps", "worker", "src", "worker", "workflows", "mistral_review", "filters.py")
	filtersData, err := os.ReadFile(filtersPath)
	if err != nil {
		t.Fatalf("read extracted filters.py: %v", err)
	}
	if !strings.Contains(string(filtersData), "no allowed repositories configured") {
		t.Error("extracted worker does not show the fail-closed ALLOWED_REPOSITORIES check")
	}
	if !strings.Contains(string(filtersData), "no allowed trigger authors configured") {
		t.Error("extracted worker does not show the fail-closed ALLOWED_TRIGGER_AUTHORS check")
	}
}

// TestFetchAgainstRealDistArtifactsDetectsTampering proves the verification is
// real: a modified checksums.txt must be rejected against the real archive.
func TestFetchAgainstRealDistArtifactsDetectsTampering(t *testing.T) {
	distDir := workflowDistDir(t)
	archiveData, err := os.ReadFile(filepath.Join(distDir, AssetName("0.1.0")))
	if err != nil {
		t.Skipf("real dist archive not available (%v); skipping", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v0.1.0/"+ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
		// Wrong checksum on purpose.
		w.Write([]byte(strings.Repeat("0", 64) + "  " + AssetName("0.1.0") + "\n"))
	})
	mux.HandleFunc("/v0.1.0/"+AssetName("0.1.0"), func(w http.ResponseWriter, r *http.Request) {
		w.Write(archiveData)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	_, err = f.Fetch(context.Background(), "0.1.0", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "SHA256 mismatch") {
		t.Fatalf("expected SHA256 mismatch against tampered checksums, got %v", err)
	}
}

// workflowDistDir locates ../workflow/dist relative to this test file, or
// returns a path that does not exist (the callers then skip).
func workflowDistDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Skip("cannot resolve test file path")
	}
	// <workspace>/cli/internal/release -> <workspace>/workflow/dist
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "workflow", "dist")
}

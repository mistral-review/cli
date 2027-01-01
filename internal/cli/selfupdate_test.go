package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/mistral-review/cli/internal/selfupdate"
)

// suHelperSource is the stand-in "released mistral-review binary" for the
// genuine end-to-end tests of the self-update wiring. Run with "version" it
// prints "mistral-review $GO_SELFUPDATE_HELPER_VERSION"; the real
// verification step of internal/selfupdate executes it after replacement.
const suHelperSource = `package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "version" {
		os.Exit(2)
	}
	fmt.Printf("mistral-review %s\n", os.Getenv("GO_SELFUPDATE_HELPER_VERSION"))
}
`

// suHelperBuild caches the built helper binary for the whole test run.
var suHelperBuild struct {
	once sync.Once
	data []byte
	err  error
}

// suTestHelperBinary builds, once per test run, a small genuine executable
// serving as the release payload (local Go toolchain, stdlib only, no
// network) and returns its bytes. See internal/selfupdate's tests for the
// rationale: the replacement, execution and version check under test are
// all real, and the payload stays small enough for `go test -race`.
func suTestHelperBinary(t *testing.T) []byte {
	t.Helper()
	suHelperBuild.once.Do(func() {
		suHelperBuild.data, suHelperBuild.err = suBuildHelperBinary()
	})
	if suHelperBuild.err != nil {
		t.Fatalf("build the helper binary: %v", suHelperBuild.err)
	}
	return suHelperBuild.data
}

func suBuildHelperBinary() ([]byte, error) {
	dir, err := os.MkdirTemp("", "mistral-review-cli-selfupdate-helper-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module selfupdatehelper\n\ngo 1.27.5\n"), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(suHelperSource), 0o600); err != nil {
		return nil, err
	}
	name := "helper"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	out := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", out, ".")
	cmd.Dir = dir
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOFLAGS=") || strings.HasPrefix(kv, "CGO_ENABLED=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "CGO_ENABLED=0")
	if buildOut, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("go build: %w\n%s", err, buildOut)
	}
	return os.ReadFile(out)
}

// suFakeRelease is a fake GitHub API + release download server recording
// every request path.
type suFakeRelease struct {
	server *httptest.Server

	mu            sync.Mutex
	hits          []string
	latestStatus  int
	latestBody    string
	checksumsBody string
	archives      map[string][]byte
	tagStatus     map[string]int
	tagBodies     map[string]string
}

func newSUFakeRelease(t *testing.T) *suFakeRelease {
	t.Helper()
	f := &suFakeRelease{
		latestStatus: http.StatusOK,
		archives:     map[string][]byte{},
		tagStatus:    map[string]int{},
		tagBodies:    map[string]string{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.hits = append(f.hits, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		switch {
		case r.URL.Path == "/api/releases/latest":
			w.WriteHeader(f.latestStatus)
			io.WriteString(w, f.latestBody)
		case strings.HasPrefix(r.URL.Path, "/api/releases/tags/"):
			tag := strings.TrimPrefix(r.URL.Path, "/api/releases/tags/")
			status, ok := f.tagStatus[tag]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(status)
			io.WriteString(w, f.tagBodies[tag])
		case strings.HasSuffix(r.URL.Path, "/checksums.txt"):
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, f.checksumsBody)
		default:
			body, ok := f.archives[path.Base(r.URL.Path)]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *suFakeRelease) apiBase() string      { return f.server.URL + "/api" }
func (f *suFakeRelease) downloadBase() string { return f.server.URL + "/dl" }

func (f *suFakeRelease) countHits(substr string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, h := range f.hits {
		if strings.Contains(h, substr) {
			n++
		}
	}
	return n
}

// suServeVersion configures the fake to serve a complete, consistent
// release for version whose archive contains the given root binary body,
// including the exact-tag metadata an explicit pin verifies.
func (f *suFakeRelease) suServeVersion(t *testing.T, version string, binaryBody []byte) {
	t.Helper()
	archive := suNativeArchive(t, binaryBody)
	asset := suAssetName(version)
	f.archives[asset] = archive
	f.checksumsBody = suChecksumsFor(map[string][]byte{asset: archive})
	f.latestStatus = http.StatusOK
	f.latestBody = fmt.Sprintf(`{"tag_name":"v%s","draft":false,"prerelease":false}`, version)
	f.tagStatus["v"+version] = http.StatusOK
	f.tagBodies["v"+version] = fmt.Sprintf(`{"tag_name":"v%s","draft":false,"prerelease":%t}`, version, strings.Contains(version, "-"))
}

func suAssetName(version string) string {
	ext := ".tar.gz"
	if runtime.GOOS == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("mistral-review_%s_%s_%s%s", version, runtime.GOOS, runtime.GOARCH, ext)
}

func suBinaryName() string {
	if runtime.GOOS == "windows" {
		return "mistral-review.exe"
	}
	return "mistral-review"
}

func suNativeArchive(t *testing.T, body []byte) []byte {
	t.Helper()
	if runtime.GOOS == "windows" {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		hdr := &zip.FileHeader{Name: "mistral-review.exe", Method: zip.Deflate}
		hdr.SetMode(0o755)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip header: %v", err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatalf("zip body: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("zip close: %v", err)
		}
		return buf.Bytes()
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	hdr := &tar.Header{Name: "mistral-review", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatalf("tar body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func suChecksumsFor(archives map[string][]byte) string {
	names := make([]string, 0, len(archives))
	for name := range archives {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		sum := sha256.Sum256(archives[name])
		fmt.Fprintf(&b, "%x  %s\n", sum, name)
	}
	return b.String()
}

// suOverrideExecutable points the selfUpdateExecutablePath seam at a temp
// target for the duration of the test.
func suOverrideExecutable(t *testing.T, target string) {
	t.Helper()
	old := selfUpdateExecutablePath
	selfUpdateExecutablePath = func() (string, error) { return target, nil }
	t.Cleanup(func() { selfUpdateExecutablePath = old })
}

// suSetVersion sets cli.Version for the duration of the test.
func suSetVersion(t *testing.T, v string) {
	t.Helper()
	old := Version
	Version = v
	t.Cleanup(func() { Version = old })
}

// suOverrideRunURLs wraps the selfUpdateRun seam so the Options passed to
// selfupdate.Run carry the fake server URLs. This is the internal test seam
// replacing the removed --release-base-url/--api-url flags and env vars:
// production code never overrides the official HTTPS endpoints.
func suOverrideRunURLs(t *testing.T, apiBase, downloadBase string) {
	t.Helper()
	old := selfUpdateRun
	selfUpdateRun = func(ctx context.Context, o selfupdate.Options) error {
		o.APIBaseURL = apiBase
		o.DownloadBaseURL = downloadBase
		return selfupdate.Run(ctx, o)
	}
	t.Cleanup(func() { selfUpdateRun = old })
}

// suNewTarget creates a temp install directory with an "installed" binary
// containing oldBody and returns its path.
func suNewTarget(t *testing.T, oldBody []byte) string {
	t.Helper()
	dir := t.TempDir()
	target := filepath.Join(dir, suBinaryName())
	if err := os.WriteFile(target, oldBody, 0o755); err != nil {
		t.Fatalf("write target: %v", err)
	}
	return target
}

func TestRunSelfUpdateEndToEnd(t *testing.T) {
	// Genuine end-to-end through the CLI wiring: fake GitHub over HTTP, a
	// temp "installed" binary, real replacement and real version
	// verification of the new binary. The fake server is injected through
	// the internal test seam, not through flags or environment variables.
	old := []byte("old-cli-1.0.0")
	target := suNewTarget(t, old)
	suOverrideExecutable(t, target)
	suSetVersion(t, "1.0.0")
	newBin := suTestHelperBinary(t)
	fake := newSUFakeRelease(t)
	fake.suServeVersion(t, "9.9.9", newBin)
	suOverrideRunURLs(t, fake.apiBase(), fake.downloadBase())
	t.Setenv("GO_SELFUPDATE_HELPER_VERSION", "9.9.9")

	var stdout, stderr bytes.Buffer
	if err := runSelfUpdate(context.Background(), nil, &stdout, &stderr); err != nil {
		t.Fatalf("runSelfUpdate: %v (stderr %q)", err, stderr.String())
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, newBin) {
		t.Error("the installed binary was not replaced")
	}
	if !strings.Contains(stdout.String(), "Successfully updated mistral-review from 1.0.0 to 9.9.9") {
		t.Errorf("stdout missing the success message: %q", stdout.String())
	}
}

func TestRunSelfUpdateDevBuildRefused(t *testing.T) {
	// Version defaults to "dev" in tests: without an explicit pin the
	// command must refuse and touch nothing.
	old := []byte("dev-build")
	target := suNewTarget(t, old)
	suOverrideExecutable(t, target)
	fake := newSUFakeRelease(t)
	fake.latestBody = `{"tag_name":"v9.9.9"}`
	suOverrideRunURLs(t, fake.apiBase(), fake.downloadBase())

	var stdout, stderr bytes.Buffer
	err := runSelfUpdate(context.Background(), nil, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "development build") {
		t.Fatalf("err = %v, want a development-build refusal", err)
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, old) {
		t.Error("the binary was modified on refusal")
	}
	if n := fake.countHits("/"); n != 0 {
		t.Errorf("expected no network calls, got %d", n)
	}
}

func TestRunSelfUpdateUpToDate(t *testing.T) {
	old := []byte("old-cli-9.9.9")
	target := suNewTarget(t, old)
	suOverrideExecutable(t, target)
	suSetVersion(t, "9.9.9")
	fake := newSUFakeRelease(t)
	fake.latestBody = `{"tag_name":"v9.9.9","draft":false,"prerelease":false}`
	suOverrideRunURLs(t, fake.apiBase(), fake.downloadBase())

	var stdout, stderr bytes.Buffer
	if err := runSelfUpdate(context.Background(), nil, &stdout, &stderr); err != nil {
		t.Fatalf("runSelfUpdate: %v", err)
	}
	if !strings.Contains(stdout.String(), "already up to date") {
		t.Errorf("stdout: %q", stdout.String())
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, old) {
		t.Error("the binary was modified while up to date")
	}
	if n := fake.countHits("/dl/"); n != 0 {
		t.Errorf("downloaded despite being up to date")
	}
}

func TestRunSelfUpdatePinnedFlag(t *testing.T) {
	old := []byte("old-cli-1.0.0")
	target := suNewTarget(t, old)
	suOverrideExecutable(t, target)
	suSetVersion(t, "1.0.0")
	newBin := suTestHelperBinary(t)
	fake := newSUFakeRelease(t)
	fake.suServeVersion(t, "9.9.9", newBin)
	// The latest endpoint is broken on purpose: a pinned run must not
	// resolve "latest" at all. The pin is verified against the exact-tag
	// metadata endpoint instead.
	fake.latestStatus = http.StatusInternalServerError
	suOverrideRunURLs(t, fake.apiBase(), fake.downloadBase())
	t.Setenv("GO_SELFUPDATE_HELPER_VERSION", "9.9.9")

	var stdout, stderr bytes.Buffer
	if err := runSelfUpdate(context.Background(), []string{"--version", "9.9.9"}, &stdout, &stderr); err != nil {
		t.Fatalf("runSelfUpdate: %v (stderr %q)", err, stderr.String())
	}
	if n := fake.countHits("/releases/latest"); n != 0 {
		t.Errorf("pinned run hit the latest-resolution endpoint: %v", fake.hits)
	}
	if n := fake.countHits("/releases/tags/v9.9.9"); n != 1 {
		t.Errorf("pinned run should verify the exact-tag metadata once, got %d", n)
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, newBin) {
		t.Error("the installed binary was not replaced")
	}
}

func TestRunSelfUpdateRejectsInvalidPin(t *testing.T) {
	target := suNewTarget(t, []byte("old"))
	suOverrideExecutable(t, target)
	suSetVersion(t, "1.0.0")
	fake := newSUFakeRelease(t)
	suOverrideRunURLs(t, fake.apiBase(), fake.downloadBase())

	var stdout, stderr bytes.Buffer
	if err := runSelfUpdate(context.Background(), []string{"--version", "bogus"}, &stdout, &stderr); err == nil {
		t.Fatal("expected an error for an invalid --version")
	}
	if n := fake.countHits("/"); n != 0 {
		t.Errorf("expected no network calls, got %d", n)
	}
}

func TestRunSelfUpdateRejectsExtraArgsAndFlags(t *testing.T) {
	suOverrideExecutable(t, suNewTarget(t, []byte("old")))
	for _, args := range [][]string{{"unexpected"}, {"--bogus-flag"}, {"--release-base-url", "http://evil.example"}, {"--api-url", "http://evil.example"}} {
		var stdout, stderr bytes.Buffer
		if err := runSelfUpdate(context.Background(), args, &stdout, &stderr); err == nil {
			t.Errorf("args %v accepted", args)
		}
	}
}

func TestRunSelfUpdateChecksumMismatch(t *testing.T) {
	old := []byte("old-cli-1.0.0")
	target := suNewTarget(t, old)
	suOverrideExecutable(t, target)
	suSetVersion(t, "1.0.0")
	fake := newSUFakeRelease(t)
	archive := suNativeArchive(t, suTestHelperBinary(t))
	asset := suAssetName("9.9.9")
	fake.archives[asset] = archive
	// Deliberately wrong checksum for the exact asset.
	fake.checksumsBody = fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("wrong")), asset)
	fake.latestBody = `{"tag_name":"v9.9.9","draft":false,"prerelease":false}`
	suOverrideRunURLs(t, fake.apiBase(), fake.downloadBase())

	var stdout, stderr bytes.Buffer
	err := runSelfUpdate(context.Background(), nil, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "SHA256 mismatch") {
		t.Fatalf("err = %v, want a SHA256 mismatch", err)
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, old) {
		t.Error("the binary was modified on checksum mismatch")
	}
}

func TestRunSelfUpdateNoURLOverrides(t *testing.T) {
	// The command exposes no flag and reads no environment variable to
	// override the download sources: the official HTTPS endpoints are
	// hardcoded. This test asserts the wiring never populates the
	// Options URL fields from flags or env.
	old := selfUpdateRun
	var got selfupdate.Options
	selfUpdateRun = func(ctx context.Context, o selfupdate.Options) error {
		got = o
		return nil
	}
	t.Cleanup(func() { selfUpdateRun = old })

	suOverrideExecutable(t, "/nonexistent/mistral-review")
	suSetVersion(t, "1.2.3")
	// Set the old env vars to prove they are ignored.
	t.Setenv("MISTRAL_REVIEW_CLI_RELEASE_BASE_URL", "http://evil.example")
	t.Setenv("MISTRAL_REVIEW_CLI_API_URL", "http://evil.example")

	var stdout, stderr bytes.Buffer
	if err := runSelfUpdate(context.Background(), nil, &stdout, &stderr); err != nil {
		t.Fatalf("runSelfUpdate: %v", err)
	}
	if got.APIBaseURL != "" {
		t.Errorf("APIBaseURL = %q, want empty (no env/flag override)", got.APIBaseURL)
	}
	if got.DownloadBaseURL != "" {
		t.Errorf("DownloadBaseURL = %q, want empty (no env/flag override)", got.DownloadBaseURL)
	}
	if got.CurrentVersion != "1.2.3" {
		t.Errorf("CurrentVersion = %q, want 1.2.3", got.CurrentVersion)
	}
	if got.ExecutablePath != "/nonexistent/mistral-review" {
		t.Errorf("ExecutablePath = %q", got.ExecutablePath)
	}
}

func TestRunSelfUpdateOptionsWiring(t *testing.T) {
	// Stub selfUpdateRun to capture the Options built by runSelfUpdate.
	old := selfUpdateRun
	var got selfupdate.Options
	var gotCtx context.Context
	selfUpdateRun = func(ctx context.Context, o selfupdate.Options) error {
		gotCtx = ctx
		got = o
		return nil
	}
	t.Cleanup(func() { selfUpdateRun = old })

	suOverrideExecutable(t, "/nonexistent/mistral-review")
	suSetVersion(t, "1.2.3")
	ctx := context.Background()
	var stdout, stderr bytes.Buffer

	t.Run("version flag", func(t *testing.T) {
		got = selfupdate.Options{}
		args := []string{"--version", "4.5.6"}
		if err := runSelfUpdate(ctx, args, &stdout, &stderr); err != nil {
			t.Fatalf("runSelfUpdate: %v", err)
		}
		if gotCtx != ctx {
			t.Error("context not passed through")
		}
		if got.CurrentVersion != "1.2.3" {
			t.Errorf("CurrentVersion = %q, want 1.2.3 (cli.Version)", got.CurrentVersion)
		}
		if got.RequestedVersion != "4.5.6" {
			t.Errorf("RequestedVersion = %q, want 4.5.6", got.RequestedVersion)
		}
		if got.ExecutablePath != "/nonexistent/mistral-review" {
			t.Errorf("ExecutablePath = %q", got.ExecutablePath)
		}
		// The CLI never populates the URL override fields: they exist
		// only as internal test seams in the selfupdate package.
		if got.DownloadBaseURL != "" {
			t.Errorf("DownloadBaseURL = %q, want empty", got.DownloadBaseURL)
		}
		if got.APIBaseURL != "" {
			t.Errorf("APIBaseURL = %q, want empty", got.APIBaseURL)
		}
		if got.Stdout != &stdout || got.Stderr != &stderr {
			t.Error("Stdout/Stderr not passed through")
		}
	})

	t.Run("defaults", func(t *testing.T) {
		got = selfupdate.Options{}
		if err := runSelfUpdate(ctx, nil, &stdout, &stderr); err != nil {
			t.Fatalf("runSelfUpdate: %v", err)
		}
		if got.RequestedVersion != "" {
			t.Errorf("RequestedVersion = %q, want empty", got.RequestedVersion)
		}
		if got.DownloadBaseURL != "" {
			t.Errorf("DownloadBaseURL = %q, want empty", got.DownloadBaseURL)
		}
		if got.APIBaseURL != "" {
			t.Errorf("APIBaseURL = %q, want empty", got.APIBaseURL)
		}
	})
}

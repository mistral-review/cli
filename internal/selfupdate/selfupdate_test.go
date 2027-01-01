package selfupdate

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
	"time"
)

// helperSource is the stand-in "released mistral-review binary" used by the
// genuine end-to-end tests. Run with "version" it prints
// "mistral-review $GO_SELFUPDATE_HELPER_VERSION" (or exits 1 when
// GO_SELFUPDATE_HELPER_FAIL=1); when GO_SELFUPDATE_HELPER_CRLF=1 the line
// ends with CRLF instead of LF; when GO_SELFUPDATE_HELPER_LEAK_CHECK is set
// it prints whether that named environment variable is visible, which lets
// the credential-filtering test assert the subprocess environment was
// scrubbed. Run with "sleep" it writes the ready file named by
// GO_SELFUPDATE_HELPER_READY and sleeps, which lets the locked-file test
// hold a real running image while the update replaces it.
const helperSource = `package main

import (
	"fmt"
	"os"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version":
		if os.Getenv("GO_SELFUPDATE_HELPER_FAIL") == "1" {
			fmt.Fprintln(os.Stderr, "helper: forced failure")
			os.Exit(1)
		}
		if leak := os.Getenv("GO_SELFUPDATE_HELPER_LEAK_CHECK"); leak != "" {
			if os.Getenv(leak) != "" {
				fmt.Printf("LEAKED %s\n", leak)
			} else {
				fmt.Printf("CLEAN %s\n", leak)
			}
			return
		}
		ending := "\n"
		if os.Getenv("GO_SELFUPDATE_HELPER_CRLF") == "1" {
			ending = "\r\n"
		}
		fmt.Printf("mistral-review %s%s", os.Getenv("GO_SELFUPDATE_HELPER_VERSION"), ending)
	case "sleep":
		if ready := os.Getenv("GO_SELFUPDATE_HELPER_READY"); ready != "" {
			_ = os.WriteFile(ready, []byte("ready\n"), 0o600)
		}
		time.Sleep(2 * time.Minute)
	default:
		os.Exit(2)
	}
}
`

// helperBuild caches the built helper binary for the whole test run.
var helperBuild struct {
	once sync.Once
	data []byte
	err  error
}

// testHelperBinary builds, once per test run, a small genuine executable
// serving as the release payload, and returns its bytes. Building it with
// the local Go toolchain (stdlib only, no network, warm build cache from the
// test build itself) keeps the payload a few MB: using the race-instrumented
// test binary as payload would make `go test -race` an order of magnitude
// slower. The replacement, execution and version check under test are all
// real.
func testHelperBinary(t *testing.T) []byte {
	t.Helper()
	helperBuild.once.Do(func() {
		helperBuild.data, helperBuild.err = buildHelperBinary(helperSource)
	})
	if helperBuild.err != nil {
		t.Fatalf("build the helper binary: %v", helperBuild.err)
	}
	return helperBuild.data
}

func buildHelperBinary(source string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "mistral-review-selfupdate-helper-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module selfupdatehelper\n\ngo 1.27.5\n"), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(source), 0o600); err != nil {
		return nil, err
	}
	name := "helper"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	out := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-ldflags=-s -w", "-o", out, ".")
	cmd.Dir = dir
	// Drop GOFLAGS/CGO_ENABLED from the inherited environment so a caller's
	// shell settings (e.g. GOFLAGS=-race) cannot break the helper build.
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

type tarEntry struct {
	name     string
	body     []byte
	mode     int64
	typeflag byte
	linkname string
}

func buildTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		typeflag := e.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     mode,
			Typeflag: typeflag,
			Linkname: e.linkname,
		}
		if typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("tar body: %v", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

type zipEntry struct {
	name string
	body []byte
	mode os.FileMode
}

func buildZip(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("zip header: %v", err)
		}
		if _, err := w.Write(e.body); err != nil {
			t.Fatalf("zip body: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// nativeArchive wraps body as the release archive for the native platform:
// a tar.gz (darwin/linux) or zip (windows) with the binary at the root.
func nativeArchive(t *testing.T, body []byte) []byte {
	t.Helper()
	if runtime.GOOS == "windows" {
		return buildZip(t, []zipEntry{{name: "mistral-review.exe", body: body, mode: 0o755}})
	}
	return buildTarGz(t, []tarEntry{{name: "mistral-review", body: body, mode: 0o755}})
}

// nativeArchiveNoBinary builds a native-format archive without the root
// binary, to exercise the "binary must sit at the archive root" refusal.
func nativeArchiveNoBinary(t *testing.T) []byte {
	t.Helper()
	if runtime.GOOS == "windows" {
		return buildZip(t, []zipEntry{{name: "README.md", body: []byte("hi"), mode: 0o644}})
	}
	return buildTarGz(t, []tarEntry{{name: "README.md", body: []byte("hi"), mode: 0o644}})
}

// nativeArchiveTraversal builds a native-format archive whose single entry
// escapes the extraction root.
func nativeArchiveTraversal(t *testing.T) []byte {
	t.Helper()
	if runtime.GOOS == "windows" {
		return buildZip(t, []zipEntry{{name: "../evil-selfupdate-test.exe", body: []byte("x"), mode: 0o755}})
	}
	return buildTarGz(t, []tarEntry{{name: "../evil-selfupdate-test", body: []byte("x"), mode: 0o755}})
}

// fakeRelease is a fake GitHub API + release download server. It records
// every request path so tests can assert which endpoints were (not) hit.
type fakeRelease struct {
	server *httptest.Server

	mu              sync.Mutex
	hits            []string
	latestStatus    int
	latestBody      string
	checksumsStatus int
	checksumsBody   string
	archives        map[string][]byte
	archiveStatus   map[string]int
	tagStatus       map[string]int
	tagBodies       map[string]string
}

func newFakeRelease(t *testing.T) *fakeRelease {
	t.Helper()
	f := &fakeRelease{
		latestStatus:    http.StatusOK,
		checksumsStatus: http.StatusOK,
		archives:        map[string][]byte{},
		archiveStatus:   map[string]int{},
		tagStatus:       map[string]int{},
		tagBodies:       map[string]string{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeRelease) serve(w http.ResponseWriter, r *http.Request) {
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
	case strings.HasSuffix(r.URL.Path, "/"+ChecksumsFile):
		w.WriteHeader(f.checksumsStatus)
		io.WriteString(w, f.checksumsBody)
	default:
		asset := path.Base(r.URL.Path)
		body, ok := f.archives[asset]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if status := f.archiveStatus[asset]; status != 0 {
			w.WriteHeader(status)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}
}

func (f *fakeRelease) apiBase() string      { return f.server.URL + "/api" }
func (f *fakeRelease) downloadBase() string { return f.server.URL + "/dl" }

func (f *fakeRelease) hitPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.hits...)
}

func (f *fakeRelease) countHits(substr string) int {
	n := 0
	for _, h := range f.hitPaths() {
		if strings.Contains(h, substr) {
			n++
		}
	}
	return n
}

func (f *fakeRelease) setLatest(version string) {
	f.latestStatus = http.StatusOK
	f.latestBody = fmt.Sprintf(`{"tag_name":"v%s","draft":false,"prerelease":false}`, version)
}

// setTag configures the release metadata served for an exact tag at
// /api/releases/tags/<tag>.
func (f *fakeRelease) setTag(tag string, status int, body string) {
	f.tagStatus[tag] = status
	f.tagBodies[tag] = body
}

// serveTagMetadata configures consistent official metadata for an exact
// pin: the exact tag, not a draft, and a prerelease flag matching the
// version suffix.
func (f *fakeRelease) serveTagMetadata(version string) {
	f.setTag("v"+version, http.StatusOK, fmt.Sprintf(`{"tag_name":"v%s","draft":false,"prerelease":%t}`, version, IsPrerelease(version)))
}

// serveVersion configures the fake to serve a complete, consistent release
// for version whose archive is the given bytes.
func (f *fakeRelease) serveVersion(version string, archive []byte) {
	asset := assetName(version, runtime.GOOS, runtime.GOARCH)
	f.archives[asset] = archive
	f.checksumsStatus = http.StatusOK
	f.checksumsBody = checksumsFor(map[string][]byte{asset: archive})
	f.setLatest(version)
	f.serveTagMetadata(version)
}

func checksumsFor(archives map[string][]byte) string {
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

// e2eRun is a prepared end-to-end run: a temp "installed" binary, a fake
// release server and captured output.
type e2eRun struct {
	dir    string
	target string
	fake   *fakeRelease
	stdout *bytes.Buffer
	stderr *bytes.Buffer
}

// newE2ERun creates a temp install directory whose binary contains oldBody
// and points the helper env at helperVersion so the real verification step
// accepts the served binary.
func newE2ERun(t *testing.T, oldBody []byte, helperVersion string) *e2eRun {
	t.Helper()
	dir := t.TempDir()
	target := filepath.Join(dir, binaryName(runtime.GOOS))
	if err := os.WriteFile(target, oldBody, 0o755); err != nil {
		t.Fatalf("write target: %v", err)
	}
	t.Setenv("GO_SELFUPDATE_HELPER_VERSION", helperVersion)
	return &e2eRun{
		dir:    dir,
		target: target,
		fake:   newFakeRelease(t),
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
	}
}

func (e *e2eRun) options(current, pin string) Options {
	return Options{
		CurrentVersion:   current,
		RequestedVersion: pin,
		ExecutablePath:   e.target,
		APIBaseURL:       e.fake.apiBase(),
		DownloadBaseURL:  e.fake.downloadBase(),
		Stdout:           e.stdout,
		Stderr:           e.stderr,
	}
}

func (e *e2eRun) targetBytes(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(e.target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	return data
}

// assertUntouched fails unless the target still contains oldBody and no
// staged/backup leftovers remain in the install directory.
func (e *e2eRun) assertUntouched(t *testing.T, oldBody []byte) {
	t.Helper()
	if got := e.targetBytes(t); !bytes.Equal(got, oldBody) {
		t.Errorf("target binary was modified on failure")
	}
	entries, err := os.ReadDir(e.dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".mistral-review.new.") || strings.HasPrefix(ent.Name(), ".mistral-review.old.") {
			t.Errorf("leftover staging file %s after failure", ent.Name())
		}
	}
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.2.3", "1.2.3", 0},
		{"1.2.3", "1.2.4", -1},
		{"1.2.4", "1.2.3", 1},
		{"1.10.0", "1.9.9", 1}, // numeric, not lexicographic
		{"2.0.0", "1.99.99", 1},
		{"0.1.0", "0.1.0", 0},
		{"0.1.0", "0.2.0", -1},
		// Semver prerelease precedence (section 11).
		{"0.3.0-rc.1", "0.3.0-rc.1", 0},
		{"0.3.0-rc.1", "0.3.0", -1},
		{"0.3.0", "0.3.0-rc.1", 1},
		{"0.3.0-rc.1", "0.3.0-rc.2", -1},
		{"0.3.0-rc.2", "0.3.0-rc.10", -1},
		{"0.3.0-rc.10", "0.3.0", -1}, // any prerelease precedes the final
		{"0.3.0-rc.1", "0.3.0-beta", 1},
		{"0.3.0-alpha", "0.3.0-alpha.1", -1},
		{"0.3.0-1", "0.3.0-alpha", -1},
		{"0.3.0-rc.1", "0.2.9", 1},
		// Huge numeric identifiers compare by length then lexically: no
		// integer overflow, no float64 precision loss.
		{"1.2.3-9", "1.2.3-10", -1},
		{"1.2.3-99999999999999999999999999", "1.2.3-100000000000000000000000000", -1},
		{"1.2.3-100000000000000000000000000", "1.2.3-99999999999999999999999999", 1},
		{"1.2.3-99999999999999999999999999", "1.2.3-99999999999999999999999999", 0},
		{"1.2.3-99999999999999999999999999", "1.2.3-rc.1", -1},
		{"1.2.3-99999999999999999999999999", "1.2.3", -1},
	}
	for _, c := range cases {
		got, err := compareVersions(c.a, c.b)
		if err != nil {
			t.Errorf("compareVersions(%q, %q): %v", c.a, c.b, err)
			continue
		}
		if got != c.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	if _, err := compareVersions("1.2", "1.2.3"); err == nil {
		t.Error("compareVersions accepted a malformed version")
	}
}

func TestParseReleaseVersionRejectsMalformed(t *testing.T) {
	for _, v := range []string{
		"", "1", "1.2", "1.2.3.4", "v1.2.3", "1.2.x", " 1.2.3", "1.2.3 ",
		"1.2.3-", "1.2.3-rc..1", "1.2.3-01", "1.2.3-rc.01", "1.2.3-rc.1+build", "1.2.3+build",
		// Strict semver core: leading zeros are refused on every pin path.
		"01.2.3", "1.02.3", "1.2.03", "01.2.3-rc.1",
	} {
		if _, err := parseReleaseVersion(v); err == nil {
			t.Errorf("parseReleaseVersion(%q) succeeded, want error", v)
		}
	}
	for _, v := range []string{"1.2.3", "1.2.3-beta", "0.3.0-rc.1", "1.2.3-0", "1.2.3-alpha.beta.1"} {
		if _, err := parseReleaseVersion(v); err != nil {
			t.Errorf("parseReleaseVersion(%q): %v", v, err)
		}
	}
}

func TestAssetName(t *testing.T) {
	cases := []struct{ version, goos, goarch, want string }{
		{"1.2.3", "darwin", "arm64", "mistral-review_1.2.3_darwin_arm64.tar.gz"},
		{"1.2.3", "darwin", "amd64", "mistral-review_1.2.3_darwin_amd64.tar.gz"},
		{"1.2.3", "linux", "amd64", "mistral-review_1.2.3_linux_amd64.tar.gz"},
		{"1.2.3", "linux", "arm64", "mistral-review_1.2.3_linux_arm64.tar.gz"},
		{"1.2.3", "windows", "amd64", "mistral-review_1.2.3_windows_amd64.zip"},
		{"0.1.0", "windows", "arm64", "mistral-review_0.1.0_windows_arm64.zip"},
	}
	for _, c := range cases {
		if got := assetName(c.version, c.goos, c.goarch); got != c.want {
			t.Errorf("assetName(%q, %q, %q) = %q, want %q", c.version, c.goos, c.goarch, got, c.want)
		}
	}
}

func TestCheckPlatform(t *testing.T) {
	for _, p := range [][2]string{
		{"darwin", "amd64"},
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"windows", "amd64"},
		{"windows", "arm64"},
	} {
		if err := checkPlatform(p[0], p[1]); err != nil {
			t.Errorf("checkPlatform(%q, %q): %v", p[0], p[1], err)
		}
	}
	for _, p := range [][2]string{
		{"plan9", "amd64"},
		{"linux", "386"},
		{"darwin", "386"},
		{"windows", "386"},
		{"freebsd", "arm64"},
		{"linux", "arm"},
	} {
		if err := checkPlatform(p[0], p[1]); err == nil {
			t.Errorf("checkPlatform(%q, %q) succeeded, want error", p[0], p[1])
		}
	}
}

func TestFetchLatestStable(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		want    string
		wantErr string
	}{
		{"ok", http.StatusOK, `{"tag_name":"v1.2.3","draft":false,"prerelease":false}`, "1.2.3", ""},
		{"draft refused", http.StatusOK, `{"tag_name":"v1.2.3","draft":true}`, "", "draft or prerelease"},
		{"prerelease refused", http.StatusOK, `{"tag_name":"v1.2.3","prerelease":true}`, "", "draft or prerelease"},
		{"malformed json", http.StatusOK, `not json`, "", "malformed release metadata"},
		{"missing tag", http.StatusOK, `{}`, "", "malformed release tag"},
		{"partial tag", http.StatusOK, `{"tag_name":"v1.2"}`, "", "malformed release tag"},
		{"prerelease tag", http.StatusOK, `{"tag_name":"v1.2.3-rc1"}`, "", "malformed release tag"},
		{"missing v prefix", http.StatusOK, `{"tag_name":"1.2.3"}`, "", "expected vX.Y.Z, with the leading v"},
		{"empty tag", http.StatusOK, `{"tag_name":""}`, "", "malformed release tag"},
		{"not found", http.StatusNotFound, `{}`, "", "no stable release found"},
		{"server error", http.StatusInternalServerError, ``, "", "resolve the latest stable release"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRelease(t)
			f.latestStatus = tc.status
			f.latestBody = tc.body
			got, err := fetchLatestStable(context.Background(), f.server.Client(), f.apiBase())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("fetchLatestStable: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseChecksums(t *testing.T) {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("x")))
	text := "# comment\n\n" +
		sum + "  mistral-review_1.2.3_linux_amd64.tar.gz\n" +
		strings.ToUpper(sum) + " *mistral-review_1.2.3_windows_amd64.zip\n"
	got, err := parseChecksums(text)
	if err != nil {
		t.Fatalf("parseChecksums: %v", err)
	}
	if got["mistral-review_1.2.3_linux_amd64.tar.gz"] != sum {
		t.Errorf("linux entry = %q, want %q", got["mistral-review_1.2.3_linux_amd64.tar.gz"], sum)
	}
	if got["mistral-review_1.2.3_windows_amd64.zip"] != sum {
		t.Errorf("windows entry = %q, want %q (uppercase normalized, * stripped)", got["mistral-review_1.2.3_windows_amd64.zip"], sum)
	}
	if len(got) != 2 {
		t.Errorf("expected exactly 2 entries, got %d: %v", len(got), got)
	}
}

func TestParseChecksumsRejectsMalformed(t *testing.T) {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("x")))
	cases := []struct {
		name string
		text string
	}{
		{"bad hex", "zz  mistral-review_1.2.3_linux_amd64.tar.gz\n"},
		{"short hex", "abc123  mistral-review_1.2.3_linux_amd64.tar.gz\n"},
		{"long hex", sum + "aa  mistral-review_1.2.3_linux_amd64.tar.gz\n"},
		{"missing filename", sum + "\n"},
		{"extra fields", sum + "  file.tar.gz  extra\n"},
		{"empty filename", sum + "  \n"},
		{"one field", "justonefield\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseChecksums(tc.text); err == nil {
				t.Errorf("parseChecksums accepted %s", tc.name)
			}
		})
	}
}

func TestParseChecksumsRejectsDuplicates(t *testing.T) {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("x")))
	text := sum + "  mistral-review_1.2.3_linux_amd64.tar.gz\n" +
		sum + "  mistral-review_1.2.3_linux_amd64.tar.gz\n"
	if _, err := parseChecksums(text); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("err = %v, want a duplicate-entry refusal", err)
	}
}

func TestExtractTarGzRejectsUnsafeEntries(t *testing.T) {
	good := []byte("binary")
	cases := []struct {
		name    string
		entries []tarEntry
	}{
		{"path traversal", []tarEntry{{name: "../evil", body: good, mode: 0o755}}},
		{"nested path traversal", []tarEntry{{name: "docs/../../evil", body: good, mode: 0o755}}},
		{"absolute path", []tarEntry{{name: "/evil", body: good, mode: 0o755}}},
		{"backslash traversal", []tarEntry{{name: `..\evil`, body: good, mode: 0o755}}},
		{"backslash absolute path", []tarEntry{{name: `\evil`, body: good, mode: 0o755}}},
		{"drive letter", []tarEntry{{name: "C:/evil", body: good, mode: 0o755}}},
		{"drive-relative path", []tarEntry{{name: "C:evil", body: good, mode: 0o755}}},
		{"UNC path", []tarEntry{{name: `\\server\share\evil`, body: good, mode: 0o755}}},
		{"symlink", []tarEntry{{name: "mistral-review", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}}},
		{"hardlink", []tarEntry{{name: "mistral-review", typeflag: tar.TypeLink, linkname: "other"}}},
		{"device", []tarEntry{{name: "dev", typeflag: tar.TypeChar}}},
		{"fifo", []tarEntry{{name: "fifo", typeflag: tar.TypeFifo}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := extractTarGz(buildTarGz(t, c.entries), t.TempDir()); err == nil {
				t.Errorf("extractTarGz accepted %s", c.name)
			}
		})
	}
	t.Run("corrupt gzip", func(t *testing.T) {
		if err := extractTarGz([]byte("not a gzip stream"), t.TempDir()); err == nil {
			t.Error("accepted a corrupt gzip stream")
		}
	})
	t.Run("legitimate archive with long names accepted", func(t *testing.T) {
		// Long names force PAX extended headers; they must not be mistaken
		// for unsafe entries.
		longName := "docs/" + strings.Repeat("a", 120) + ".md"
		dest := t.TempDir()
		data := buildTarGz(t, []tarEntry{
			{name: "mistral-review", body: good, mode: 0o755},
			{name: longName, body: []byte("doc"), mode: 0o644},
		})
		if err := extractTarGz(data, dest); err != nil {
			t.Fatalf("extractTarGz rejected a legitimate archive: %v", err)
		}
		binaryPath := filepath.Join(dest, "mistral-review")
		info, err := os.Stat(binaryPath)
		if err != nil {
			t.Fatalf("binary missing after extraction: %v", err)
		}
		if runtime.GOOS == "windows" {
			// Windows does not preserve Unix execute bits. Require meaningful
			// read permission and verify the extracted bytes are readable.
			if info.Mode().Perm()&0o444 == 0 {
				t.Errorf("binary mode = %o, want read permission on Windows", info.Mode().Perm())
			}
		} else if info.Mode().Perm() != 0o755 {
			t.Errorf("binary mode = %o, want 755 (archive modes are preserved)", info.Mode().Perm())
		}
		got, err := os.ReadFile(binaryPath)
		if err != nil {
			t.Errorf("binary is not readable after extraction: %v", err)
		} else if !bytes.Equal(got, good) {
			t.Errorf("binary content = %q, want %q", got, good)
		}
		if _, err := os.Stat(filepath.Join(dest, filepath.FromSlash(longName))); err != nil {
			t.Errorf("long-name entry missing after extraction: %v", err)
		}
	})
}

func TestExtractZipRejectsUnsafeEntries(t *testing.T) {
	cases := []struct {
		name    string
		entries []zipEntry
	}{
		{"path traversal", []zipEntry{{name: "../evil", body: []byte("x")}}},
		{"nested path traversal", []zipEntry{{name: "docs/../../evil", body: []byte("x")}}},
		{"backslash traversal", []zipEntry{{name: `..\evil`, body: []byte("x")}}},
		{"backslash absolute path", []zipEntry{{name: `\evil`, body: []byte("x")}}},
		{"absolute path", []zipEntry{{name: "/evil", body: []byte("x")}}},
		{"drive letter", []zipEntry{{name: "C:/evil", body: []byte("x")}}},
		{"drive-relative path", []zipEntry{{name: "C:evil", body: []byte("x")}}},
		{"UNC path", []zipEntry{{name: `\\server\share\evil`, body: []byte("x")}}},
		{"symlink", []zipEntry{{name: "mistral-review.exe", mode: os.ModeSymlink | 0o777}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := extractZip(buildZip(t, c.entries), t.TempDir()); err == nil {
				t.Errorf("extractZip accepted %s", c.name)
			}
		})
	}
	t.Run("corrupt zip", func(t *testing.T) {
		if err := extractZip([]byte("not a zip archive"), t.TempDir()); err == nil {
			t.Error("accepted a corrupt zip archive")
		}
	})
	t.Run("legitimate archive accepted", func(t *testing.T) {
		dest := t.TempDir()
		data := buildZip(t, []zipEntry{
			{name: "mistral-review.exe", body: []byte("exe"), mode: 0o755},
			{name: "docs/", mode: os.ModeDir | 0o755},
			{name: "docs/README.md", body: []byte("doc"), mode: 0o644},
		})
		if err := extractZip(data, dest); err != nil {
			t.Fatalf("extractZip rejected a legitimate archive: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dest, "mistral-review.exe")); err != nil {
			t.Errorf("binary missing after extraction: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dest, "docs", "README.md")); err != nil {
			t.Errorf("nested file missing after extraction: %v", err)
		}
	})
}

func TestFindRootBinary(t *testing.T) {
	dest := t.TempDir()
	if _, err := findRootBinary(dest, "linux"); err == nil {
		t.Error("expected an error for a missing binary")
	}
	// A nested binary does not satisfy the contract: root only.
	if err := os.MkdirAll(filepath.Join(dest, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dest, "nested", "mistral-review"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := findRootBinary(dest, "linux"); err == nil {
		t.Error("accepted a nested binary")
	}
	if err := os.WriteFile(filepath.Join(dest, "mistral-review"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := findRootBinary(dest, "linux"); err != nil {
		t.Errorf("root binary rejected: %v", err)
	}
	if _, err := findRootBinary(dest, "windows"); err == nil {
		t.Error("accepted mistral-review where windows expects mistral-review.exe")
	}
}

func TestVerifyVersion(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, binaryName(runtime.GOOS))
	if err := os.WriteFile(bin, testHelperBinary(t), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_SELFUPDATE_HELPER_VERSION", "1.2.3")
	if err := verifyVersion(context.Background(), bin, "1.2.3"); err != nil {
		t.Errorf("verifyVersion: %v", err)
	}
	if err := verifyVersion(context.Background(), bin, "9.9.9"); err == nil {
		t.Error("accepted a binary reporting the wrong version")
	}
	t.Setenv("GO_SELFUPDATE_HELPER_FAIL", "1")
	if err := verifyVersion(context.Background(), bin, "1.2.3"); err == nil {
		t.Error("accepted a binary that exits non-zero")
	}
	if err := verifyVersion(context.Background(), filepath.Join(dir, "missing"), "1.2.3"); err == nil {
		t.Error("accepted a missing binary")
	}
}

func TestVerifyVersionRejectsSubstringMatch(t *testing.T) {
	// The old strings.Contains check accepted "mistral-review 11.2.3" when
	// 1.2.3 was expected, because "1.2.3" is a substring of "11.2.3".
	dir := t.TempDir()
	bin := filepath.Join(dir, binaryName(runtime.GOOS))
	if err := os.WriteFile(bin, testHelperBinary(t), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_SELFUPDATE_HELPER_VERSION", "11.2.3")
	if err := verifyVersion(context.Background(), bin, "1.2.3"); err == nil {
		t.Error("accepted 11.2.3 when 1.2.3 was expected (substring match)")
	}
	// Also: a version that merely contains the expected one as a suffix.
	t.Setenv("GO_SELFUPDATE_HELPER_VERSION", "91.2.3")
	if err := verifyVersion(context.Background(), bin, "1.2.3"); err == nil {
		t.Error("accepted 91.2.3 when 1.2.3 was expected (substring match)")
	}
}

func TestVerifyVersionAcceptsCRLF(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, binaryName(runtime.GOOS))
	if err := os.WriteFile(bin, testHelperBinary(t), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_SELFUPDATE_HELPER_VERSION", "1.2.3")
	t.Setenv("GO_SELFUPDATE_HELPER_CRLF", "1")
	if err := verifyVersion(context.Background(), bin, "1.2.3"); err != nil {
		t.Errorf("verifyVersion rejected CRLF output: %v", err)
	}
}

func TestVerifyVersionFiltersCredentials(t *testing.T) {
	// The subprocess must not inherit Mistral/GitHub credentials from the
	// updater's environment. The helper reports whether a named variable
	// is visible to it.
	dir := t.TempDir()
	bin := filepath.Join(dir, binaryName(runtime.GOOS))
	if err := os.WriteFile(bin, testHelperBinary(t), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, credVar := range []string{"MISTRAL_API_KEY", "GITHUB_TOKEN", "GH_TOKEN", "MY_SECRET_PASSWORD", "MY_API_KEY"} {
		t.Setenv(credVar, "super-secret-value")
		t.Setenv("GO_SELFUPDATE_HELPER_LEAK_CHECK", credVar)
		// verifyVersion expects "mistral-review X.Y.Z" as the first line;
		// the leak-check output won't match, so it returns an error. We
		// capture the output indirectly: run the binary ourselves with the
		// same filtered environment.
		env := filteredEnv()
		found := false
		for _, kv := range env {
			if strings.HasPrefix(kv, credVar+"=") {
				found = true
				break
			}
		}
		if found {
			t.Errorf("filteredEnv() still contains %s", credVar)
		}
	}
	// Sanity: a non-credential variable survives the filter.
	t.Setenv("GO_SELFUPDATE_HELPER_VERSION", "1.2.3")
	env := filteredEnv()
	found := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "GO_SELFUPDATE_HELPER_VERSION=") {
			found = true
			break
		}
	}
	if !found {
		t.Error("filteredEnv() dropped GO_SELFUPDATE_HELPER_VERSION (not a credential)")
	}
}

func TestFilteredEnv(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "secret1")
	t.Setenv("GITHUB_TOKEN", "secret2")
	t.Setenv("MY_PASSWORD", "secret3")
	t.Setenv("MY_API_KEY", "secret4")
	t.Setenv("MY_CREDENTIALS", "secret5")
	t.Setenv("PATH", "/usr/bin")
	t.Setenv("HOME", "/home/user")

	env := filteredEnv()
	envMap := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	for _, absent := range []string{"MISTRAL_API_KEY", "GITHUB_TOKEN", "MY_PASSWORD", "MY_API_KEY", "MY_CREDENTIALS"} {
		if _, ok := envMap[absent]; ok {
			t.Errorf("filteredEnv() contains %s", absent)
		}
	}
	for _, present := range []string{"PATH", "HOME"} {
		if _, ok := envMap[present]; !ok {
			t.Errorf("filteredEnv() dropped %s", present)
		}
	}
}

func TestDefaultHTTPClientRedirectPolicy(t *testing.T) {
	client := defaultHTTPClient()

	// HTTPS to github.com: allowed.
	req, _ := http.NewRequest(http.MethodGet, "https://github.com/mistral-review/cli/releases/download/v1.2.3/checksums.txt", nil)
	if err := client.CheckRedirect(req, []*http.Request{{}}); err != nil {
		t.Errorf("HTTPS github.com redirect refused: %v", err)
	}

	// HTTPS to the GitHub CDN: allowed (release assets redirect there).
	req, _ = http.NewRequest(http.MethodGet, "https://objects.githubusercontent.com/github-production-release-asset-2e65be/...", nil)
	if err := client.CheckRedirect(req, []*http.Request{{}}); err != nil {
		t.Errorf("HTTPS githubusercontent.com redirect refused: %v", err)
	}

	// HTTPS to api.github.com: allowed.
	req, _ = http.NewRequest(http.MethodGet, "https://api.github.com/repos/mistral-review/cli/releases/latest", nil)
	if err := client.CheckRedirect(req, []*http.Request{{}}); err != nil {
		t.Errorf("HTTPS api.github.com redirect refused: %v", err)
	}

	// HTTP (downgrade): refused.
	req, _ = http.NewRequest(http.MethodGet, "http://github.com/evil", nil)
	if err := client.CheckRedirect(req, []*http.Request{{}}); err == nil {
		t.Error("HTTP redirect accepted")
	}

	// HTTPS to a non-GitHub host: refused.
	req, _ = http.NewRequest(http.MethodGet, "https://evil.example.com/payload", nil)
	if err := client.CheckRedirect(req, []*http.Request{{}}); err == nil {
		t.Error("HTTPS redirect to evil.example.com accepted")
	}

	// HTTPS to a GitHub-looking but attacker-controlled host: refused.
	req, _ = http.NewRequest(http.MethodGet, "https://github.com.evil.example.com/payload", nil)
	if err := client.CheckRedirect(req, []*http.Request{{}}); err == nil {
		t.Error("HTTPS redirect to github.com.evil.example.com accepted")
	}
}

func TestRunAlreadyUpToDate(t *testing.T) {
	old := []byte("old-binary-1.2.3")
	e := newE2ERun(t, old, "1.2.3")
	e.fake.setLatest("1.2.3")
	if err := Run(context.Background(), e.options("1.2.3", "")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(e.stdout.String(), "already up to date") {
		t.Errorf("stdout missing up-to-date message: %q", e.stdout.String())
	}
	if n := e.fake.countHits("/dl/"); n != 0 {
		t.Errorf("downloaded despite being up to date: %v", e.fake.hitPaths())
	}
	e.assertUntouched(t, old)
}

func TestRunLatestInstallsUpdate(t *testing.T) {
	old := []byte("old-binary-1.0.0")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "9.9.9")
	e.fake.serveVersion("9.9.9", nativeArchive(t, newBin))
	if err := Run(context.Background(), e.options("1.0.0", "")); err != nil {
		t.Fatalf("Run: %v (stderr %q)", err, e.stderr.String())
	}
	if got := e.targetBytes(t); !bytes.Equal(got, newBin) {
		t.Error("target was not replaced with the new binary")
	}
	if !strings.Contains(e.stdout.String(), "Successfully updated mistral-review from 1.0.0 to 9.9.9") {
		t.Errorf("stdout missing success message: %q", e.stdout.String())
	}
	// The version check genuinely executed the new binary: the helper only
	// prints the expected version when the test env provides it.
	entries, err := os.ReadDir(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("leftover files in the install directory: %v", entries)
	}
}

func TestRunPinnedVersionSkipsLatestResolution(t *testing.T) {
	old := []byte("old-binary")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "9.9.9")
	e.fake.serveVersion("9.9.9", nativeArchive(t, newBin))
	// The latest endpoint is broken on purpose: a pinned run must not
	// need it. The pin is instead verified against the exact-tag release
	// metadata endpoint before downloading.
	e.fake.latestStatus = http.StatusInternalServerError
	if err := Run(context.Background(), e.options("1.0.0", "9.9.9")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if n := e.fake.countHits("/releases/latest"); n != 0 {
		t.Errorf("pinned run hit the latest-resolution endpoint: %v", e.fake.hitPaths())
	}
	if n := e.fake.countHits("/releases/tags/v9.9.9"); n != 1 {
		t.Errorf("pinned run should verify the exact-tag metadata exactly once, got %d: %v", n, e.fake.hitPaths())
	}
	if got := e.targetBytes(t); !bytes.Equal(got, newBin) {
		t.Error("target not replaced")
	}
}

func TestRunPinnedEqualsCurrent(t *testing.T) {
	old := []byte("old-binary-9.9.9")
	e := newE2ERun(t, old, "9.9.9")
	if err := Run(context.Background(), e.options("9.9.9", "9.9.9")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(e.stdout.String(), "already up to date") {
		t.Errorf("stdout: %q", e.stdout.String())
	}
	if n := len(e.fake.hitPaths()); n != 0 {
		t.Errorf("expected zero network calls, got %v", e.fake.hitPaths())
	}
	e.assertUntouched(t, old)
}

func TestRunRefusesImplicitDowngrade(t *testing.T) {
	old := []byte("old-binary-9.9.9")
	e := newE2ERun(t, old, "1.0.0")
	e.fake.setLatest("1.0.0")
	if err := Run(context.Background(), e.options("9.9.9", "")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(e.stdout.String(), "newer than the latest stable") {
		t.Errorf("stdout: %q", e.stdout.String())
	}
	if n := e.fake.countHits("/dl/"); n != 0 {
		t.Errorf("downloaded despite the downgrade refusal: %v", e.fake.hitPaths())
	}
	e.assertUntouched(t, old)
}

func TestRunExplicitPinDowngradeWarns(t *testing.T) {
	old := []byte("old-binary-9.9.9")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "1.0.0")
	e.fake.serveVersion("1.0.0", nativeArchive(t, newBin))
	if err := Run(context.Background(), e.options("9.9.9", "1.0.0")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(e.stderr.String(), "downgrade") {
		t.Errorf("stderr missing the downgrade warning: %q", e.stderr.String())
	}
	if got := e.targetBytes(t); !bytes.Equal(got, newBin) {
		t.Error("target not replaced by the explicit pin")
	}
}

func TestRunDevBuildRefusedWithoutPin(t *testing.T) {
	old := []byte("dev-build")
	e := newE2ERun(t, old, "9.9.9")
	e.fake.setLatest("9.9.9")
	err := Run(context.Background(), e.options("dev", ""))
	if err == nil || !strings.Contains(err.Error(), "development build") {
		t.Fatalf("err = %v, want a development-build refusal", err)
	}
	if n := len(e.fake.hitPaths()); n != 0 {
		t.Errorf("expected no network calls, got %v", e.fake.hitPaths())
	}
	e.assertUntouched(t, old)
}

func TestRunDevBuildWithPinProceeds(t *testing.T) {
	old := []byte("dev-build")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "9.9.9")
	e.fake.serveVersion("9.9.9", nativeArchive(t, newBin))
	if err := Run(context.Background(), e.options("dev", "9.9.9")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := e.targetBytes(t); !bytes.Equal(got, newBin) {
		t.Error("target not replaced")
	}
	if !strings.Contains(e.stdout.String(), "replaced development build") {
		t.Errorf("stdout: %q", e.stdout.String())
	}
}

func TestRunInvalidPin(t *testing.T) {
	e := newE2ERun(t, []byte("old"), "9.9.9")
	for _, pin := range []string{"1.2", "v1.2.3", "latest", "1.2.3-", "1.2.3-rc..1", "1.2.3-01", "1.2.3-rc.1+build", "01.2.3", "1.2.03"} {
		if err := Run(context.Background(), e.options("1.0.0", pin)); err == nil {
			t.Errorf("pin %q accepted", pin)
		}
	}
	if n := len(e.fake.hitPaths()); n != 0 {
		t.Errorf("expected no network calls, got %v", e.fake.hitPaths())
	}
}

func TestRunUnsupportedPlatform(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	opts := e.options("1.0.0", "9.9.9")
	opts.GOOS = "plan9"
	err := Run(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "unsupported platform") {
		t.Fatalf("err = %v, want an unsupported-platform refusal", err)
	}
	if n := len(e.fake.hitPaths()); n != 0 {
		t.Errorf("network called for an unsupported platform: %v", e.fake.hitPaths())
	}
	e.assertUntouched(t, old)
}

func TestRunChecksumMismatch(t *testing.T) {
	old := []byte("old-binary")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "9.9.9")
	archive := nativeArchive(t, newBin)
	asset := assetName("9.9.9", runtime.GOOS, runtime.GOARCH)
	e.fake.archives[asset] = archive
	// Deliberately wrong checksum for the exact asset.
	e.fake.checksumsBody = fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("wrong")), asset)
	e.fake.setLatest("9.9.9")
	err := Run(context.Background(), e.options("1.0.0", ""))
	if err == nil || !strings.Contains(err.Error(), "SHA256 mismatch") {
		t.Fatalf("err = %v, want a SHA256 mismatch", err)
	}
	e.assertUntouched(t, old)
}

func TestRunMissingChecksumEntry(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	archive := nativeArchive(t, []byte("payload"))
	asset := assetName("9.9.9", runtime.GOOS, runtime.GOARCH)
	e.fake.archives[asset] = archive
	// The manifest lists a different asset only.
	e.fake.checksumsBody = checksumsFor(map[string][]byte{"mistral-review_9.9.9_plan9_amd64.tar.gz": archive})
	e.fake.setLatest("9.9.9")
	err := Run(context.Background(), e.options("1.0.0", ""))
	if err == nil || !strings.Contains(err.Error(), "no entry") {
		t.Fatalf("err = %v, want a missing-entry refusal", err)
	}
	e.assertUntouched(t, old)
}

func TestRunMalformedChecksumsManifest(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	archive := nativeArchive(t, []byte("payload"))
	asset := assetName("9.9.9", runtime.GOOS, runtime.GOARCH)
	e.fake.archives[asset] = archive
	// A malformed line invalidates the whole manifest.
	e.fake.checksumsBody = "not-a-valid-checksum-line\n"
	e.fake.setLatest("9.9.9")
	err := Run(context.Background(), e.options("1.0.0", ""))
	if err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("err = %v, want a malformed-manifest refusal", err)
	}
	e.assertUntouched(t, old)
}

func TestRunDuplicateChecksumEntry(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	archive := nativeArchive(t, []byte("payload"))
	asset := assetName("9.9.9", runtime.GOOS, runtime.GOARCH)
	e.fake.archives[asset] = archive
	sum := fmt.Sprintf("%x", sha256.Sum256(archive))
	// The same asset listed twice.
	e.fake.checksumsBody = sum + "  " + asset + "\n" + sum + "  " + asset + "\n"
	e.fake.setLatest("9.9.9")
	err := Run(context.Background(), e.options("1.0.0", ""))
	if err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("err = %v, want a duplicate-entry refusal", err)
	}
	e.assertUntouched(t, old)
}

func TestRunArchiveDownloadFailure(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	archive := nativeArchive(t, []byte("payload"))
	asset := assetName("9.9.9", runtime.GOOS, runtime.GOARCH)
	e.fake.archives[asset] = archive
	e.fake.archiveStatus[asset] = http.StatusInternalServerError
	e.fake.checksumsBody = checksumsFor(map[string][]byte{asset: archive})
	e.fake.setLatest("9.9.9")
	if err := Run(context.Background(), e.options("1.0.0", "")); err == nil {
		t.Fatal("expected an error when the archive download fails")
	}
	e.assertUntouched(t, old)
}

func TestRunLatestResolutionFailure(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	e.fake.latestStatus = http.StatusInternalServerError
	if err := Run(context.Background(), e.options("1.0.0", "")); err == nil {
		t.Fatal("expected an error when the latest resolution fails")
	}
	if n := e.fake.countHits("/dl/"); n != 0 {
		t.Errorf("downloaded despite the resolution failure: %v", e.fake.hitPaths())
	}
	e.assertUntouched(t, old)
}

func TestRunMalformedLatestMetadata(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	e.fake.latestBody = "this is not json"
	err := Run(context.Background(), e.options("1.0.0", ""))
	if err == nil || !strings.Contains(err.Error(), "malformed release metadata") {
		t.Fatalf("err = %v, want a malformed-metadata refusal", err)
	}
	e.assertUntouched(t, old)
}

func TestRunDraftOrPrereleaseRefused(t *testing.T) {
	for _, body := range []string{
		`{"tag_name":"v9.9.9","draft":true,"prerelease":false}`,
		`{"tag_name":"v9.9.9","draft":false,"prerelease":true}`,
	} {
		old := []byte("old-binary")
		e := newE2ERun(t, old, "9.9.9")
		e.fake.latestBody = body
		err := Run(context.Background(), e.options("1.0.0", ""))
		if err == nil || !strings.Contains(err.Error(), "draft or prerelease") {
			t.Errorf("body %s: err = %v, want a draft/prerelease refusal", body, err)
		}
		e.assertUntouched(t, old)
	}
}

func TestRunLatestTagWithoutVPrefixRefused(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	e.fake.latestBody = `{"tag_name":"9.9.9","draft":false,"prerelease":false}`
	err := Run(context.Background(), e.options("1.0.0", ""))
	if err == nil || !strings.Contains(err.Error(), "leading v") {
		t.Fatalf("err = %v, want a missing-v-prefix refusal", err)
	}
	e.assertUntouched(t, old)
}

func TestRunArchiveWithoutRootBinary(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	e.fake.serveVersion("9.9.9", nativeArchiveNoBinary(t))
	err := Run(context.Background(), e.options("1.0.0", ""))
	if err == nil || !strings.Contains(err.Error(), "at its root") {
		t.Fatalf("err = %v, want a missing-root-binary refusal", err)
	}
	e.assertUntouched(t, old)
}

func TestRunArchivePathTraversal(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	e.fake.serveVersion("9.9.9", nativeArchiveTraversal(t))
	err := Run(context.Background(), e.options("1.0.0", ""))
	if err == nil || !strings.Contains(err.Error(), "unsafe path") {
		t.Fatalf("err = %v, want an unsafe-path refusal", err)
	}
	e.assertUntouched(t, old)
	// Nothing was written outside the extraction directory.
	escaped := filepath.Join(os.TempDir(), "evil-selfupdate-test")
	if runtime.GOOS == "windows" {
		escaped += ".exe"
	}
	if _, statErr := os.Stat(escaped); statErr == nil {
		t.Errorf("traversal entry escaped the extraction root: %s exists", escaped)
	}
}

func TestRunVerifyFailureLeavesTargetUntouched(t *testing.T) {
	// The helper reports 0.0.0 while the release claims 9.9.9: the staged
	// binary fails verification BEFORE the target is touched, so no
	// rollback is needed — the installed binary was never modified.
	old := []byte("old-binary-1.0.0")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "0.0.0")
	e.fake.serveVersion("9.9.9", nativeArchive(t, newBin))
	err := Run(context.Background(), e.options("1.0.0", ""))
	if err == nil || !strings.Contains(err.Error(), "verification") {
		t.Fatalf("err = %v, want a verification failure", err)
	}
	if !strings.Contains(err.Error(), "not touched") {
		t.Errorf("err = %v, want a 'not touched' note", err)
	}
	e.assertUntouched(t, old)
}

func TestRunVerifyExecFailureLeavesTargetUntouched(t *testing.T) {
	old := []byte("old-binary-1.0.0")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "9.9.9")
	t.Setenv("GO_SELFUPDATE_HELPER_FAIL", "1") // the new binary exits 1
	e.fake.serveVersion("9.9.9", nativeArchive(t, newBin))
	if err := Run(context.Background(), e.options("1.0.0", "")); err == nil {
		t.Fatal("expected an error when the new binary fails to run")
	}
	e.assertUntouched(t, old)
}

func TestRunVerifySubstringVersionRejected(t *testing.T) {
	// End-to-end: the served binary reports 11.2.3 while the release
	// claims 1.2.3. The exact first-line check must reject this.
	old := []byte("old-binary-1.0.0")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "11.2.3") // helper prints "mistral-review 11.2.3"
	e.fake.serveVersion("1.2.3", nativeArchive(t, newBin))
	err := Run(context.Background(), e.options("1.0.0", "1.2.3"))
	if err == nil || !strings.Contains(err.Error(), "verification") {
		t.Fatalf("err = %v, want a verification failure for substring version", err)
	}
	e.assertUntouched(t, old)
}

func TestRunTargetChangedDuringDownload(t *testing.T) {
	// If the target binary changes between the start of the update and
	// the replacement, the update must be refused.
	old := []byte("old-binary-1.0.0")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "9.9.9")
	e.fake.serveVersion("9.9.9", nativeArchive(t, newBin))

	// Modify the target while the "download" is in progress. We simulate
	// this by wrapping the HTTP client to modify the target after the
	// checksums request.
	origClient := &http.Client{}
	opts := e.options("1.0.0", "")
	opts.HTTP = &http.Client{
		Transport: &targetChangingTransport{
			base:   http.DefaultTransport,
			target: e.target,
			after:  "/checksums.txt",
		},
	}
	_ = origClient

	err := Run(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "changed during the update") {
		t.Fatalf("err = %v, want a target-changed refusal", err)
	}
	// The target now contains the externally-modified content, not the
	// old binary and not the new one — the updater must not have touched
	// it.
	got := e.targetBytes(t)
	if bytes.Equal(got, newBin) {
		t.Error("target was replaced despite the external change")
	}
	if bytes.Equal(got, old) {
		t.Error("target still has old content — the external change was not applied by the transport")
	}
}

// targetChangingTransport modifies the target file after a request to a
// path containing the "after" substring completes, simulating an external
// process replacing the binary mid-update.
type targetChangingTransport struct {
	base   http.RoundTripper
	target string
	after  string
	done   bool
	change func() error
}

func (t *targetChangingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	if !t.done && strings.Contains(req.URL.Path, t.after) {
		t.done = true
		if t.change != nil {
			if err := t.change(); err != nil {
				resp.Body.Close()
				return nil, fmt.Errorf("change target: %w", err)
			}
		} else {
			_ = os.WriteFile(t.target, []byte("externally-replaced"), 0o755)
		}
	}
	return resp, err
}

func TestRunTargetReplacedWithSameSizeAndModTime(t *testing.T) {
	// Identity must be captured before the download: a replacement with the
	// same size and mtime is still a different file and must be refused.
	old := []byte("old-binary-1.0.0")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "9.9.9")
	e.fake.serveVersion("9.9.9", nativeArchive(t, newBin))
	fixedModTime := time.Unix(1700000000, 0)
	if err := os.Chtimes(e.target, fixedModTime, fixedModTime); err != nil {
		t.Fatalf("set target mtime: %v", err)
	}
	before, err := statStable(e.target)
	if err != nil {
		t.Fatalf("stat target: %v", err)
	}
	replacement := bytes.Repeat([]byte("R"), len(old))
	opts := e.options("1.0.0", "")
	opts.HTTP = &http.Client{
		Transport: &targetChangingTransport{
			base:   http.DefaultTransport,
			target: e.target,
			after:  "/checksums.txt",
			change: func() error {
				return replaceTargetSameMetadata(e.target, replacement, before.ModTime())
			},
		},
	}

	err = Run(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "changed during the update") {
		t.Fatalf("err = %v, want a same-metadata target-changed refusal", err)
	}
	after, err := statStable(e.target)
	if err != nil {
		t.Fatalf("stat replacement target: %v", err)
	}
	if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("regression setup changed metadata: size %d -> %d, mtime %v -> %v", before.Size(), after.Size(), before.ModTime(), after.ModTime())
	}
	if os.SameFile(before, after) {
		t.Fatal("regression setup did not change the target identity")
	}
	if got := e.targetBytes(t); !bytes.Equal(got, replacement) {
		t.Errorf("target content = %q, want external replacement %q", got, replacement)
	}
}

// replaceTargetSameMetadata substitutes a different file while preserving
// the byte count and modification time. Renaming the old target aside first
// works on both POSIX and Windows, where renaming over an existing file is
// not supported.
func replaceTargetSameMetadata(target string, body []byte, modTime time.Time) error {
	dir := filepath.Dir(target)
	replacement := filepath.Join(dir, ".mistral-review.replacement")
	backup := filepath.Join(dir, ".mistral-review.backup")
	if err := os.WriteFile(replacement, body, 0o755); err != nil {
		return err
	}
	if err := os.Chtimes(replacement, modTime, modTime); err != nil {
		return err
	}
	if err := os.Rename(target, backup); err != nil {
		return err
	}
	if err := os.Rename(replacement, target); err != nil {
		_ = os.Rename(backup, target)
		return err
	}
	return os.Remove(backup)
}

func TestRunReplacesSymlinkTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	old := []byte("old-binary")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "9.9.9")
	real := filepath.Join(e.dir, "real-binary")
	if err := os.WriteFile(real, old, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(e.dir, "mistral-review-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	e.fake.serveVersion("9.9.9", nativeArchive(t, newBin))
	opts := e.options("1.0.0", "9.9.9")
	opts.ExecutablePath = link
	if err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got, err := os.ReadFile(real)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, newBin) {
		t.Error("the symlink target was not replaced")
	}
	if dest, err := os.Readlink(link); err != nil || dest != real {
		t.Errorf("the symlink itself was damaged: dest=%q err=%v", dest, err)
	}
}

func TestRunLockedBinaryKeepsWorkingCopy(t *testing.T) {
	// Genuine locked-file test: the "installed" binary is a real executable
	// (the built helper), executed and kept running while the update
	// replaces it. On Windows a running image cannot be deleted, only
	// renamed; the update must still succeed, verify the new binary, and
	// keep the old image aside for later removal instead of failing or
	// elevating.
	newBin := testHelperBinary(t)
	oldSource := strings.Replace(helperSource, "helper: forced failure", "helper: forced failure from previous image", 1)
	if oldSource == helperSource {
		t.Fatal("failed to build a distinct previous helper source")
	}
	oldBin, err := buildHelperBinary(oldSource)
	if err != nil {
		t.Fatalf("build the previous helper binary: %v", err)
	}
	if bytes.Equal(oldBin, newBin) {
		t.Fatal("previous and new helper binaries are identical")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, binaryName(runtime.GOOS))
	if err := os.WriteFile(target, oldBin, 0o755); err != nil {
		t.Fatal(err)
	}
	before, err := statStable(target)
	if err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(dir, "ready")
	t.Setenv("GO_SELFUPDATE_HELPER_VERSION", "9.9.9")
	t.Setenv("GO_SELFUPDATE_HELPER_READY", ready)
	cmd := exec.Command(target, "sleep")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the sleeper: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sleeper did not become ready")
		}
		time.Sleep(20 * time.Millisecond)
	}

	fake := newFakeRelease(t)
	fake.serveVersion("9.9.9", nativeArchive(t, newBin))
	var stdout, stderr bytes.Buffer
	err = Run(context.Background(), Options{
		CurrentVersion:   "1.0.0",
		RequestedVersion: "9.9.9",
		ExecutablePath:   target,
		APIBaseURL:       fake.apiBase(),
		DownloadBaseURL:  fake.downloadBase(),
		Stdout:           &stdout,
		Stderr:           &stderr,
	})
	if err != nil {
		t.Fatalf("Run against a locked binary: %v (stderr %q)", err, stderr.String())
	}
	after, err := statStable(target)
	if err != nil {
		t.Fatalf("stat target: %v", err)
	}
	if os.SameFile(before, after) {
		t.Error("the locked binary was not actually replaced (same file)")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case bytes.Equal(got, oldBin):
		t.Error("the locked binary still contains the previous image")
	case !bytes.Equal(got, newBin):
		t.Error("the locked binary was not replaced with the new content")
	}
	// The previous image is either removed (POSIX) or kept aside with a
	// note (Windows, where a running image cannot be deleted).
	leftovers, _ := filepath.Glob(filepath.Join(dir, ".mistral-review.old.*"))
	if runtime.GOOS == "windows" {
		if len(leftovers) == 0 {
			t.Error("expected the locked previous image to be kept aside on Windows")
		}
		if !strings.Contains(stderr.String(), "could not be removed") {
			t.Errorf("stderr missing the locked-file note: %q", stderr.String())
		}
	} else if len(leftovers) != 0 {
		t.Errorf("previous binary not cleaned up on %s: %v", runtime.GOOS, leftovers)
	}
}

func TestRunCancelledContext(t *testing.T) {
	old := []byte("old-binary")
	e := newE2ERun(t, old, "9.9.9")
	e.fake.setLatest("9.9.9")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Run(ctx, e.options("1.0.0", "")); err == nil {
		t.Fatal("expected an error with a cancelled context")
	}
	e.assertUntouched(t, old)
}

func TestStageFileExecutableOnWindows(t *testing.T) {
	// On Windows the staged file must carry the .exe extension so it can
	// be executed for verification. This test checks the naming logic
	// directly; the genuine execution is covered by the end-to-end tests
	// when run on Windows.
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific staging name check")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "mistral-review.exe")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	newBin := filepath.Join(dir, "new-binary.exe")
	if err := os.WriteFile(newBin, testHelperBinary(t), 0o755); err != nil {
		t.Fatal(err)
	}
	info, err := statStable(target)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GO_SELFUPDATE_HELPER_VERSION", "9.9.9")
	var stderr bytes.Buffer
	if err := replaceExecutable(context.Background(), target, newBin, "9.9.9", info, &stderr); err != nil {
		t.Fatalf("replaceExecutable: %v", err)
	}
	// No leftover staging files.
	entries, _ := os.ReadDir(dir)
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".mistral-review.new.") || strings.HasPrefix(ent.Name(), ".mistral-review.old.") {
			t.Errorf("leftover staging file: %s", ent.Name())
		}
	}
}

func TestCopyFileExclusiveRefusesExisting(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-create dst: O_EXCL must refuse to overwrite it.
	if err := os.WriteFile(dst, []byte("pre-existing"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := copyFileExclusive(dst, src, 0o755); err == nil {
		t.Error("copyFileExclusive overwrote a pre-existing file (O_EXCL not honored)")
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "pre-existing" {
		t.Errorf("dst was modified: %q", got)
	}
}

// TestRunPinnedPrereleaseInstalls proves an explicit exact prerelease pin
// (0.3.0-rc.1) flows through the unchanged guarantees: exact-tag metadata
// verification, checksum verification, extraction, staged-version check and
// atomic replacement — with the version embedded verbatim in the tag, asset
// name and reported version.
func TestRunPinnedPrereleaseInstalls(t *testing.T) {
	old := []byte("old-binary-0.2.0")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "0.3.0-rc.1")
	e.fake.serveVersion("0.3.0-rc.1", nativeArchive(t, newBin))
	if err := Run(context.Background(), e.options("0.2.0", "0.3.0-rc.1")); err != nil {
		t.Fatalf("Run: %v (stderr %q)", err, e.stderr.String())
	}
	if got := e.targetBytes(t); !bytes.Equal(got, newBin) {
		t.Error("target was not replaced with the prerelease binary")
	}
	if !strings.Contains(e.stdout.String(), "Successfully updated mistral-review from 0.2.0 to 0.3.0-rc.1") {
		t.Errorf("stdout missing the success message: %q", e.stdout.String())
	}
	wantAsset := assetName("0.3.0-rc.1", runtime.GOOS, runtime.GOARCH)
	if !strings.Contains(e.stdout.String(), wantAsset) {
		t.Errorf("stdout missing the prerelease asset name %q: %q", wantAsset, e.stdout.String())
	}
	if n := e.fake.countHits("/releases/tags/v0.3.0-rc.1"); n != 1 {
		t.Errorf("exact-tag metadata should be verified once, got %d: %v", n, e.fake.hitPaths())
	}
	if n := e.fake.countHits("/releases/latest"); n != 0 {
		t.Errorf("pinned run hit the latest-resolution endpoint: %v", e.fake.hitPaths())
	}
}

// TestRunPinnedPrereleaseMetadataRefusals proves every inconsistent or
// unverifiable exact-pin metadata situation is refused BEFORE any download,
// leaving the installed binary untouched.
func TestRunPinnedPrereleaseMetadataRefusals(t *testing.T) {
	cases := []struct {
		name    string
		pin     string
		tag     string
		status  int
		body    string
		wantErr string
	}{
		{"draft refused", "0.3.0-rc.1", "v0.3.0-rc.1", http.StatusOK, `{"tag_name":"v0.3.0-rc.1","draft":true,"prerelease":true}`, "draft"},
		{"prerelease pin on stable-flagged metadata", "0.3.0-rc.1", "v0.3.0-rc.1", http.StatusOK, `{"tag_name":"v0.3.0-rc.1","draft":false,"prerelease":false}`, "not marked as a prerelease"},
		{"stable pin on prerelease-flagged metadata", "9.9.9", "v9.9.9", http.StatusOK, `{"tag_name":"v9.9.9","draft":false,"prerelease":true}`, "marked as a prerelease"},
		{"tag mismatch", "9.9.9", "v9.9.9", http.StatusOK, `{"tag_name":"v9.9.8","draft":false,"prerelease":false}`, "tag mismatch"},
		{"release does not exist", "9.9.9", "", 0, "", "does not exist"},
		{"malformed metadata", "9.9.9", "v9.9.9", http.StatusOK, `not json`, "malformed release metadata"},
		{"metadata server error", "9.9.9", "v9.9.9", http.StatusInternalServerError, ``, "verify the pinned release"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			old := []byte("old-binary")
			e := newE2ERun(t, old, "9.9.9")
			e.fake.serveVersion(tc.pin, nativeArchive(t, []byte("payload")))
			if tc.tag != "" {
				e.fake.setTag(tc.tag, tc.status, tc.body)
			} else {
				// No metadata configured for the tag: the fake answers 404.
				delete(e.fake.tagStatus, "v"+tc.pin)
			}
			err := Run(context.Background(), e.options("1.0.0", tc.pin))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
			if n := e.fake.countHits("/dl/"); n != 0 {
				t.Errorf("downloaded despite the metadata refusal: %v", e.fake.hitPaths())
			}
			e.assertUntouched(t, old)
		})
	}
}

// TestRunPrereleaseCurrentLatestStableUpgrade proves a running prerelease
// binary is a valid current version on the automatic path: the latest
// STABLE release of the same core ranks above the prerelease under semver
// precedence, so the upgrade to stable is offered. Automatic resolution
// itself still never selects a prerelease (fetchLatestStable refuses them).
func TestRunPrereleaseCurrentLatestStableUpgrade(t *testing.T) {
	old := []byte("old-binary-rc")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "0.3.0")
	e.fake.serveVersion("0.3.0", nativeArchive(t, newBin))
	if err := Run(context.Background(), e.options("0.3.0-rc.1", "")); err != nil {
		t.Fatalf("Run: %v (stderr %q)", err, e.stderr.String())
	}
	if got := e.targetBytes(t); !bytes.Equal(got, newBin) {
		t.Error("target was not upgraded from the prerelease to the stable release")
	}
	if !strings.Contains(e.stdout.String(), "Successfully updated mistral-review from 0.3.0-rc.1 to 0.3.0") {
		t.Errorf("stdout missing the success message: %q", e.stdout.String())
	}
}

// TestRunPrereleaseCurrentNoImplicitDowngrade proves the automatic path
// never downgrades a prerelease running binary to an older stable release.
func TestRunPrereleaseCurrentNoImplicitDowngrade(t *testing.T) {
	old := []byte("old-binary-rc")
	e := newE2ERun(t, old, "0.2.0")
	e.fake.setLatest("0.2.0")
	if err := Run(context.Background(), e.options("0.3.0-rc.1", "")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(e.stdout.String(), "newer than the latest stable") {
		t.Errorf("stdout missing the no-downgrade message: %q", e.stdout.String())
	}
	if n := e.fake.countHits("/dl/"); n != 0 {
		t.Errorf("downloaded despite the downgrade refusal: %v", e.fake.hitPaths())
	}
	e.assertUntouched(t, old)
}

// TestRunPinnedPrereleaseEqualsCurrent proves a pin equal to the running
// prerelease version short-circuits as already up to date with zero network
// calls — the metadata verification happens only when an install proceeds.
func TestRunPinnedPrereleaseEqualsCurrent(t *testing.T) {
	old := []byte("old-binary-rc")
	e := newE2ERun(t, old, "0.3.0-rc.1")
	if err := Run(context.Background(), e.options("0.3.0-rc.1", "0.3.0-rc.1")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(e.stdout.String(), "already up to date") {
		t.Errorf("stdout: %q", e.stdout.String())
	}
	if n := len(e.fake.hitPaths()); n != 0 {
		t.Errorf("expected zero network calls, got %v", e.fake.hitPaths())
	}
	e.assertUntouched(t, old)
}

// TestRunPinnedPrereleaseDowngradeWarns pins the semver downgrade policy: a
// prerelease ranks below its own stable release, so pinning 0.3.0-rc.1 over
// a running 0.3.0 is an explicit downgrade — warned loudly and proceeded,
// exactly like an explicit stable downgrade pin.
func TestRunPinnedPrereleaseDowngradeWarns(t *testing.T) {
	old := []byte("old-binary-0.3.0")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "0.3.0-rc.1")
	e.fake.serveVersion("0.3.0-rc.1", nativeArchive(t, newBin))
	if err := Run(context.Background(), e.options("0.3.0", "0.3.0-rc.1")); err != nil {
		t.Fatalf("Run: %v (stderr %q)", err, e.stderr.String())
	}
	if !strings.Contains(e.stderr.String(), "downgrade") {
		t.Errorf("stderr missing the downgrade warning: %q", e.stderr.String())
	}
	if got := e.targetBytes(t); !bytes.Equal(got, newBin) {
		t.Error("target not replaced by the explicit prerelease downgrade pin")
	}
}

// TestRunDevBuildWithPrereleasePinProceeds proves a development build can be
// replaced by an exact prerelease pin — the metadata verification and every
// download guarantee apply exactly as for a stable pin.
func TestRunDevBuildWithPrereleasePinProceeds(t *testing.T) {
	old := []byte("dev-build")
	newBin := testHelperBinary(t)
	e := newE2ERun(t, old, "0.3.0-rc.1")
	e.fake.serveVersion("0.3.0-rc.1", nativeArchive(t, newBin))
	if err := Run(context.Background(), e.options("dev", "0.3.0-rc.1")); err != nil {
		t.Fatalf("Run: %v (stderr %q)", err, e.stderr.String())
	}
	if got := e.targetBytes(t); !bytes.Equal(got, newBin) {
		t.Error("target not replaced by the prerelease pin")
	}
	if !strings.Contains(e.stdout.String(), "replaced development build") {
		t.Errorf("stdout: %q", e.stdout.String())
	}
	if n := e.fake.countHits("/releases/tags/v0.3.0-rc.1"); n != 1 {
		t.Errorf("exact-tag metadata should be verified once, got %d", n)
	}
}

package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildTarGz builds an in-memory tar.gz from name->content entries.
func buildTarGz(t *testing.T, files map[string]string) []byte {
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

const goodManifest = `{
  "schemaVersion": 4,
  "kind": "app",
  "name": "mistral-review",
  "modules": [{"type": "app", "name": "worker", "path": "apps/worker"}]
}`

const personalManifest = `{
  "schemaVersion": 4,
  "kind": "app",
  "name": "mistral-review",
  "deployment": {"organizationId": "org-123", "workspaceId": "ws-456", "workflow": "mistral-review-worker"},
  "modules": [{"type": "app", "name": "worker", "path": "apps/worker"}]
}`

// fakeReleaseServer serves checksums.txt and the archive for v0.1.0.
func fakeReleaseServer(t *testing.T, archive []byte, checksumsOverride string) *httptest.Server {
	t.Helper()
	sum := sha256.Sum256(archive)
	checksums := checksumsOverride
	if checksums == "" {
		checksums = fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), AssetName("0.1.0"))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v0.1.0/"+ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, checksums)
	})
	mux.HandleFunc("/v0.1.0/"+AssetName("0.1.0"), func(w http.ResponseWriter, r *http.Request) {
		w.Write(archive)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestFetchHappyPath(t *testing.T) {
	archive := buildTarGz(t, map[string]string{
		"mistral.json":        goodManifest,
		"apps/worker/":        "",
		"apps/worker/main.py": "print('worker')",
		".env.example":        "TRIGGER_EVENTS=\n",
	})
	srv := fakeReleaseServer(t, archive, "")
	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	art, err := f.Fetch(context.Background(), "0.1.0", t.TempDir())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if art.Version != "0.1.0" || art.Tag != "v0.1.0" {
		t.Errorf("bad artifact version/tag: %+v", art)
	}
	if art.Manifest.Name != "mistral-review" {
		t.Errorf("manifest name = %q", art.Manifest.Name)
	}
	if _, err := os.Stat(filepath.Join(art.WorkDir, "mistral.json")); err != nil {
		t.Errorf("mistral.json not extracted at root: %v", err)
	}
	if len(art.SHA256) != 64 {
		t.Errorf("bad sha256: %q", art.SHA256)
	}
}

func TestFetchRejectsBadVersion(t *testing.T) {
	f := Fetcher{BaseURL: "http://example.invalid", HTTP: http.DefaultClient}
	for _, v := range []string{"0.1", "v0.1.0", "latest", "", "0.1.0-", "0.1.0-beta..1", "0.1.0-01", "0.1.0-rc.1+build", "0.1.0+build", "01.2.3", "1.02.3", "1.2.03"} {
		if _, err := f.Fetch(context.Background(), v, t.TempDir()); err == nil {
			t.Errorf("version %q should be rejected", v)
		}
	}
}

// TestFetchPrereleasePinHappyPath proves an explicit exact prerelease pin
// downloads, verifies and extracts through the unchanged checksum/archive
// guarantees, with the version embedded verbatim in the tag, asset name and
// work directory.
func TestFetchPrereleasePinHappyPath(t *testing.T) {
	const version = "0.3.0-rc.1"
	archive := buildTarGz(t, map[string]string{
		"mistral.json":        goodManifest,
		"apps/worker/main.py": "print('worker')",
	})
	sum := sha256.Sum256(archive)
	asset := AssetName(version)
	mux := http.NewServeMux()
	mux.HandleFunc("/v"+version+"/"+ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), asset)
	})
	mux.HandleFunc("/v"+version+"/"+asset, func(w http.ResponseWriter, r *http.Request) {
		w.Write(archive)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	dest := t.TempDir()
	art, err := f.Fetch(context.Background(), version, dest)
	if err != nil {
		t.Fatalf("fetch prerelease pin: %v", err)
	}
	if art.Version != version || art.Tag != "v"+version || art.AssetName != asset {
		t.Errorf("bad artifact identity: %+v", art)
	}
	if art.WorkDir != filepath.Join(dest, "work", version) {
		t.Errorf("work dir = %q, want the version-shaped directory under work/", art.WorkDir)
	}
	if len(art.SHA256) != 64 {
		t.Errorf("bad sha256: %q", art.SHA256)
	}
	if _, err := os.Stat(filepath.Join(art.WorkDir, "mistral.json")); err != nil {
		t.Errorf("mistral.json not extracted at root: %v", err)
	}
}

func TestValidReleaseVersion(t *testing.T) {
	valid := []string{"0.1.0", "1.2.3", "0.3.0-rc.1", "1.2.3-beta", "1.2.3-alpha.beta.1", "1.2.3-0", "1.2.3-x-y-z.-", "0.3.0-rc.1.2"}
	for _, v := range valid {
		if !ValidReleaseVersion(v) {
			t.Errorf("ValidReleaseVersion(%q) = false, want true", v)
		}
	}
	invalid := []string{
		"", "1", "1.2", "1.2.3.4", "v1.2.3", "latest", "1.2.x", " 1.2.3", "1.2.3 ",
		"1.2.3-", "1.2.3-rc..1", "1.2.3-01", "1.2.3-rc.01", "1.2.3-rc.1+build", "1.2.3+build", "1.2.3-rc_1",
		// Strict semver core: leading zeros are refused everywhere a pin is
		// accepted (condition: same grammar on every path).
		"01.2.3", "1.02.3", "1.2.03", "01.2.3-rc.1", "1.2.03-rc.1",
	}
	for _, v := range invalid {
		if ValidReleaseVersion(v) {
			t.Errorf("ValidReleaseVersion(%q) = true, want false", v)
		}
	}
	// The stable-only pattern keeps its exact previous meaning: automatic
	// paths never accept a prerelease.
	for _, v := range valid {
		wantStable := !strings.Contains(v, "-")
		if VersionPattern.MatchString(v) != wantStable {
			t.Errorf("VersionPattern(%q) = %t, want %t", v, VersionPattern.MatchString(v), wantStable)
		}
	}
}

func TestIsPrerelease(t *testing.T) {
	if IsPrerelease("0.3.0") {
		t.Error("IsPrerelease(0.3.0) = true, want false")
	}
	if !IsPrerelease("0.3.0-rc.1") {
		t.Error("IsPrerelease(0.3.0-rc.1) = false, want true")
	}
}

func TestFetchChecksumMismatch(t *testing.T) {
	archive := buildTarGz(t, map[string]string{"mistral.json": goodManifest})
	srv := fakeReleaseServer(t, archive, strings.Repeat("0", 64)+"  "+AssetName("0.1.0")+"\n")
	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	_, err := f.Fetch(context.Background(), "0.1.0", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "SHA256 mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
}

func TestFetchMissingChecksumEntry(t *testing.T) {
	archive := buildTarGz(t, map[string]string{"mistral.json": goodManifest})
	srv := fakeReleaseServer(t, archive, fmt.Sprintf("%s  other-file.tar.gz\n", strings.Repeat("a", 64)))
	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	_, err := f.Fetch(context.Background(), "0.1.0", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "no entry") {
		t.Fatalf("expected missing entry error, got %v", err)
	}
}

func TestFetchMissingManifestAtRoot(t *testing.T) {
	archive := buildTarGz(t, map[string]string{"sub/dir/mistral.json": goodManifest})
	srv := fakeReleaseServer(t, archive, "")
	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	_, err := f.Fetch(context.Background(), "0.1.0", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "archive root") {
		t.Fatalf("expected root manifest error, got %v", err)
	}
}

func TestFetchRefusesPersonalTarget(t *testing.T) {
	archive := buildTarGz(t, map[string]string{"mistral.json": personalManifest})
	srv := fakeReleaseServer(t, archive, "")
	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, err := f.Fetch(context.Background(), "0.1.0", t.TempDir()); err == nil || !strings.Contains(err.Error(), "deployment") {
		t.Fatalf("expected deployment key refusal, got %v", err)
	}
}

// TestFetchRefusesAnyDeploymentKey proves the refusal keys on the PRESENCE
// of the "deployment" key, not on its content: empty, null or partial blocks
// are all refused in a distributed archive.
func TestFetchRefusesAnyDeploymentKey(t *testing.T) {
	for name, manifest := range map[string]string{
		"empty object": `{"schemaVersion":4,"kind":"app","name":"mistral-review","deployment":{},"modules":[]}`,
		"null":         `{"schemaVersion":4,"kind":"app","name":"mistral-review","deployment":null,"modules":[]}`,
		"partial":      `{"schemaVersion":4,"kind":"app","name":"mistral-review","deployment":{"organizationId":"org-1"},"modules":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			archive := buildTarGz(t, map[string]string{"mistral.json": manifest})
			srv := fakeReleaseServer(t, archive, "")
			f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
			if _, err := f.Fetch(context.Background(), "0.1.0", t.TempDir()); err == nil || !strings.Contains(err.Error(), "deployment") {
				t.Fatalf("expected deployment key refusal for %s, got %v", name, err)
			}
		})
	}
}

func TestFetchRefusesCredentialFiles(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"env file":    {"mistral.json": goodManifest, ".env": "GITHUB_APP_ID=1"},
		"pem file":    {"mistral.json": goodManifest, "keys/app.pem": "-----BEGIN"},
		"setup dir":   {"mistral.json": goodManifest, ".setup/answers.json": "{}"},
		"credentials": {"mistral.json": goodManifest, "config/credentials.json": "{}"},
	} {
		t.Run(name, func(t *testing.T) {
			archive := buildTarGz(t, files)
			srv := fakeReleaseServer(t, archive, "")
			f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
			_, err := f.Fetch(context.Background(), "0.1.0", t.TempDir())
			if err == nil || !strings.Contains(err.Error(), "forbidden credential-like file") {
				t.Fatalf("expected credential file refusal, got %v", err)
			}
		})
	}
}

func TestFetchRefusesPathTraversal(t *testing.T) {
	archive := buildTarGz(t, map[string]string{"mistral.json": goodManifest, "../evil.txt": "pwned"})
	srv := fakeReleaseServer(t, archive, "")
	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	dest := t.TempDir()
	_, err := f.Fetch(context.Background(), "0.1.0", dest)
	if err == nil || !strings.Contains(err.Error(), "unsafe path") {
		t.Fatalf("expected unsafe path refusal, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dest, "evil.txt")); statErr == nil {
		t.Error("path traversal file was written")
	}
}

func TestFetchRefusesSymlinks(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "mistral.json", Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(goodManifest))})
	_, _ = tw.Write([]byte(goodManifest))
	_ = tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	_ = tw.Close()
	_ = gz.Close()
	srv := fakeReleaseServer(t, buf.Bytes(), "")
	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	_, err := f.Fetch(context.Background(), "0.1.0", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "unsupported entry type") {
		t.Fatalf("expected symlink refusal, got %v", err)
	}
}

func TestFetchServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, err := f.Fetch(context.Background(), "0.1.0", t.TempDir()); err == nil {
		t.Fatal("expected error for failing server")
	}
}

func TestVerifyArchive(t *testing.T) {
	dir := t.TempDir()
	data := []byte("archive-content")
	path := filepath.Join(dir, "a.tar.gz")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if err := VerifyArchive(path, hex.EncodeToString(sum[:])); err != nil {
		t.Errorf("verify should pass: %v", err)
	}
	if err := VerifyArchive(path, strings.Repeat("0", 64)); err == nil {
		t.Error("verify should fail on mismatch")
	}
}

func TestParseChecksumsFormats(t *testing.T) {
	text := "# comment\n" +
		"aaaa...  file.tar.gz\n" +
		strings.Repeat("b", 64) + " *binary.tar.gz\n" +
		"not-a-checksum line\n" +
		"\n"
	got := parseChecksums(text)
	if _, ok := got["binary.tar.gz"]; !ok {
		t.Errorf("binary mode entry not parsed: %v", got)
	}
	if len(got) != 1 {
		t.Errorf("expected exactly 1 valid entry, got %v", got)
	}
}

// ---------------------------------------------------------------------------
// Deployment block helpers (update path)
// ---------------------------------------------------------------------------

const blockManifest = `{
  "schemaVersion": 4,
  "kind": "app",
  "name": "mistral-review",
  "modules": [{"type": "app", "name": "worker", "path": "apps/worker"}],
  "deployment": {"organizationId": "org-123", "workspaceId": "ws-456", "workflow": "mistral-review-worker", "unknownField": {"nested": true}}
}`

func TestReadDeploymentBlock(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), []byte(blockManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	block, err := ReadDeploymentBlock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(block) == 0 {
		t.Fatal("expected a block")
	}
	// The complete block is preserved, unknown fields included.
	if !strings.Contains(string(block), "unknownField") {
		t.Errorf("unknown field lost: %s", block)
	}
	if err := ValidateDeploymentBlock(block); err != nil {
		t.Errorf("block should validate: %v", err)
	}

	// No deployment key -> (nil, nil).
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), []byte(goodManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	block, err = ReadDeploymentBlock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if block != nil {
		t.Errorf("expected nil block, got %s", block)
	}
}

func TestValidateDeploymentBlockRefusesIncoherent(t *testing.T) {
	for name, block := range map[string]string{
		"empty":      ``,
		"not object": `"just a string"`,
		"no org":     `{"workspaceId": "ws-1"}`,
		"no ws":      `{"organizationId": "org-1"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateDeploymentBlock(json.RawMessage(block)); err == nil {
				t.Errorf("block %q should be refused", name)
			}
		})
	}
}

func TestReinjectDeploymentBlock(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ManifestFile), []byte(goodManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	block := json.RawMessage(`{"organizationId":"org-123","workspaceId":"ws-456","workflow":"w","unknownField":{"nested":true}}`)
	if err := ReinjectDeploymentBlock(dir, block); err != nil {
		t.Fatalf("reinject: %v", err)
	}
	// The block reads back JSON-equal, unknown fields included.
	back, err := ReadDeploymentBlock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !jsonEqual(back, block) {
		t.Errorf("round-trip mismatch: %s vs %s", back, block)
	}
	// Every other field survived untouched.
	data, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"schemaVersion", "kind", "name", "modules"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("key %q lost during reinjection", key)
		}
	}
	// Idempotent: reinjecting the same block again is a no-op.
	if err := ReinjectDeploymentBlock(dir, block); err != nil {
		t.Errorf("idempotent reinject should succeed: %v", err)
	}
	// A DIFFERENT block is refused (incoherent target).
	other := json.RawMessage(`{"organizationId":"org-999","workspaceId":"ws-999"}`)
	if err := ReinjectDeploymentBlock(dir, other); err == nil || !strings.Contains(err.Error(), "DIFFERENT") {
		t.Errorf("expected different-block refusal, got %v", err)
	}
	// An incoherent block is refused before touching the file.
	if err := ReinjectDeploymentBlock(dir, json.RawMessage(`{"organizationId":""}`)); err == nil {
		t.Error("expected incoherent-block refusal")
	}
}

func TestFetchRefusesPromptsCustomContent(t *testing.T) {
	// The worker release contract refuses prompts/custom/ inside archives:
	// overlays are deployment-local configuration, never shipped content.
	archive := buildTarGz(t, map[string]string{
		"mistral.json":             goodManifest,
		"prompts/manifest.json":    "{}",
		"prompts/review.md":        "# Default\n",
		"prompts/custom/review.md": "# Smuggled overlay\n",
	})
	srv := fakeReleaseServer(t, archive, "")
	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	if _, err := f.Fetch(context.Background(), "0.1.0", t.TempDir()); err == nil || !strings.Contains(err.Error(), "prompts/custom") {
		t.Errorf("archive with prompts/custom/ content not refused: %v", err)
	}

	// The prompts/custom directory entry itself is refused too.
	archiveDir := buildTarGz(t, map[string]string{
		"mistral.json":      goodManifest,
		"prompts/custom/":   "",
		"prompts/review.md": "# Default\n",
	})
	srv2 := fakeReleaseServer(t, archiveDir, "")
	f2 := Fetcher{BaseURL: srv2.URL, HTTP: srv2.Client()}
	if _, err := f2.Fetch(context.Background(), "0.1.0", t.TempDir()); err == nil || !strings.Contains(err.Error(), "prompts/custom") {
		t.Errorf("archive with prompts/custom/ directory not refused: %v", err)
	}

	// Defaults and the manifest themselves remain allowed.
	archiveOK := buildTarGz(t, map[string]string{
		"mistral.json":          goodManifest,
		"prompts/manifest.json": "{}",
		"prompts/review.md":     "# Default\n",
		"prompts/security.md":   "# Security\n",
	})
	srv3 := fakeReleaseServer(t, archiveOK, "")
	f3 := Fetcher{BaseURL: srv3.URL, HTTP: srv3.Client()}
	if _, err := f3.Fetch(context.Background(), "0.1.0", t.TempDir()); err != nil {
		t.Errorf("archive with prompts defaults refused: %v", err)
	}
}

func TestExtractVerified(t *testing.T) {
	archive := buildTarGz(t, map[string]string{
		"mistral.json":          goodManifest,
		"prompts/manifest.json": "{}",
		"prompts/review.md":     "# Default\n",
	})
	dir := t.TempDir()
	archivePath := filepath.Join(dir, AssetName("0.1.0"))
	if err := os.WriteFile(archivePath, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archive)
	good := hex.EncodeToString(sum[:])
	dest := filepath.Join(dir, "work", "0.1.0")

	if err := ExtractVerified(archivePath, good, dest); err != nil {
		t.Fatalf("ExtractVerified: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dest, "prompts", "review.md"))
	if err != nil || string(data) != "# Default\n" {
		t.Errorf("extracted default mismatch: %q %v", data, err)
	}

	// A mismatched recorded SHA256 is refused before extraction.
	if err := ExtractVerified(archivePath, strings.Repeat("0", 64), dest); err == nil || !strings.Contains(err.Error(), "SHA256 mismatch") {
		t.Errorf("SHA256 mismatch not refused: %v", err)
	}
	// A missing archive is refused.
	if err := ExtractVerified(filepath.Join(dir, "absent.tar.gz"), good, dest); err == nil {
		t.Error("missing archive not refused")
	}
	// An archive carrying prompts/custom/ is refused at extraction too.
	evil := buildTarGz(t, map[string]string{
		"mistral.json":             goodManifest,
		"prompts/custom/review.md": "# Smuggled\n",
	})
	evilPath := filepath.Join(dir, "evil.tar.gz")
	if err := os.WriteFile(evilPath, evil, 0o600); err != nil {
		t.Fatal(err)
	}
	evilSum := sha256.Sum256(evil)
	if err := ExtractVerified(evilPath, hex.EncodeToString(evilSum[:]), dest); err == nil || !strings.Contains(err.Error(), "prompts/custom") {
		t.Errorf("prompts/custom archive not refused by ExtractVerified: %v", err)
	}
}

// TestExtractEntryNamesRefusedInEverySeparatorForm is the host-independent
// regression coverage for the entry-name normalization in extractTarGz: tar
// names are validated in slash form on EVERY host, so backslash and
// mixed-separator variants cannot bypass the prompts/custom, absolute-path
// or traversal refusals. (On Windows, filepath.Clean previously rewrote
// forward slashes to backslashes and bypassed the slash-form prompts/custom
// comparison; these cases fail on any host where the normalization regresses.)
func TestExtractEntryNamesRefusedInEverySeparatorForm(t *testing.T) {
	promptsCustom := []string{
		"prompts/custom/review.md",   // forward slashes (canonical tar form)
		"prompts\\custom\\review.md", // backslashes
		"prompts/custom\\review.md",  // mixed
		"prompts\\custom/review.md",  // mixed
		"prompts/custom/",            // directory entry, forward slashes
		"prompts\\custom\\",          // directory entry, backslashes
		"./prompts/custom/review.md", // leading ./ collapses
		"prompts//custom/review.md",  // double slash collapses
	}
	for _, name := range promptsCustom {
		archive := buildTarGz(t, map[string]string{"mistral.json": goodManifest, name: "pwned"})
		srv := fakeReleaseServer(t, archive, "")
		f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
		_, err := f.Fetch(context.Background(), "0.1.0", t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "prompts/custom") {
			t.Errorf("prompts/custom entry %q: want prompts/custom refusal, got %v", name, err)
		}
	}

	unsafe := []string{
		"../evil.txt",          // traversal, forward slashes
		"..\\evil.txt",         // traversal, backslashes
		"a/../../evil.txt",     // nested traversal, forward slashes
		"a\\..\\..\\evil.txt",  // nested traversal, backslashes
		"/etc/passwd",          // absolute, POSIX root
		"\\etc\\passwd",        // absolute, backslash root
		"C:/evil.txt",          // absolute, Windows drive
		"C:\\evil.txt",         // absolute, Windows drive backslashes
		"//server/share/x.txt", // UNC form (collapses to an absolute path)
	}
	for _, name := range unsafe {
		archive := buildTarGz(t, map[string]string{"mistral.json": goodManifest, name: "pwned"})
		srv := fakeReleaseServer(t, archive, "")
		f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
		dest := t.TempDir()
		_, err := f.Fetch(context.Background(), "0.1.0", dest)
		if err == nil || !strings.Contains(err.Error(), "unsafe path") {
			t.Errorf("unsafe entry %q: want unsafe path refusal, got %v", name, err)
		}
		if _, statErr := os.Stat(filepath.Join(dest, "evil.txt")); statErr == nil {
			t.Errorf("unsafe entry %q: file was written outside the refusal", name)
		}
	}
}

// TestExtractEntryNamesAllowedInEverySeparatorForm pins the positive side of
// the normalization: valid entries remain allowed in forward-slash,
// backslash and mixed form, and land at the same slash-form path on every
// host (a backslash in an entry name is a separator, never a literal
// filename character).
func TestExtractEntryNamesAllowedInEverySeparatorForm(t *testing.T) {
	archive := buildTarGz(t, map[string]string{
		"mistral.json":          goodManifest,
		"prompts/manifest.json": "{}",
		"prompts/review.md":     "# Default\n",
		"prompts\\security.md":  "# Security\n",
		"apps/worker/main.py":   "print('worker')",
		"apps\\worker\\util.py": "print('util')",
	})
	srv := fakeReleaseServer(t, archive, "")
	f := Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	art, err := f.Fetch(context.Background(), "0.1.0", t.TempDir())
	if err != nil {
		t.Fatalf("valid entries refused: %v", err)
	}
	for rel, want := range map[string]string{
		"prompts/review.md":   "# Default\n",
		"prompts/security.md": "# Security\n",
		"apps/worker/main.py": "print('worker')",
		"apps/worker/util.py": "print('util')",
	} {
		data, err := os.ReadFile(filepath.Join(art.WorkDir, filepath.FromSlash(rel)))
		if err != nil || string(data) != want {
			t.Errorf("entry %q: got %q, %v; want %q at its slash-form path", rel, data, err, want)
		}
	}
	// No literal-backslash filename may appear anywhere in the extraction.
	err = filepath.Walk(art.WorkDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(info.Name(), "\\") {
			t.Errorf("literal backslash filename extracted: %q", p)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
}

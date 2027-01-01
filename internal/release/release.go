// Package release downloads and verifies versioned worker releases published
// under the release contract documented in docs/release-contract.md:
//
//	repository: mistral-review/workflow
//	tag:        vX.Y.Z (stable), or vX.Y.Z-suffix for an explicit exact
//	            prerelease pin (automatic discovery stays stable-only)
//	assets:     mistral-review-workflow_X.Y.Z.tar.gz (mistral.json at the root)
//	            checksums.txt (SHA256, sha256sum format)
//
// The archive is verified before extraction, extracted with path-traversal
// protection, and scanned for credential files. Any "deployment" key inside
// mistral.json is always refused: distributed archives must never carry a
// deployment target.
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
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the download base of the worker releases.
	DefaultBaseURL = "https://github.com/mistral-review/workflow/releases/download"
	// AssetPrefix prefixes every worker archive asset name.
	AssetPrefix = "mistral-review-workflow_"
	// ChecksumsFile is the name of the SHA256 manifest asset.
	ChecksumsFile = "checksums.txt"
	// ManifestFile must sit at the archive root.
	ManifestFile = "mistral.json"

	maxArchiveBytes = 200 << 20 // 200 MiB total
	maxFileBytes    = 50 << 20  // 50 MiB per file
)

// VersionPattern validates the X.Y.Z stable release version. Automatic
// latest/discovery paths require this form only: prereleases are never
// automatic candidates.
var VersionPattern = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// prereleasePattern validates the shape of a strict semver prerelease
// version: a strict X.Y.Z core followed by one or more dot-separated
// identifiers of [0-9A-Za-z-]. The identifier-level rules (no leading zeros
// on purely numeric identifiers) and the refusal of build metadata are
// enforced by parseReleaseVersion.
var prereleasePattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*$`)

// strictCorePartPattern validates one numeric core component of a strict
// semver version: "0" or a non-zero digit followed by digits — leading zeros
// are refused.
var strictCorePartPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

// ValidReleaseVersion reports whether v is an exact release version this
// CLI can pin: a strict stable X.Y.Z (no leading zeros in any core
// component) or a strict semver prerelease X.Y.Z-suffix (for example
// 0.3.0-rc.1). Build metadata (+) is refused: release tags and asset names
// carry none. The same strict grammar is enforced at every pin acceptance
// point (installer, self-update, setup/update --release-version, Fetch).
// Automatic latest/discovery paths never use this: they keep requiring the
// stable VersionPattern only, so a prerelease is only ever installed through
// an explicit exact pin.
func ValidReleaseVersion(v string) bool {
	_, err := parseReleaseVersion(v)
	return err == nil
}

// IsPrerelease reports whether v carries a prerelease suffix. Callers must
// validate v with ValidReleaseVersion (or VersionPattern) first.
func IsPrerelease(v string) bool {
	return strings.Contains(v, "-")
}

// parsedReleaseVersion is a validated release version split into its
// numeric core and its prerelease identifiers (nil for a stable version).
type parsedReleaseVersion struct {
	core [3]int
	pre  []string
}

// parseReleaseVersion validates v as a strict stable X.Y.Z (core components
// without leading zeros) or a strict semver prerelease X.Y.Z-suffix and
// splits it for comparison. Prerelease identifiers must be non-empty
// [0-9A-Za-z-] strings, and purely numeric identifiers must not carry
// leading zeros (semver 2.0.0 sections 9 and 11). Build metadata is refused.
func parseReleaseVersion(v string) (parsedReleaseVersion, error) {
	var out parsedReleaseVersion
	core := v
	if i := strings.Index(v, "-"); i >= 0 {
		if !prereleasePattern.MatchString(v) {
			return out, fmt.Errorf("invalid prerelease version %q (expected strict X.Y.Z-suffix with dot-separated [0-9A-Za-z-] identifiers and no build metadata)", v)
		}
		core = v[:i]
		for _, id := range strings.Split(v[i+1:], ".") {
			if isNumericIdentifier(id) && len(id) > 1 && id[0] == '0' {
				return out, fmt.Errorf("invalid prerelease version %q: numeric identifier %q has a leading zero", v, id)
			}
			out.pre = append(out.pre, id)
		}
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return out, fmt.Errorf("invalid version %q (expected strict X.Y.Z)", v)
	}
	for i, p := range parts {
		if !strictCorePartPattern.MatchString(p) {
			return out, fmt.Errorf("invalid version %q: core component %q is not a strict semver number (leading zeros are refused)", v, p)
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, fmt.Errorf("invalid version component %q", p)
		}
		out.core[i] = n
	}
	return out, nil
}

// isNumericIdentifier reports whether id consists only of ASCII digits.
func isNumericIdentifier(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// comparePrerelease compares two prerelease identifier lists under semver
// precedence (section 11): a stable version (nil list) ranks above every
// prerelease of the same core; two prereleases compare identifier by
// identifier, and a shorter identifier set ranks first on an equal prefix.
func comparePrerelease(a, b []string) int {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	if len(a) == 0 {
		return 1
	}
	if len(b) == 0 {
		return -1
	}
	for i := 0; i < len(a) && i < len(b); i++ {
		if c := comparePrereleaseIdentifier(a[i], b[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

// comparePrereleaseIdentifier compares two semver prerelease identifiers:
// numeric identifiers compare by value (without integer overflow — validated
// identifiers carry no leading zeros, so length then lexical order is
// numeric order), numeric identifiers rank below alphanumeric ones, and
// alphanumeric identifiers compare lexically in ASCII order.
func comparePrereleaseIdentifier(a, b string) int {
	na, nb := isNumericIdentifier(a), isNumericIdentifier(b)
	switch {
	case na && nb:
		if len(a) != len(b) {
			if len(a) < len(b) {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	case na:
		return -1
	case nb:
		return 1
	}
	return strings.Compare(a, b)
}

// Fetcher downloads and verifies releases. BaseURL and HTTP are injectable so
// tests can point at a fake release server.
type Fetcher struct {
	BaseURL string
	HTTP    *http.Client
}

// NewFetcher returns a Fetcher with production defaults.
func NewFetcher() Fetcher {
	return Fetcher{
		BaseURL: DefaultBaseURL,
		HTTP:    &http.Client{Timeout: 5 * time.Minute},
	}
}

// Manifest is the subset of mistral.json the installer relies on.
type Manifest struct {
	SchemaVersion int            `json:"schemaVersion"`
	Kind          string         `json:"kind"`
	Name          string         `json:"name"`
	Deployment    *DeploymentRef `json:"deployment,omitempty"`
	Modules       []Module       `json:"modules"`
}

// DeploymentRef is a personal deployment target. Distributed archives must
// not contain one.
type DeploymentRef struct {
	OrganizationID string `json:"organizationId"`
	WorkspaceID    string `json:"workspaceId"`
	Workflow       string `json:"workflow"`
}

// Module is one deployable module of the app.
type Module struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Path string `json:"path"`
}

// Artifact describes a fetched, verified and extracted release.
type Artifact struct {
	Version     string
	Tag         string
	AssetName   string
	ArchivePath string
	SHA256      string
	WorkDir     string
	Manifest    Manifest
}

// AssetName returns the archive asset name for a version.
func AssetName(version string) string { return AssetPrefix + version + ".tar.gz" }

// Tag returns the git tag for a version.
func Tag(version string) string { return "v" + version }

// Fetch downloads, verifies and extracts the release for version into
// destDir. It returns the artifact describing the extracted work directory.
func (f Fetcher) Fetch(ctx context.Context, version, destDir string) (*Artifact, error) {
	if !ValidReleaseVersion(version) {
		return nil, fmt.Errorf("release: invalid version %q (expected X.Y.Z or a strict semver prerelease such as X.Y.Z-rc.1)", version)
	}
	base := strings.TrimRight(f.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	httpClient := f.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	asset := AssetName(version)

	checksumsURL := fmt.Sprintf("%s/%s/%s", base, Tag(version), ChecksumsFile)
	checksumsBody, err := get(ctx, httpClient, checksumsURL)
	if err != nil {
		return nil, fmt.Errorf("release: download %s: %w", checksumsURL, err)
	}
	want, ok := parseChecksums(string(checksumsBody))[asset]
	if !ok {
		return nil, fmt.Errorf("release: %s has no entry for %s", ChecksumsFile, asset)
	}

	assetURL := fmt.Sprintf("%s/%s/%s", base, Tag(version), asset)
	archive, err := get(ctx, httpClient, assetURL)
	if err != nil {
		return nil, fmt.Errorf("release: download %s: %w", assetURL, err)
	}
	if int64(len(archive)) > maxArchiveBytes {
		return nil, fmt.Errorf("release: archive too large (%d bytes)", len(archive))
	}
	sum := sha256.Sum256(archive)
	got := hex.EncodeToString(sum[:])
	if got != strings.ToLower(want) {
		return nil, fmt.Errorf("release: SHA256 mismatch for %s: expected %s, got %s", asset, want, got)
	}

	archivesDir := filepath.Join(destDir, "archives")
	if err := os.MkdirAll(archivesDir, 0o700); err != nil {
		return nil, fmt.Errorf("release: create %s: %w", archivesDir, err)
	}
	archivePath := filepath.Join(archivesDir, asset)
	if err := os.WriteFile(archivePath, archive, 0o600); err != nil {
		return nil, fmt.Errorf("release: write archive: %w", err)
	}

	workDir := filepath.Join(destDir, "work", version)
	if err := os.RemoveAll(workDir); err != nil {
		return nil, fmt.Errorf("release: clean work dir: %w", err)
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, fmt.Errorf("release: create work dir: %w", err)
	}
	if err := extractTarGz(archive, workDir); err != nil {
		return nil, fmt.Errorf("release: extract %s: %w", asset, err)
	}

	manifestPath := filepath.Join(workDir, ManifestFile)
	//nolint:gosec // G304: manifestPath is filepath.Join(workDir, ManifestFile), a constant name inside the work directory
	manifestData, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("release: %s not found at the archive root: %w", ManifestFile, err)
	}
	var manifest Manifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return nil, fmt.Errorf("release: parse %s: %w", ManifestFile, err)
	}
	if manifest.Kind != "app" {
		return nil, fmt.Errorf("release: %s kind must be \"app\", got %q", ManifestFile, manifest.Kind)
	}
	// Any "deployment" key at all — populated, empty or null — is always
	// refused in a distributed archive: the key presence itself is the
	// signal, not its content. There is no opt-in: a distributed archive
	// must never carry a deployment target.
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(manifestData, &rawFields); err != nil {
		return nil, fmt.Errorf("release: parse %s fields: %w", ManifestFile, err)
	}
	if _, present := rawFields["deployment"]; present {
		return nil, fmt.Errorf("release: %s contains a \"deployment\" key; distributed archives must not carry one", ManifestFile)
	}
	if err := scanForCredentialFiles(workDir); err != nil {
		return nil, err
	}

	return &Artifact{
		Version:     version,
		Tag:         Tag(version),
		AssetName:   asset,
		ArchivePath: archivePath,
		SHA256:      got,
		WorkDir:     workDir,
		Manifest:    manifest,
	}, nil
}

// VerifyArchive re-checks a stored archive against its recorded SHA256.
// Used by doctor to detect local corruption.
func VerifyArchive(archivePath, wantSHA256 string) error {
	//nolint:gosec // G304: archivePath is the archive location recorded in this CLI own local state (doctor re-verification), not remote input
	data, err := os.ReadFile(archivePath)
	if err != nil {
		return fmt.Errorf("release: read archive: %w", err)
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if got != strings.ToLower(wantSHA256) {
		return fmt.Errorf("release: archive SHA256 mismatch: expected %s, got %s", wantSHA256, got)
	}
	return nil
}

// ExtractVerified re-verifies a stored archive against its recorded SHA256
// and extracts it fresh into destDir (removed first). It is the read path
// for the prompts commands: defaults and prompts/manifest.json are only ever
// read from a SHA256-verified extraction, never from a mutable work
// directory. The extraction applies the same path-traversal, entry-type and
// prompts/custom/ refusals as Fetch.
func ExtractVerified(archivePath, wantSHA256, destDir string) error {
	if err := VerifyArchive(archivePath, wantSHA256); err != nil {
		return err
	}
	//nolint:gosec // G304: archivePath is the archive location recorded in this CLI own local state, re-verified against its recorded SHA256 above
	data, err := os.ReadFile(archivePath)
	if err != nil {
		return fmt.Errorf("release: read archive: %w", err)
	}
	if err := os.RemoveAll(destDir); err != nil {
		return fmt.Errorf("release: clean extraction dir: %w", err)
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return fmt.Errorf("release: create extraction dir: %w", err)
	}
	if err := extractTarGz(data, destDir); err != nil {
		return fmt.Errorf("release: extract: %w", err)
	}
	return nil
}

// ReadDeploymentBlock extracts the complete raw "deployment" block from the
// mistral.json at the root of workDir (written there by the deploy tool
// during a deploy). It returns (nil, nil) when the file carries no deployment
// key. The raw message preserves every field, including fields this CLI does
// not know, so the block can be reinjected byte-faithfully later.
func ReadDeploymentBlock(workDir string) (json.RawMessage, error) {
	//nolint:gosec // G304: path is the work directory joined with the constant manifest file name
	data, err := os.ReadFile(filepath.Join(workDir, ManifestFile))
	if err != nil {
		return nil, fmt.Errorf("release: read %s: %w", ManifestFile, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("release: parse %s: %w", ManifestFile, err)
	}
	block, present := raw["deployment"]
	if !present {
		return nil, nil
	}
	return block, nil
}

// ValidateDeploymentBlock checks that a persisted deployment block is a JSON
// object carrying the target identifiers the update path relies on. An
// absent or incoherent block must refuse an update, never be guessed.
func ValidateDeploymentBlock(block json.RawMessage) error {
	if len(bytes.TrimSpace(block)) == 0 {
		return fmt.Errorf("release: empty deployment block")
	}
	var ref DeploymentRef
	if err := json.Unmarshal(block, &ref); err != nil {
		return fmt.Errorf("release: deployment block is not a valid object: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(block, &raw); err != nil {
		return fmt.Errorf("release: deployment block is not a valid object: %w", err)
	}
	if ref.OrganizationID == "" || ref.WorkspaceID == "" {
		return fmt.Errorf("release: deployment block is missing organizationId/workspaceId")
	}
	return nil
}

// ReinjectDeploymentBlock writes block as the "deployment" key of the
// mistral.json of a clean extraction at workDir, touching no other field
// (every other value round-trips as raw JSON). It refuses when the file
// already carries a DIFFERENT deployment block — an incoherent target — and
// accepts one that is JSON-equal to block so a re-run is idempotent.
func ReinjectDeploymentBlock(workDir string, block json.RawMessage) error {
	if err := ValidateDeploymentBlock(block); err != nil {
		return err
	}
	manifestPath := filepath.Join(workDir, ManifestFile)
	//nolint:gosec // G304: manifestPath is filepath.Join(workDir, ManifestFile), a constant name inside the work directory
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("release: read %s: %w", ManifestFile, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("release: parse %s: %w", ManifestFile, err)
	}
	if existing, present := raw["deployment"]; present {
		if jsonEqual(existing, block) {
			return nil // already injected: idempotent re-run
		}
		return fmt.Errorf("release: %s already carries a DIFFERENT deployment block; refusing to overwrite an incoherent target", ManifestFile)
	}
	raw["deployment"] = block
	out, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return fmt.Errorf("release: marshal %s: %w", ManifestFile, err)
	}
	out = append(out, '\n')
	if err := os.WriteFile(manifestPath, out, 0o600); err != nil {
		return fmt.Errorf("release: write %s: %w", ManifestFile, err)
	}
	// Verify the round-trip: the reinjected block must read back
	// JSON-equal, exclusively (no other key was added or dropped).
	back, err := ReadDeploymentBlock(workDir)
	if err != nil {
		return err
	}
	if !jsonEqual(back, block) {
		return fmt.Errorf("release: reinjected deployment block does not read back equal")
	}
	return nil
}

// jsonEqual reports whether two raw JSON values are semantically equal.
func jsonEqual(a, b json.RawMessage) bool {
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

func get(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	//nolint:errcheck // the read result is what matters; a body close error after the read is not actionable here
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxArchiveBytes+1))
}

// parseChecksums parses sha256sum-format lines: "<hex>  <filename>".
func parseChecksums(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hexPart := strings.ToLower(fields[0])
		if len(hexPart) != sha256.Size*2 {
			continue
		}
		if _, err := hex.DecodeString(hexPart); err != nil {
			continue
		}
		name := strings.TrimPrefix(fields[len(fields)-1], "*")
		out[name] = hexPart
	}
	return out
}

// extractTarGz extracts a tar.gz archive into dest with path-traversal
// protection. Only regular files and directories are accepted.
func extractTarGz(data []byte, dest string) error {
	gz, err := gzip.NewReader(strings.NewReader(string(data)))
	if err != nil {
		return fmt.Errorf("gzip: %w", err)
	}
	//nolint:errcheck // gzip reader close releases no external resource and reports nothing after a full read
	defer gz.Close()
	tr := tar.NewReader(gz)
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("tar: %w", err)
		}
		// Normalize the entry name to slash form BEFORE any validation.
		// Tar entry names use forward slashes, and a backslash inside an
		// entry name must not smuggle a platform separator past the checks
		// below: filepath.Clean rewrites forward slashes to backslashes on
		// Windows, which previously bypassed the slash-form prompts/custom
		// comparison there. path.Clean is host-independent, so the refusal
		// set below is identical on every host.
		slashName := strings.ReplaceAll(hdr.Name, "\\", "/")
		clean := path.Clean(slashName)
		if clean == "." {
			continue
		}
		// Refuse absolute paths in every host form (POSIX root, Windows
		// drive letter or drive-relative) and any traversal, all computed on
		// the slash form.
		if path.IsAbs(clean) || strings.HasPrefix(clean, "..") || (len(clean) >= 2 && clean[1] == ':') {
			return fmt.Errorf("tar: unsafe path %q", hdr.Name)
		}
		// The worker release contract refuses prompts/custom/ content in
		// archives: overrides are deployment-local configuration written by
		// the CLI into a verified extraction immediately before a deploy,
		// never shipped inside a release (workflow docs/custom-prompts.md).
		if clean == "prompts/custom" || strings.HasPrefix(clean, "prompts/custom/") {
			return fmt.Errorf("tar: archive contains %q; prompts/custom/ overlays are deployment-local and must never ship inside a release archive", hdr.Name)
		}
		// Convert to the host separator only now, after validation.
		target := filepath.Join(dest, filepath.FromSlash(clean))
		switch hdr.Typeflag {
		case tar.TypeDir:
			//nolint:gosec // G703: clean was validated on its slash-normalized form above (absolute, drive-letter, ..-escaping and prompts/custom entry names are refused before the join)
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if hdr.Size > maxFileBytes {
				return fmt.Errorf("tar: file %q too large (%d bytes)", hdr.Name, hdr.Size)
			}
			total += hdr.Size
			if total > maxArchiveBytes {
				return fmt.Errorf("tar: archive expands beyond %d bytes", maxArchiveBytes)
			}
			//nolint:gosec // G703: clean was validated on its slash-normalized form above (absolute, drive-letter, ..-escaping and prompts/custom entry names are refused before the join)
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			//nolint:gosec // G304: target was validated against path traversal above (absolute and ..-escaping entry names are refused before the join)
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, io.LimitReader(tr, hdr.Size+1)); err != nil {
				//nolint:errcheck,gosec // error path: the copy error is the one reported; this close is best-effort
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("tar: unsupported entry type %d for %q (only regular files and directories are allowed)", hdr.Typeflag, hdr.Name)
		}
	}
}

// scanForCredentialFiles refuses archives that contain credential material.
// The worker archive must never carry .env files, private keys or setup
// directories; .env.example (names only) is allowed.
func scanForCredentialFiles(root string) error {
	forbidden := []string{".env", ".pem", ".key", ".p12", ".pfx", "id_rsa", "id_ed25519", ".setup"}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		base := info.Name()
		lower := strings.ToLower(base)
		if lower == ".env.example" || lower == ".env.example.sample" {
			return nil
		}
		for _, pattern := range forbidden {
			if lower == pattern || strings.HasSuffix(lower, pattern) || strings.Contains(lower, "credential") {
				rel, _ := filepath.Rel(root, path)
				return fmt.Errorf("release: archive contains a forbidden credential-like file %q", rel)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

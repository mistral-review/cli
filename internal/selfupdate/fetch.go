package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	maxArchiveBytes  = 200 << 20 // 200 MiB total, mirroring internal/release
	maxFileBytes     = 50 << 20  // 50 MiB per extracted file
	maxChecksumBytes = 1 << 20   // 1 MiB for checksums.txt
	maxMetadataBytes = 1 << 20   // 1 MiB for GitHub API metadata
)

// httpStatusError reports a non-200 HTTP response.
type httpStatusError struct {
	Status string
	Code   int
}

func (e *httpStatusError) Error() string { return "unexpected status " + e.Status }

// get performs an unauthenticated GET and returns the body, refusing
// responses larger than maxBytes. No credentials are attached: self-update
// only ever talks to the public GitHub API and release downloads.
func get(ctx context.Context, client *http.Client, url string, maxBytes int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "mistral-review-selfupdate")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	//nolint:errcheck // the read result is what matters; a body close error after the read is not actionable here
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{Status: resp.Status, Code: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("response too large (%d bytes, limit %d)", len(body), maxBytes)
	}
	return body, nil
}

// gitHubRelease is the subset of the GitHub release API response the
// latest-stable resolution relies on.
type gitHubRelease struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
}

// fetchLatestStable resolves the latest stable release version (X.Y.Z,
// without the leading v) through the official GitHub API. Drafts and
// prereleases are refused even though /releases/latest already excludes
// them: the refusal is defense in depth, not a shortcut. The tag must
// carry the leading v (vX.Y.Z); a bare X.Y.Z tag is refused.
func fetchLatestStable(ctx context.Context, client *http.Client, apiBase string) (string, error) {
	url := apiBase + "/releases/latest"
	body, err := get(ctx, client, url, maxMetadataBytes)
	if err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && statusErr.Code == http.StatusNotFound {
			return "", fmt.Errorf("self-update: no stable release found at %s (has a vX.Y.Z tag been published on github.com/mistral-review/cli?)", url)
		}
		return "", fmt.Errorf("self-update: resolve the latest stable release: %w", err)
	}
	var rel gitHubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return "", fmt.Errorf("self-update: malformed release metadata from %s: %w", url, err)
	}
	if rel.Draft || rel.Prerelease {
		return "", fmt.Errorf("self-update: release %q is a draft or prerelease; refusing to install it", rel.TagName)
	}
	// The release contract publishes vX.Y.Z tags; the leading v is
	// required, not optional.
	if !strings.HasPrefix(rel.TagName, "v") {
		return "", fmt.Errorf("self-update: malformed release tag %q (expected vX.Y.Z, with the leading v)", rel.TagName)
	}
	version := strings.TrimPrefix(rel.TagName, "v")
	if !stableVersionPattern.MatchString(version) {
		return "", fmt.Errorf("self-update: malformed release tag %q (expected strict stable vX.Y.Z, no leading zeros and no prerelease suffix)", rel.TagName)
	}
	return version, nil
}

// fetchPinnedRelease verifies the official release metadata of an exact pin
// before anything is downloaded: the release must exist under the exact tag
// v<version>, the returned metadata must name that same tag, it must not be
// a draft, and its prerelease flag must be consistent with the requested
// version suffix — a stable pin can never consume a prerelease release, and
// a prerelease pin (X.Y.Z-suffix) requires metadata marked prerelease. The
// latest-stable path performs the equivalent checks inside fetchLatestStable;
// automatic resolution never reaches this function, so a prerelease is only
// ever installed through an explicit pin.
func fetchPinnedRelease(ctx context.Context, client *http.Client, apiBase, version string) error {
	url := apiBase + "/releases/tags/v" + version
	body, err := get(ctx, client, url, maxMetadataBytes)
	if err != nil {
		var statusErr *httpStatusError
		if errors.As(err, &statusErr) && statusErr.Code == http.StatusNotFound {
			return fmt.Errorf("self-update: release v%s does not exist on github.com/mistral-review/cli; refusing to pin an unverifiable version", version)
		}
		return fmt.Errorf("self-update: verify the pinned release v%s: %w", version, err)
	}
	var rel gitHubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return fmt.Errorf("self-update: malformed release metadata for v%s from %s: %w", version, url, err)
	}
	if rel.TagName != "v"+version {
		return fmt.Errorf("self-update: release metadata tag mismatch for pin v%s: the endpoint returned %q; refusing to pin unverifiable release metadata", version, rel.TagName)
	}
	if rel.Draft {
		return fmt.Errorf("self-update: release v%s is a draft; drafts are never installed", version)
	}
	if rel.Prerelease != IsPrerelease(version) {
		if IsPrerelease(version) {
			return fmt.Errorf("self-update: release v%s is not marked as a prerelease; a prerelease pin requires release metadata marked prerelease — refusing mismatched metadata", version)
		}
		return fmt.Errorf("self-update: release v%s is marked as a prerelease; a stable pin cannot consume a prerelease release — pin the exact prerelease version explicitly instead", version)
	}
	return nil
}

// parseChecksums parses a sha256sum-format manifest ("<hex>  <filename>")
// into a filename → lowercase hex map. Unlike a lenient parser, any
// malformed non-comment line or duplicate filename entry invalidates the
// whole manifest: a silently skipped line could hide a tampered entry, and
// a duplicate could shadow the expected checksum.
func parseChecksums(text string) (map[string]string, error) {
	out := map[string]string{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("self-update: %s line %d is malformed (expected \"<sha256>  <filename>\"): %q", ChecksumsFile, i+1, line)
		}
		hexPart := strings.ToLower(fields[0])
		if len(hexPart) != sha256.Size*2 {
			return nil, fmt.Errorf("self-update: %s line %d has a malformed SHA256 (%d hex chars, expected %d)", ChecksumsFile, i+1, len(hexPart), sha256.Size*2)
		}
		if _, err := hex.DecodeString(hexPart); err != nil {
			return nil, fmt.Errorf("self-update: %s line %d has a non-hex SHA256: %q", ChecksumsFile, i+1, fields[0])
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == "" {
			return nil, fmt.Errorf("self-update: %s line %d has an empty filename", ChecksumsFile, i+1)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("self-update: %s has a duplicate entry for %s", ChecksumsFile, name)
		}
		out[name] = hexPart
	}
	return out, nil
}

// downloadVerified downloads checksums.txt and the archive for version and
// returns the archive bytes only when its SHA256 matches the manifest entry
// for the exact asset name.
func downloadVerified(ctx context.Context, client *http.Client, baseURL, version, asset string) ([]byte, error) {
	tag := "v" + version
	checksumsURL := baseURL + "/" + tag + "/" + ChecksumsFile
	body, err := get(ctx, client, checksumsURL, maxChecksumBytes)
	if err != nil {
		return nil, fmt.Errorf("self-update: download %s: %w", checksumsURL, err)
	}
	manifest, err := parseChecksums(string(body))
	if err != nil {
		return nil, err
	}
	want, ok := manifest[asset]
	if !ok {
		return nil, fmt.Errorf("self-update: %s has no entry for %s", ChecksumsFile, asset)
	}
	assetURL := baseURL + "/" + tag + "/" + asset
	archive, err := get(ctx, client, assetURL, maxArchiveBytes)
	if err != nil {
		return nil, fmt.Errorf("self-update: download %s: %w", assetURL, err)
	}
	sum := sha256.Sum256(archive)
	got := hex.EncodeToString(sum[:])
	if got != strings.ToLower(want) {
		return nil, fmt.Errorf("self-update: SHA256 mismatch for %s: expected %s, got %s", asset, want, got)
	}
	return archive, nil
}

// extractArchive extracts a verified archive into dest, dispatching on the
// asset format of the distribution contract.
func extractArchive(data []byte, asset, dest string) error {
	switch {
	case strings.HasSuffix(asset, ".tar.gz"):
		if err := extractTarGz(data, dest); err != nil {
			return fmt.Errorf("self-update: extract %s: %w", asset, err)
		}
	case strings.HasSuffix(asset, ".zip"):
		if err := extractZip(data, dest); err != nil {
			return fmt.Errorf("self-update: extract %s: %w", asset, err)
		}
	default:
		return fmt.Errorf("self-update: unsupported archive format for %s", asset)
	}
	return nil
}

// archiveTarget validates an archive entry with portable slash semantics
// and maps it into dest. Backslashes and Windows volumes are refused on
// every host, so an archive cannot become unsafe when extracted on Windows.
// The boolean result reports a root entry that the caller should skip.
func archiveTarget(dest, name string) (target string, skip bool, err error) {
	if name == "" || strings.Contains(name, `\`) || path.IsAbs(name) || hasWindowsVolume(name) {
		return "", false, fmt.Errorf("unsafe path %q", name)
	}
	clean := path.Clean(name)
	if clean == "." {
		return "", true, nil
	}
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || hasWindowsVolume(clean) {
		return "", false, fmt.Errorf("unsafe path %q", name)
	}
	target = filepath.Join(dest, filepath.FromSlash(clean))
	rel, relErr := filepath.Rel(dest, target)
	if relErr != nil || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", false, fmt.Errorf("unsafe path %q", name)
	}
	return target, false, nil
}

// hasWindowsVolume reports drive-absolute and drive-relative paths such as
// C:/evil and C:evil. UNC and device paths are rejected by archiveTarget's
// absolute-path and backslash checks.
func hasWindowsVolume(name string) bool {
	return len(name) >= 2 && name[1] == ':'
}

// extractTarGz extracts a tar.gz archive into dest with path-traversal
// protection: absolute paths, paths escaping the destination and any entry
// that is not a regular file or directory (symlinks, hardlinks, devices)
// are refused. File modes from the archive are preserved.
func extractTarGz(data []byte, dest string) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("gzip: %w", err)
	}
	//nolint:errcheck // gzip reader close releases no external resource and reports nothing after a full read
	defer gz.Close()
	tr := tar.NewReader(gz)
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("tar: %w", err)
		}
		target, skip, err := archiveTarget(dest, hdr.Name)
		if err != nil {
			return fmt.Errorf("tar: %w", err)
		}
		if skip {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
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
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return err
			}
			//nolint:gosec // G115: a tar header mode fits in 24 bits and is masked to 0o777 here; the int64->uint32 conversion cannot overflow
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o600
			}
			//nolint:gosec // G304: target comes from archiveTarget, which refuses absolute paths, .. escapes and Windows volume names
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			n, copyErr := io.Copy(f, io.LimitReader(tr, hdr.Size+1))
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			if n != hdr.Size {
				return fmt.Errorf("tar: truncated entry %q", hdr.Name)
			}
		default:
			return fmt.Errorf("tar: unsupported entry type %d for %q (only regular files and directories are allowed)", hdr.Typeflag, hdr.Name)
		}
	}
}

// extractZip extracts a zip archive into dest with the same protections as
// extractTarGz. Entry names are validated with slash semantics and
// backslashes, drive letters, absolute paths and escaping paths are refused
// on every platform, not just the one extracting.
func extractZip(data []byte, dest string) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("zip: %w", err)
	}
	var total int64
	for _, f := range zr.File {
		name := f.Name
		target, skip, err := archiveTarget(dest, name)
		if err != nil {
			return fmt.Errorf("zip: %w", err)
		}
		if skip {
			continue
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			continue
		}
		mode := f.Mode()
		if mode&os.ModeSymlink != 0 || !mode.IsRegular() {
			return fmt.Errorf("zip: unsupported entry %q (only regular files and directories are allowed)", name)
		}
		if f.UncompressedSize64 > maxFileBytes {
			return fmt.Errorf("zip: file %q too large (%d bytes)", name, f.UncompressedSize64)
		}
		total += int64(f.UncompressedSize64)
		if total > maxArchiveBytes {
			return fmt.Errorf("zip: archive expands beyond %d bytes", maxArchiveBytes)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		perm := mode.Perm()
		if perm == 0 {
			perm = 0o600
		}
		//nolint:gosec // G304: target comes from archiveTarget, which refuses absolute paths, .. escapes and Windows volume names
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
		if err != nil {
			//nolint:errcheck,gosec // error path: the open error is the one reported; this close is best-effort
			rc.Close()
			return err
		}
		n, copyErr := io.Copy(out, io.LimitReader(rc, maxFileBytes+1))
		closeErr := out.Close()
		//nolint:errcheck,gosec // zip entry reader: the checksum is verified when the copy reads EOF; close only releases the reader
		rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if n != int64(f.UncompressedSize64) {
			return fmt.Errorf("zip: truncated entry %q", name)
		}
	}
	return nil
}

// findRootBinary locates the CLI binary at the exact archive root, as the
// distribution contract requires; a nested binary does not satisfy it.
func findRootBinary(dir, goos string) (string, error) {
	name := binaryName(goos)
	p := filepath.Join(dir, name)
	info, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("self-update: archive has no %q at its root (the contract places the binary at the archive root)", name)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("self-update: archive root entry %q is not a regular file", name)
	}
	return p, nil
}

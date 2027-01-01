// Package selfupdate installs a newer mistral-review CLI release over the
// running executable (issue #17, CLI self-update part).
//
// The artifact contract is the CLI binary release contract documented in
// docs/release-contract.md and docs/distribution.md:
//
//	repository:  mistral-review/cli (official GitHub releases only)
//	tag:         vX.Y.Z (stable; automatic latest resolution refuses drafts
//	             and prereleases), or vX.Y.Z-suffix for an explicit exact
//	             prerelease pin such as v0.3.0-rc.1
//	assets:      mistral-review_X.Y.Z_<os>_<arch>.tar.gz (darwin/linux)
//	             mistral-review_X.Y.Z_windows_<arch>.zip (windows)
//	             checksums.txt (SHA256, sha256sum format)
//	binary:      mistral-review / mistral-review.exe at the archive root
//
// Guarantees:
//   - Exact artifact selection for the running platform (darwin, linux,
//     windows on amd64/arm64); unsupported platforms fail before any
//     network call.
//   - The SHA256 of the archive is verified against the release's
//     checksums.txt BEFORE extraction; a missing entry, a malformed
//     manifest line, a duplicate entry or a mismatch aborts and leaves the
//     installed binary untouched.
//   - Archives are extracted with path-traversal protection; only regular
//     files and directories are accepted (symlinks, devices, absolute or
//     escaping paths are refused), and the binary must sit at the exact
//     archive root.
//   - The staged binary is executed (`<binary> version`) and must report
//     exactly "mistral-review X.Y.Z" on its first output line BEFORE the
//     installed binary is touched; a failure leaves the installed binary
//     untouched. The subprocess environment is filtered so no Mistral or
//     GitHub credentials leak into the downloaded binary.
//   - Only the running executable itself is replaced — symlinks are
//     resolved so the real file is replaced, never the link. On Unix the
//     replacement is a single atomic rename over the target (no path gap);
//     on Windows the locked running image is renamed aside first, with
//     rollback on any failure. A target that changed during the download
//     is refused. Staging uses O_EXCL and cleans up on every failure.
//   - No implicit downgrade: the "latest stable" path never installs an
//     older version, and a development build ("dev") is never replaced
//     unless a version is explicitly pinned with --version. Comparisons use
//     semver precedence, so a prerelease ranks below its own stable release.
//   - Exact pins only for prereleases: --version accepts a stable X.Y.Z or
//     a strict semver prerelease (X.Y.Z-suffix, for example 0.3.0-rc.1).
//     Every pin is verified against the official release metadata before
//     anything is downloaded — the exact tag must exist and match, drafts
//     are always refused, and the release's prerelease flag must be
//     consistent with the requested suffix (a stable pin can never consume
//     a prerelease release, and a prerelease pin requires metadata marked
//     prerelease). Automatic latest resolution stays stable-only and never
//     selects a prerelease.
//   - Strictly local: no state directory, no Mistral credentials, no
//     remote deployment mutation. The only network calls are
//     unauthenticated GETs to the public GitHub API and release downloads,
//     over HTTPS only; redirects must stay on HTTPS and on GitHub-owned
//     hosts (including the GitHub CDN).
package selfupdate

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultAPIBaseURL is the GitHub API base of the official CLI
	// repository, used to resolve the latest stable release.
	DefaultAPIBaseURL = "https://api.github.com/repos/mistral-review/cli"
	// DefaultDownloadBaseURL is the download base of the official CLI
	// release assets.
	DefaultDownloadBaseURL = "https://github.com/mistral-review/cli/releases/download"
	// ChecksumsFile is the name of the SHA256 manifest asset.
	ChecksumsFile = "checksums.txt"
)

// stableVersionPattern validates a strict stable X.Y.Z version (no leading
// zeros in any core component) — the only form automatic latest resolution
// accepts.
var stableVersionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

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
func ValidReleaseVersion(v string) bool {
	_, err := parseReleaseVersion(v)
	return err == nil
}

// IsPrerelease reports whether v carries a prerelease suffix. Callers must
// validate v with ValidReleaseVersion first.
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

// supportedPlatforms lists the GOOS/GOARCH pairs with published CLI
// archives (docs/distribution.md).
var supportedPlatforms = map[string]bool{
	"darwin/amd64":  true,
	"darwin/arm64":  true,
	"linux/amd64":   true,
	"linux/arm64":   true,
	"windows/amd64": true,
	"windows/arm64": true,
}

// Options configures a self-update run.
type Options struct {
	// CurrentVersion is the version of the running binary (cli.Version).
	// "dev" or any value that is neither a stable X.Y.Z nor a strict semver
	// prerelease marks a development build.
	CurrentVersion string
	// RequestedVersion pins an exact release: a stable X.Y.Z or a strict
	// semver prerelease (X.Y.Z-suffix, for example 0.3.0-rc.1). When empty,
	// the latest stable release is resolved through the official GitHub API
	// (drafts and prereleases are refused there).
	RequestedVersion string
	// ExecutablePath is the running executable. Empty uses
	// os.Executable(). Symlinks are resolved so the real file is
	// replaced, not the link.
	ExecutablePath string
	// GOOS and GOARCH default to the runtime platform; tests may override
	// them to exercise platform selection.
	GOOS   string
	GOARCH string
	// APIBaseURL overrides the GitHub API repository base used to resolve
	// the latest stable release (default DefaultAPIBaseURL). This is an
	// internal test seam: the CLI exposes no flag or environment variable
	// for it, so production always uses the official HTTPS endpoint.
	APIBaseURL string
	// DownloadBaseURL overrides the release download base (default
	// DefaultDownloadBaseURL). Internal test seam, same rationale as
	// APIBaseURL.
	DownloadBaseURL string
	// HTTP is the client used for every request; nil uses a default client
	// with a 5-minute timeout and an HTTPS-only, GitHub-hosts-only
	// redirect policy. No credentials are ever attached. Internal test
	// seam.
	HTTP *http.Client
	// Stdout and Stderr receive progress messages; nil discards them.
	Stdout io.Writer
	Stderr io.Writer
}

// Run resolves the target release, downloads and verifies it, then
// atomically replaces the running executable. It returns nil when the
// binary was updated, when it was already up to date, or when the running
// version is newer than the latest stable release (no implicit downgrade).
func Run(ctx context.Context, opts Options) error {
	stdout := opts.Stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}

	// Platform first: an unsupported platform fails before any network
	// call, so there is nothing to clean up.
	if err := checkPlatform(goos, goarch); err != nil {
		return err
	}

	current := strings.TrimSpace(opts.CurrentVersion)
	currentValid := ValidReleaseVersion(current)

	// Resolve the target version: an explicit pin, or the latest stable
	// release via the official GitHub API (drafts and prereleases are
	// refused there).
	var target string
	pinned := strings.TrimSpace(opts.RequestedVersion)
	if pinned != "" {
		if !ValidReleaseVersion(pinned) {
			return fmt.Errorf("self-update: invalid --version %q (expected X.Y.Z or a strict semver prerelease such as X.Y.Z-rc.1)", pinned)
		}
		target = pinned
	} else {
		if !currentValid {
			return fmt.Errorf("self-update: the running binary is a development build (version %q), so no safe upgrade target can be inferred; pass --version X.Y.Z (or an exact prerelease such as X.Y.Z-rc.1) to install a specific release, or rerun the installer (install.sh / install.ps1)", current)
		}
		latest, err := fetchLatestStable(ctx, opts.httpClient(), opts.apiBase())
		if err != nil {
			return err
		}
		target = latest
		fmt.Fprintf(stdout, "Latest stable release: %s (running %s)\n", target, current)
	}

	// Version decision: self-update never downgrades implicitly.
	if currentValid {
		cmp, err := compareVersions(target, current)
		if err != nil {
			return fmt.Errorf("self-update: %w", err)
		}
		switch {
		case cmp == 0:
			fmt.Fprintf(stdout, "mistral-review %s is already up to date.\n", current)
			return nil
		case cmp < 0 && pinned == "":
			fmt.Fprintf(stdout, "mistral-review %s is newer than the latest stable release %s; nothing to do (self-update never downgrades implicitly).\n", current, target)
			return nil
		case cmp < 0:
			// An explicit pin of an older version is explicit intent, not
			// an implicit downgrade: proceed, but say so loudly.
			fmt.Fprintf(stderr, "self-update: warning: --version %s explicitly downgrades the running %s binary.\n", target, current)
		}
	}

	// An exact pin is verified against the official release metadata before
	// anything is downloaded: the tag must exist and match exactly, drafts
	// are always refused, and the release's prerelease flag must be
	// consistent with the requested version suffix. The latest-stable path
	// already validated its metadata inside fetchLatestStable. A pin equal
	// to the running version returned above without any network call.
	if pinned != "" {
		if err := fetchPinnedRelease(ctx, opts.httpClient(), opts.apiBase(), pinned); err != nil {
			return err
		}
	}

	// Resolve the executable to replace: the running binary itself, with
	// symlinks resolved, and only ever a regular file.
	exePath := opts.ExecutablePath
	if exePath == "" {
		p, err := os.Executable()
		if err != nil {
			return fmt.Errorf("self-update: locate the running executable: %w", err)
		}
		exePath = p
	}
	resolved, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		return fmt.Errorf("self-update: resolve executable path %s: %w", exePath, err)
	}
	targetInfo, err := statStable(resolved)
	if err != nil {
		return fmt.Errorf("self-update: stat executable %s: %w", resolved, err)
	}
	if !targetInfo.Mode().IsRegular() {
		return fmt.Errorf("self-update: refusing to replace %s: not a regular file", resolved)
	}

	// Download, verify the SHA256 against checksums.txt and extract into a
	// private temporary directory. Nothing touches the installed binary
	// until every check has passed. targetInfo was captured before the
	// download; replaceExecutable re-stats the target and refuses if it
	// changed in the meantime.
	workDir, err := os.MkdirTemp("", "mistral-review-selfupdate-")
	if err != nil {
		return fmt.Errorf("self-update: create temporary directory: %w", err)
	}
	//nolint:errcheck // best-effort cleanup of the temporary work directory
	defer os.RemoveAll(workDir)

	asset := assetName(target, goos, goarch)
	fmt.Fprintf(stdout, "Downloading %s\n", asset)
	archive, err := downloadVerified(ctx, opts.httpClient(), opts.downloadBase(), target, asset)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "SHA256 verified against %s\n", ChecksumsFile)

	extractDir := filepath.Join(workDir, "extract")
	if err := os.MkdirAll(extractDir, 0o700); err != nil {
		return fmt.Errorf("self-update: create extraction directory: %w", err)
	}
	if err := extractArchive(archive, asset, extractDir); err != nil {
		return err
	}
	newBinary, err := findRootBinary(extractDir, goos)
	if err != nil {
		return err
	}

	// Stage, verify the staged binary, then replace atomically. The
	// pre-download target identity is passed so a target changed during
	// the download is refused.
	fmt.Fprintf(stdout, "Installing mistral-review %s over %s\n", target, resolved)
	if err := replaceExecutable(ctx, resolved, newBinary, target, targetInfo, stderr); err != nil {
		return err
	}
	if currentValid {
		fmt.Fprintf(stdout, "Successfully updated mistral-review from %s to %s.\n", current, target)
	} else {
		fmt.Fprintf(stdout, "Successfully installed mistral-review %s (replaced development build %q).\n", target, current)
	}
	return nil
}

// httpClient returns the client used for every request. When Options.HTTP
// is nil (production), the default client enforces HTTPS on every redirect
// hop and only follows redirects to GitHub-owned hosts, including the
// GitHub CDN (objects.githubusercontent.com) that release assets redirect
// to.
func (o Options) httpClient() *http.Client {
	if o.HTTP != nil {
		return o.HTTP
	}
	return defaultHTTPClient()
}

// defaultHTTPClient returns the production HTTP client: a 5-minute timeout
// and a redirect policy that refuses to leave HTTPS or the GitHub-owned
// hosts. Release asset downloads legitimately redirect from github.com to
// the GitHub CDN (*.githubusercontent.com), which is allowlisted.
func defaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if req.URL.Scheme != "https" {
				return fmt.Errorf("self-update: refusing non-HTTPS redirect to %s", req.URL)
			}
			host := strings.ToLower(req.URL.Hostname())
			if host != "github.com" && host != "api.github.com" &&
				!strings.HasSuffix(host, ".github.com") &&
				!strings.HasSuffix(host, ".githubusercontent.com") {
				return fmt.Errorf("self-update: refusing redirect to non-GitHub host %q", host)
			}
			return nil
		},
	}
}

func (o Options) apiBase() string {
	if o.APIBaseURL != "" {
		return strings.TrimRight(o.APIBaseURL, "/")
	}
	return DefaultAPIBaseURL
}

func (o Options) downloadBase() string {
	if o.DownloadBaseURL != "" {
		return strings.TrimRight(o.DownloadBaseURL, "/")
	}
	return DefaultDownloadBaseURL
}

// checkPlatform refuses platforms without a published CLI archive.
func checkPlatform(goos, goarch string) error {
	if !supportedPlatforms[goos+"/"+goarch] {
		return fmt.Errorf("self-update: unsupported platform %s/%s (published CLI archives exist for darwin, linux and windows on amd64/arm64); install manually with install.sh / install.ps1", goos, goarch)
	}
	return nil
}

// assetName returns the exact release asset name for a version and
// platform, per the distribution contract.
func assetName(version, goos, goarch string) string {
	ext := ".tar.gz"
	if goos == "windows" {
		ext = ".zip"
	}
	return "mistral-review_" + version + "_" + goos + "_" + goarch + ext
}

// binaryName returns the executable name inside an archive for a platform.
func binaryName(goos string) string {
	if goos == "windows" {
		return "mistral-review.exe"
	}
	return "mistral-review"
}

// compareVersions compares two release versions under semver precedence
// (1.10.0 is newer than 1.9.9; a prerelease ranks below its own stable
// release; two prereleases compare identifier by identifier) and returns
// -1, 0 or +1. Either input failing validation is an error.
func compareVersions(a, b string) (int, error) {
	va, err := parseReleaseVersion(a)
	if err != nil {
		return 0, err
	}
	vb, err := parseReleaseVersion(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < 3; i++ {
		if va.core[i] < vb.core[i] {
			return -1, nil
		}
		if va.core[i] > vb.core[i] {
			return +1, nil
		}
	}
	return comparePrerelease(va.pre, vb.pre), nil
}

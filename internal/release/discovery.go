// Package release discovery queries the official GitHub releases of the
// worker repository (mistral-review/workflow) to find the latest published
// stable release compatible with this CLI build.
//
// The compatibility contract (docs/release-contract.md) is explicit: CLI and
// worker versions are independent, no live compatibility guarantee is made
// for future worker lines, and the supported range must be revalidated when
// the worker contract changes. This file implements that contract
// fail-closed:
//
//   - Only published, non-draft, non-prerelease releases on the official
//     repository are considered.
//   - Only versions inside SupportedWorkerRange are candidates. A version
//     outside the range is never guessed compatible.
//   - A release may declare "minimum-cli-version: X.Y.Z" in its notes body;
//     when present and valid it is enforced against the running CLI version.
//     When present but malformed, compatibility is treated as unknown and
//     the release is skipped.
//   - Discovery never downgrades: a candidate older than or equal to the
//     installed version is reported as "already up to date".
package release

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultGitHubAPIBase is the GitHub REST API base URL.
	DefaultGitHubAPIBase = "https://api.github.com"
	// DefaultWorkerRepo is the official worker repository (owner/name).
	DefaultWorkerRepo = "mistral-review/workflow"
	// minCLIVersionMarker is the release-notes line that declares the
	// minimum CLI version a worker release requires, e.g.
	// "minimum-cli-version: 0.2.0".
	minCLIVersionMarker = "minimum-cli-version"
)

// SupportedWorkerRange is the compile-time worker compatibility range of
// this CLI build. It MUST be reviewed whenever the worker contract changes
// (see docs/release-contract.md "Version compatibility"). Versions outside
// [Min, Max) are never guessed compatible: they are skipped during discovery
// and refused when pinned explicitly.
//
// The zero value of Max means "no upper bound validated yet" — which the
// discovery treats as "only Min is known supported" rather than "everything
// goes", because guessing compatibility is explicitly forbidden.
var SupportedWorkerRange = VersionRange{Min: "0.1.0", Max: "0.2.0"}

// VersionRange is a half-open semver range [Min, Max). An empty Max means
// the upper bound is unvalidated.
type VersionRange struct {
	Min string
	Max string // exclusive; empty = unvalidated upper bound
}

// Contains reports whether version is inside the range. A version is inside
// when it is >= Min and (Max is empty or version < Max). An empty Min means
// no lower bound.
func (r VersionRange) Contains(version string) bool {
	if !VersionPattern.MatchString(version) {
		return false
	}
	if r.Min != "" && CompareVersions(version, r.Min) < 0 {
		return false
	}
	if r.Max != "" && CompareVersions(version, r.Max) >= 0 {
		return false
	}
	return true
}

// GitHubAsset is one asset attached to a GitHub release.
type GitHubAsset struct {
	Name string `json:"name"`
}

// GitHubRelease is the subset of the GitHub Releases API response the
// discovery relies on.
type GitHubRelease struct {
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	PublishedAt string        `json:"published_at"`
	Body        string        `json:"body"`
	Assets      []GitHubAsset `json:"assets"`
}

// Version extracts the X.Y.Z version from the tag (vX.Y.Z). It returns ""
// when the tag does not match the release contract.
func (r GitHubRelease) Version() string {
	v := strings.TrimPrefix(r.TagName, "v")
	if !VersionPattern.MatchString(v) {
		return ""
	}
	return v
}

// HasWorkerAssets reports whether the release carries both contract assets:
// the versioned archive and checksums.txt.
func (r GitHubRelease) HasWorkerAssets() bool {
	v := r.Version()
	if v == "" {
		return false
	}
	wantArchive := AssetName(v)
	hasArchive, hasChecksums := false, false
	for _, a := range r.Assets {
		switch a.Name {
		case wantArchive:
			hasArchive = true
		case ChecksumsFile:
			hasChecksums = true
		}
	}
	return hasArchive && hasChecksums
}

// MinimumCLIVersion parses the "minimum-cli-version: X.Y.Z" marker from the
// release notes body. It returns:
//
//   - ("", false, nil) when the marker is absent: no constraint declared.
//   - (version, true, nil) when the marker is present and valid.
//   - ("", true, err) when the marker is present but malformed: compatibility
//     cannot be determined and must not be guessed.
func (r GitHubRelease) MinimumCLIVersion() (string, bool, error) {
	for _, line := range strings.Split(r.Body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, minCLIVersionMarker) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line, minCLIVersionMarker))
		rest = strings.TrimPrefix(rest, ":")
		rest = strings.TrimSpace(rest)
		if !VersionPattern.MatchString(rest) {
			return "", true, fmt.Errorf("release %s: malformed %q marker %q (expected X.Y.Z); compatibility unknown, refusing to guess", r.TagName, minCLIVersionMarker, rest)
		}
		return rest, true, nil
	}
	return "", false, nil
}

// Discoverer queries the GitHub Releases API of the official worker
// repository. APIBase, Repo and HTTP are injectable so tests can point at a
// fake server.
type Discoverer struct {
	APIBase string
	Repo    string
	HTTP    *http.Client
}

// NewDiscoverer returns a Discoverer with production defaults.
func NewDiscoverer() Discoverer {
	return Discoverer{
		APIBase: DefaultGitHubAPIBase,
		Repo:    DefaultWorkerRepo,
		HTTP:    &http.Client{Timeout: 60 * time.Second},
	}
}

// ListReleases returns every release listed by the GitHub API for the
// configured repository, in API order (newest first). Drafts and prereleases
// are included in the raw list; callers filter them.
func (d Discoverer) ListReleases(ctx context.Context) ([]GitHubRelease, error) {
	base := strings.TrimRight(d.APIBase, "/")
	if base == "" {
		base = DefaultGitHubAPIBase
	}
	repo := d.Repo
	if repo == "" {
		repo = DefaultWorkerRepo
	}
	httpClient := d.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	url := fmt.Sprintf("%s/repos/%s/releases", base, repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("release discovery: build request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("release discovery: GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release discovery: GET %s: unexpected status %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("release discovery: read %s: %w", url, err)
	}
	var releases []GitHubRelease
	if err := json.Unmarshal(body, &releases); err != nil {
		return nil, fmt.Errorf("release discovery: parse %s: %w", url, err)
	}
	return releases, nil
}

// DiscoveryResult is the outcome of resolving a worker update target.
type DiscoveryResult struct {
	// Status classifies the outcome:
	//   "update-available" — a newer compatible release was found
	//   "up-to-date"       — the installed version is already the latest compatible
	//   "no-compatible"    — no published stable release is compatible with this CLI
	//   "cli-upgrade-required" — a newer release exists but needs a newer CLI
	Status string
	// Candidate is the discovered release when Status is "update-available"
	// or "cli-upgrade-required".
	Candidate *GitHubRelease
	// CandidateVersion is the X.Y.Z version of Candidate.
	CandidateVersion string
	// InstalledVersion is the currently recorded worker version ("" when none).
	InstalledVersion string
	// MinimumCLI is the minimum CLI version the candidate requires, when
	// declared in the release notes.
	MinimumCLI string
	// CurrentCLI is the running CLI version used for the compatibility check.
	CurrentCLI string
	// Skipped lists releases that were published and stable but not selected,
	// with the reason each was skipped. It powers honest diagnostics.
	Skipped []SkippedRelease
}

// SkippedRelease records why one published stable release was not selected.
type SkippedRelease struct {
	Version string
	Reason  string
}

// ResolveDiscovery discovers the latest compatible stable worker release and
// classifies the outcome against the installed version and the running CLI
// version. It never returns a candidate that would downgrade the installed
// worker, never guesses compatibility outside SupportedWorkerRange, and
// never selects a release whose minimum CLI version exceeds the running CLI.
func (d Discoverer) ResolveDiscovery(ctx context.Context, installedVersion, currentCLIVersion string) (*DiscoveryResult, error) {
	releases, err := d.ListReleases(ctx)
	if err != nil {
		return nil, err
	}
	result := &DiscoveryResult{
		InstalledVersion: installedVersion,
		CurrentCLI:       currentCLIVersion,
	}
	var best *GitHubRelease
	var bestVersion string
	var bestMinCLI string
	var cliUpgradeCandidate *GitHubRelease
	var cliUpgradeVersion string
	var cliUpgradeMinCLI string

	for i := range releases {
		rel := &releases[i]
		v := rel.Version()
		if v == "" {
			continue // not a contract tag: not a worker release
		}
		if rel.Draft || rel.Prerelease {
			continue // only published stable releases are candidates
		}
		if !rel.HasWorkerAssets() {
			result.Skipped = append(result.Skipped, SkippedRelease{Version: v, Reason: "missing contract assets (archive or checksums.txt)"})
			continue
		}
		if !SupportedWorkerRange.Contains(v) {
			result.Skipped = append(result.Skipped, SkippedRelease{Version: v, Reason: fmt.Sprintf("outside the supported worker range [%s, %s): compatibility not validated by this CLI", SupportedWorkerRange.Min, SupportedWorkerRange.Max)})
			continue
		}
		minCLI, declared, mErr := rel.MinimumCLIVersion()
		if mErr != nil {
			result.Skipped = append(result.Skipped, SkippedRelease{Version: v, Reason: mErr.Error()})
			continue
		}
		if declared && currentCLIVersion != "" && VersionPattern.MatchString(currentCLIVersion) && CompareVersions(currentCLIVersion, minCLI) < 0 {
			// The release is newer than anything selected so far and needs a
			// newer CLI: remember it to explain the required upgrade, but
			// never select it.
			if cliUpgradeCandidate == nil || CompareVersions(v, cliUpgradeVersion) > 0 {
				cliUpgradeCandidate = rel
				cliUpgradeVersion = v
				cliUpgradeMinCLI = minCLI
			}
			continue
		}
		if best == nil || CompareVersions(v, bestVersion) > 0 {
			best = rel
			bestVersion = v
			bestMinCLI = minCLI
		}
	}

	switch {
	case best != nil:
		if installedVersion != "" && CompareVersions(bestVersion, installedVersion) <= 0 {
			result.Status = "up-to-date"
			result.Candidate = best
			result.CandidateVersion = bestVersion
			return result, nil
		}
		result.Status = "update-available"
		result.Candidate = best
		result.CandidateVersion = bestVersion
		result.MinimumCLI = bestMinCLI
		return result, nil
	case cliUpgradeCandidate != nil:
		result.Status = "cli-upgrade-required"
		result.Candidate = cliUpgradeCandidate
		result.CandidateVersion = cliUpgradeVersion
		result.MinimumCLI = cliUpgradeMinCLI
		return result, nil
	default:
		result.Status = "no-compatible"
		return result, nil
	}
}

// ValidatePinnedVersion checks an explicit --release-version against the
// compatibility contract. It returns an error when the version is malformed,
// outside the supported range, or would downgrade the installed worker.
// The caller still verifies the release exists and matches checksums through
// the normal Fetcher.Fetch path.
func ValidatePinnedVersion(pinned, installedVersion string) error {
	if !VersionPattern.MatchString(pinned) {
		return fmt.Errorf("release: invalid version %q (expected X.Y.Z)", pinned)
	}
	if !SupportedWorkerRange.Contains(pinned) {
		return fmt.Errorf("release: worker version %s is outside the supported range [%s, %s) for this CLI; compatibility is not validated — refusing to guess. Upgrade the CLI or pick a supported version", pinned, SupportedWorkerRange.Min, SupportedWorkerRange.Max)
	}
	if installedVersion != "" && CompareVersions(pinned, installedVersion) < 0 {
		return fmt.Errorf("release: pinned version %s is older than the installed %s; refusing an implicit downgrade — pass --allow-downgrade explicitly if this is intended", pinned, installedVersion)
	}
	return nil
}

// CompareVersions compares two X.Y.Z versions numerically. It returns -1 when
// a < b, 0 when equal, +1 when a > b. Non-matching versions compare as
// strings after numeric parsing fails; callers must validate with
// VersionPattern first.
func CompareVersions(a, b string) int {
	pa, errA := parseVersion(a)
	pb, errB := parseVersion(b)
	if errA != nil || errB != nil {
		return strings.Compare(a, b)
	}
	for i := 0; i < 3; i++ {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// parseVersion splits X.Y.Z into its three numeric components.
func parseVersion(v string) ([3]int, error) {
	var out [3]int
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, fmt.Errorf("invalid version %q", v)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, fmt.Errorf("invalid version component %q", p)
		}
		out[i] = n
	}
	return out, nil
}

// minCLIVersionPattern matches the marker line defensively (used in tests).
var minCLIVersionPattern = regexp.MustCompile(`(?m)^\s*minimum-cli-version\s*:\s*(\S+)\s*$`)

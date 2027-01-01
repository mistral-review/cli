// Package release discovery queries the official GitHub releases of the
// worker repository (mistral-review/workflow) to find the latest published
// stable release compatible with this CLI build.
//
// The compatibility contract (docs/release-contract.md) is explicit: CLI and
// worker versions are independent, no live compatibility guarantee is made
// for future worker lines, and the supported range must be revalidated when
// the worker contract changes. This file implements that contract
// fail-closed through the centralized CompatibilityPolicy:
//
//   - Only published, non-draft, non-prerelease releases on the official
//     repository are considered.
//   - The known baseline (0.1.0) is always supported.
//   - A later worker version is supported ONLY when it is explicitly listed
//     in the policy's reviewed versions OR its release notes carry a valid
//     "minimum-cli-version: X.Y.Z" marker that the running CLI satisfies.
//     A missing marker never implies compatibility: no minimum is guessed.
//     0.1.x blanket compatibility is explicitly NOT assumed.
//   - A release may declare "minimum-cli-version: X.Y.Z" in its notes body;
//     when present and valid it is enforced against the running CLI version,
//     including for explicitly pinned versions. Malformed or duplicate
//     markers make compatibility unknown and the release is refused.
//   - A dev/unknown (non-semver) running CLI version never bypasses a
//     declared minimum-CLI requirement: the requirement cannot be verified,
//     so the release is treated as needing a CLI upgrade, never as
//     compatible.
//   - Discovery never downgrades: a candidate older than or equal to the
//     installed version is reported as "already up to date". When the
//     installed version is already the best compatible release but a newer
//     published release requires a newer CLI, the required upgrade is
//     explained instead of silently reporting "up to date".
package release

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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

	// releasesPerPage is the page size used when paginating the GitHub
	// Releases API.
	releasesPerPage = 100
	// maxReleasePages bounds the pagination: at most this many pages are
	// fetched. When a page comes back full at the bound, more releases exist
	// than this CLI will scan and the discovery fails closed (overflow)
	// instead of silently working with a partial list.
	maxReleasePages = 5
)

// CompatibilityPolicy is the centralized, single-source-of-truth worker /
// CLI compatibility policy of this CLI build. Any change here MUST be
// reviewed and documented in docs/release-contract.md ("Version
// compatibility") by the integrator.
//
// Policy rules:
//   - Baseline is the explicitly reviewed known-good worker version. It is
//     always supported.
//   - ReviewedVersions lists worker versions beyond Baseline that the CLI
//     maintainers have explicitly reviewed as compatible with this build.
//   - Any other worker version is supported ONLY when its release notes
//     carry a valid "minimum-cli-version: X.Y.Z" marker that the running
//     CLI satisfies. A missing marker never implies compatibility.
//   - 0.1.x (or any other line) blanket compatibility is NOT assumed.
var CompatibilityPolicy = WorkerCompatibilityPolicy{
	Baseline:         "0.1.0",
	ReviewedVersions: []string{},
}

// WorkerCompatibilityPolicy defines which worker versions this CLI build
// supports and how minimum-CLI requirements are enforced. See
// CompatibilityPolicy for the rules.
type WorkerCompatibilityPolicy struct {
	// Baseline is the explicitly reviewed known-good worker version.
	Baseline string
	// ReviewedVersions lists additional worker versions explicitly reviewed
	// as compatible with this CLI build.
	ReviewedVersions []string
}

// IsBaseline reports whether version is the policy baseline.
func (p WorkerCompatibilityPolicy) IsBaseline(version string) bool {
	return p.Baseline != "" && version == p.Baseline
}

// IsReviewed reports whether version is in the explicit reviewed list.
func (p WorkerCompatibilityPolicy) IsReviewed(version string) bool {
	for _, v := range p.ReviewedVersions {
		if v == version {
			return true
		}
	}
	return false
}

// SupportsMetadata reports whether a worker version is supported solely by
// the policy (baseline or explicitly reviewed), independent of any
// release-notes metadata. Versions beyond the baseline that are not
// explicitly reviewed require a valid minimum-cli-version marker. The
// policy lists stable versions only: a prerelease version is never supported
// through CompatibilityPolicy — an exact prerelease pin is authorized
// exclusively by its lockstep minimum-cli-version marker (see
// ValidatePinnedVersion), never by a policy entry.
func (p WorkerCompatibilityPolicy) SupportsMetadata(version string) bool {
	if !VersionPattern.MatchString(version) {
		return false
	}
	return p.IsBaseline(version) || p.IsReviewed(version)
}

// Describe returns a human-readable summary of the policy for diagnostics.
func (p WorkerCompatibilityPolicy) Describe() string {
	if len(p.ReviewedVersions) == 0 {
		return fmt.Sprintf("baseline v%s only; later versions require an explicit reviewed entry or a valid minimum-cli-version marker", p.Baseline)
	}
	return fmt.Sprintf("baseline v%s plus reviewed versions %s; other versions require a valid minimum-cli-version marker",
		p.Baseline, strings.Join(p.ReviewedVersions, ", "))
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

// HasWorkerAssets reports whether the release carries both contract assets
// for its own stable version: the versioned archive and checksums.txt. It
// is the discovery filter: a prerelease tag has no stable Version() and is
// never a discovery candidate.
func (r GitHubRelease) HasWorkerAssets() bool {
	v := r.Version()
	if v == "" {
		return false
	}
	return r.HasWorkerAssetsFor(v)
}

// HasWorkerAssetsFor reports whether the release carries both contract
// assets for the given exact version (stable or prerelease): the versioned
// archive and checksums.txt. Exact-pin paths use it with the pinned version
// so a prerelease pin checks its own asset names.
func (r GitHubRelease) HasWorkerAssetsFor(version string) bool {
	wantArchive := AssetName(version)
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
// release notes body. The marker accepts the same strict grammar as pins: a
// stable X.Y.Z or a strict semver prerelease X.Y.Z-suffix. For an exact
// prerelease pin the marker must equal the pinned version exactly (the
// lockstep rule enforced by ValidatePinnedVersion); for stable pins the
// existing policy rules apply. It returns:
//
//   - ("", false, nil) when the marker is absent: no constraint declared.
//   - (version, true, nil) when exactly one marker is present and valid.
//   - ("", true, err) when the marker is present but malformed, or when
//     multiple markers are present (duplicate/ambiguous declaration):
//     compatibility cannot be determined and must not be guessed.
func (r GitHubRelease) MinimumCLIVersion() (string, bool, error) {
	var found []string
	for _, line := range strings.Split(r.Body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, minCLIVersionMarker) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line, minCLIVersionMarker))
		rest = strings.TrimPrefix(rest, ":")
		rest = strings.TrimSpace(rest)
		if !ValidReleaseVersion(rest) {
			return "", true, fmt.Errorf("release %s: malformed %q marker %q (expected strict X.Y.Z or prerelease X.Y.Z-suffix); compatibility unknown, refusing to guess", r.TagName, minCLIVersionMarker, rest)
		}
		found = append(found, rest)
	}
	if len(found) == 0 {
		return "", false, nil
	}
	if len(found) > 1 {
		return "", true, fmt.Errorf("release %s: duplicate %q markers (%s); compatibility unknown, refusing to guess", r.TagName, minCLIVersionMarker, strings.Join(found, ", "))
	}
	return found[0], true, nil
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
// configured repository, in API order (newest first), paginating with
// explicitly constructed page URLs (per_page/page parameters) — arbitrary
// "next" link URLs from response headers are never followed. Pagination is
// bounded to maxReleasePages pages; when the last allowed page comes back
// full, more releases exist than this CLI will scan and an overflow error
// is returned so the caller fails closed instead of silently working with
// a partial list. Drafts and prereleases are included in the raw list;
// callers filter them.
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
	var all []GitHubRelease
	for page := 1; page <= maxReleasePages; page++ {
		url := fmt.Sprintf("%s/repos/%s/releases?per_page=%d&page=%d", base, repo, releasesPerPage, page)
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
		body, err := func() ([]byte, error) {
			//nolint:errcheck // the read result is what matters; a body close error after the read is not actionable here
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("release discovery: GET %s: unexpected status %s", url, resp.Status)
			}
			b, rErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			if rErr != nil {
				return nil, fmt.Errorf("release discovery: read %s: %w", url, rErr)
			}
			return b, nil
		}()
		if err != nil {
			return nil, err
		}
		var pageReleases []GitHubRelease
		if err := json.Unmarshal(body, &pageReleases); err != nil {
			return nil, fmt.Errorf("release discovery: parse %s: %w", url, err)
		}
		all = append(all, pageReleases...)
		if len(pageReleases) < releasesPerPage {
			// Short page: this is the last page.
			break
		}
		if page == maxReleasePages {
			return nil, fmt.Errorf("release discovery: more than %d releases exist (page %d of %d is full); refusing to scan a partial list — narrow the query or raise the bound deliberately", maxReleasePages*releasesPerPage, page, maxReleasePages)
		}
	}
	return all, nil
}

// GetReleaseByTag fetches a single release by its git tag (e.g. "v0.1.1")
// from the GitHub API. It is used to read the release notes (and thus any
// minimum-cli-version marker) of an explicitly pinned version. It returns
// (nil, nil) when the tag does not exist (404).
func (d Discoverer) GetReleaseByTag(ctx context.Context, tag string) (*GitHubRelease, error) {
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
	url := fmt.Sprintf("%s/repos/%s/releases/tags/%s", base, repo, tag)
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
	//nolint:errcheck // the read result is what matters; a body close error after the read is not actionable here
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release discovery: GET %s: unexpected status %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("release discovery: read %s: %w", url, err)
	}
	var rel GitHubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, fmt.Errorf("release discovery: parse %s: %w", url, err)
	}
	return &rel, nil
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
	// CLIVersionKnown reports whether CurrentCLI is a valid release version
	// (stable X.Y.Z or strict semver prerelease). When false, declared
	// minimum-CLI requirements cannot be verified and are enforced
	// fail-closed (treated as unmet).
	CLIVersionKnown bool
	// Skipped lists releases that were published and stable but not selected,
	// with the reason each was skipped. It powers honest diagnostics.
	Skipped []SkippedRelease
}

// SkippedRelease records why one published stable release was not selected.
type SkippedRelease struct {
	Version string
	Reason  string
}

// cliVersionSatisfies reports whether the running CLI version satisfies a
// declared minimum. It returns (satisfied, known):
//   - known=false when the running CLI version is not a valid release
//     version (e.g. "dev"): the requirement cannot be verified and is
//     treated as UNMET (fail-closed) — a dev/unknown CLI never bypasses a
//     declared minimum.
//   - known=true when the running CLI is a stable X.Y.Z or a strict semver
//     prerelease; the comparison uses semver precedence, so a prerelease
//     running CLI satisfies a stable minimum only when it ranks at or above
//     it (0.3.0-rc.1 satisfies 0.2.0 but NOT 0.3.0 — a prerelease precedes
//     its own stable release).
func cliVersionSatisfies(currentCLI, minimum string) (satisfied, known bool) {
	if !ValidReleaseVersion(currentCLI) {
		return false, false
	}
	return CompareVersions(currentCLI, minimum) >= 0, true
}

// ResolveDiscovery discovers the latest compatible stable worker release and
// classifies the outcome against the installed version and the running CLI
// version. It never returns a candidate that would downgrade the installed
// worker, never guesses compatibility outside the centralized
// CompatibilityPolicy, and never selects a release whose minimum CLI version
// exceeds the running CLI (a dev/unknown CLI version cannot verify the
// requirement and is treated as not satisfying it).
func (d Discoverer) ResolveDiscovery(ctx context.Context, installedVersion, currentCLIVersion string) (*DiscoveryResult, error) {
	releases, err := d.ListReleases(ctx)
	if err != nil {
		return nil, err
	}
	result := &DiscoveryResult{
		InstalledVersion: installedVersion,
		CurrentCLI:       currentCLIVersion,
		CLIVersionKnown:  ValidReleaseVersion(currentCLIVersion),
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
		minCLI, declared, mErr := rel.MinimumCLIVersion()
		if mErr != nil {
			result.Skipped = append(result.Skipped, SkippedRelease{Version: v, Reason: mErr.Error()})
			continue
		}

		// Centralized policy: baseline or explicitly reviewed versions are
		// supported without metadata. Any other version needs a valid
		// minimum-cli-version marker that the running CLI satisfies.
		policyOK := CompatibilityPolicy.SupportsMetadata(v)
		if !policyOK && !declared {
			result.Skipped = append(result.Skipped, SkippedRelease{
				Version: v,
				Reason: fmt.Sprintf("not the known baseline (v%s), not in the reviewed list, and no minimum-cli-version marker declared; compatibility is not validated — refusing to guess (policy: %s)",
					CompatibilityPolicy.Baseline, CompatibilityPolicy.Describe()),
			})
			continue
		}

		if declared {
			satisfied, known := cliVersionSatisfies(currentCLIVersion, minCLI)
			if !satisfied {
				// The release needs a newer (or verifiable) CLI: remember it
				// to explain the required upgrade, but never select it.
				reason := fmt.Sprintf("requires CLI >= %s", minCLI)
				if !known {
					reason = fmt.Sprintf("requires CLI >= %s but the running CLI version %q is not a known release version; the requirement cannot be verified", minCLI, currentCLIVersion)
				}
				if cliUpgradeCandidate == nil || CompareVersions(v, cliUpgradeVersion) > 0 {
					cliUpgradeCandidate = rel
					cliUpgradeVersion = v
					cliUpgradeMinCLI = minCLI
				}
				result.Skipped = append(result.Skipped, SkippedRelease{Version: v, Reason: reason})
				continue
			}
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
			// Installed is already the best compatible release. When a
			// newer published release exists but requires a newer CLI,
			// explain the upgrade path instead of silently reporting
			// "up to date".
			if cliUpgradeCandidate != nil && CompareVersions(cliUpgradeVersion, installedVersion) > 0 && CompareVersions(cliUpgradeVersion, bestVersion) > 0 {
				result.Status = "cli-upgrade-required"
				result.Candidate = cliUpgradeCandidate
				result.CandidateVersion = cliUpgradeVersion
				result.MinimumCLI = cliUpgradeMinCLI
				return result, nil
			}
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
		if installedVersion != "" && CompareVersions(cliUpgradeVersion, installedVersion) <= 0 {
			// An older/equal incompatible release is not an upgrade path.
			// Keep the skipped reason visible, but do not tell the user to
			// upgrade the CLI for a candidate that is not newer than the
			// installed worker.
			result.Status = "no-compatible"
			return result, nil
		}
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
// centralized compatibility policy and the running CLI version. It returns
// an error when the version is malformed (neither a strict stable X.Y.Z nor
// a strict semver prerelease), is not supported by the policy, requires a
// newer CLI than the running one, or would downgrade the installed worker
// under semver precedence (a prerelease ranks below its own stable release,
// so pinning 0.3.0-rc.1 over an installed 0.3.0 is a downgrade that needs
// --allow-downgrade). A dev/unknown running CLI version never bypasses a
// declared minimum-CLI requirement.
//
// Prerelease pins follow the lockstep rule: the release notes must carry
// exactly one minimum-cli-version marker EQUAL to the pinned prerelease
// version (duplicate markers are already refused by MinimumCLIVersion), and
// the running CLI must satisfy it under semver precedence — worker
// X-rc.N needs a CLI at or above X-rc.N, so worker rc.2 cannot be pinned
// with CLI rc.1. A prerelease version is never authorized through
// CompatibilityPolicy (SupportsMetadata lists stable versions only); the
// lockstep marker is the only compatibility path for a prerelease pin.
//
// The caller still verifies the release exists and matches checksums through
// the normal Fetcher.Fetch path, and verifies the release metadata (exact
// tag, not a draft, prerelease flag consistent with the requested suffix)
// before calling this. minimumCLI and minimumCLIDeclared come from the
// release's notes (GitHubRelease.MinimumCLIVersion); pass declared=false
// when the release notes carry no marker.
func ValidatePinnedVersion(pinned, installedVersion, currentCLIVersion, minimumCLI string, minimumCLIDeclared bool, allowDowngrade bool) error {
	if !ValidReleaseVersion(pinned) {
		return fmt.Errorf("release: invalid version %q (expected strict X.Y.Z or a strict semver prerelease such as X.Y.Z-rc.1)", pinned)
	}

	if IsPrerelease(pinned) {
		// Lockstep rule: an exact prerelease pin is authorized only by a
		// single minimum-cli-version marker equal to the pinned version.
		if !minimumCLIDeclared || minimumCLI != pinned {
			return fmt.Errorf("release: prerelease pin %s requires exactly one minimum-cli-version marker equal to the pinned version (got %q); refusing an unverified prerelease compatibility — the CLI prerelease must be released first or alongside", pinned, minimumCLI)
		}
	}

	policyOK := CompatibilityPolicy.SupportsMetadata(pinned)
	if !policyOK && !minimumCLIDeclared {
		return fmt.Errorf("release: worker version %s is not the known baseline (v%s), not in the reviewed list, and declares no minimum-cli-version marker; compatibility is not validated — refusing to guess. Use a supported version or upgrade the CLI (see docs/release-contract.md; policy: %s)",
			pinned, CompatibilityPolicy.Baseline, CompatibilityPolicy.Describe())
	}
	if minimumCLIDeclared {
		satisfied, known := cliVersionSatisfies(currentCLIVersion, minimumCLI)
		if !satisfied {
			if !known {
				return fmt.Errorf("release: worker version %s requires CLI >= %s but the running CLI version %q is not a known release version; the requirement cannot be verified — refusing to bypass it. Upgrade to a released CLI build (see docs/release-contract.md)", pinned, minimumCLI, currentCLIVersion)
			}
			return fmt.Errorf("release: worker version %s requires CLI >= %s (running: %s); upgrade the CLI first, then rerun (see docs/release-contract.md)", pinned, minimumCLI, currentCLIVersion)
		}
	}
	if installedVersion != "" && CompareVersions(pinned, installedVersion) < 0 && !allowDowngrade {
		return fmt.Errorf("release: pinned version %s is older than the installed %s; refusing an implicit downgrade — pass --allow-downgrade explicitly if this is intended", pinned, installedVersion)
	}
	return nil
}

// CompareVersions compares two release versions under semver precedence.
// It returns -1 when a < b, 0 when equal, +1 when a > b: the numeric core
// first; a prerelease ranks below the same core's stable release; two
// prereleases compare identifier by identifier (numeric by value, numeric
// before alphanumeric, alphanumeric lexically, shorter set first on an
// equal prefix). Inputs that are not valid release versions compare as
// plain strings; callers must validate with ValidReleaseVersion (or
// VersionPattern on stable-only paths) first.
func CompareVersions(a, b string) int {
	pa, errA := parseReleaseVersion(a)
	pb, errB := parseReleaseVersion(b)
	if errA != nil || errB != nil {
		return strings.Compare(a, b)
	}
	for i := 0; i < 3; i++ {
		if pa.core[i] != pb.core[i] {
			if pa.core[i] < pb.core[i] {
				return -1
			}
			return 1
		}
	}
	return comparePrerelease(pa.pre, pb.pre)
}

package release

import (
	"context"
	"fmt"
)

// ValidatePinnedRelease performs the full official validation of an explicit
// worker pin against the published release metadata and the centralized
// compatibility policy: strict grammar, exact tag existence and match, draft
// refusal, prerelease-channel consistency in both directions, contract
// assets, release-notes marker and policy (including the prerelease
// lockstep marker rule). It is shared by the update pin path (cli
// resolvePinned) and the setup pin path (provision stepRelease) so a fresh
// install performs the same official tag, draft, channel, asset, marker and
// policy validation as an update pin — an RC can never be installed without
// checking its marker and prerelease flag. It returns the declared minimum
// CLI version ("" when the release notes carry no marker). Errors are
// returned unprefixed; callers add their command or step prefix.
//
// The caller decides WHEN this runs: the setup path invokes it inside the
// release step that actually downloads, after the established key, target
// and input refusals and only when that step executes, so completed stages
// and early refusals perform no metadata request.
func ValidatePinnedRelease(ctx context.Context, d Discoverer, pinned, installed, cliVersion string, allowDowngrade bool) (string, error) {
	if !ValidReleaseVersion(pinned) {
		return "", fmt.Errorf("invalid version %q (expected strict X.Y.Z or a strict semver prerelease such as X.Y.Z-rc.1)", pinned)
	}

	rel, err := d.GetReleaseByTag(ctx, Tag(pinned))
	if err != nil {
		return "", fmt.Errorf("cannot verify worker release v%s against the compatibility policy: %w", pinned, err)
	}
	if rel == nil {
		return "", fmt.Errorf("worker release v%s does not exist on %s; refusing to pin an unverifiable version", pinned, DefaultWorkerRepo)
	}
	if rel.TagName != Tag(pinned) {
		return "", fmt.Errorf("worker release tag mismatch for pin v%s: exact tag %s returned metadata for %q; refusing to pin unverifiable release metadata", pinned, Tag(pinned), rel.TagName)
	}
	if rel.Draft {
		return "", fmt.Errorf("worker release v%s is a draft; drafts can never be pinned", pinned)
	}
	if rel.Prerelease != IsPrerelease(pinned) {
		if IsPrerelease(pinned) {
			return "", fmt.Errorf("worker release v%s is not marked as a prerelease; a prerelease pin requires release metadata marked prerelease — refusing mismatched metadata", pinned)
		}
		return "", fmt.Errorf("worker release v%s is marked as a prerelease; a stable pin cannot consume a prerelease release — pin the exact prerelease version explicitly instead", pinned)
	}
	if !rel.HasWorkerAssetsFor(pinned) {
		return "", fmt.Errorf("worker release v%s is missing required contract assets (expected %s and %s); refusing to pin an unverifiable release", pinned, AssetName(pinned), ChecksumsFile)
	}

	minCLI, minCLIDeclared, mErr := rel.MinimumCLIVersion()
	if mErr != nil {
		return "", mErr
	}
	if err := ValidatePinnedVersion(pinned, installed, cliVersion, minCLI, minCLIDeclared, allowDowngrade); err != nil {
		return "", err
	}
	return minCLI, nil
}

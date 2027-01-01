package prompts

import (
	"context"
	"fmt"
	"os"

	"github.com/mistral-review/cli/internal/release"
)

// UpstreamResolver resolves the newest compatible published worker release.
// It abstracts release.Discoverer so tests can fake discovery.
type UpstreamResolver interface {
	// ResolveLatestCompatible returns the X.Y.Z version of the newest
	// published stable release compatible with the running CLI, or an error
	// when none can be determined.
	ResolveLatestCompatible(ctx context.Context, installedVersion, cliVersion string) (string, error)
}

// DiscovererResolver wraps release.Discoverer as an UpstreamResolver.
type DiscovererResolver struct {
	Discoverer release.Discoverer
}

// ResolveLatestCompatible implements UpstreamResolver with the same
// compatibility policy the update command uses.
func (r DiscovererResolver) ResolveLatestCompatible(ctx context.Context, installedVersion, cliVersion string) (string, error) {
	res, err := r.Discoverer.ResolveDiscovery(ctx, installedVersion, cliVersion)
	if err != nil {
		return "", fmt.Errorf("prompts: cannot discover worker releases: %w", err)
	}
	switch res.Status {
	case "update-available", "up-to-date":
		if res.CandidateVersion == "" {
			return "", fmt.Errorf("prompts: discovery returned status %q without a candidate version", res.Status)
		}
		return res.CandidateVersion, nil
	default:
		return "", fmt.Errorf("prompts: no compatible published worker release (discovery status %q); cannot compare against upstream defaults", res.Status)
	}
}

// UpstreamDefault is the default template of one mode from a fetched,
// SHA256-verified upstream release.
type UpstreamDefault struct {
	Version       string
	ReleaseSHA256 string
	Raw           []byte
	Validated     *ValidatedTemplate
	workDir       string
}

// Cleanup removes the temporary extraction.
func (u *UpstreamDefault) Cleanup() {
	if u.workDir != "" {
		_ = os.RemoveAll(u.workDir)
	}
}

// FetchUpstreamDefault resolves the newest compatible release, downloads and
// SHA256-verifies its archive into a temporary directory, and reads the mode
// default from that verified extraction. Defaults are never read from a
// mutable work directory or the GitHub contents API.
func FetchUpstreamDefault(ctx context.Context, resolver UpstreamResolver, fetcher release.Fetcher, installedVersion, cliVersion, mode string) (*UpstreamDefault, error) {
	if !ValidMode(mode) {
		return nil, fmt.Errorf("prompts: unsupported mode %q (expected general or security)", mode)
	}
	version, err := resolver.ResolveLatestCompatible(ctx, installedVersion, cliVersion)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "mistral-review-prompts-upstream-*")
	if err != nil {
		return nil, fmt.Errorf("prompts: create upstream verification directory: %w", err)
	}
	artifact, err := fetcher.Fetch(ctx, version, tmp)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return nil, fmt.Errorf("prompts: cannot fetch and verify upstream worker v%s: %w", version, err)
	}
	manifest, err := LoadManifest(artifact.WorkDir)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return nil, fmt.Errorf("prompts: upstream worker v%s has no valid prompt manifest: %w", version, err)
	}
	raw, validated, err := LoadDefault(artifact.WorkDir, mode, manifest)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return nil, fmt.Errorf("prompts: cannot read the %s default of upstream worker v%s: %w", mode, version, err)
	}
	return &UpstreamDefault{
		Version:       version,
		ReleaseSHA256: artifact.SHA256,
		Raw:           raw,
		Validated:     validated,
		workDir:       tmp,
	}, nil
}

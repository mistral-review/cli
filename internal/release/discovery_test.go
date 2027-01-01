package release

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeGitHubReleases serves a releases list payload at /repos/<repo>/releases.
// It supports pagination via ?per_page=N&page=M query parameters.
func fakeGitHubReleases(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/mistral-review/workflow/releases", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// fakeGitHubReleasesPaginated serves different payloads per page number.
func fakeGitHubReleasesPaginated(t *testing.T, pages map[int]string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/mistral-review/workflow/releases", func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if p := r.URL.Query().Get("page"); p != "" {
			fmt.Sscanf(p, "%d", &page)
		}
		body, ok := pages[page]
		if !ok {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "[]")
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// fakeGitHubReleaseByTag serves a single release payload at
// /repos/<repo>/releases/tags/<tag>.
func fakeGitHubReleaseByTag(t *testing.T, tag string, status int, body string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/mistral-review/workflow/releases/tags/"+tag, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func releaseJSON(tag string, draft, prerelease bool, body string, assets ...string) string {
	assetJSON := make([]string, 0, len(assets))
	for _, a := range assets {
		assetJSON = append(assetJSON, fmt.Sprintf(`{"name":%q}`, a))
	}
	return fmt.Sprintf(`{"tag_name":%q,"name":%q,"draft":%t,"prerelease":%t,"published_at":"2024-01-01T00:00:00Z","body":%q,"assets":[%s]}`,
		tag, tag, draft, prerelease, body, strings.Join(assetJSON, ","))
}

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.1.0", "0.1.0", 0},
		{"0.1.0", "0.1.1", -1},
		{"0.1.1", "0.1.0", 1},
		{"0.1.9", "0.1.10", -1},
		{"0.2.0", "0.1.99", 1},
		{"1.0.0", "0.99.99", 1},
		{"0.10.0", "0.9.0", 1},
		// Semver prerelease precedence (section 11).
		{"0.3.0-rc.1", "0.3.0-rc.1", 0},
		{"0.3.0-rc.1", "0.3.0", -1}, // a prerelease precedes its stable release
		{"0.3.0", "0.3.0-rc.1", 1},
		{"0.3.0-rc.1", "0.3.0-rc.2", -1},
		{"0.3.0-rc.2", "0.3.0-rc.10", -1},    // numeric identifiers compare by value
		{"0.3.0-rc.10", "0.3.0", -1},         // any prerelease precedes the final
		{"0.3.0-rc.1", "0.3.0-beta", 1},      // alphanumeric identifiers compare lexically
		{"0.3.0-alpha", "0.3.0-alpha.1", -1}, // a shorter identifier set ranks first
		{"0.3.0-1", "0.3.0-alpha", -1},       // numeric identifiers rank below alphanumeric
		{"0.3.0-rc.1", "0.2.9", 1},           // the numeric core dominates
		{"0.3.0-rc.1", "0.3.1-rc.1", -1},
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
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestCompatibilityPolicyBaseline(t *testing.T) {
	if !CompatibilityPolicy.SupportsMetadata("0.1.0") {
		t.Error("baseline 0.1.0 should be supported by policy")
	}
	// 0.1.1 is NOT automatically supported: no blanket 0.1.x compatibility.
	if CompatibilityPolicy.SupportsMetadata("0.1.1") {
		t.Error("0.1.1 should NOT be supported by policy alone (no blanket 0.1.x)")
	}
	if CompatibilityPolicy.SupportsMetadata("0.2.0") {
		t.Error("0.2.0 should NOT be supported by policy alone")
	}
	if CompatibilityPolicy.SupportsMetadata("not-a-version") {
		t.Error("malformed version should NOT be supported")
	}
	// A prerelease version is not implicitly supported: it needs an explicit
	// reviewed entry or a satisfiable marker, exactly like any unreviewed
	// stable version.
	if CompatibilityPolicy.SupportsMetadata("0.3.0-rc.1") {
		t.Error("prerelease 0.3.0-rc.1 should NOT be supported by policy alone")
	}
}

func TestCompatibilityPolicyReviewedVersions(t *testing.T) {
	p := WorkerCompatibilityPolicy{Baseline: "0.1.0", ReviewedVersions: []string{"0.1.1", "0.1.2"}}
	if !p.SupportsMetadata("0.1.0") {
		t.Error("baseline should be supported")
	}
	if !p.SupportsMetadata("0.1.1") {
		t.Error("reviewed 0.1.1 should be supported")
	}
	if !p.SupportsMetadata("0.1.2") {
		t.Error("reviewed 0.1.2 should be supported")
	}
	if p.SupportsMetadata("0.1.3") {
		t.Error("non-reviewed 0.1.3 should NOT be supported by policy alone")
	}
}

func TestDiscoverBaselineUpdateAvailable(t *testing.T) {
	// 0.1.1 declares minimum-cli-version: 0.1.0, running CLI is 0.1.0.
	// The marker makes 0.1.1 compatible (it is not baseline/reviewed).
	body := "[" +
		releaseJSON("v0.1.1", false, false, "minimum-cli-version: 0.1.0", AssetName("0.1.1"), ChecksumsFile) + "," +
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.Status != "update-available" {
		t.Fatalf("status = %q, want update-available", res.Status)
	}
	if res.CandidateVersion != "0.1.1" {
		t.Errorf("candidate = %q, want 0.1.1", res.CandidateVersion)
	}
}

func TestDiscoverNoBlanketCompatibility(t *testing.T) {
	// 0.1.1 has NO minimum-cli-version marker and is not baseline/reviewed.
	// It must be skipped: no guessed compatibility.
	body := "[" +
		releaseJSON("v0.1.1", false, false, "", AssetName("0.1.1"), ChecksumsFile) + "," +
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	// 0.1.1 skipped (no marker, not baseline), 0.1.0 == installed => up-to-date.
	if res.Status != "up-to-date" {
		t.Errorf("status = %q, want up-to-date", res.Status)
	}
	found := false
	for _, s := range res.Skipped {
		if s.Version == "0.1.1" && strings.Contains(s.Reason, "no minimum-cli-version marker") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 0.1.1 skipped for missing marker, got %+v", res.Skipped)
	}
}

func TestDiscoverSkipsDraftsAndPrereleases(t *testing.T) {
	body := "[" +
		releaseJSON("v0.2.0", false, true, "minimum-cli-version: 0.1.0", AssetName("0.2.0"), ChecksumsFile) + "," + // prerelease
		releaseJSON("v0.3.0-rc.1", false, true, "minimum-cli-version: 0.1.0", AssetName("0.3.0-rc.1"), ChecksumsFile) + "," + // prerelease tag: never a discovery candidate
		releaseJSON("v0.1.5", true, false, "minimum-cli-version: 0.1.0", AssetName("0.1.5"), ChecksumsFile) + "," + // draft
		releaseJSON("v0.1.1", false, false, "minimum-cli-version: 0.1.0", AssetName("0.1.1"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.CandidateVersion != "0.1.1" {
		t.Errorf("candidate = %q, want 0.1.1 (drafts and prereleases skipped)", res.CandidateVersion)
	}
}

// TestDiscoverInstalledPrereleaseMovesToStable proves an installed
// prerelease (0.3.0-rc.1) is offered the stable 0.3.0 through the intended
// stable discovery path, while RCs are skipped by BOTH the prerelease flag
// and the version suffix — an RC is never an automatic latest candidate.
func TestDiscoverInstalledPrereleaseMovesToStable(t *testing.T) {
	body := "[" +
		releaseJSON("v0.3.0-rc.2", false, true, "minimum-cli-version: 0.3.0-rc.2", AssetName("0.3.0-rc.2"), ChecksumsFile) + "," + // newer RC, flag set: skipped
		releaseJSON("v0.3.0-rc.3", false, false, "minimum-cli-version: 0.3.0-rc.3", AssetName("0.3.0-rc.3"), ChecksumsFile) + "," + // RC suffix without the flag: still skipped
		releaseJSON("v0.3.0", false, false, "minimum-cli-version: 0.1.0", AssetName("0.3.0"), ChecksumsFile) + // stable: the intended path
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.3.0-rc.1", "0.3.0-rc.1")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.CandidateVersion != "0.3.0" {
		t.Errorf("candidate = %q, want 0.3.0 (stable path from an installed RC; RCs never automatic)", res.CandidateVersion)
	}
}

func TestDiscoverUpToDate(t *testing.T) {
	body := "[" +
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.Status != "up-to-date" {
		t.Errorf("status = %q, want up-to-date", res.Status)
	}
}

func TestDiscoverNoDowngrade(t *testing.T) {
	// Installed 0.1.0, only 0.1.0 published: must NOT downgrade.
	body := "[" +
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.Status != "up-to-date" {
		t.Errorf("status = %q, want up-to-date (no implicit downgrade)", res.Status)
	}
}

func TestDiscoverMinimumCLIRequired(t *testing.T) {
	// 0.1.5 declares minimum-cli-version: 0.2.0; running CLI is 0.1.0.
	body := "[" +
		releaseJSON("v0.1.5", false, false, "minimum-cli-version: 0.2.0", AssetName("0.1.5"), ChecksumsFile) + "," +
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	// 0.1.5 needs CLI 0.2.0 but 0.1.0 is still compatible and equal to installed.
	// Since 0.1.5 > installed 0.1.0 and needs a newer CLI, explain the upgrade.
	if res.Status != "cli-upgrade-required" {
		t.Errorf("status = %q, want cli-upgrade-required (newer release needs newer CLI)", res.Status)
	}
	if res.CandidateVersion != "0.1.5" {
		t.Errorf("candidate = %q, want 0.1.5", res.CandidateVersion)
	}
	if res.MinimumCLI != "0.2.0" {
		t.Errorf("minimumCLI = %q, want 0.2.0", res.MinimumCLI)
	}
}

func TestDiscoverCLIUpgradeRequired(t *testing.T) {
	// Only 0.1.5 is published (needs marker since not baseline) and it needs CLI >= 0.2.0.
	body := "[" +
		releaseJSON("v0.1.5", false, false, "minimum-cli-version: 0.2.0", AssetName("0.1.5"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.Status != "cli-upgrade-required" {
		t.Errorf("status = %q, want cli-upgrade-required", res.Status)
	}
	if res.MinimumCLI != "0.2.0" {
		t.Errorf("minimumCLI = %q, want 0.2.0", res.MinimumCLI)
	}
	if res.CandidateVersion != "0.1.5" {
		t.Errorf("candidate = %q, want 0.1.5", res.CandidateVersion)
	}
}

func TestDiscoverOlderIncompatibleIsNotUpgrade(t *testing.T) {
	// The only candidate is equal to the installed worker and requires a
	// newer CLI. It is not a newer-than-best upgrade path.
	body := "[" +
		releaseJSON("v0.1.0", false, false, "minimum-cli-version: 0.2.0", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.Status != "no-compatible" {
		t.Fatalf("status = %q, want no-compatible for an older/equal incompatible candidate", res.Status)
	}
	if res.CandidateVersion != "" {
		t.Errorf("candidate = %q, want no upgrade candidate", res.CandidateVersion)
	}
}

func TestDiscoverMinimumCLISatisfied(t *testing.T) {
	// Running CLI 0.2.0 satisfies the minimum-cli-version: 0.2.0 marker.
	body := "[" +
		releaseJSON("v0.1.5", false, false, "minimum-cli-version: 0.2.0", AssetName("0.1.5"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.2.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.Status != "update-available" {
		t.Errorf("status = %q, want update-available", res.Status)
	}
	if res.CandidateVersion != "0.1.5" {
		t.Errorf("candidate = %q, want 0.1.5", res.CandidateVersion)
	}
}

func TestDiscoverDevCLINeverBypassesMinimum(t *testing.T) {
	// Running CLI is "dev" (non-semver). A release declaring
	// minimum-cli-version must NOT be treated as compatible: the requirement
	// cannot be verified, so it is fail-closed (cli-upgrade-required).
	body := "[" +
		releaseJSON("v0.1.5", false, false, "minimum-cli-version: 0.2.0", AssetName("0.1.5"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "dev")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.Status != "cli-upgrade-required" {
		t.Errorf("status = %q, want cli-upgrade-required (dev CLI cannot verify minimum)", res.Status)
	}
	if res.CLIVersionKnown {
		t.Error("CLIVersionKnown should be false for dev build")
	}
	found := false
	for _, s := range res.Skipped {
		if s.Version == "0.1.5" && strings.Contains(s.Reason, "cannot be verified") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 0.1.5 skipped with unverifiable-requirement reason, got %+v", res.Skipped)
	}
}

func TestDiscoverDevCLIWithSatisfiableMarker(t *testing.T) {
	// Dev CLI + marker that any CLI would satisfy (minimum-cli-version: 0.1.0).
	// Still fail-closed: dev cannot be verified as >= 0.1.0.
	body := "[" +
		releaseJSON("v0.1.5", false, false, "minimum-cli-version: 0.1.0", AssetName("0.1.5"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "dev")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	// Dev CLI cannot verify even a low minimum: fail closed.
	if res.Status != "cli-upgrade-required" {
		t.Errorf("status = %q, want cli-upgrade-required (dev CLI never bypasses declared minimum)", res.Status)
	}
}

func TestDiscoverMalformedMinimumCLI(t *testing.T) {
	body := "[" +
		releaseJSON("v0.1.5", false, false, "minimum-cli-version: not-a-version", AssetName("0.1.5"), ChecksumsFile) + "," +
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	found := false
	for _, s := range res.Skipped {
		if s.Version == "0.1.5" && strings.Contains(s.Reason, "malformed") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 0.1.5 skipped as malformed, got %+v", res.Skipped)
	}
	if res.Status != "up-to-date" {
		t.Errorf("status = %q, want up-to-date", res.Status)
	}
}

func TestDiscoverDuplicateMinimumCLI(t *testing.T) {
	// Two minimum-cli-version markers in the same release notes: ambiguous.
	body := "[" +
		releaseJSON("v0.1.5", false, false, "minimum-cli-version: 0.2.0\nminimum-cli-version: 0.3.0", AssetName("0.1.5"), ChecksumsFile) + "," +
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	found := false
	for _, s := range res.Skipped {
		if s.Version == "0.1.5" && strings.Contains(s.Reason, "duplicate") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 0.1.5 skipped as duplicate marker, got %+v", res.Skipped)
	}
}

func TestDiscoverMissingAssets(t *testing.T) {
	body := "[" +
		releaseJSON("v0.1.5", false, false, "") + "," + // no assets at all
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	found := false
	for _, s := range res.Skipped {
		if s.Version == "0.1.5" && strings.Contains(s.Reason, "missing contract assets") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 0.1.5 skipped for missing assets, got %+v", res.Skipped)
	}
}

func TestDiscoverNetworkFailure(t *testing.T) {
	srv := fakeGitHubReleases(t, http.StatusInternalServerError, `{"message":"boom"}`)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	_, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err == nil {
		t.Fatal("expected error on 500")
	}
	if !strings.Contains(err.Error(), "unexpected status") {
		t.Errorf("error = %v, want status mention", err)
	}
}

func TestDiscoverMalformedJSON(t *testing.T) {
	srv := fakeGitHubReleases(t, http.StatusOK, `not json at all`)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	_, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err == nil {
		t.Fatal("expected error on malformed JSON")
	}
}

func TestDiscoverEmptyList(t *testing.T) {
	srv := fakeGitHubReleases(t, http.StatusOK, `[]`)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.Status != "no-compatible" {
		t.Errorf("status = %q, want no-compatible", res.Status)
	}
}

func TestDiscoverUnreachableServer(t *testing.T) {
	d := Discoverer{APIBase: "http://127.0.0.1:1", HTTP: &http.Client{}}
	_, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err == nil {
		t.Fatal("expected error on unreachable server")
	}
}

// --- Pagination tests ---

func TestListReleasesPagination(t *testing.T) {
	// Page 1 returns a full page (100 items), page 2 returns a short page.
	// We simulate this by using a small per_page override in the test.
	// Since releasesPerPage is a const, we test with the real const by
	// generating enough items.
	page1Items := make([]string, 0, releasesPerPage)
	for i := 0; i < releasesPerPage; i++ {
		page1Items = append(page1Items, releaseJSON(fmt.Sprintf("v0.1.%d", i), false, false, "minimum-cli-version: 0.1.0", AssetName(fmt.Sprintf("0.1.%d", i)), ChecksumsFile))
	}
	page1 := "[" + strings.Join(page1Items, ",") + "]"
	page2 := "[" + releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) + "]"

	srv := fakeGitHubReleasesPaginated(t, map[int]string{1: page1, 2: page2})
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	releases, err := d.ListReleases(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(releases) != releasesPerPage+1 {
		t.Errorf("got %d releases, want %d", len(releases), releasesPerPage+1)
	}
}

func TestListReleasesPaginationOverflow(t *testing.T) {
	// Every page returns a full page: at maxReleasePages the discovery must
	// fail with an overflow error instead of silently returning a partial list.
	fullPageItems := make([]string, 0, releasesPerPage)
	for i := 0; i < releasesPerPage; i++ {
		fullPageItems = append(fullPageItems, releaseJSON(fmt.Sprintf("v0.1.%d", i), false, false, "minimum-cli-version: 0.1.0", AssetName(fmt.Sprintf("0.1.%d", i)), ChecksumsFile))
	}
	fullPage := "[" + strings.Join(fullPageItems, ",") + "]"

	pages := map[int]string{}
	for p := 1; p <= maxReleasePages; p++ {
		pages[p] = fullPage
	}
	srv := fakeGitHubReleasesPaginated(t, pages)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	_, err := d.ListReleases(context.Background())
	if err == nil {
		t.Fatal("expected overflow error when all pages are full")
	}
	if !strings.Contains(err.Error(), "refusing to scan a partial list") {
		t.Errorf("error = %v, want overflow mention", err)
	}
}

func TestListReleasesSinglePage(t *testing.T) {
	// A single short page: no pagination needed.
	body := "[" +
		releaseJSON("v0.1.1", false, false, "minimum-cli-version: 0.1.0", AssetName("0.1.1"), ChecksumsFile) + "," +
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	releases, err := d.ListReleases(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(releases) != 2 {
		t.Errorf("got %d releases, want 2", len(releases))
	}
}

// --- GetReleaseByTag tests ---

func TestGetReleaseByTag(t *testing.T) {
	body := releaseJSON("v0.1.5", false, false, "minimum-cli-version: 0.2.0", AssetName("0.1.5"), ChecksumsFile)
	srv := fakeGitHubReleaseByTag(t, "v0.1.5", http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	rel, err := d.GetReleaseByTag(context.Background(), "v0.1.5")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if rel == nil {
		t.Fatal("expected release, got nil")
	}
	if rel.Version() != "0.1.5" {
		t.Errorf("version = %q, want 0.1.5", rel.Version())
	}
}

func TestGetReleaseByTagNotFound(t *testing.T) {
	srv := fakeGitHubReleaseByTag(t, "v9.9.9", http.StatusNotFound, `{"message":"Not Found"}`)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	rel, err := d.GetReleaseByTag(context.Background(), "v9.9.9")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if rel != nil {
		t.Errorf("expected nil for 404, got %+v", rel)
	}
}

// --- ValidatePinnedVersion tests ---

func TestValidatePinnedVersion(t *testing.T) {
	cases := []struct {
		name               string
		pinned             string
		installed          string
		currentCLI         string
		minimumCLI         string
		minimumCLIDeclared bool
		allowDowngrade     bool
		wantErr            bool
	}{
		// Baseline is always valid.
		{"baseline", "0.1.0", "", "0.1.0", "", false, false, false},
		{"baseline same installed", "0.1.0", "0.1.0", "0.1.0", "", false, false, false},
		// Non-baseline without marker: refused (no guessed compatibility).
		{"no marker not baseline", "0.1.1", "0.1.0", "0.1.0", "", false, false, true},
		// Non-baseline with satisfiable marker: valid.
		{"marker satisfied", "0.1.1", "0.1.0", "0.1.0", "0.1.0", true, false, false},
		{"marker satisfied newer cli", "0.1.5", "0.1.0", "0.2.0", "0.2.0", true, false, false},
		// Non-baseline with unmet marker: refused.
		{"marker unmet", "0.1.5", "0.1.0", "0.1.0", "0.2.0", true, false, true},
		// Dev CLI never bypasses a declared marker.
		{"dev cli bypass attempt", "0.1.5", "0.1.0", "dev", "0.1.0", true, false, true},
		{"dev cli low marker", "0.1.1", "0.1.0", "dev", "0.1.0", true, false, true},
		// Dev CLI + no marker + not baseline: still refused.
		{"dev cli no marker", "0.1.1", "0.1.0", "dev", "", false, false, true},
		// Invalid format.
		{"invalid format", "latest", "0.1.0", "0.1.0", "", false, false, true},
		{"invalid format v-prefixed", "v0.1.1", "0.1.0", "0.1.0", "", false, false, true},
		// Downgrade.
		{"downgrade", "0.1.0", "0.1.1", "0.1.0", "", false, false, true},
		{"downgrade allowed", "0.1.0", "0.1.1", "0.1.0", "", false, true, false},
		// Prerelease pins: lockstep marker equal to the pin, semver precedence.
		{"prerelease pin no marker", "0.3.0-rc.1", "0.1.0", "0.1.0", "", false, false, true},
		{"prerelease pin marker different from pin", "0.3.0-rc.1", "0.1.0", "0.3.0-rc.1", "0.2.0", true, false, true},
		{"prerelease pin lockstep marker satisfied", "0.3.0-rc.1", "0.1.0", "0.3.0-rc.1", "0.3.0-rc.1", true, false, false},
		{"stable cli above satisfies lockstep marker", "0.3.0-rc.1", "0.1.0", "0.3.0", "0.3.0-rc.1", true, false, false},
		{"prerelease pin cli below lockstep marker", "0.3.0-rc.1", "0.1.0", "0.2.0", "0.3.0-rc.1", true, false, true},
		{"prerelease pin dev cli", "0.3.0-rc.1", "0.1.0", "dev", "0.3.0-rc.1", true, false, true},
		// Worker rc.2 needs CLI >= rc.2: an rc.1 CLI cannot use it (lockstep).
		{"prerelease cli unmet lockstep newer rc", "0.3.0-rc.2", "0.3.0-rc.1", "0.3.0-rc.1", "0.3.0-rc.2", true, false, true},
		{"prerelease pin downgrade vs installed stable", "0.3.0-rc.1", "0.3.0", "0.3.0", "0.3.0-rc.1", true, false, true},
		{"prerelease pin downgrade allowed", "0.3.0-rc.1", "0.3.0", "0.3.0", "0.3.0-rc.1", true, true, false},
		{"stable pin over installed prerelease is an upgrade", "0.3.0", "0.3.0-rc.1", "0.3.0", "0.1.0", true, false, false},
		{"prerelease pin upgrade rc2 over rc1", "0.3.0-rc.2", "0.3.0-rc.1", "0.3.0-rc.2", "0.3.0-rc.2", true, false, false},
		{"malformed prerelease pin", "0.3.0-rc..1", "0.1.0", "0.1.0", "", false, false, true},
		{"prerelease pin leading-zero identifier", "0.3.0-rc.01", "0.1.0", "0.1.0", "", false, false, true},
		{"prerelease pin leading-zero core", "03.3.0-rc.1", "0.1.0", "0.1.0", "", false, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidatePinnedVersion(c.pinned, c.installed, c.currentCLI, c.minimumCLI, c.minimumCLIDeclared, c.allowDowngrade)
			if (err != nil) != c.wantErr {
				t.Errorf("ValidatePinnedVersion(%q, %q, %q, %q, %t, %t) error = %v, wantErr %t",
					c.pinned, c.installed, c.currentCLI, c.minimumCLI, c.minimumCLIDeclared, c.allowDowngrade, err, c.wantErr)
			}
		})
	}
}

func TestGitHubReleaseMinimumCLIVersion(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantVer   string
		wantFound bool
		wantErr   bool
	}{
		{"absent", "just some notes", "", false, false},
		{"valid", "minimum-cli-version: 0.2.0", "0.2.0", true, false},
		{"valid with spaces", "  minimum-cli-version:   0.2.0  ", "0.2.0", true, false},
		{"valid multiline", "some notes\nminimum-cli-version: 0.2.0\nmore notes", "0.2.0", true, false},
		{"malformed", "minimum-cli-version: latest", "", true, true},
		{"malformed empty", "minimum-cli-version:", "", true, true},
		{"prerelease marker accepted", "minimum-cli-version: 0.3.0-rc.1", "0.3.0-rc.1", true, false},
		{"prerelease marker leading-zero core refused", "minimum-cli-version: 03.3.0-rc.1", "", true, true},
		{"duplicate same", "minimum-cli-version: 0.2.0\nminimum-cli-version: 0.2.0", "", true, true},
		{"duplicate different", "minimum-cli-version: 0.2.0\nminimum-cli-version: 0.3.0", "", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := GitHubRelease{TagName: "v0.1.0", Body: c.body}
			ver, found, err := r.MinimumCLIVersion()
			if (err != nil) != c.wantErr {
				t.Errorf("error = %v, wantErr %t", err, c.wantErr)
			}
			if found != c.wantFound {
				t.Errorf("found = %t, want %t", found, c.wantFound)
			}
			if ver != c.wantVer {
				t.Errorf("version = %q, want %q", ver, c.wantVer)
			}
		})
	}
}

// TestHasWorkerAssetsForPrerelease proves the exact-pin asset check works
// for a prerelease version while the discovery filter (HasWorkerAssets,
// which requires a stable Version()) still refuses the same release.
func TestHasWorkerAssetsForPrerelease(t *testing.T) {
	var rel GitHubRelease
	if err := json.Unmarshal([]byte(releaseJSON("v0.3.0-rc.1", false, true, "", AssetName("0.3.0-rc.1"), ChecksumsFile)), &rel); err != nil {
		t.Fatalf("parse release JSON: %v", err)
	}
	if rel.Version() != "" {
		t.Errorf("Version() = %q, want empty for a prerelease tag (discovery filter)", rel.Version())
	}
	if rel.HasWorkerAssets() {
		t.Error("HasWorkerAssets() should be false for a prerelease tag (never a discovery candidate)")
	}
	if !rel.HasWorkerAssetsFor("0.3.0-rc.1") {
		t.Error("HasWorkerAssetsFor(0.3.0-rc.1) should find the prerelease contract assets")
	}
	if rel.HasWorkerAssetsFor("0.3.0") {
		t.Error("HasWorkerAssetsFor(0.3.0) should not match the prerelease asset names")
	}
}

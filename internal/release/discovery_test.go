package release

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeGitHubReleases serves a releases list payload at /repos/<repo>/releases.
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
	}
	for _, c := range cases {
		if got := CompareVersions(c.a, c.b); got != c.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestVersionRangeContains(t *testing.T) {
	r := VersionRange{Min: "0.1.0", Max: "0.2.0"}
	for _, v := range []string{"0.1.0", "0.1.1", "0.1.99"} {
		if !r.Contains(v) {
			t.Errorf("expected %s in range", v)
		}
	}
	for _, v := range []string{"0.0.9", "0.2.0", "0.3.0", "1.0.0", "not-a-version", ""} {
		if r.Contains(v) {
			t.Errorf("expected %s outside range", v)
		}
	}
}

func TestDiscoverLatestStableCompatible(t *testing.T) {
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
	if res.Status != "update-available" {
		t.Fatalf("status = %q, want update-available", res.Status)
	}
	if res.CandidateVersion != "0.1.1" {
		t.Errorf("candidate = %q, want 0.1.1", res.CandidateVersion)
	}
}

func TestDiscoverSkipsDraftsAndPrereleases(t *testing.T) {
	body := "[" +
		releaseJSON("v0.2.0", false, true, "", AssetName("0.2.0"), ChecksumsFile) + "," + // prerelease
		releaseJSON("v0.1.5", true, false, "", AssetName("0.1.5"), ChecksumsFile) + "," + // draft
		releaseJSON("v0.1.1", false, false, "", AssetName("0.1.1"), ChecksumsFile) +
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
	// Installed 0.1.1, latest published is 0.1.0: must NOT downgrade.
	body := "[" +
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.1", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.Status != "up-to-date" {
		t.Errorf("status = %q, want up-to-date (no implicit downgrade)", res.Status)
	}
}

func TestDiscoverOutsideSupportedRange(t *testing.T) {
	// 0.2.0 is outside [0.1.0, 0.2.0): must not be guessed compatible.
	body := "[" +
		releaseJSON("v0.2.0", false, false, "", AssetName("0.2.0"), ChecksumsFile) + "," +
		releaseJSON("v0.1.0", false, false, "", AssetName("0.1.0"), ChecksumsFile) +
		"]"
	srv := fakeGitHubReleases(t, http.StatusOK, body)
	d := Discoverer{APIBase: srv.URL, HTTP: srv.Client()}
	res, err := d.ResolveDiscovery(context.Background(), "0.1.0", "0.1.0")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if res.Status != "up-to-date" {
		t.Errorf("status = %q, want up-to-date (0.2.0 outside range, 0.1.0 == installed)", res.Status)
	}
	found := false
	for _, s := range res.Skipped {
		if s.Version == "0.2.0" && strings.Contains(s.Reason, "outside the supported worker range") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 0.2.0 in skipped with range reason, got %+v", res.Skipped)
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
	if res.Status != "up-to-date" {
		t.Errorf("status = %q, want up-to-date", res.Status)
	}
}

func TestDiscoverCLIUpgradeRequired(t *testing.T) {
	// Only 0.1.5 is published (inside range) and it needs CLI >= 0.2.0.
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
	// Malformed marker => compatibility unknown => skipped, not guessed.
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

func TestValidatePinnedVersion(t *testing.T) {
	cases := []struct {
		name      string
		pinned    string
		installed string
		wantErr   bool
	}{
		{"valid newer", "0.1.1", "0.1.0", false},
		{"valid same", "0.1.0", "0.1.0", false},
		{"invalid format", "latest", "0.1.0", true},
		{"invalid format v-prefixed", "v0.1.1", "0.1.0", true},
		{"outside range", "0.2.0", "0.1.0", true},
		{"below range", "0.0.9", "0.1.0", true},
		{"downgrade", "0.1.0", "0.1.1", true},
		{"no installed", "0.1.1", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidatePinnedVersion(c.pinned, c.installed)
			if (err != nil) != c.wantErr {
				t.Errorf("ValidatePinnedVersion(%q, %q) error = %v, wantErr %t", c.pinned, c.installed, err, c.wantErr)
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

package prompts

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/release"
)

// fakeResolver is an UpstreamResolver fake.
type fakeResolver struct {
	version string
	err     error
	calls   int
}

func (f *fakeResolver) ResolveLatestCompatible(ctx context.Context, installedVersion, cliVersion string) (string, error) {
	f.calls++
	return f.version, f.err
}

// fakeUpstreamServer serves a checksums.txt and archive for one version.
func fakeUpstreamServer(t *testing.T, version string, files map[string]string) *httptest.Server {
	t.Helper()
	archive := buildArchive(t, files)
	sum := sha256Sum(archive)
	mux := http.NewServeMux()
	mux.HandleFunc("/v"+version+"/"+release.ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n", sum, release.AssetName(version))
	})
	mux.HandleFunc("/v"+version+"/"+release.AssetName(version), func(w http.ResponseWriter, r *http.Request) {
		w.Write(archive)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestFetchUpstreamDefault(t *testing.T) {
	upstreamDefault := "# Upstream v0.2.0 default\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	srv := fakeUpstreamServer(t, "0.2.0", promptArchiveFiles(upstreamDefault, testSecurityDefault, canonicalManifest))
	fetcher := release.Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}
	resolver := &fakeResolver{version: "0.2.0"}

	up, err := FetchUpstreamDefault(context.Background(), resolver, fetcher, "0.1.0", "0.3.0", ModeGeneral)
	if err != nil {
		t.Fatalf("fetch upstream default: %v", err)
	}
	defer up.Cleanup()
	if up.Version != "0.2.0" {
		t.Errorf("version = %q", up.Version)
	}
	if string(up.Raw) != upstreamDefault {
		t.Errorf("raw default = %q", up.Raw)
	}
	if up.Validated.SHA256 != TemplateSHA256(upstreamDefault) {
		t.Errorf("validated sha = %s", up.Validated.SHA256)
	}
	if resolver.calls != 1 {
		t.Errorf("resolver calls = %d", resolver.calls)
	}
}

func TestFetchUpstreamDefaultFailures(t *testing.T) {
	srv := fakeUpstreamServer(t, "0.2.0", promptArchiveFiles(testGeneralDefault, testSecurityDefault, canonicalManifest))
	fetcher := release.Fetcher{BaseURL: srv.URL, HTTP: srv.Client()}

	t.Run("resolver error propagates", func(t *testing.T) {
		resolver := &fakeResolver{err: fmt.Errorf("no compatible release")}
		if _, err := FetchUpstreamDefault(context.Background(), resolver, fetcher, "0.1.0", "0.3.0", ModeGeneral); err == nil || !strings.Contains(err.Error(), "no compatible release") {
			t.Errorf("resolver error not propagated: %v", err)
		}
	})

	t.Run("unknown mode refused", func(t *testing.T) {
		resolver := &fakeResolver{version: "0.2.0"}
		if _, err := FetchUpstreamDefault(context.Background(), resolver, fetcher, "0.1.0", "0.3.0", "other"); err == nil {
			t.Error("unknown mode accepted")
		}
	})

	t.Run("archive without a valid manifest refused", func(t *testing.T) {
		badSrv := fakeUpstreamServer(t, "0.2.0", map[string]string{
			"mistral.json":          testAppManifest,
			"prompts/manifest.json": `{"schemaVersion": 99}`,
			"prompts/review.md":     testGeneralDefault,
		})
		badFetcher := release.Fetcher{BaseURL: badSrv.URL, HTTP: badSrv.Client()}
		resolver := &fakeResolver{version: "0.2.0"}
		if _, err := FetchUpstreamDefault(context.Background(), resolver, badFetcher, "0.1.0", "0.3.0", ModeGeneral); err == nil || !strings.Contains(err.Error(), "manifest") {
			t.Errorf("invalid upstream manifest not refused: %v", err)
		}
	})

	t.Run("checksum mismatch refused", func(t *testing.T) {
		// Serve a checksum for different content than the archive.
		mux := http.NewServeMux()
		mux.HandleFunc("/v0.2.0/"+release.ChecksumsFile, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "%s  %s\n", strings.Repeat("0", 64), release.AssetName("0.2.0"))
		})
		mux.HandleFunc("/v0.2.0/"+release.AssetName("0.2.0"), func(w http.ResponseWriter, r *http.Request) {
			w.Write(buildArchive(t, promptArchiveFiles(testGeneralDefault, testSecurityDefault, canonicalManifest)))
		})
		badSrv := httptest.NewServer(mux)
		defer badSrv.Close()
		badFetcher := release.Fetcher{BaseURL: badSrv.URL, HTTP: badSrv.Client()}
		resolver := &fakeResolver{version: "0.2.0"}
		if _, err := FetchUpstreamDefault(context.Background(), resolver, badFetcher, "0.1.0", "0.3.0", ModeGeneral); err == nil || !strings.Contains(err.Error(), "SHA256") {
			t.Errorf("checksum mismatch not refused: %v", err)
		}
	})
}

func TestDiscovererResolverStatusMapping(t *testing.T) {
	// The status mapping is exercised through the real Discoverer against a
	// fake GitHub API in the cli package tests; here we only verify the
	// error path for an unreachable API.
	d := release.NewDiscoverer()
	d.APIBase = "http://127.0.0.1:1" // nothing listens there
	r := DiscovererResolver{Discoverer: d}
	if _, err := r.ResolveLatestCompatible(context.Background(), "0.1.0", "0.3.0"); err == nil {
		t.Error("unreachable discovery did not error")
	}
}

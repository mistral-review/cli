package directdeploy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// permissiveClient returns a client whose Client-level policies would follow
// redirects and inject jar cookies under http.Client.Do. doOnce bypasses all
// of them by construction (it uses only client.Transport), which is what
// these regression tests prove: the policies are present but never consulted.
func permissiveClient(t *testing.T, cookieURL string) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New: %v", err)
	}
	u, err := url.Parse(cookieURL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	jar.SetCookies(u, []*http.Cookie{{Name: "session", Value: "SECRET"}})
	return &http.Client{
		// A policy that FOLLOWS redirects — the opposite of safe — to prove
		// doOnce never consults it.
		CheckRedirect: func(req *http.Request, via []*http.Request) error { return nil },
		Jar:           jar,
	}
}

// TestInitiateArchiveRedirectNeverFollowed proves B2 for the key-holding
// client: 307 and 302 responses are never followed, cross-host, same-host or
// via a hostname alias, and an HTTPS surface is not downgraded — the redirect
// target receives ZERO requests and nothing (key, cookie, body) is replayed.
func TestInitiateArchiveRedirectNeverFollowed(t *testing.T) {
	t.Parallel()
	call := func(client *Client) error {
		_, err := client.InitiateArchive(context.Background(), 1, MaxArchiveBytes)
		return err
	}
	redirectRows(t, call, "initiate")
}

// TestCreateDeploymentRedirectNeverFollowed proves B2 for the create POST.
func TestCreateDeploymentRedirectNeverFollowed(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	call := func(client *Client) error {
		_, err := client.CreateDeployment(context.Background(), req)
		return err
	}
	redirectRows(t, call, "create")
}

// redirectRows runs the shared redirect matrix for one API call site.
//
// N7: the source server caps the chain — a second hit (which only happens if
// a redirect is followed back to the source, i.e. the OLD Client.Do behavior
// on same-host rows) gets a final 200 with a body valid for both call sites,
// so old behavior fails fast by assertion instead of looping until the test
// timeout. New RoundTrip-once behavior stops after the first response:
// exactly one source hit, zero target hits.
func redirectRows(t *testing.T, call func(client *Client) error, label string) {
	t.Helper()
	// Valid for BOTH initiation and create parsing, so a followed redirect
	// that reaches this body makes old behavior succeed (and fail the
	// test's assertions) instead of hanging.
	const dualValidBody = `{"upload_url": "https://signed.example.invalid/x", "upload_headers": {}, "archive_id": "` + fakeArchiveID + `", "name": "` + fakeDeployName + `", "service_id": "svc-fake-1", "spec": {"archive_id": "` + fakeArchiveID + `"}}`
	rows := []struct {
		name     string
		code     int
		location func(targetURL, srcURL string) string
	}{
		{
			name: "307-cross-host", code: 307,
			location: func(targetURL, srcURL string) string { return targetURL + "/replayed" },
		},
		{
			name: "302-cross-host", code: 302,
			location: func(targetURL, srcURL string) string { return targetURL + "/replayed" },
		},
		{
			name: "307-same-host", code: 307,
			location: func(targetURL, srcURL string) string { return srcURL + "/again" },
		},
		{
			name: "302-same-host", code: 302,
			location: func(targetURL, srcURL string) string { return srcURL + "/again" },
		},
		{
			name: "302-host-alias", code: 302,
			location: func(targetURL, srcURL string) string {
				// Same server reached via the localhost alias instead of
				// 127.0.0.1 — a followed redirect would hit it again.
				return strings.Replace(srcURL, "127.0.0.1", "localhost", 1) + "/again"
			},
		},
	}
	for _, row := range rows {
		t.Run(label+"/"+row.name, func(t *testing.T) {
			t.Parallel()
			var th, sh atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				th.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer target.Close()
			var src *httptest.Server
			src = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := sh.Add(1)
				if got := r.Header.Get("Cookie"); got != "" {
					t.Errorf("API server received Cookie header %q (jar must be bypassed)", got)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer "+fakeAPIKey {
					t.Errorf("API server Authorization = %q (key belongs on the API host only)", got)
				}
				if n > 1 {
					// N7 chain cap: only reachable when a redirect was
					// followed back to this server (old Client.Do behavior).
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(dualValidBody))
					return
				}
				w.Header().Set("Location", row.location(target.URL, src.URL))
				w.WriteHeader(row.code)
			}))
			defer src.Close()

			client := &Client{BaseURL: src.URL, APIKey: fakeAPIKey, HTTP: permissiveClient(t, src.URL)}
			err := call(client)
			if err == nil {
				t.Fatalf("redirect response accepted as success")
			}
			if !errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("3xx after a sent POST must be ambiguous: %q", err.Error())
			}
			if httpStatusOf(err) != row.code {
				t.Errorf("HTTPStatus() = %d, want %d", httpStatusOf(err), row.code)
			}
			if th.Load() != 0 {
				t.Errorf("redirect target received %d request(s); redirects must never be followed", th.Load())
			}
			// New code: exactly one source hit. Old behavior would reach the
			// second hit (chain cap) and fail the assertions above instead.
			if sh.Load() != 1 {
				t.Errorf("source server hits = %d, want exactly 1 (no replay, no follow)", sh.Load())
			}
			if strings.Contains(err.Error(), target.URL) || strings.Contains(err.Error(), src.URL) {
				t.Errorf("error leaks a URL: %q", err.Error())
			}
		})
	}
}

// TestHTTPSDowngradeNeverFollowed proves B2's downgrade row: an HTTPS API
// surface answering with a redirect to a plain-HTTP URL is never followed;
// the plain target receives zero requests.
func TestHTTPSDowngradeNeverFollowed(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	calls := map[string]func(client *Client) error{
		"initiate": func(client *Client) error {
			_, err := client.InitiateArchive(context.Background(), 1, MaxArchiveBytes)
			return err
		},
		"create": func(client *Client) error {
			_, err := client.CreateDeployment(context.Background(), req)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var plainHits atomic.Int32
			plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				plainHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer plain.Close()
			var tlsHits atomic.Int32
			tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tlsHits.Add(1)
				w.Header().Set("Location", plain.URL+"/downgraded")
				w.WriteHeader(http.StatusFound)
			}))
			defer tlsSrv.Close()

			// The client trusts the fake TLS cert via its Transport; its
			// Client-level policies remain permissive and unused.
			httpClient := tlsSrv.Client()
			httpClient.CheckRedirect = func(req *http.Request, via []*http.Request) error { return nil }
			client := &Client{BaseURL: tlsSrv.URL, APIKey: fakeAPIKey, HTTP: httpClient}
			err := call(client)
			if err == nil {
				t.Fatalf("HTTPS->HTTP downgrade redirect accepted")
			}
			if !errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("3xx must be ambiguous: %q", err.Error())
			}
			if plainHits.Load() != 0 {
				t.Errorf("plain-HTTP target received %d request(s); downgrade must never be followed", plainHits.Load())
			}
			if tlsHits.Load() != 1 {
				t.Errorf("TLS server hits = %d, want exactly 1", tlsHits.Load())
			}
		})
	}
}

// TestUploadRefusesRedirects keeps the original dedicated redirect test with
// its corrected classification: under doOnce there is no CheckRedirect path
// at all — the 302 response comes back as an ordinary response and is
// classified ErrOutcomeUnknown (3xx after a sent request is ambiguous, B3),
// and the redirect target is never contacted. TestUploadRedirectNeverFollowed
// runs the stronger permissive-client matrix.
func TestUploadRefusesRedirects(t *testing.T) {
	t.Parallel()
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer target.Close()

	var redirectorHits atomic.Int32
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectorHits.Add(1)
		w.Header().Set("Location", target.URL+"/redirected")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirector.Close()

	signedURL := redirector.URL + "/upload?sig=" + fakeSignature
	up := &ArchiveUpload{UploadURL: signedURL, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
	u := &Uploader{AllowPlainHTTP: true}
	err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), 1)
	if err == nil {
		t.Fatalf("expected an error for the 302 response")
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("3xx after a sent request must be ambiguous: %q", err.Error())
	}
	if httpStatusOf(err) != http.StatusFound {
		t.Errorf("HTTPStatus() = %d, want 302", httpStatusOf(err))
	}
	if targetHits.Load() != 0 {
		t.Errorf("redirect target was reached %d time(s); redirects must be refused", targetHits.Load())
	}
	if redirectorHits.Load() != 1 {
		t.Errorf("redirector hits = %d, want exactly 1 (no retry)", redirectorHits.Load())
	}
	if strings.Contains(err.Error(), signedURL) || strings.Contains(err.Error(), fakeSignature) {
		t.Errorf("error leaks the signed URL or signature: %q", err.Error())
	}
}

// TestUploadRedirectNeverFollowed proves B1 for the signed upload with a
// deliberately permissive client: a 307 would re-PUT the archive and signed
// headers to a second host and a 302 would turn into a GET under
// http.Client.Do; through doOnce the target receives ZERO requests.
func TestUploadRedirectNeverFollowed(t *testing.T) {
	t.Parallel()
	payload := []byte("fake-archive-bytes-redirect")
	for _, code := range []int{302, 307} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			var targetHits atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetHits.Add(1)
				t.Errorf("redirect target reached with method %s (must never be followed)", r.Method)
				w.WriteHeader(http.StatusOK)
			}))
			defer target.Close()
			var srcHits atomic.Int32
			src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				srcHits.Add(1)
				if got := r.Header.Get("Cookie"); got != "" {
					t.Errorf("signed host received Cookie %q (jar must be bypassed)", got)
				}
				w.Header().Set("Location", target.URL+"/replayed?sig="+fakeSignature)
				w.WriteHeader(code)
			}))
			defer src.Close()

			up := &ArchiveUpload{
				UploadURL:     src.URL + "/upload?sig=" + fakeSignature,
				UploadHeaders: http.Header{"x-ms-blob-type": []string{"BlockBlob"}},
				ArchiveID:     fakeArchiveID,
			}
			u := &Uploader{HTTP: permissiveClient(t, src.URL), AllowPlainHTTP: true}
			err := u.Upload(context.Background(), up, bytes.NewReader(payload), int64(len(payload)))
			if err == nil {
				t.Fatalf("redirect accepted as successful upload")
			}
			if !errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("3xx upload response must be ambiguous: %q", err.Error())
			}
			if httpStatusOf(err) != code {
				t.Errorf("HTTPStatus() = %d, want %d", httpStatusOf(err), code)
			}
			if targetHits.Load() != 0 {
				t.Errorf("redirect target received %d request(s); archive must never be replayed", targetHits.Load())
			}
			if srcHits.Load() != 1 {
				t.Errorf("signed host hits = %d, want exactly 1", srcHits.Load())
			}
			if strings.Contains(err.Error(), target.URL) || strings.Contains(err.Error(), fakeSignature) {
				t.Errorf("error leaks target URL or signature: %q", err.Error())
			}
		})
	}
}

// TestUploadCookieJarBypassed proves B1's cookie row: a client jar holding
// session=SECRET for the signed host never injects a Cookie header, because
// doOnce bypasses Client.send (client.go:182-184).
func TestUploadCookieJarBypassed(t *testing.T) {
	t.Parallel()
	payload := []byte("fake-archive-bytes-jar")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if got := r.Header.Get("Cookie"); got != "" {
			t.Errorf("signed host received Cookie header %q from the client jar", got)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	up := &ArchiveUpload{UploadURL: srv.URL + "/upload?sig=" + fakeSignature, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
	u := &Uploader{HTTP: permissiveClient(t, srv.URL), AllowPlainHTTP: true}
	if err := u.Upload(context.Background(), up, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if hits.Load() != 1 {
		t.Errorf("hits = %d, want 1", hits.Load())
	}
}

// TestInitiateArchiveCookieJarBypassed proves the same jar bypass on the API
// call sites (the key legitimately reaches the API host; jar cookies must not).
func TestInitiateArchiveCookieJarBypassed(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if got := r.Header.Get("Cookie"); got != "" {
			t.Errorf("API server received Cookie header %q from the client jar", got)
		}
		_, _ = w.Write([]byte(validInitiationBody()))
	}))
	defer srv.Close()

	client := &Client{BaseURL: srv.URL, APIKey: fakeAPIKey, HTTP: permissiveClient(t, srv.URL)}
	if _, err := client.InitiateArchive(context.Background(), 1, MaxArchiveBytes); err != nil {
		t.Fatalf("InitiateArchive: %v", err)
	}
	if hits.Load() != 1 {
		t.Errorf("hits = %d, want 1", hits.Load())
	}
}

// TestMalformedLocationNoLeak proves B1's Location row: a redirect response
// whose Location carries ?sig=LEAKED_SIGNATURE never appears in returned
// errors, on the upload path and on the initiation path, and the Location
// target is never contacted.
func TestMalformedLocationNoLeak(t *testing.T) {
	t.Parallel()
	const leaked = "LEAKED_SIGNATURE"

	t.Run("upload", func(t *testing.T) {
		t.Parallel()
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()
		src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A malformed Location (bad percent-encoding) carrying a
			// signature-like query value.
			w.Header().Set("Location", target.URL+"/x?sig="+leaked+"%zz")
			w.WriteHeader(http.StatusFound)
		}))
		defer src.Close()

		up := &ArchiveUpload{UploadURL: src.URL + "/upload?sig=" + fakeSignature, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
		u := &Uploader{HTTP: permissiveClient(t, src.URL), AllowPlainHTTP: true}
		err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), 1)
		if err == nil {
			t.Fatalf("expected an error")
		}
		if strings.Contains(err.Error(), leaked) {
			t.Errorf("error leaks the Location signature: %q", err.Error())
		}
		if strings.Contains(err.Error(), target.URL) {
			t.Errorf("error leaks the Location target: %q", err.Error())
		}
		if targetHits.Load() != 0 {
			t.Errorf("Location target received %d request(s)", targetHits.Load())
		}
	})

	t.Run("initiate", func(t *testing.T) {
		t.Parallel()
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()
		src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", target.URL+"/x?sig="+leaked+"%zz")
			w.WriteHeader(http.StatusFound)
		}))
		defer src.Close()

		client := &Client{BaseURL: src.URL, APIKey: fakeAPIKey, HTTP: permissiveClient(t, src.URL)}
		_, err := client.InitiateArchive(context.Background(), 1, MaxArchiveBytes)
		if err == nil {
			t.Fatalf("expected an error")
		}
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("3xx must be ambiguous: %q", err.Error())
		}
		if strings.Contains(err.Error(), leaked) {
			t.Errorf("error leaks the Location signature: %q", err.Error())
		}
		if strings.Contains(err.Error(), target.URL) {
			t.Errorf("error leaks the Location target: %q", err.Error())
		}
		if targetHits.Load() != 0 {
			t.Errorf("Location target received %d request(s)", targetHits.Load())
		}
	})
}

// TestMalformedResponseNoLeak proves B1's raw-text row: malformed status
// lines and header lines make the transport fail with errors that quote raw
// response bytes; the returned error must be fixed text that quotes none of
// it, classified ErrOutcomeUnknown.
func TestMalformedResponseNoLeak(t *testing.T) {
	t.Parallel()
	rows := []struct {
		name      string
		raw       string
		forbidden string
	}{
		{name: "malformed-status-line", raw: "GARBAGE-STATUS-LINE\r\n\r\n", forbidden: "GARBAGE-STATUS-LINE"},
		{name: "malformed-header-line", raw: "HTTP/1.1 200 OK\r\nBad Header Line Without Colon\r\n\r\n", forbidden: "Bad Header Line"},
	}
	for _, row := range rows {
		t.Run(row.name+"/upload", func(t *testing.T) {
			t.Parallel()
			srv, hits := rawResponseServer(t, row.raw)
			defer srv.Close()
			up := &ArchiveUpload{UploadURL: srv.URL + "/upload?sig=" + fakeSignature, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
			u := &Uploader{AllowPlainHTTP: true}
			err := u.Upload(context.Background(), up, bytes.NewReader([]byte("fake-bytes")), 10)
			if err == nil {
				t.Fatalf("expected an error")
			}
			if !errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("transport failure must be ambiguous: %q", err.Error())
			}
			if strings.Contains(err.Error(), row.forbidden) {
				t.Errorf("error leaks raw response text: %q", err.Error())
			}
			if strings.Contains(err.Error(), fakeSignature) || strings.Contains(err.Error(), srv.URL) {
				t.Errorf("error leaks URL or signature: %q", err.Error())
			}
			if hits.Load() != 1 {
				t.Errorf("hits = %d, want 1", hits.Load())
			}
		})
		t.Run(row.name+"/initiate", func(t *testing.T) {
			t.Parallel()
			srv, hits := rawResponseServer(t, row.raw)
			defer srv.Close()
			_, err := testClient(srv.URL).InitiateArchive(context.Background(), 1, MaxArchiveBytes)
			if err == nil {
				t.Fatalf("expected an error")
			}
			if !errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("transport failure must be ambiguous: %q", err.Error())
			}
			if strings.Contains(err.Error(), row.forbidden) {
				t.Errorf("error leaks raw response text: %q", err.Error())
			}
			if hits.Load() != 1 {
				t.Errorf("hits = %d, want 1", hits.Load())
			}
		})
	}
}

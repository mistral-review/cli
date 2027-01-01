package directdeploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	fakeAPIKey     = "fake-provisioning-key-123"
	fakeSecretEcho = "secret-value-123"
	fakeSignature  = "FAKE_SIGNATURE_789"
	fakeDeployName = "mistral-review-worker-fake"
)

// testClient returns a Client bound to a loopback fake API host.
func testClient(baseURL string) *Client {
	return &Client{BaseURL: baseURL, APIKey: fakeAPIKey}
}

// hijackCloseServer accepts the request then closes the connection without
// any response, simulating an ambiguous mid-flow transport failure.
func hijackCloseServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("handler is not hijackable")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}))
	return srv, &hits
}

// rawResponseServer consumes one request, writes rawResponse verbatim and
// closes the connection — used for truncated bodies and malformed status
// lines or headers that httptest handlers cannot produce.
func rawResponseServer(t *testing.T, rawResponse string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(rawHandler(t, rawResponse, &hits))
	return srv, &hits
}

// rawHandler drains the request body, then hijacks the connection, writes
// rawResponse verbatim and closes it. The request must be drained first:
// the server has already consumed the headers (that is why the handler
// runs), and closing a connection with unread client bytes would RST and
// could destroy the raw response before the client reads it.
func rawHandler(t *testing.T, rawResponse string, hits *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("handler is not hijackable")
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := rw.WriteString(rawResponse); err != nil {
			t.Errorf("write raw response: %v", err)
			return
		}
		if err := rw.Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
	}
}

// hangingServer blocks each request until the client's context ends or the
// test releases it. The release channel is required because the server-side
// request context does not fire promptly when the client cancels, and
// httptest.Server.Close blocks until handlers return.
func hangingServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return srv
}

// statusHandler responds with the given status and a secret-laden body.
func statusHandler(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"detail":"` + fakeSecretEcho + `"}`))
	}
}

// bodyHandler responds with the given status and body.
func bodyHandler(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
}

// hijackHandler accepts the request then closes the connection without any
// response (ambiguous transport failure), as a handler for runRow.
func hijackHandler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("handler is not hijackable")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	}
}

// redirectHandler responds 302 with the given Location.
func redirectHandler(location string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusFound)
	}
}

// redirectHandler307 responds 307 with the given Location.
func redirectHandler307(location string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
}

// httpStatusOf extracts the HTTP status from an ambiguous-outcome error.
func httpStatusOf(err error) int {
	var withStatus interface{ HTTPStatus() int }
	if errors.As(err, &withStatus) {
		return withStatus.HTTPStatus()
	}
	return -1
}

// outcomeRow is one classification row: a fake-server behavior and the
// expected error classification.
type outcomeRow struct {
	name         string
	handler      http.HandlerFunc
	wantUnknown  bool
	wantStatus   int // expected HTTPStatus() for unknown rows that got a response; 0 = no response
	wantDefinite int // expected StatusError.Status for definite rows
}

// checkOutcome asserts the classification of err for one row, including the
// no-retry property (exactly one request reached the fake) and body
// withholding.
func checkOutcome(t *testing.T, row outcomeRow, err error, hits int32) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error")
	}
	if hits != 1 {
		t.Errorf("fake host hits = %d, want exactly 1 (no retry, no redirect follow)", hits)
	}
	if strings.Contains(err.Error(), fakeSecretEcho) {
		t.Errorf("error echoes response body secret: %q", err.Error())
	}
	if strings.Contains(err.Error(), fakeAPIKey) {
		t.Errorf("error echoes API key: %q", err.Error())
	}
	if row.wantUnknown {
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("error %q does not match ErrOutcomeUnknown", err.Error())
		}
		var statusErr *StatusError
		if errors.As(err, &statusErr) {
			t.Errorf("ambiguous error %q unexpectedly matches *StatusError", err.Error())
		}
		if row.wantStatus != 0 && httpStatusOf(err) != row.wantStatus {
			t.Errorf("HTTPStatus() = %d, want %d", httpStatusOf(err), row.wantStatus)
		}
		if row.wantStatus == 0 && httpStatusOf(err) != 0 {
			t.Errorf("HTTPStatus() = %d, want 0 (no response received)", httpStatusOf(err))
		}
		return
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("definite refusal %q unexpectedly matches ErrOutcomeUnknown", err.Error())
	}
	var statusErr *StatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("definite refusal does not match *StatusError: %T %v", err, err)
	}
	if statusErr.Status != row.wantDefinite {
		t.Errorf("StatusError.Status = %d, want %d", statusErr.Status, row.wantDefinite)
	}
}

// runRow starts a loopback server for the row handler, runs call against it
// and checks the outcome.
func runRow(t *testing.T, row outcomeRow, call func(baseURL string) error) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		row.handler(w, r)
	}))
	defer srv.Close()
	err := call(srv.URL)
	checkOutcome(t, row, err, hits.Load())
}

func TestInitiateArchiveRequestShape(t *testing.T) {
	t.Parallel()
	var gotMethod, gotPath, gotAuth, gotAccept, gotContentType string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		gotContentType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated) // documented success status
		_, _ = w.Write([]byte(validInitiationBody()))
	}))
	defer srv.Close()

	up, err := testClient(srv.URL).InitiateArchive(context.Background(), 123, MaxArchiveBytes)
	if err != nil {
		t.Fatalf("InitiateArchive: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != ArchiveInitiatePath {
		t.Errorf("path = %q, want %q", gotPath, ArchiveInitiatePath)
	}
	if gotAuth != "Bearer "+fakeAPIKey {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotAccept != "application/json" || gotContentType != "application/json" {
		t.Errorf("Accept=%q Content-Type=%q", gotAccept, gotContentType)
	}
	var body map[string]int64
	if err := json.Unmarshal(gotBody, &body); err != nil {
		t.Fatalf("request body not JSON: %v", err)
	}
	if len(body) != 1 || body["size"] != 123 {
		t.Errorf("body = %s, want exactly {\"size\":123}", gotBody)
	}
	if up.ArchiveID != fakeArchiveID || up.UploadURL != fakeUploadURL {
		t.Errorf("parsed upload = %+v", up)
	}
}

// TestInitiateArchiveAcceptsAny2xx pins the 2xx class, not one status: the
// documented status is 201, but any 2xx is accepted (B2).
func TestInitiateArchiveAcceptsAny2xx(t *testing.T) {
	t.Parallel()
	for _, code := range []int{200, 201, 202} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(bodyHandler(code, validInitiationBody()))
			defer srv.Close()
			if _, err := testClient(srv.URL).InitiateArchive(context.Background(), 1, MaxArchiveBytes); err != nil {
				t.Errorf("status %d rejected: %v", code, err)
			}
		})
	}
}

func TestInitiateArchiveSizeLimitsRefusedBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(validInitiationBody()))
	}))
	defer srv.Close()

	cases := []struct {
		name     string
		size     int64
		maxBytes int64
	}{
		{"zero size", 0, MaxArchiveBytes},
		{"negative size", -5, MaxArchiveBytes},
		{"size above documented max", MaxArchiveBytes + 1, MaxArchiveBytes},
		{"size above caller limit", 200<<20 + 1, 200 << 20},
		{"maxBytes zero", 1, 0},
		{"maxBytes negative", 1, -1},
		{"maxBytes above documented max", 1, MaxArchiveBytes + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := hits.Load()
			_, err := testClient(srv.URL).InitiateArchive(context.Background(), tc.size, tc.maxBytes)
			if err == nil {
				t.Fatalf("expected refusal for size=%d maxBytes=%d", tc.size, tc.maxBytes)
			}
			if errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("local validation refusal %q must be definite, not ErrOutcomeUnknown", err.Error())
			}
			if got := hits.Load() - before; got != 0 {
				t.Errorf("refused call still sent %d request(s)", got)
			}
		})
	}

	// Empty API key is refused before any request as well.
	before := hits.Load()
	c := testClient(srv.URL)
	c.APIKey = ""
	if _, err := c.InitiateArchive(context.Background(), 1, MaxArchiveBytes); err == nil {
		t.Errorf("expected refusal with empty API key")
	}
	if got := hits.Load() - before; got != 0 {
		t.Errorf("empty-key call still sent %d request(s)", got)
	}
}

// TestInitiateArchiveOutcomeClassification covers the B3 rows for the
// initiation POST (which can create an archive resource): transport errors,
// unreadable bodies, 3xx, 408, 5xx and parse refusals after 2xx are ambiguous;
// 4xx other than 408 is definite.
func TestInitiateArchiveOutcomeClassification(t *testing.T) {
	t.Parallel()
	call := func(baseURL string) error {
		_, err := testClient(baseURL).InitiateArchive(context.Background(), 1, MaxArchiveBytes)
		return err
	}
	credentialHeaderBody := `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"authorization": "Bearer x"}, "archive_id": "a"}`
	rows := []outcomeRow{
		{name: "transport-error", handler: hijackHandler(t), wantUnknown: true, wantStatus: 0},
		{name: "status-500", handler: statusHandler(500), wantUnknown: true, wantStatus: 500},
		{name: "status-504", handler: statusHandler(504), wantUnknown: true, wantStatus: 504},
		{name: "status-408", handler: statusHandler(408), wantUnknown: true, wantStatus: 408},
		{name: "status-302", handler: redirectHandler("http://127.0.0.1:1/never-followed?sig=" + fakeSignature), wantUnknown: true, wantStatus: 302},
		{name: "201-truncated-body", handler: rawHandler(t, "HTTP/1.1 201 Created\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{}", nil), wantUnknown: true, wantStatus: 201},
		{name: "201-empty-object", handler: bodyHandler(201, `{}`), wantUnknown: true, wantStatus: 201},
		{name: "201-invalid-json", handler: bodyHandler(201, `not json`), wantUnknown: true, wantStatus: 201},
		{name: "201-credential-header-refused", handler: bodyHandler(201, credentialHeaderBody), wantUnknown: true, wantStatus: 201},
		{name: "status-400-definite", handler: statusHandler(400), wantUnknown: false, wantDefinite: 400},
		{name: "status-404-definite", handler: statusHandler(404), wantUnknown: false, wantDefinite: 404},
		{name: "status-422-definite", handler: statusHandler(422), wantUnknown: false, wantDefinite: 422},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			runRow(t, row, call)
		})
	}
}

func TestCreateDeploymentRequestShape(t *testing.T) {
	t.Parallel()
	for _, hardened := range []bool{true, false} {
		t.Run(map[bool]string{true: "hardened-true", false: "hardened-false"}[hardened], func(t *testing.T) {
			t.Parallel()
			req := mustCreateRequest(t, hardened)
			var gotAuth string
			var gotBody map[string]json.RawMessage
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("method = %q, want POST", r.Method)
				}
				if r.URL.Path != DeploymentsPath {
					t.Errorf("path = %q, want %q", r.URL.Path, DeploymentsPath)
				}
				gotAuth = r.Header.Get("Authorization")
				data, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("create body not an object: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted) // documented success status
				_, _ = w.Write([]byte(createBodyFor(req)))
			}))
			defer srv.Close()

			created, err := testClient(srv.URL).CreateDeployment(context.Background(), req)
			if err != nil {
				t.Fatalf("CreateDeployment: %v", err)
			}
			if gotAuth != "Bearer "+fakeAPIKey {
				t.Errorf("Authorization = %q (API host must receive the key)", gotAuth)
			}
			// Top-level shape: exactly name, hardened, spec.
			for _, key := range []string{"name", "hardened", "spec"} {
				if _, ok := gotBody[key]; !ok {
					t.Errorf("top-level key %q missing from create body", key)
				}
			}
			if len(gotBody) != 3 {
				t.Errorf("unexpected top-level keys in create body: %v", gotBody)
			}
			var name string
			if err := json.Unmarshal(gotBody["name"], &name); err != nil || name != fakeDeployName {
				t.Errorf("name = %q, err %v", name, err)
			}
			// hardened is ALWAYS serialized: an explicit decision, never a
			// silent default, in both directions.
			var hardenedGot bool
			if err := json.Unmarshal(gotBody["hardened"], &hardenedGot); err != nil {
				t.Errorf("hardened not a boolean: %v", err)
			}
			if hardenedGot != hardened {
				t.Errorf("hardened = %v, want %v (explicit decision)", hardenedGot, hardened)
			}
			var spec map[string]json.RawMessage
			if err := json.Unmarshal(gotBody["spec"], &spec); err != nil {
				t.Fatalf("spec not an object: %v", err)
			}
			var archiveID, dockerfilePath string
			if err := json.Unmarshal(spec["archive_id"], &archiveID); err != nil || archiveID != fakeArchiveID {
				t.Errorf("spec.archive_id = %q, err %v", archiveID, err)
			}
			if err := json.Unmarshal(spec["dockerfile_path"], &dockerfilePath); err != nil || dockerfilePath != WorkerDockerfilePath {
				t.Errorf("spec.dockerfile_path = %q, err %v", dockerfilePath, err)
			}
			if _, ok := spec["build_directory"]; ok {
				t.Errorf("build_directory must be unset when archive_id is used")
			}
			if _, ok := spec["requested_roles"]; ok {
				t.Errorf("requested_roles must be omitted (documented default only)")
			}
			if len(spec) != 2 {
				t.Errorf("unexpected spec keys: %v", spec)
			}
			if created.Name != fakeDeployName || created.ServiceID != "svc-fake-1" {
				t.Errorf("created = %+v", created)
			}
			if !created.ArchiveIDEchoPresent || created.ArchiveIDEcho != fakeArchiveID {
				t.Errorf("archive_id echo not parsed: %+v", created)
			}
			if !created.IsHardenedPresent || created.IsHardened != hardened {
				t.Errorf("is_hardened echo not validated: %+v", created)
			}
		})
	}
}

// TestCreateDeploymentAcceptsAny2xx pins the 2xx class, not one status: the
// documented status is 202, but any 2xx is accepted (B2).
func TestCreateDeploymentAcceptsAny2xx(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	for _, code := range []int{200, 201, 202} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(bodyHandler(code, createBodyFor(req)))
			defer srv.Close()
			if _, err := testClient(srv.URL).CreateDeployment(context.Background(), req); err != nil {
				t.Errorf("status %d rejected: %v", code, err)
			}
		})
	}
}

// TestCreateDeploymentOutcomeClassification is the core B3 matrix: after the
// create POST is sent, transport errors, unreadable bodies, 3xx, 408, 5xx and
// every parse/echo failure after a 2xx are ambiguous (ErrOutcomeUnknown);
// 4xx other than 408 is a definite refusal (*StatusError).
func TestCreateDeploymentOutcomeClassification(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, true)
	call := func(baseURL string) error {
		_, err := testClient(baseURL).CreateDeployment(context.Background(), req)
		return err
	}
	nameMismatch := `{"name": "other-name", "service_id": "s", "spec": {"archive_id": "` + fakeArchiveID + `"}}`
	hardenedMismatch := `{"name": "` + fakeDeployName + `", "service_id": "s", "is_hardened": false, "spec": {"archive_id": "` + fakeArchiveID + `"}}`
	archiveMismatch := `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": {"archive_id": "arch-OTHER"}}`
	missingSpec := `{"name": "` + fakeDeployName + `", "service_id": "s"}`
	rows := []outcomeRow{
		{name: "transport-error", handler: hijackHandler(t), wantUnknown: true, wantStatus: 0},
		{name: "status-500", handler: statusHandler(500), wantUnknown: true, wantStatus: 500},
		{name: "status-504", handler: statusHandler(504), wantUnknown: true, wantStatus: 504},
		{name: "status-408", handler: statusHandler(408), wantUnknown: true, wantStatus: 408},
		{name: "status-302", handler: redirectHandler("http://127.0.0.1:1/never-followed?sig=" + fakeSignature), wantUnknown: true, wantStatus: 302},
		{name: "202-truncated-body", handler: rawHandler(t, "HTTP/1.1 202 Accepted\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{}", nil), wantUnknown: true, wantStatus: 202},
		{name: "202-empty-object", handler: bodyHandler(202, `{}`), wantUnknown: true, wantStatus: 202},
		{name: "202-name-echo-mismatch", handler: bodyHandler(202, nameMismatch), wantUnknown: true, wantStatus: 202},
		{name: "202-hardened-echo-mismatch", handler: bodyHandler(202, hardenedMismatch), wantUnknown: true, wantStatus: 202},
		{name: "202-archive-id-echo-mismatch", handler: bodyHandler(202, archiveMismatch), wantUnknown: true, wantStatus: 202},
		{name: "202-missing-spec", handler: bodyHandler(202, missingSpec), wantUnknown: true, wantStatus: 202},
		{name: "status-400-definite", handler: statusHandler(400), wantUnknown: false, wantDefinite: 400},
		{name: "status-404-definite", handler: statusHandler(404), wantUnknown: false, wantDefinite: 404},
		{name: "status-422-definite", handler: statusHandler(422), wantUnknown: false, wantDefinite: 422},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			runRow(t, row, call)
		})
	}
}

// TestContextSentinelsPreserved proves errors.Is keeps matching
// context.Canceled and context.DeadlineExceeded through the ambiguous-outcome
// classification, for all three call sites (B1/B3).
func TestContextSentinelsPreserved(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	payload := []byte("fake-archive-bytes-ctx")

	calls := map[string]func(ctx context.Context, baseURL string) error{
		"initiate": func(ctx context.Context, baseURL string) error {
			_, err := testClient(baseURL).InitiateArchive(ctx, 1, MaxArchiveBytes)
			return err
		},
		"create": func(ctx context.Context, baseURL string) error {
			_, err := testClient(baseURL).CreateDeployment(ctx, req)
			return err
		},
		"upload": func(ctx context.Context, baseURL string) error {
			up := &ArchiveUpload{UploadURL: baseURL + "/upload?sig=" + fakeSignature, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
			u := &Uploader{AllowPlainHTTP: true}
			return u.Upload(ctx, up, bytes.NewReader(payload), int64(len(payload)))
		},
	}
	for name, call := range calls {
		t.Run(name+"-canceled", func(t *testing.T) {
			t.Parallel()
			srv := hangingServer(t)
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)
			defer cancel()
			err := call(ctx, srv.URL)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error %q does not match context.Canceled", err)
			}
			if !errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("error %q does not match ErrOutcomeUnknown", err)
			}
		})
		t.Run(name+"-deadline", func(t *testing.T) {
			t.Parallel()
			srv := hangingServer(t)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			err := call(ctx, srv.URL)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("error %q does not match context.DeadlineExceeded", err)
			}
			if !errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("error %q does not match ErrOutcomeUnknown", err)
			}
		})
	}
}

// signedUploadServer builds a loopback fake signed host that records what it
// received and asserts no credential header ever arrives.
func signedUploadServer(t *testing.T, payload []byte, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodPut {
			t.Errorf("signed host got method %q, want PUT", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("signed host received Authorization header %q", got)
		}
		if got := r.Header.Get("Cookie"); got != "" {
			t.Errorf("signed host received Cookie header %q", got)
		}
		if got := r.Header.Get("X-Api-Key"); got != "" {
			t.Errorf("signed host received X-Api-Key header %q", got)
		}
		if got := r.Header.Get("x-ms-blob-type"); got != "BlockBlob" {
			t.Errorf("signed host missing returned header x-ms-blob-type, got %q", got)
		}
		if got := r.Header.Get("x-custom"); got != "v" {
			t.Errorf("signed host missing returned header x-custom, got %q", got)
		}
		if r.ContentLength != int64(len(payload)) {
			t.Errorf("ContentLength = %d, want %d", r.ContentLength, len(payload))
		}
		body, _ := io.ReadAll(r.Body)
		if !bytes.Equal(body, payload) {
			t.Errorf("signed host received %d bytes, want exact %d payload bytes", len(body), len(payload))
		}
		w.WriteHeader(status)
	}))
	return srv, &hits
}

func TestUploadSendsOnlyReturnedHeaders(t *testing.T) {
	t.Parallel()
	payload := []byte("fake-archive-bytes-000111")
	var hits atomic.Int32
	var gotUA, gotAcceptEncoding string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotUA = r.UserAgent()
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		if r.Method != http.MethodPut {
			t.Errorf("signed host got method %q, want PUT", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("signed host received Authorization header %q", got)
		}
		if got := r.Header.Get("Cookie"); got != "" {
			t.Errorf("signed host received Cookie header %q", got)
		}
		if got := r.Header.Get("X-Api-Key"); got != "" {
			t.Errorf("signed host received X-Api-Key header %q", got)
		}
		if got := r.Header.Get("x-ms-blob-type"); got != "BlockBlob" {
			t.Errorf("signed host missing returned header x-ms-blob-type, got %q", got)
		}
		if got := r.Header.Get("x-custom"); got != "v" {
			t.Errorf("signed host missing returned header x-custom, got %q", got)
		}
		if r.ContentLength != int64(len(payload)) {
			t.Errorf("ContentLength = %d, want %d", r.ContentLength, len(payload))
		}
		body, _ := io.ReadAll(r.Body)
		if !bytes.Equal(body, payload) {
			t.Errorf("signed host received %d bytes, want exact %d payload bytes", len(body), len(payload))
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	up := &ArchiveUpload{
		UploadURL: srv.URL + "/upload?sig=" + fakeSignature,
		UploadHeaders: http.Header{
			"x-ms-blob-type": []string{"BlockBlob"},
			"x-custom":       []string{"v"},
		},
		ArchiveID: fakeArchiveID,
	}
	u := &Uploader{AllowPlainHTTP: true} // loopback fake only
	if err := u.Upload(context.Background(), up, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if hits.Load() != 1 {
		t.Errorf("signed host hits = %d, want exactly 1 (no retry)", hits.Load())
	}
	// The package suppresses the transport's default User-Agent so the signed
	// header set stays minimal (request.go:700-704).
	if gotUA != "" {
		t.Errorf("User-Agent = %q, want suppressed (empty)", gotUA)
	}
	// The standard transport still adds Accept-Encoding: gzip
	// (transport.go:3027-3044); this is documented as a signing unknown, not
	// claimed away. The assertion pins the documented reality.
	if gotAcceptEncoding != "gzip" {
		t.Errorf("Accept-Encoding = %q, want \"gzip\" (transport-added, documented)", gotAcceptEncoding)
	}
}

func TestUploadHTTPSLoopbackWithTrustedClient(t *testing.T) {
	t.Parallel()
	payload := []byte("fake-archive-bytes-tls")
	var hits atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodPut {
			t.Errorf("TLS signed host got method %q, want PUT", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("TLS signed host received Authorization %q", got)
		}
		if got := r.Header.Get("x-ms-blob-type"); got != "BlockBlob" {
			t.Errorf("TLS signed host missing returned header, got %q", got)
		}
		body, _ := io.ReadAll(r.Body)
		if !bytes.Equal(body, payload) {
			t.Errorf("TLS signed host received wrong bytes")
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer tlsSrv.Close()

	up := &ArchiveUpload{
		UploadURL:     tlsSrv.URL + "/upload?sig=" + fakeSignature,
		UploadHeaders: http.Header{"x-ms-blob-type": []string{"BlockBlob"}, "x-custom": []string{"v"}},
		ArchiveID:     fakeArchiveID,
	}
	// A caller-provided client contributes its Transport (here: one trusting
	// the fake cert); its Jar/CheckRedirect/Timeout are not consulted.
	u := &Uploader{HTTP: tlsSrv.Client()}
	if err := u.Upload(context.Background(), up, bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("https Upload with trusted client: %v", err)
	}
	if hits.Load() != 1 {
		t.Errorf("TLS signed host hits = %d, want 1", hits.Load())
	}
}

func TestUploadHTTPSRequiredOutsideLoopbackFakes(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	up := &ArchiveUpload{UploadURL: srv.URL + "/upload", UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
	u := &Uploader{} // AllowPlainHTTP false: production posture
	err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), 1)
	if err == nil {
		t.Fatalf("plain-HTTP signed URL accepted without AllowPlainHTTP")
	}
	if !strings.Contains(err.Error(), "https") {
		t.Errorf("error %q does not explain the https requirement", err.Error())
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("local validation refusal must be definite, not ErrOutcomeUnknown: %q", err.Error())
	}
	if hits.Load() != 0 {
		t.Errorf("refused upload still reached the host %d time(s)", hits.Load())
	}
}

// TestUploadPlainHTTPNonLoopbackRefusedEvenWithFlag proves N2: AllowPlainHTTP
// never permits plain HTTP to a non-loopback host. example.invalid does not
// resolve, so receiving the loopback-refusal text (rather than a DNS error)
// proves the refusal happens before any dial.
func TestUploadPlainHTTPNonLoopbackRefusedEvenWithFlag(t *testing.T) {
	t.Parallel()
	up := &ArchiveUpload{UploadURL: "http://example.invalid/upload?sig=" + fakeSignature, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
	u := &Uploader{AllowPlainHTTP: true}
	err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), 1)
	if err == nil {
		t.Fatalf("non-loopback plain-HTTP URL accepted with AllowPlainHTTP set")
	}
	if !strings.Contains(err.Error(), "loopback") {
		t.Errorf("error %q does not explain the loopback-only rule (a dial was attempted?)", err.Error())
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("local validation refusal must be definite, not ErrOutcomeUnknown: %q", err.Error())
	}
}

// TestUploadLoopbackPlainHTTPAllowed proves N2's allowance side: loopback
// hosts (127.0.0.1 and the name localhost) are permitted with the flag.
func TestUploadLoopbackPlainHTTPAllowed(t *testing.T) {
	t.Parallel()
	payload := []byte("fake-archive-bytes-loopback")
	for _, host := range []string{"127.0.0.1", "localhost"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			srv, hits := signedUploadServer(t, payload, http.StatusCreated)
			defer srv.Close()
			uploadURL := strings.Replace(srv.URL, "127.0.0.1", host, 1) + "/upload?sig=" + fakeSignature
			up := &ArchiveUpload{
				UploadURL:     uploadURL,
				UploadHeaders: http.Header{"x-ms-blob-type": []string{"BlockBlob"}, "x-custom": []string{"v"}},
				ArchiveID:     fakeArchiveID,
			}
			u := &Uploader{AllowPlainHTTP: true}
			if err := u.Upload(context.Background(), up, bytes.NewReader(payload), int64(len(payload))); err != nil {
				t.Fatalf("loopback upload via %s refused: %v", host, err)
			}
			if hits.Load() != 1 {
				t.Errorf("hits = %d, want 1", hits.Load())
			}
		})
	}
}

func TestIsLoopbackHost(t *testing.T) {
	t.Parallel()
	cases := []struct {
		host string
		want bool
	}{
		{"localhost", true},
		{"LOCALHOST", true},
		{"LocalHost", true},
		{"127.0.0.1", true},
		{"127.1.2.3", true},
		{"127.255.255.254", true},
		{"::1", true},
		{"0:0:0:0:0:0:0:1", true},
		{"192.0.2.1", false},
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"8.8.8.8", false},
		{"::2", false},
		{"2001:db8::1", false},
		{"example.com", false},
		{"localhost.example.com", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isLoopbackHost(tc.host); got != tc.want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestValidateUploadURL(t *testing.T) {
	t.Parallel()
	mustParse := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", raw, err)
		}
		return u
	}
	cases := []struct {
		name           string
		raw            string
		allowPlainHTTP bool
		wantErr        bool
	}{
		{"https any host", "https://signed.example.invalid/x?sig=1", false, false},
		{"https any host with flag", "https://signed.example.invalid/x", true, false},
		{"http loopback no flag", "http://127.0.0.1:8080/x", false, true},
		{"http loopback with flag", "http://127.0.0.1:8080/x", true, false},
		{"http localhost with flag", "http://localhost:8080/x", true, false},
		{"http ::1 with flag", "http://[::1]:8080/x", true, false},
		{"http non-loopback with flag", "http://192.0.2.1:8080/x", true, true},
		{"http non-loopback no flag", "http://192.0.2.1:8080/x", false, true},
		{"http name non-loopback with flag", "http://example.com/x", true, true},
		{"ftp", "ftp://127.0.0.1/x", true, true},
		{"userinfo https", "https://user:pw@signed.example.invalid/x", false, true},
		{"userinfo http loopback", "http://user:pw@127.0.0.1:8080/x", true, true},
		{"relative", "/upload/x", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateUploadURL(mustParse(tc.raw), tc.allowPlainHTTP)
			if (err != nil) != tc.wantErr {
				t.Errorf("validateUploadURL(%q, %v) err = %v, wantErr %v", tc.raw, tc.allowPlainHTTP, err, tc.wantErr)
			}
			if err != nil && strings.Contains(err.Error(), "pw") {
				t.Errorf("error echoes userinfo password: %q", err.Error())
			}
		})
	}
}

func TestUploadSizeLimitsRefusedBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	up := &ArchiveUpload{UploadURL: srv.URL + "/upload", UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
	u := &Uploader{AllowPlainHTTP: true}
	for _, size := range []int64{0, -1, MaxArchiveBytes + 1} {
		before := hits.Load()
		if err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), size); err == nil {
			t.Errorf("expected refusal for size %d", size)
		}
		if got := hits.Load() - before; got != 0 {
			t.Errorf("refused size %d still sent %d request(s)", size, got)
		}
	}
	if err := u.Upload(context.Background(), nil, bytes.NewReader([]byte("x")), 1); err == nil {
		t.Errorf("expected refusal for nil upload")
	}
}

// TestUploadRevalidatesHandConstructedHeaders proves the Upload-side
// re-validation: an ArchiveUpload built by hand (bypassing
// parseArchiveUpload) with a credential-like or transport-reserved header is
// refused before any request is sent.
func TestUploadRevalidatesHandConstructedHeaders(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	u := &Uploader{AllowPlainHTTP: true}
	for _, headers := range []http.Header{
		{"Authorization": []string{"Bearer " + fakeAPIKey}},
		{"authorization": []string{"Bearer " + fakeAPIKey}},
		{"Cookie": []string{"session=abc"}},
		{"Content-Length": []string{"1"}},
		{"content-length": []string{"1"}},
		{"Host": []string{"evil.example"}},
		{"bad name": []string{"v"}},
	} {
		before := hits.Load()
		up := &ArchiveUpload{UploadURL: srv.URL + "/upload?sig=" + fakeSignature, UploadHeaders: headers, ArchiveID: fakeArchiveID}
		err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), 1)
		if err == nil {
			t.Errorf("hand-constructed headers %v accepted", headers)
		}
		if errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("local validation refusal must be definite, not ErrOutcomeUnknown: %q", err.Error())
		}
		if got := hits.Load() - before; got != 0 {
			t.Errorf("refused headers %v still sent %d request(s)", headers, got)
		}
	}
}

// TestUploadRefusesCredentialLikeReturnedHeaders proves the parse-level
// refusal holds end to end: an initiation response trying to make the upload
// forward a credential header is refused, and the refusal is classified
// ambiguous because the archive POST may already have created a resource.
func TestUploadRefusesCredentialLikeReturnedHeaders(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"upload_url": "https://signed.example.invalid/x", "upload_headers": {"authorization": "Bearer ` + fakeAPIKey + `"}, "archive_id": "a"}`))
	}))
	defer srv.Close()

	_, err := testClient(srv.URL).InitiateArchive(context.Background(), 1, MaxArchiveBytes)
	if err == nil {
		t.Fatalf("credential-like upload header accepted")
	}
	if !strings.Contains(err.Error(), "credential-like") {
		t.Errorf("error %q does not explain the credential-header refusal", err.Error())
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("post-2xx parse refusal must be ambiguous: %q", err.Error())
	}
	if strings.Contains(err.Error(), fakeAPIKey) {
		t.Errorf("error echoes the API key: %q", err.Error())
	}
	if hits.Load() != 1 {
		t.Errorf("initiation hits = %d, want 1 (the refusal is at parse time, no upload was attempted)", hits.Load())
	}
}

func TestUploadNon2xxWithholdsBody(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(statusHandler(http.StatusForbidden))
	defer srv.Close()

	up := &ArchiveUpload{UploadURL: srv.URL + "/upload?sig=" + fakeSignature, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
	u := &Uploader{AllowPlainHTTP: true}
	err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), 1)
	var statusErr *StatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("expected definite *StatusError for 403, got %T: %v", err, err)
	}
	if statusErr.Status != http.StatusForbidden {
		t.Errorf("status = %d", statusErr.Status)
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("403 must be definite, not ErrOutcomeUnknown: %q", err.Error())
	}
	if strings.Contains(err.Error(), fakeSecretEcho) || strings.Contains(err.Error(), fakeSignature) {
		t.Errorf("error leaks body or signature: %q", err.Error())
	}
}

// TestUploadOutcomeClassification covers the ambiguous upload rows: transport
// errors, 3xx, 408 and 5xx are ErrOutcomeUnknown (re-initiate a fresh
// archive); 4xx other than 408 is a definite refusal.
func TestUploadOutcomeClassification(t *testing.T) {
	t.Parallel()
	payload := []byte("fake-archive-bytes-classify")
	call := func(baseURL string) error {
		up := &ArchiveUpload{UploadURL: baseURL + "/upload?sig=" + fakeSignature, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
		u := &Uploader{AllowPlainHTTP: true}
		return u.Upload(context.Background(), up, bytes.NewReader(payload), int64(len(payload)))
	}
	rows := []outcomeRow{
		{name: "transport-error", handler: hijackHandler(t), wantUnknown: true, wantStatus: 0},
		{name: "status-500", handler: statusHandler(500), wantUnknown: true, wantStatus: 500},
		{name: "status-503", handler: statusHandler(503), wantUnknown: true, wantStatus: 503},
		{name: "status-408", handler: statusHandler(408), wantUnknown: true, wantStatus: 408},
		{name: "status-302", handler: redirectHandler("http://127.0.0.1:1/never-followed?sig=" + fakeSignature), wantUnknown: true, wantStatus: 302},
		{name: "status-307", handler: redirectHandler307("http://127.0.0.1:1/never-followed?sig=" + fakeSignature), wantUnknown: true, wantStatus: 307},
		{name: "status-403-definite", handler: statusHandler(403), wantUnknown: false, wantDefinite: 403},
		{name: "status-404-definite", handler: statusHandler(404), wantUnknown: false, wantDefinite: 404},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			runRow(t, row, call)
		})
	}
}

// TestUploadAmbiguousTransportNoRetry proves a mid-upload transport failure is
// classified unknown, reaches the host exactly once (Go never retries a fresh
// connection, transport.go:858-867), and leaks neither URL nor signature.
func TestUploadAmbiguousTransportNoRetry(t *testing.T) {
	t.Parallel()
	srv, hits := hijackCloseServer(t)
	defer srv.Close()

	signedURL := srv.URL + "/upload?sig=" + fakeSignature
	up := &ArchiveUpload{UploadURL: signedURL, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
	u := &Uploader{AllowPlainHTTP: true}
	payload := []byte("fake-archive-bytes-ambiguity")
	err := u.Upload(context.Background(), up, bytes.NewReader(payload), int64(len(payload)))
	if err == nil {
		t.Fatalf("expected ambiguous-transport error")
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("error %q does not match ErrOutcomeUnknown", err.Error())
	}
	if !strings.Contains(err.Error(), "outcome unknown") {
		t.Errorf("error %q does not mark the outcome unknown", err.Error())
	}
	if !strings.Contains(err.Error(), "re-initiate") {
		t.Errorf("error %q does not direct re-initiation instead of replay", err.Error())
	}
	if hits.Load() != 1 {
		t.Errorf("host hits = %d, want exactly 1 (no blind retry)", hits.Load())
	}
	if strings.Contains(err.Error(), signedURL) || strings.Contains(err.Error(), fakeSignature) {
		t.Errorf("error leaks the signed URL or signature: %q", err.Error())
	}
}

// TestUploadUserinfoRefused proves B1's userinfo refusal at send time: a
// hand-built ArchiveUpload whose URL carries user:password@ is refused before
// any request, and the password never appears in the error.
func TestUploadUserinfoRefused(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	u := &Uploader{AllowPlainHTTP: true}
	for _, raw := range []string{
		"http://user:pw@" + strings.TrimPrefix(srv.URL, "http://") + "/upload",
		"https://user:pw@signed.example.invalid/upload",
	} {
		before := hits.Load()
		up := &ArchiveUpload{UploadURL: raw, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
		err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), 1)
		if err == nil {
			t.Errorf("userinfo URL %q accepted", raw)
			continue
		}
		if !strings.Contains(err.Error(), "userinfo") {
			t.Errorf("error %q does not explain the userinfo refusal", err.Error())
		}
		if strings.Contains(err.Error(), "pw") || strings.Contains(err.Error(), raw) {
			t.Errorf("error leaks userinfo or URL: %q", err.Error())
		}
		if errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("local validation refusal must be definite: %q", err.Error())
		}
		if got := hits.Load() - before; got != 0 {
			t.Errorf("refused userinfo URL still sent %d request(s)", got)
		}
	}
}

// TestAPIUserinfoBaseURLRefused proves B1's userinfo refusal on the API call
// sites: a BaseURL carrying user:password@ is refused before any request, for
// both initiation and create.
func TestAPIUserinfoBaseURLRefused(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(validInitiationBody()))
	}))
	defer srv.Close()

	base := "http://user:pw@" + strings.TrimPrefix(srv.URL, "http://")
	req := mustCreateRequest(t, false)
	calls := map[string]func() error{
		"initiate": func() error {
			_, err := (&Client{BaseURL: base, APIKey: fakeAPIKey}).InitiateArchive(context.Background(), 1, MaxArchiveBytes)
			return err
		},
		"create": func() error {
			_, err := (&Client{BaseURL: base, APIKey: fakeAPIKey}).CreateDeployment(context.Background(), req)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			before := hits.Load()
			err := call()
			if err == nil {
				t.Fatalf("userinfo BaseURL accepted")
			}
			if !strings.Contains(err.Error(), "userinfo") {
				t.Errorf("error %q does not explain the userinfo refusal", err.Error())
			}
			if strings.Contains(err.Error(), "pw") {
				t.Errorf("error leaks the userinfo password: %q", err.Error())
			}
			if errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("local validation refusal must be definite: %q", err.Error())
			}
			if got := hits.Load() - before; got != 0 {
				t.Errorf("refused call still sent %d request(s)", got)
			}
		})
	}
}

// TestInitiateArchiveStatusErrorWithholdsBody keeps the original dedicated
// 422 test: a definite 4xx is a *StatusError, NOT ErrOutcomeUnknown, and the
// response body (which may echo secrets) is withheld. The same assertions
// also run inside TestInitiateArchiveOutcomeClassification.
func TestInitiateArchiveStatusErrorWithholdsBody(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(statusHandler(http.StatusUnprocessableEntity))
	defer srv.Close()

	_, err := testClient(srv.URL).InitiateArchive(context.Background(), 1, MaxArchiveBytes)
	var statusErr *StatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("expected definite *StatusError, got %T: %v", err, err)
	}
	if statusErr.Status != http.StatusUnprocessableEntity {
		t.Errorf("status = %d", statusErr.Status)
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("422 must be definite, not ErrOutcomeUnknown: %q", err.Error())
	}
	if strings.Contains(err.Error(), fakeSecretEcho) {
		t.Errorf("error echoes response body secret: %q", err.Error())
	}
	if strings.Contains(err.Error(), fakeAPIKey) {
		t.Errorf("error echoes API key: %q", err.Error())
	}
}

// TestCreateDeploymentStatusErrorWithholdsBody is the create-side equivalent
// of TestInitiateArchiveStatusErrorWithholdsBody.
func TestCreateDeploymentStatusErrorWithholdsBody(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(statusHandler(http.StatusUnprocessableEntity))
	defer srv.Close()

	req := mustCreateRequest(t, false)
	_, err := testClient(srv.URL).CreateDeployment(context.Background(), req)
	var statusErr *StatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("expected definite *StatusError, got %T: %v", err, err)
	}
	if statusErr.Status != http.StatusUnprocessableEntity {
		t.Errorf("status = %d", statusErr.Status)
	}
	if errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("422 must be definite, not ErrOutcomeUnknown: %q", err.Error())
	}
	if strings.Contains(err.Error(), fakeSecretEcho) || strings.Contains(err.Error(), fakeAPIKey) {
		t.Errorf("error leaks body or key: %q", err.Error())
	}
}

// TestCreateDeploymentEchoMismatchFailsClosed keeps the original dedicated
// echo-mismatch test with its corrected classification: an archive_id echo
// mismatch after a 2xx is a parse/echo failure, hence ErrOutcomeUnknown
// (B3), with the fixed safe reason in the message.
func TestCreateDeploymentEchoMismatchFailsClosed(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	body := `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": {"archive_id": "arch-OTHER"}}`
	srv := httptest.NewServer(bodyHandler(http.StatusAccepted, body))
	defer srv.Close()

	_, err := testClient(srv.URL).CreateDeployment(context.Background(), req)
	if err == nil {
		t.Fatalf("archive_id echo mismatch accepted")
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("post-2xx echo failure must be ambiguous: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "echoes a different archive_id") {
		t.Errorf("error %q does not explain the echo mismatch", err.Error())
	}
	if httpStatusOf(err) != http.StatusAccepted {
		t.Errorf("HTTPStatus() = %d, want 202", httpStatusOf(err))
	}
}

// TestCreateDeploymentAmbiguousTransportNoRetry keeps the original dedicated
// no-retry test: a mid-create transport failure is ErrOutcomeUnknown, reaches
// the fake exactly once, and directs snapshot reconciliation.
func TestCreateDeploymentAmbiguousTransportNoRetry(t *testing.T) {
	t.Parallel()
	srv, hits := hijackCloseServer(t)
	defer srv.Close()

	req := mustCreateRequest(t, false)
	_, err := testClient(srv.URL).CreateDeployment(context.Background(), req)
	if err == nil {
		t.Fatalf("expected ambiguous-transport error")
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("error %q does not match ErrOutcomeUnknown", err.Error())
	}
	if !strings.Contains(err.Error(), "outcome unknown") {
		t.Errorf("error %q does not mark the outcome unknown", err.Error())
	}
	if !strings.Contains(err.Error(), "reconcile") {
		t.Errorf("error %q does not direct snapshot reconciliation", err.Error())
	}
	if hits.Load() != 1 {
		t.Errorf("host hits = %d, want exactly 1 (no blind retry)", hits.Load())
	}
	if strings.Contains(err.Error(), srv.URL) {
		t.Errorf("error leaks the request URL: %q", err.Error())
	}
}

// TestNewCreateRequestRefusals keeps the original request-builder refusals.
func TestNewCreateRequestRefusals(t *testing.T) {
	t.Parallel()
	if _, err := NewCreateRequest("", fakeArchiveID, false); err == nil {
		t.Errorf("empty name accepted")
	}
	if _, err := NewCreateRequest(fakeDeployName, "", false); err == nil {
		t.Errorf("empty archive_id accepted")
	}
	req, err := NewCreateRequest(fakeDeployName, fakeArchiveID, false)
	if err != nil {
		t.Fatalf("valid request refused: %v", err)
	}
	if req.Spec.DockerfilePath != "deploy/docker/Dockerfile.worker" {
		t.Errorf("DockerfilePath = %q", req.Spec.DockerfilePath)
	}
}

// TestNoSecretsInAnyError is the consolidated security sweep: across every
// failure mode, no error string may contain the fake provisioning key, the
// fake signature, a full signed URL, or a secret echoed in a response body.
func TestNoSecretsInAnyError(t *testing.T) {
	t.Parallel()
	forbidden := []string{fakeAPIKey, fakeSignature, fakeSecretEcho}

	check := func(t *testing.T, err error, extra ...string) {
		t.Helper()
		if err == nil {
			t.Fatalf("expected an error")
		}
		for _, f := range append(forbidden, extra...) {
			if strings.Contains(err.Error(), f) {
				t.Errorf("error %q contains forbidden value %q", err.Error(), f)
			}
		}
	}

	t.Run("initiation-422", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(statusHandler(http.StatusUnprocessableEntity))
		defer srv.Close()
		_, err := testClient(srv.URL).InitiateArchive(context.Background(), 1, MaxArchiveBytes)
		check(t, err)
	})

	t.Run("initiation-ambiguous-500", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(statusHandler(500))
		defer srv.Close()
		_, err := testClient(srv.URL).InitiateArchive(context.Background(), 1, MaxArchiveBytes)
		check(t, err)
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("500 must be ambiguous: %q", err.Error())
		}
	})

	t.Run("upload-403", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(statusHandler(http.StatusForbidden))
		defer srv.Close()
		signedURL := srv.URL + "/upload?sig=" + fakeSignature
		up := &ArchiveUpload{UploadURL: signedURL, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
		u := &Uploader{AllowPlainHTTP: true}
		err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), 1)
		check(t, err, signedURL)
	})

	t.Run("upload-ambiguous", func(t *testing.T) {
		t.Parallel()
		srv, _ := hijackCloseServer(t)
		defer srv.Close()
		signedURL := srv.URL + "/upload?sig=" + fakeSignature
		up := &ArchiveUpload{UploadURL: signedURL, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
		u := &Uploader{AllowPlainHTTP: true}
		err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), 1)
		check(t, err, signedURL)
	})

	t.Run("upload-userinfo-refused", func(t *testing.T) {
		t.Parallel()
		raw := "http://user:pw@127.0.0.1:1/upload?sig=" + fakeSignature
		up := &ArchiveUpload{UploadURL: raw, UploadHeaders: http.Header{}, ArchiveID: fakeArchiveID}
		u := &Uploader{AllowPlainHTTP: true}
		err := u.Upload(context.Background(), up, bytes.NewReader([]byte("x")), 1)
		check(t, err, raw, "pw")
	})

	t.Run("create-422", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(statusHandler(http.StatusUnprocessableEntity))
		defer srv.Close()
		req := mustCreateRequest(t, false)
		_, err := testClient(srv.URL).CreateDeployment(context.Background(), req)
		check(t, err)
	})

	t.Run("create-ambiguous", func(t *testing.T) {
		t.Parallel()
		srv, _ := hijackCloseServer(t)
		defer srv.Close()
		req := mustCreateRequest(t, false)
		_, err := testClient(srv.URL).CreateDeployment(context.Background(), req)
		check(t, err, srv.URL)
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("transport failure must be ambiguous: %q", err.Error())
		}
	})

	t.Run("create-echo-mismatch", func(t *testing.T) {
		t.Parallel()
		req := mustCreateRequest(t, false)
		body := `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": {"archive_id": "arch-OTHER"}}`
		srv := httptest.NewServer(bodyHandler(202, body))
		defer srv.Close()
		_, err := testClient(srv.URL).CreateDeployment(context.Background(), req)
		check(t, err)
		if !errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("post-2xx echo failure must be ambiguous: %q", err.Error())
		}
	})

	t.Run("initiation-malformed-response", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(bodyHandler(201, `{"upload_url": "https://signed.example.invalid/x?sig=`+fakeSignature+`", "upload_headers": {"Authorization": "`+fakeAPIKey+`"}, "archive_id": "a"}`))
		defer srv.Close()
		_, err := testClient(srv.URL).InitiateArchive(context.Background(), 1, MaxArchiveBytes)
		check(t, err)
	})
}

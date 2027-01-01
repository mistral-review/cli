package directdeploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// revision_test.go holds the regression tests for the final re-review round:
// R1 (caller-owned timeout covers the body read), N5 (already-ended context is
// a definite not-sent error, zero hits) and N8 (non-2xx bodies closed without
// draining, prompt return on held connections). N7 lives in transport_test.go
// (redirectRows chain cap); N6 is a doc comment in parse.go.

// delayedBodyHandler flushes the status line and headers immediately, waits
// delay, then writes the body — the R1 probe shape: under the old doOnce
// (which canceled the request context when it returned), the caller's body
// read failed; with caller-owned timeouts it succeeds.
func delayedBodyHandler(code int, body string, delay time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		w.(http.Flusher).Flush()
		time.Sleep(delay)
		_, _ = w.Write([]byte(body))
	}
}

// stalledBodyServer flushes 2xx headers and then stalls the body until the
// request context ends, the test releases it, or 4s pass.
func stalledBodyServer(t *testing.T, code int) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		case <-time.After(4 * time.Second):
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	return srv
}

// rawHoldHandler drains the request, hijacks the connection, writes raw
// verbatim, flushes, and then holds the connection open until released or 4s.
func rawHoldHandler(t *testing.T, raw string, release chan struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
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
		if _, err := rw.WriteString(raw); err != nil {
			t.Errorf("write raw response: %v", err)
			return
		}
		if err := rw.Flush(); err != nil {
			t.Errorf("flush: %v", err)
			return
		}
		select {
		case <-release:
		case <-time.After(4 * time.Second):
		}
	}
}

// R1: a valid body delayed 20ms after the flushed headers must succeed —
// the caller-owned timeout covers the body read (the old doOnce canceled the
// context when it returned, failing exactly this probe).
func TestCreateDeploymentDelayedBodySucceeds(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	srv := httptest.NewServer(delayedBodyHandler(http.StatusAccepted, createBodyFor(req), 20*time.Millisecond))
	defer srv.Close()

	created, err := testClient(srv.URL).CreateDeployment(context.Background(), req)
	if err != nil {
		t.Fatalf("delayed valid body rejected: %v", err)
	}
	if created.Name != fakeDeployName || !created.ArchiveIDEchoPresent {
		t.Errorf("created = %+v", created)
	}
}

func TestInitiateArchiveDelayedBodySucceeds(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(delayedBodyHandler(http.StatusCreated, validInitiationBody(), 20*time.Millisecond))
	defer srv.Close()

	up, err := testClient(srv.URL).InitiateArchive(context.Background(), 1, MaxArchiveBytes)
	if err != nil {
		t.Fatalf("delayed valid body rejected: %v", err)
	}
	if up.ArchiveID != fakeArchiveID {
		t.Errorf("ArchiveID = %q", up.ArchiveID)
	}
}

// R1: large valid bodies (200 KB and 1 MB, padded with trailing JSON
// whitespace) must succeed — the deadline covers the whole body read.
func TestCreateDeploymentLargeBodySucceeds(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	for _, size := range []int{200 << 10, 1 << 20} {
		t.Run(fmt.Sprintf("%dB", size), func(t *testing.T) {
			t.Parallel()
			body := createBodyFor(req) + strings.Repeat(" ", size)
			srv := httptest.NewServer(bodyHandler(http.StatusAccepted, body))
			defer srv.Close()
			if _, err := testClient(srv.URL).CreateDeployment(context.Background(), req); err != nil {
				t.Errorf("%d-byte valid body rejected: %v", size, err)
			}
		})
	}
}

func TestInitiateArchiveLargeBodySucceeds(t *testing.T) {
	t.Parallel()
	for _, size := range []int{200 << 10, 1 << 20} {
		t.Run(fmt.Sprintf("%dB", size), func(t *testing.T) {
			t.Parallel()
			body := validInitiationBody() + strings.Repeat(" ", size)
			srv := httptest.NewServer(bodyHandler(http.StatusCreated, body))
			defer srv.Close()
			if _, err := testClient(srv.URL).InitiateArchive(context.Background(), 1, MaxArchiveBytes); err != nil {
				t.Errorf("%d-byte valid body rejected: %v", size, err)
			}
		})
	}
}

// R1: headers flushed, then the body stalls beyond the caller deadline — the
// call must return at the deadline (not at the server's 4s hold) with
// errors.Is DeadlineExceeded AND ErrOutcomeUnknown, and no hang.
func TestCreateDeploymentStalledBodyDeadline(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	srv := stalledBodyServer(t, http.StatusAccepted)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := testClient(srv.URL).CreateDeployment(ctx, req)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected stalled-body error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %q does not match context.DeadlineExceeded", err)
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("error %q does not match ErrOutcomeUnknown", err)
	}
	if httpStatusOf(err) != http.StatusAccepted {
		t.Errorf("HTTPStatus() = %d, want 202 (headers were received)", httpStatusOf(err))
	}
	if elapsed > 2*time.Second {
		t.Errorf("blocked %v; caller deadline was 200ms, server holds 4s", elapsed)
	}
}

func TestInitiateArchiveStalledBodyDeadline(t *testing.T) {
	t.Parallel()
	srv := stalledBodyServer(t, http.StatusCreated)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := testClient(srv.URL).InitiateArchive(ctx, 1, MaxArchiveBytes)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected stalled-body error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %q does not match context.DeadlineExceeded", err)
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("error %q does not match ErrOutcomeUnknown", err)
	}
	if httpStatusOf(err) != http.StatusCreated {
		t.Errorf("HTTPStatus() = %d, want 201", httpStatusOf(err))
	}
	if elapsed > 2*time.Second {
		t.Errorf("blocked %v; caller deadline was 200ms, server holds 4s", elapsed)
	}
}

// N5: a context that already ended BEFORE the call is a definite local
// not-sent error — NOT ErrOutcomeUnknown — and the server sees zero hits, for
// all three call sites and both context-end shapes.
func TestAlreadyEndedContextIsDefiniteNotSent(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	payload := []byte("fake-archive-bytes-n5")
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
	scenarios := map[string]func() (context.Context, context.CancelFunc, error){
		"canceled": func() (context.Context, context.CancelFunc, error) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, func() {}, context.Canceled
		},
		"deadline-already-exceeded": func() (context.Context, context.CancelFunc, error) {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			return ctx, cancel, context.DeadlineExceeded
		},
	}
	for callName, call := range calls {
		for scenName, scen := range scenarios {
			t.Run(callName+"/"+scenName, func(t *testing.T) {
				t.Parallel()
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					_, _ = w.Write([]byte(validInitiationBody()))
				}))
				defer srv.Close()

				ctx, cancel, wantSentinel := scen()
				defer cancel()
				err := call(ctx, srv.URL)
				if err == nil {
					t.Fatalf("expected an error for an already-ended context")
				}
				if !errors.Is(err, wantSentinel) {
					t.Errorf("error %q does not match %v", err, wantSentinel)
				}
				if errors.Is(err, ErrOutcomeUnknown) {
					t.Errorf("already-ended context mislabeled as remote ambiguous outcome: %q", err)
				}
				if hits.Load() != 0 {
					t.Errorf("server hits = %d, want 0 (request must never be sent)", hits.Load())
				}
			})
		}
	}
}

// N8: a non-2xx response whose declared body never arrives and whose
// connection is held open well beyond the caller deadline must return
// promptly (bounded by the deadline, not the 4s hold), classified from the
// status, with no goroutine leak. Under the old draining code the call
// blocked for the full hold.
func TestNon2xxHeldBodyPromptReturn(t *testing.T) {
	// Not parallel: timing and goroutine-count assertions.
	before := runtime.NumGoroutine()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusInternalServerError)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		case <-time.After(4 * time.Second):
		}
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	req := mustCreateRequest(t, false)
	payload := []byte("fake-archive-bytes-held")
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
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := call(ctx, srv.URL)
			elapsed := time.Since(start)
			if err == nil {
				t.Fatalf("expected an error for the held 500 response")
			}
			if elapsed > 2*time.Second {
				t.Errorf("blocked %v on a held non-2xx body (server holds 4s, caller deadline 500ms)", elapsed)
			}
			if !errors.Is(err, ErrOutcomeUnknown) {
				t.Errorf("500 must be ambiguous: %q", err)
			}
			if httpStatusOf(err) != http.StatusInternalServerError {
				t.Errorf("HTTPStatus() = %d, want 500", httpStatusOf(err))
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Errorf("possible goroutine leak: before=%d after=%d", before, after)
	}
}

// N8 (101 variant): a 101 Switching Protocols response whose connection is
// held open must also return promptly — the old code drained the raw
// connection body for the full hold.
func TestSwitchingProtocolsHeldConnectionPromptReturn(t *testing.T) {
	before := runtime.NumGoroutine()
	release := make(chan struct{})
	srv := httptest.NewServer(rawHoldHandler(t,
		"HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: fake\r\n\r\n",
		release))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := testClient(srv.URL).InitiateArchive(ctx, 1, MaxArchiveBytes)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected an error for the held 101 response")
	}
	if elapsed > 2*time.Second {
		t.Errorf("blocked %v on a held 101 connection (server holds 4s)", elapsed)
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("101 must be ambiguous (not 2xx, not 4xx): %q", err)
	}
	time.Sleep(200 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Errorf("possible goroutine leak: before=%d after=%d", before, after)
	}
}

package github

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/netutil"
)

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func noSleep(context.Context, time.Duration) error { return nil }

// hookConfigServer returns a test server answering PATCH /app/hook/config.
func hookConfigServer(t *testing.T, status int) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/app/hook/config", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, `{}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// dnsFaultTransport fails the first failTimes requests with a pre-send DNS
// error, then delegates to next.
type dnsFaultTransport struct {
	failTimes int32
	calls     int32
	next      http.RoundTripper
}

func (t *dnsFaultTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	call := atomic.AddInt32(&t.calls, 1)
	if call <= atomic.LoadInt32(&t.failTimes) {
		return nil, &net.OpError{
			Op:  "dial",
			Net: "tcp",
			Err: &net.DNSError{Err: "no such host", Name: r.URL.Hostname(), IsNotFound: true},
		}
	}
	return t.next.RoundTrip(r)
}

func TestUpdateHookConfigRetriesTransientDNSGlitch(t *testing.T) {
	// The observed glitch: "lookup api.github.com: no such host" on
	// PATCH /app/hook/config after Secrets/Webhook/Trigger succeeded. A DNS
	// failure is pre-send — no byte reached GitHub — so the PATCH is safely
	// retried within the bounded budget.
	srv := hookConfigServer(t, http.StatusOK)
	fault := &dnsFaultTransport{failTimes: 2, next: srv.Client().Transport}
	c := NewClient()
	c.APIBase = srv.URL
	c.HTTP = &http.Client{Transport: fault}
	c.DNSRetry = netutil.RetryPolicy{MaxAttempts: 3, Sleep: noSleep}

	err := c.UpdateHookConfig(context.Background(), "jwt", HookConfig{
		URL:         "https://hooks.mistral.example/wh-1",
		ContentType: "json",
		Secret:      "wh-secret",
		InsecureSSL: "0",
	})
	if err != nil {
		t.Fatalf("UpdateHookConfig: %v", err)
	}
	if got := atomic.LoadInt32(&fault.calls); got != 3 {
		t.Errorf("requests = %d, want 3 (2 DNS failures + 1 success)", got)
	}
}

func TestUpdateHookConfigPersistentDNSGivesConciseNetworkError(t *testing.T) {
	srv := hookConfigServer(t, http.StatusOK)
	fault := &dnsFaultTransport{failTimes: 100, next: srv.Client().Transport}
	c := NewClient()
	c.APIBase = srv.URL
	c.HTTP = &http.Client{Transport: fault}
	c.DNSRetry = netutil.RetryPolicy{MaxAttempts: 3, Sleep: noSleep}

	err := c.UpdateHookConfig(context.Background(), "jwt", HookConfig{
		URL:         "https://hooks.mistral.example/wh-1",
		ContentType: "json",
		Secret:      "wh-secret",
		InsecureSSL: "0",
	})
	var dnsErr *netutil.DNSError
	if !errors.As(err, &dnsErr) {
		t.Fatalf("err = %v, want *netutil.DNSError", err)
	}
	msg := err.Error()
	host, _, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	for _, want := range []string{"network error", "DNS", host, "not a credentials problem"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q:\n%s", want, msg)
		}
	}
	for _, blame := range []string{"MISTRAL_API_KEY", "API key", "manual"} {
		if strings.Contains(msg, blame) {
			t.Errorf("error blames %q, want network-specific:\n%s", blame, msg)
		}
	}
	if got := atomic.LoadInt32(&fault.calls); got != 3 {
		t.Errorf("requests = %d, want bounded 3", got)
	}
}

func TestUpdateHookConfigNeverReplaysAmbiguousWrite(t *testing.T) {
	var calls int32
	c := NewClient()
	c.APIBase = "https://api.github.com"
	c.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		// Connection established then dropped mid-request: the PATCH may
		// have reached GitHub, so it must NOT be replayed.
		return nil, &net.OpError{Op: "write", Net: "tcp", Err: errors.New("connection reset by peer")}
	})}
	c.DNSRetry = netutil.RetryPolicy{MaxAttempts: 3, Sleep: noSleep}

	err := c.UpdateHookConfig(context.Background(), "jwt", HookConfig{
		URL:         "https://hooks.mistral.example/wh-1",
		ContentType: "json",
		Secret:      "wh-secret",
		InsecureSSL: "0",
	})
	if err == nil {
		t.Fatal("UpdateHookConfig succeeded, want transport error")
	}
	var dnsErr *netutil.DNSError
	if errors.As(err, &dnsErr) {
		t.Errorf("ambiguous write wrapped as DNSError: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("requests = %d, want 1: an ambiguous write is never replayed", got)
	}
}

func TestConvertManifestCodeAmbiguousErrorDoesNotLeakURLOrCode(t *testing.T) {
	const code = "manifest-code-ambiguous-secret"
	c := NewClient()
	c.APIBase = "https://api.github.com"
	c.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, &net.OpError{Op: "write", Net: "tcp", Err: errors.New("connection reset by peer")}
	})}
	c.DNSRetry = netutil.RetryPolicy{MaxAttempts: 3, Sleep: noSleep}

	_, err := c.ConvertManifestCode(context.Background(), code)
	if err == nil {
		t.Fatal("ConvertManifestCode succeeded, want ambiguous transport error")
	}
	for _, leak := range []string{code, "/app-manifests/", "https://api.github.com"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("terminal error leaked %q: %v", leak, err)
		}
	}
}

func TestUpdateHookConfigHTTPErrorStatusNotRetried(t *testing.T) {
	var calls int32
	srv := hookConfigServer(t, http.StatusUnprocessableEntity)
	c := NewClient()
	c.APIBase = srv.URL
	c.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return srv.Client().Transport.RoundTrip(r)
	})}
	c.DNSRetry = netutil.RetryPolicy{MaxAttempts: 3, Sleep: noSleep}

	err := c.UpdateHookConfig(context.Background(), "jwt", HookConfig{
		URL:         "https://hooks.mistral.example/wh-1",
		ContentType: "json",
		Secret:      "wh-secret",
		InsecureSSL: "0",
	})
	if err == nil || !strings.Contains(err.Error(), "status 422") {
		t.Fatalf("err = %v, want status 422", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("requests = %d, want 1: HTTP error statuses are not retried", got)
	}
}

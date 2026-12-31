package mistralapi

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

// newDeploymentsServer returns a test server serving the given body for
// GET /v1/workflows/deployments.
func newDeploymentsServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/workflows/deployments", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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

func noSleep(context.Context, time.Duration) error { return nil }

func TestListDeploymentsRetriesTransientDNSGlitch(t *testing.T) {
	// The observed glitch: "lookup api.mistral.ai: no such host" during the
	// deployment discovery GET. A transient resolver failure must be retried
	// transparently instead of degrading the flow.
	srv := newDeploymentsServer(t, `{"deployments": [], "next_cursor": null, "workspace_id": "ws-1"}`)
	defer srv.Close()

	fault := &dnsFaultTransport{failTimes: 2, next: srv.Client().Transport}
	c := NewClient("test-key")
	c.BaseURL = srv.URL
	c.HTTP = &http.Client{Transport: fault}
	c.DNSRetry = netutil.RetryPolicy{MaxAttempts: 3, Sleep: noSleep}

	list, err := c.ListAllDeployments(context.Background(), 10)
	if err != nil {
		t.Fatalf("ListAllDeployments: %v", err)
	}
	if list.WorkspaceID != "ws-1" {
		t.Errorf("workspace = %q, want ws-1", list.WorkspaceID)
	}
	if got := atomic.LoadInt32(&fault.calls); got != 3 {
		t.Errorf("requests = %d, want 3 (2 DNS failures + 1 success)", got)
	}
}

func TestListDeploymentsPersistentDNSGivesConciseNetworkError(t *testing.T) {
	srv := newDeploymentsServer(t, `{"deployments": [], "next_cursor": null, "workspace_id": "ws-1"}`)
	defer srv.Close()

	fault := &dnsFaultTransport{failTimes: 100, next: srv.Client().Transport}
	c := NewClient("test-key")
	c.BaseURL = srv.URL
	c.HTTP = &http.Client{Transport: fault}
	c.DNSRetry = netutil.RetryPolicy{MaxAttempts: 3, Sleep: noSleep}

	_, err := c.ListAllDeployments(context.Background(), 10)
	var dnsErr *netutil.DNSError
	if !errors.As(err, &dnsErr) {
		t.Fatalf("err = %v, want *netutil.DNSError", err)
	}
	msg := err.Error()
	for _, want := range []string{"network error", "DNS", "not a credentials problem"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "MISTRAL_API_KEY") {
		t.Errorf("error blames the API key:\n%s", msg)
	}
	if got := atomic.LoadInt32(&fault.calls); got != 3 {
		t.Errorf("requests = %d, want bounded 3", got)
	}
}

func TestGetDeploymentNeverReplaysAmbiguousFailure(t *testing.T) {
	var calls int32
	c := NewClient("test-key")
	c.BaseURL = "https://api.mistral.ai"
	c.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		// Connection established then dropped: the outcome is ambiguous.
		return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
	})}
	c.DNSRetry = netutil.RetryPolicy{MaxAttempts: 3, Sleep: noSleep}

	_, err := c.GetDeployment(context.Background(), "worker")
	if err == nil {
		t.Fatal("GetDeployment succeeded, want transport error")
	}
	var dnsErr *netutil.DNSError
	if errors.As(err, &dnsErr) {
		t.Errorf("ambiguous failure wrapped as DNSError: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("requests = %d, want 1: ambiguous failures are never replayed", got)
	}
}

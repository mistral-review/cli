package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// dnsFailure builds the error chain a real dial produces on an unresolvable
// host: *net.OpError wrapping *net.DNSError (http.Client.Do adds the
// *url.Error layer itself).
func dnsFailure(host string) error {
	return &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: &net.DNSError{Err: "no such host", Name: host, IsNotFound: true},
	}
}

// ambiguousFailure builds a transport error whose outcome is unknown: the
// connection was established and dropped mid-request.
func ambiguousFailure() error {
	return &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")}
}

func okResponse(req *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       http.NoBody,
		Header:     make(http.Header),
		Request:    req,
	}
}

func newRequestFunc() func() (*http.Request, error) {
	return func() (*http.Request, error) {
		return http.NewRequestWithContext(context.Background(), http.MethodPatch, "https://api.github.com/app/hook/config", strings.NewReader("{}"))
	}
}

func noSleep(context.Context, time.Duration) error { return nil }

func TestDoRetriesPreSendDNSFailuresThenSucceeds(t *testing.T) {
	var calls int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if atomic.AddInt32(&calls, 1) < 3 {
			return nil, dnsFailure("api.github.com")
		}
		return okResponse(r), nil
	})}
	var retries []int
	p := RetryPolicy{
		MaxAttempts: 3,
		Sleep:       noSleep,
		OnRetry:     func(attempt int, err error) { retries = append(retries, attempt) },
	}
	resp, err := p.Do(context.Background(), client, newRequestFunc())
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
	if len(retries) != 2 || retries[0] != 1 || retries[1] != 2 {
		t.Errorf("OnRetry attempts = %v, want [1 2]", retries)
	}
}

func TestDoNeverReplaysAmbiguousWrite(t *testing.T) {
	var calls int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return nil, ambiguousFailure()
	})}
	p := RetryPolicy{MaxAttempts: 3, Sleep: noSleep}
	_, err := p.Do(context.Background(), client, newRequestFunc())
	if err == nil {
		t.Fatal("Do succeeded, want the ambiguous transport error")
	}
	var dnsErr *DNSError
	if errors.As(err, &dnsErr) {
		t.Errorf("ambiguous error was wrapped as DNSError: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("attempts = %d, want 1: an ambiguous write must never be replayed", got)
	}
}

func TestDoExhaustedDNSBudgetReturnsConciseNetworkError(t *testing.T) {
	var calls int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return nil, dnsFailure(r.URL.Hostname())
	})}
	p := RetryPolicy{MaxAttempts: 3, Sleep: noSleep}
	_, err := p.Do(context.Background(), client, func() (*http.Request, error) {
		return http.NewRequestWithContext(context.Background(), http.MethodGet, "https://api.mistral.ai/v1/workflows/deployments", nil)
	})
	var dnsErr *DNSError
	if !errors.As(err, &dnsErr) {
		t.Fatalf("err = %v, want *DNSError", err)
	}
	if dnsErr.Host != "api.mistral.ai" || dnsErr.Attempts != 3 {
		t.Errorf("DNSError = %+v, want host api.mistral.ai attempts 3", dnsErr)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("attempts = %d, want 3 (bounded)", got)
	}
	msg := err.Error()
	for _, want := range []string{"network error", "DNS", "api.mistral.ai", "no such host", "not a credentials problem"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message missing %q:\n%s", want, msg)
		}
	}
	for _, blame := range []string{"MISTRAL_API_KEY", "API key", "manual"} {
		if strings.Contains(msg, blame) {
			t.Errorf("error message blames %q, want network-specific:\n%s", blame, msg)
		}
	}
	// The chain still exposes the underlying *net.DNSError for callers.
	if !IsDNSError(err) {
		t.Error("IsDNSError(DNSError) = false, want true")
	}
}

func TestDoCancellationDuringBackoffIsBounded(t *testing.T) {
	var calls int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return nil, dnsFailure("api.github.com")
	})}
	ctx, cancel := context.WithCancel(context.Background())
	p := RetryPolicy{
		MaxAttempts: 10,
		Backoff:     func(int) time.Duration { return time.Hour },
		Sleep: func(ctx context.Context, d time.Duration) error {
			// Simulate a real cancellable wait: cancel while sleeping.
			cancel()
			return ctx.Err()
		},
	}
	start := time.Now()
	_, err := p.Do(ctx, client, newRequestFunc())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("cancellation took %v, want bounded", elapsed)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("attempts = %d, want 1 (stopped at cancellation)", got)
	}
}

func TestDoZeroPolicySingleAttempt(t *testing.T) {
	var calls int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		return nil, dnsFailure("api.github.com")
	})}
	var p RetryPolicy // zero value: no retries
	_, err := p.Do(context.Background(), client, newRequestFunc())
	var dnsErr *DNSError
	if !errors.As(err, &dnsErr) {
		t.Fatalf("err = %v, want *DNSError even without retries", err)
	}
	if dnsErr.Attempts != 1 {
		t.Errorf("attempts = %d, want 1", dnsErr.Attempts)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("calls = %d, want 1", got)
	}
}

func TestIsDNSError(t *testing.T) {
	if !IsDNSError(fmt.Errorf("wrap: %w", dnsFailure("api.github.com"))) {
		t.Error("IsDNSError(wrapped dial DNSError) = false, want true")
	}
	if IsDNSError(ambiguousFailure()) {
		t.Error("IsDNSError(connection reset) = true, want false")
	}
	if IsDNSError(errors.New("boom")) {
		t.Error("IsDNSError(plain error) = true, want false")
	}
	if IsDNSError(nil) {
		t.Error("IsDNSError(nil) = true, want false")
	}
}

func TestDNSErrorMessageDropsResolverNoise(t *testing.T) {
	err := &DNSError{
		Host:     "api.github.com",
		Attempts: 3,
		Err: &net.DNSError{
			Err:        "no such host",
			Name:       "api.github.com",
			Server:     "10.0.0.1:53",
			IsNotFound: true,
		},
	}
	msg := err.Error()
	if strings.Contains(msg, "10.0.0.1") {
		t.Errorf("message leaks resolver address noise: %s", msg)
	}
	if !strings.Contains(msg, "lookup api.github.com: no such host") {
		t.Errorf("message missing concise reason: %s", msg)
	}
}

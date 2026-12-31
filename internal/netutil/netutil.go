// Package netutil provides bounded, cancellable retries for pre-send DNS
// failures of HTTP requests.
//
// A DNS resolution failure happens before any connection exists, so no byte
// of the request ever left the machine: retrying it is safe for every
// method, including writes (POST/PATCH/PUT). Every other transport error —
// timeouts, connection resets, TLS failures after connect — is AMBIGUOUS
// (the request may have reached the server) and is never replayed here.
package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// DNSError reports an exhausted retry budget for a pre-send DNS failure. It
// carries a concise, network-specific message: a resolver problem is never
// blamed on credentials or on the requested URL.
type DNSError struct {
	// Host is the hostname that could not be resolved.
	Host string
	// Attempts is the number of attempts made (including the first).
	Attempts int
	// Err is the underlying resolution failure (chains to *net.DNSError).
	Err error
}

func (e *DNSError) Error() string {
	reason := e.Err.Error()
	var dnsErr *net.DNSError
	if errors.As(e.Err, &dnsErr) {
		// Drop the resolver address noise: "lookup <host> on 10.0.0.1:53:
		// no such host" becomes "lookup <host>: no such host".
		reason = "lookup " + dnsErr.Name + ": " + dnsErr.Err
	}
	return fmt.Sprintf("network error: DNS lookup of %s failed: %s (after %d attempts) — check the network connection or DNS configuration and retry; this is not a credentials problem", e.Host, reason, e.Attempts)
}

// Unwrap returns the underlying resolution failure.
func (e *DNSError) Unwrap() error { return e.Err }

// IsDNSError reports whether err chains to a *net.DNSError, i.e. whether the
// request failed during name resolution — before any byte was sent. Only
// such errors are safe to retry, including for write methods.
func IsDNSError(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr)
}

// RetryPolicy bounds retries of pre-send DNS failures. The zero value
// performs a single attempt (no retries).
type RetryPolicy struct {
	// MaxAttempts is the total number of attempts including the first;
	// values below 1 mean a single attempt.
	MaxAttempts int
	// Backoff returns the wait before the next attempt, given the 1-based
	// attempt that just failed. Nil means a 400ms * attempt backoff.
	Backoff func(attempt int) time.Duration
	// Sleep waits for the backoff, honoring ctx cancellation. Nil means a
	// cancellable timer wait. Tests override it to avoid real delays.
	Sleep func(ctx context.Context, d time.Duration) error
	// OnRetry, when set, is called after a failed DNS attempt that will be
	// retried, with the 1-based failed attempt number. It lets callers
	// narrate the retry.
	OnRetry func(attempt int, err error)
}

// DefaultDNSRetry is the production policy: three attempts with a short
// linear backoff, enough to ride out transient resolver glitches without
// stalling the setup.
func DefaultDNSRetry() RetryPolicy {
	return RetryPolicy{MaxAttempts: 3}
}

// Do executes one HTTP call built by newRequest, retrying ONLY pre-send DNS
// failures up to MaxAttempts with a cancellable backoff. A fresh request is
// built for every attempt so request bodies are never replayed from a
// consumed reader. Non-DNS errors return immediately — an ambiguous write is
// never replayed. When the budget is exhausted on DNS failures, a *DNSError
// is returned; ctx cancellation during a backoff returns ctx.Err().
func (p RetryPolicy) Do(ctx context.Context, client *http.Client, newRequest func() (*http.Request, error)) (*http.Response, error) {
	attempts := p.MaxAttempts
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	host := ""
	for attempt := 1; attempt <= attempts; attempt++ {
		req, err := newRequest()
		if err != nil {
			return nil, err
		}
		if req.URL != nil {
			host = req.URL.Hostname()
		}
		resp, err := client.Do(req)
		if err == nil {
			return resp, nil
		}
		if !IsDNSError(err) {
			// Ambiguous or permanent failure: never replay it, whatever
			// the method — the request may have reached the server.
			return nil, err
		}
		lastErr = err
		if attempt >= attempts {
			break
		}
		if p.OnRetry != nil {
			p.OnRetry(attempt, err)
		}
		if err := p.sleep(ctx, p.backoff(attempt)); err != nil {
			return nil, err
		}
	}
	return nil, &DNSError{Host: host, Attempts: attempts, Err: lastErr}
}

func (p RetryPolicy) backoff(attempt int) time.Duration {
	if p.Backoff != nil {
		return p.Backoff(attempt)
	}
	return time.Duration(attempt) * 400 * time.Millisecond
}

func (p RetryPolicy) sleep(ctx context.Context, d time.Duration) error {
	if p.Sleep != nil {
		return p.Sleep(ctx, d)
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

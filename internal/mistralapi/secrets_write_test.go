package mistralapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

type secretRoundTripFunc func(*http.Request) (*http.Response, error)

func (f secretRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPutWorkspaceSecretClassifiesWriteOutcome(t *testing.T) {
	for _, tc := range []struct {
		status  int
		unknown bool
	}{
		{http.StatusBadRequest, false},
		{http.StatusForbidden, false},
		{http.StatusConflict, false},
		{http.StatusRequestTimeout, true},
		{http.StatusTooManyRequests, true},
		{http.StatusInternalServerError, true},
		{http.StatusBadGateway, true},
	} {
		f := newFakeSecretServer(t, tc.status, `{"error":"withheld"}`)
		c := NewClient("test-key")
		c.BaseURL = f.srv.URL
		c.HTTP = f.srv.Client()
		err := c.PutWorkspaceSecret(context.Background(), "ws-1", "mistral-review-x", "value")
		if err == nil {
			t.Fatalf("status %d: expected an error", tc.status)
		}
		var writeErr *WorkspaceSecretWriteError
		if !errors.As(err, &writeErr) {
			t.Fatalf("status %d: error has type %T, want *WorkspaceSecretWriteError", tc.status, err)
		}
		if writeErr.StatusCode != tc.status {
			t.Errorf("status code = %d, want %d", writeErr.StatusCode, tc.status)
		}
		if got := WorkspaceSecretWriteOutcomeUnknown(err); got != tc.unknown {
			t.Errorf("status %d: outcome unknown = %v, want %v", tc.status, got, tc.unknown)
		}
	}
}

func TestPutWorkspaceSecretTransportFailureIsUncertainAndRedacted(t *testing.T) {
	secret := "never-expose-this-value"
	c := NewClient("test-key")
	c.BaseURL = "https://example.invalid"
	c.HTTP = &http.Client{Transport: secretRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})}
	err := c.PutWorkspaceSecret(context.Background(), "ws-1", "mistral-review-x", secret)
	if err == nil {
		t.Fatal("expected a transport error")
	}
	if !WorkspaceSecretWriteOutcomeUnknown(err) {
		t.Fatal("a timeout must be classified as an uncertain write")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked the value: %v", err)
	}
	if !WorkspaceSecretWriteOutcomeUnknown(errors.New("unclassified")) {
		t.Fatal("unknown error types must fail closed as uncertain")
	}
}

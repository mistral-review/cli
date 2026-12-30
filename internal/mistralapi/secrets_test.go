package mistralapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeSecretServer records PUT /v1/secrets/... requests and answers with a
// programmable status/body.
type fakeSecretServer struct {
	srv *httptest.Server

	hitsN      int
	lastMethod string
	lastPath   string
	lastAuth   string
	lastBody   map[string]any

	status int
	body   string
}

func newFakeSecretServer(t *testing.T, status int, body string) *fakeSecretServer {
	t.Helper()
	f := &fakeSecretServer{status: status, body: body}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hitsN++
		f.lastMethod, f.lastPath, f.lastAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		f.lastBody = map[string]any{}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&f.lastBody)
		}
		w.WriteHeader(f.status)
		fmt.Fprint(w, f.body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSecretServer) hits() int { return f.hitsN }

func TestPutWorkspaceSecretPayload(t *testing.T) {
	f := newFakeSecretServer(t, http.StatusOK, `{}`)
	c := NewClient("test-key")
	c.BaseURL = f.srv.URL
	c.HTTP = f.srv.Client()

	// A multiline PEM must survive JSON encoding byte-faithfully.
	pem := "-----BEGIN RSA PRIVATE KEY-----\nline1\nline2\n-----END RSA PRIVATE KEY-----\n"
	if err := c.PutWorkspaceSecret(context.Background(), "ws-1", "mistral-review-github-app-private-key", pem); err != nil {
		t.Fatalf("put: %v", err)
	}
	if f.hits() != 1 {
		t.Fatalf("expected exactly one request, got %d", f.hits())
	}
	if f.lastMethod != http.MethodPut {
		t.Errorf("method = %s, want PUT", f.lastMethod)
	}
	wantPath := "/v1/secrets/workspaces/ws-1/mistral-review-github-app-private-key"
	if f.lastPath != wantPath {
		t.Errorf("path = %q, want %q", f.lastPath, wantPath)
	}
	if f.lastAuth != "Bearer test-key" {
		t.Errorf("auth = %q", f.lastAuth)
	}
	got, ok := f.lastBody["value"].(string)
	if !ok || got != pem {
		t.Errorf("multiline value did not round-trip: %q", f.lastBody["value"])
	}
	if len(f.lastBody) != 1 {
		t.Errorf("body must be exactly {\"value\": ...}, got %v", f.lastBody)
	}
}

// TestPutWorkspaceSecretValidationFailsClosed proves invalid inputs are
// refused BEFORE any HTTP request is made.
func TestPutWorkspaceSecretValidationFailsClosed(t *testing.T) {
	longName := "mistral-review-" + strings.Repeat("a", 300)
	bigValue := strings.Repeat("x", MaxWorkspaceSecretValueBytes+1)
	cases := map[string]struct {
		ws, name, value string
	}{
		"empty workspace":   {ws: "", name: "mistral-review-x", value: "v"},
		"blank workspace":   {ws: "   ", name: "mistral-review-x", value: "v"},
		"workspace with /":  {ws: "ws/1", name: "mistral-review-x", value: "v"},
		"workspace with ?":  {ws: "ws?1", name: "mistral-review-x", value: "v"},
		"workspace with ":   {ws: "ws 1", name: "mistral-review-x", value: "v"},
		"empty name":        {ws: "ws-1", name: "", value: "v"},
		"uppercase name":    {ws: "ws-1", name: "Mistral-Review-X", value: "v"},
		"name with dot":     {ws: "ws-1", name: "mistral-review.x", value: "v"},
		"name with slash":   {ws: "ws-1", name: "mistral-review/x", value: "v"},
		"name too long":     {ws: "ws-1", name: longName, value: "v"},
		"empty value":       {ws: "ws-1", name: "mistral-review-x", value: ""},
		"value over 64 KiB": {ws: "ws-1", name: "mistral-review-x", value: bigValue},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeSecretServer(t, http.StatusOK, `{}`)
			c := NewClient("k")
			c.BaseURL = f.srv.URL
			c.HTTP = f.srv.Client()
			if err := c.PutWorkspaceSecret(context.Background(), tc.ws, tc.name, tc.value); err == nil {
				t.Fatal("expected a validation error")
			}
			if f.hits() != 0 {
				t.Errorf("no HTTP request may be sent on invalid input, got %d", f.hits())
			}
		})
	}
}

// TestPutWorkspaceSecretErrorRedaction proves a failure status reaches the
// caller while the response body — which may echo the secret value — never
// does, and the value never appears in the error either.
func TestPutWorkspaceSecretErrorRedaction(t *testing.T) {
	secret := "topsecret-pem-material"
	f := newFakeSecretServer(t, http.StatusForbidden, `{"error": "cannot write `+secret+`"}`)
	c := NewClient("k")
	c.BaseURL = f.srv.URL
	c.HTTP = f.srv.Client()

	err := c.PutWorkspaceSecret(context.Background(), "ws-1", "mistral-review-x", secret)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("error should carry the status code: %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error leaks the secret value: %v", err)
	}
	if strings.Contains(err.Error(), "cannot write") {
		t.Errorf("error leaks the response body: %v", err)
	}
}

func TestPutWorkspaceSecretMissingAPIKey(t *testing.T) {
	f := newFakeSecretServer(t, http.StatusOK, `{}`)
	c := NewClient("")
	c.BaseURL = f.srv.URL
	c.HTTP = f.srv.Client()
	err := c.PutWorkspaceSecret(context.Background(), "ws-1", "mistral-review-x", "v")
	if err == nil || !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
		t.Fatalf("expected a missing-key error, got %v", err)
	}
	if f.hits() != 0 {
		t.Errorf("no HTTP request may be sent without an API key, got %d", f.hits())
	}
}

func TestValidateWorkspaceSecretName(t *testing.T) {
	valid := []string{"mistral-review-github-app-id", "a", "x-y_z", "mistral-review-allowed-repositories"}
	for _, n := range valid {
		if err := ValidateWorkspaceSecretName(n); err != nil {
			t.Errorf("valid name %q refused: %v", n, err)
		}
	}
	invalid := []string{"", "Upper", "with space", "with.dot", "with/slash", strings.Repeat("a", 257)}
	for _, n := range invalid {
		if err := ValidateWorkspaceSecretName(n); err == nil {
			t.Errorf("invalid name %q accepted", n)
		}
	}
}

func TestValidateWorkspaceID(t *testing.T) {
	valid := []string{"ws-1", "550e8400-e29b-41d4-a716-446655440000", "WS_1.2"}
	for _, id := range valid {
		if err := ValidateWorkspaceID(id); err != nil {
			t.Errorf("valid workspace ID %q refused: %v", id, err)
		}
	}
	invalid := []string{"", "  ", "a/b", "a?b", "a#b", "a%b", "a\\b", "a b", "a\tb", strings.Repeat("a", 129)}
	for _, id := range invalid {
		if err := ValidateWorkspaceID(id); err == nil {
			t.Errorf("invalid workspace ID %q accepted", id)
		}
	}
}

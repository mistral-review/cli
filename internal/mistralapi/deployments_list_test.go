package mistralapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// newListServer returns a test client whose server serves the given handler
// for GET /v1/workflows/deployments.
func newListServer(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/workflows/deployments", handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := NewClient("test-key")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	return c, srv
}

func TestListDeploymentsParsesDocumentedShape(t *testing.T) {
	c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing bearer auth: %q", r.Header.Get("Authorization"))
		}
		if r.URL.Query().Get("limit") != "1" {
			t.Errorf("limit query = %q", r.URL.Query().Get("limit"))
		}
		fmt.Fprint(w, `{
			"deployments": [
				{"id": "dep-1", "name": "mistral-review-worker", "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-02T00:00:00Z", "is_active": true, "unknown_field": "ignored"},
				{"id": "dep-2", "name": "other"}
			],
			"next_cursor": null,
			"workspace_id": "ws-123"
		}`)
	})
	list, err := c.ListDeployments(context.Background(), url.Values{"limit": {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	if list.WorkspaceID != "ws-123" {
		t.Errorf("workspace_id = %q", list.WorkspaceID)
	}
	if len(list.Deployments) != 2 {
		t.Fatalf("deployments = %d", len(list.Deployments))
	}
	d := list.Deployments[0]
	if d.ID != "dep-1" || d.Name != "mistral-review-worker" || !d.IsActive || d.CreatedAt == "" || d.UpdatedAt == "" {
		t.Errorf("bad summary: %+v", d)
	}
	if list.Deployments[1].IsActive {
		t.Errorf("absent is_active must parse as false: %+v", list.Deployments[1])
	}
}

func TestKeyWorkspaceID(t *testing.T) {
	c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"deployments": [], "next_cursor": null, "workspace_id": "ws-abc"}`)
	})
	id, err := c.KeyWorkspaceID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if id != "ws-abc" {
		t.Errorf("KeyWorkspaceID = %q", id)
	}
}

func TestKeyWorkspaceIDAbsentIsUnverifiedNotGuessed(t *testing.T) {
	c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"deployments": [], "next_cursor": null}`)
	})
	id, err := c.KeyWorkspaceID(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if id != "" {
		t.Errorf("absent workspace_id must return empty (unverified), got %q", id)
	}
}

func TestListDeploymentsStatusErrorDistinguishesAuth(t *testing.T) {
	for _, status := range []int{401, 403, 404, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				// A body that echoes a secret must never surface in the error.
				fmt.Fprint(w, `{"error": "leak test-key here"}`)
			})
			_, err := c.ListDeployments(context.Background(), nil)
			var se *StatusError
			if !errors.As(err, &se) {
				t.Fatalf("expected *StatusError, got %T: %v", err, err)
			}
			if se.Status != status {
				t.Errorf("status = %d", se.Status)
			}
			if strings.Contains(err.Error(), "test-key") || strings.Contains(err.Error(), "leak") {
				t.Errorf("error leaks the response body: %v", err)
			}
		})
	}
}

func TestListDeploymentsMalformedJSON(t *testing.T) {
	c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `not json`)
	})
	if _, err := c.ListDeployments(context.Background(), nil); err == nil {
		t.Fatal("expected a parse error")
	}
}

func TestListDeploymentsNoAPIKey(t *testing.T) {
	c := NewClient("")
	if _, err := c.ListDeployments(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
		t.Fatalf("expected missing-key error, got %v", err)
	}
}

func TestListAllDeploymentsFollowsCursor(t *testing.T) {
	calls := 0
	c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if got := r.URL.Query().Get("active_only"); got != "false" {
			t.Errorf("active_only = %q, want false so inactive targets remain visible", got)
		}
		switch r.URL.Query().Get("cursor") {
		case "":
			fmt.Fprint(w, `{"deployments": [{"id": "d1", "name": "a"}], "next_cursor": "c2", "workspace_id": "ws-1"}`)
		case "c2":
			fmt.Fprint(w, `{"deployments": [{"id": "d2", "name": "b"}], "next_cursor": null, "workspace_id": "ws-1"}`)
		default:
			t.Errorf("unexpected cursor %q", r.URL.Query().Get("cursor"))
		}
	})
	list, err := c.ListAllDeployments(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2", calls)
	}
	if len(list.Deployments) != 2 || list.Deployments[0].ID != "d1" || list.Deployments[1].ID != "d2" {
		t.Errorf("bad combined list: %+v", list.Deployments)
	}
	if list.WorkspaceID != "ws-1" {
		t.Errorf("workspace_id = %q", list.WorkspaceID)
	}
}

func TestListAllDeploymentsRejectsRunawayCursor(t *testing.T) {
	c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"deployments": [], "next_cursor": "forever", "workspace_id": "ws-1"}`)
	})
	list, err := c.ListAllDeployments(context.Background(), 3)
	if err == nil || !strings.Contains(err.Error(), "incomplete deployment list") {
		t.Fatalf("expected an incomplete-list refusal, got list=%+v err=%v", list, err)
	}
}

func TestListAllDeploymentsRejectsWorkspaceChangeAcrossPages(t *testing.T) {
	c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			fmt.Fprint(w, `{"deployments": [], "next_cursor": "c2", "workspace_id": "ws-1"}`)
			return
		}
		fmt.Fprint(w, `{"deployments": [], "next_cursor": null, "workspace_id": "ws-2"}`)
	})
	if _, err := c.ListAllDeployments(context.Background(), 3); err == nil || !strings.Contains(err.Error(), "workspace_id changed") {
		t.Fatalf("expected a cross-page workspace refusal, got %v", err)
	}
}

func TestListDeploymentsParsesDocumentedManagedActivity(t *testing.T) {
	c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"deployments":[{"id":"dep-1","name":"worker","is_active":false,"worker_count":0,"active_worker_count":0,"last_heartbeat":"2026-01-01T00:00:00Z","managed":{"service_id":"svc-1","name":"worker","spec":{"type":"workflows_worker"},"status":{"phase":"provisioning","ready_replicas":0},"stopped":false}}],"next_cursor":null,"workspace_id":"ws-1"}`)
	})
	list, err := c.ListDeployments(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	d := list.Deployments[0]
	if d.ID != "dep-1" || !d.IsActivePresent || d.IsActive || !d.WorkerCountPresent || d.WorkerCount != 0 || !d.ActiveWorkerCountPresent || d.ActiveWorkerCount != 0 {
		t.Fatalf("documented activity fields were not preserved: %+v", d)
	}
	if !d.ManagedPresent || d.ManagedNull || !d.ManagedObject || d.ManagedMalformed {
		t.Fatalf("managed object was not parsed: %+v", d)
	}
	if !d.StatusPresent || !d.StatusObject || d.StatusMalformed || d.StatusPhase != "provisioning" {
		t.Fatalf("managed.status was not parsed: %+v", d)
	}
	// managed.stopped is a SIBLING of managed.status, not a field inside it.
	if !d.StoppedPresent || d.Stopped {
		t.Fatalf("managed.stopped was not parsed: %+v", d)
	}
}

// TestListDeploymentsIgnoresNonDocumentedShapes proves that legacy or
// speculative wire shapes are not mistaken for the documented contract: a
// top-level status (with stopped nested inside it), an item-level
// workspace_id and alias keys carry no identity or activity evidence, while
// the documented keys and the envelope workspace_id still parse.
func TestListDeploymentsIgnoresNonDocumentedShapes(t *testing.T) {
	c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"deployments":[{"id":"dep-1","name":"worker","workspace_id":"ws-other","is_active":true,"active":false,"status":{"phase":"active","stopped":true},"managed":null}],"next_cursor":null,"workspace_id":"ws-1"}`)
	})
	list, err := c.ListDeployments(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	d := list.Deployments[0]
	if d.StatusPresent || d.StatusPhase != "" || d.StoppedPresent || d.Stopped {
		t.Errorf("top-level status must not be parsed as managed state: %+v", d)
	}
	if !d.ManagedPresent || !d.ManagedNull || d.ManagedObject {
		t.Errorf("an explicit null managed must be distinguished from an absent key: %+v", d)
	}
	if !d.IsActivePresent || !d.IsActive {
		t.Errorf("the documented is_active key must still parse (alias 'active' ignored): %+v", d)
	}
	if list.WorkspaceID != "ws-1" {
		t.Errorf("the envelope workspace_id is authoritative, got %q", list.WorkspaceID)
	}
}

// TestListDeploymentsManagedMalformedFailsClosed covers present-but-invalid
// managed values: none of them may masquerade as a readable managed state.
func TestListDeploymentsManagedMalformedFailsClosed(t *testing.T) {
	for name, managed := range map[string]string{
		"string":        `"managed":"active"`,
		"number":        `"managed":42`,
		"stopped text":  `"managed":{"stopped":"no"}`,
		"status absent": `"managed":{"spec":{"type":"workflows_worker"}}`,
		"status null":   `"managed":{"status":null}`,
		"status text":   `"managed":{"status":"active"}`,
		"phase number":  `"managed":{"status":{"phase":7}}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"deployments":[{"id":"dep-1","name":"worker","is_active":true,%s}],"next_cursor":null,"workspace_id":"ws-1"}`, managed)
			})
			list, err := c.ListDeployments(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			d := list.Deployments[0]
			if d.ManagedObject && !d.ManagedMalformed && !d.StatusMalformed {
				t.Errorf("malformed managed shape %s was accepted as clean: %+v", managed, d)
			}
			if d.StoppedPresent {
				t.Errorf("malformed managed shape %s produced a stopped verdict: %+v", managed, d)
			}
		})
	}
}

// TestListDeploymentsManagedStatusRequired pins the published
// ManagedDeploymentResponse contract: status is a REQUIRED
// DeploymentObservedState object. An empty object and a null phase are valid
// (phase is optional and nullable); an absent, null or non-object status — or
// a non-string phase — violates the schema and is recorded as malformed so
// the automatic mutation path fails closed before any PUT or PATCH (see
// internal/provision/secret_identity.go).
func TestListDeploymentsManagedStatusRequired(t *testing.T) {
	cases := []struct {
		name          string
		statusJSON    string // raw value for the "status" key; "" omits the key
		wantPresent   bool
		wantObject    bool
		wantMalformed bool
		wantPhase     string
	}{
		{"phase string", `{"phase":"active"}`, true, true, false, "active"},
		{"empty object", `{}`, true, true, false, ""},
		{"null phase", `{"phase":null}`, true, true, false, ""},
		{"absent key", "", false, false, true, ""},
		{"null value", `null`, true, false, true, ""},
		{"string value", `"active"`, true, false, true, ""},
		{"numeric phase", `{"phase":7}`, true, true, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			managed := `"managed":{"spec":{"type":"workflows_worker"}}`
			if tc.statusJSON != "" {
				managed = `"managed":{"spec":{"type":"workflows_worker"},"status":` + tc.statusJSON + `}`
			}
			c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"deployments":[{"id":"dep-1","name":"worker","is_active":true,%s}],"next_cursor":null,"workspace_id":"ws-1"}`, managed)
			})
			list, err := c.ListDeployments(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			d := list.Deployments[0]
			if d.StatusPresent != tc.wantPresent || d.StatusObject != tc.wantObject || d.StatusMalformed != tc.wantMalformed || d.StatusPhase != tc.wantPhase {
				t.Errorf("status flags = present:%v object:%v malformed:%v phase:%q, want present:%v object:%v malformed:%v phase:%q",
					d.StatusPresent, d.StatusObject, d.StatusMalformed, d.StatusPhase,
					tc.wantPresent, tc.wantObject, tc.wantMalformed, tc.wantPhase)
			}
		})
	}
}

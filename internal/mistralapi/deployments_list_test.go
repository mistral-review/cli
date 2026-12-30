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

func TestListDeploymentsParsesDocumentedWorkerActivity(t *testing.T) {
	c, _ := newListServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"deployments":[{"id":"dep-1","name":"worker","workspace_id":"ws-1","is_active":false,"worker_count":0,"active_worker_count":0,"last_heartbeat":"2026-01-01T00:00:00Z","status":{"phase":"provisioning","stopped":false}}],"next_cursor":null,"workspace_id":"ws-1"}`)
	})
	list, err := c.ListDeployments(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	d := list.Deployments[0]
	if d.ID != "dep-1" || d.WorkspaceID != "ws-1" || !d.IsActivePresent || d.IsActive || !d.WorkerCountPresent || d.WorkerCount != 0 || !d.ActiveWorkerCountPresent || d.ActiveWorkerCount != 0 || !d.StatusObject || !d.StatusStoppedPresent || d.StatusStopped || d.StatusPhase != "provisioning" {
		t.Fatalf("documented activity fields were not preserved: %+v", d)
	}
}

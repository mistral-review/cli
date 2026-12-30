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

// recordRequest captures one request for assertions.
type recordRequest struct {
	Method string
	Path   string
	Auth   string
	Body   map[string]any
}

func TestCreateWebhookPayload(t *testing.T) {
	var rec recordRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.Method, rec.Path, rec.Auth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&rec.Body)
		fmt.Fprint(w, `{"id": "wh-1", "url": "https://hooks.mistral.example/wh-1"}`)
	}))
	defer srv.Close()
	c := NewClient("test-key")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	wh, err := c.CreateWebhook(context.Background(), "mistral-review", "topsecret")
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	if rec.Method != http.MethodPost || rec.Path != "/v1/webhooks" {
		t.Errorf("unexpected request: %s %s", rec.Method, rec.Path)
	}
	if rec.Auth != "Bearer test-key" {
		t.Errorf("auth = %q", rec.Auth)
	}
	if rec.Body["provider"] != "github" || rec.Body["name"] != "mistral-review" || rec.Body["secret"] != "topsecret" || rec.Body["owner_type"] != "workspace" {
		t.Errorf("bad payload: %v", rec.Body)
	}
	if wh.ID != "wh-1" || wh.URL != "https://hooks.mistral.example/wh-1" {
		t.Errorf("bad webhook: %+v", wh)
	}
}

func TestCreateWebhookAlternativeFieldNames(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"webhook_id": "wh-2", "webhook_url": "https://hooks.example/wh-2"}`)
	}))
	defer srv.Close()
	c := NewClient("k")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	wh, err := c.CreateWebhook(context.Background(), "n", "s")
	if err != nil {
		t.Fatal(err)
	}
	if wh.ID != "wh-2" || wh.URL != "https://hooks.example/wh-2" {
		t.Errorf("defensive parsing failed: %+v", wh)
	}
}

func TestCreateTriggerPayload(t *testing.T) {
	var rec recordRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.Method, rec.Path = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&rec.Body)
		fmt.Fprint(w, `{"id": "tr-1"}`)
	}))
	defer srv.Close()
	c := NewClient("test-key")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	tr, err := c.CreateTrigger(context.Background(), "Mistral Review", "wh-1", "mistral-review")
	if err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if rec.Method != http.MethodPost || rec.Path != "/v1/triggers" {
		t.Errorf("unexpected request: %s %s", rec.Method, rec.Path)
	}
	if rec.Body["title"] != "Mistral Review" || rec.Body["event_source_id"] != "wh-1" || rec.Body["handler"] != "workflows" || rec.Body["owner_type"] != "workspace" {
		t.Errorf("bad payload: %v", rec.Body)
	}
	action, ok := rec.Body["action"].(map[string]any)
	if !ok || action["primitive_id"] != "mistral-review" || action["type"] != "start_workflow" {
		t.Errorf("bad action: %v", rec.Body["action"])
	}
	if filters, present := rec.Body["filters"]; !present || filters != nil {
		t.Errorf("filters must be present and null: %v", rec.Body)
	}
	if tr.ID != "tr-1" {
		t.Errorf("bad trigger: %+v", tr)
	}
}

func TestPatchDeploymentSecretsPayload(t *testing.T) {
	var rec recordRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.Method, rec.Path = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&rec.Body)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	c := NewClient("test-key")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	bindings := []json.RawMessage{
		NewBinding("GITHUB_APP_ID", "secret:workspace:mistral-review-github-app-id"),
		NewBinding("GITHUB_APP_PRIVATE_KEY", "secret:workspace:mistral-review-github-app-private-key"),
	}
	if err := c.PatchDeploymentSecrets(context.Background(), "mistral-review-worker", bindings); err != nil {
		t.Fatalf("patch: %v", err)
	}
	if rec.Method != http.MethodPatch || rec.Path != "/v1/workflows/deployments/mistral-review-worker" {
		t.Errorf("unexpected request: %s %s", rec.Method, rec.Path)
	}
	spec, ok := rec.Body["spec"].(map[string]any)
	if !ok {
		t.Fatalf("missing spec: %v", rec.Body)
	}
	secrets, ok := spec["secrets"].([]any)
	if !ok || len(secrets) != 2 {
		t.Fatalf("bad secrets: %v", spec)
	}
	first := secrets[0].(map[string]any)
	if first["env_var_name"] != "GITHUB_APP_ID" || first["reference"] != "secret:workspace:mistral-review-github-app-id" {
		t.Errorf("bad binding: %v", first)
	}
}

func TestGetDeployment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s", r.Method)
		}
		// Documented DeploymentDetailResponse shape: bindings live at
		// managed.spec.secrets.
		fmt.Fprint(w, `{"id": "dep-1", "name": "mistral-review-worker", "is_active": true, "managed": {"service_id": "svc-1", "name": "mistral-review-worker", "spec": {"type": "workflows_worker", "secrets": [{"env_var_name": "EXISTING", "reference": "secret:workspace:existing", "unknown_field": "preserved"}]}, "status": {"phase": "active"}, "stopped": false}, "workers": []}`)
	}))
	defer srv.Close()
	c := NewClient("k")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	dep, err := c.GetDeployment(context.Background(), "mistral-review-worker")
	if err != nil {
		t.Fatal(err)
	}
	if !dep.SecretsPresent {
		t.Fatal("secrets list should be present")
	}
	if len(dep.Secrets) != 1 || BindingEnvVar(dep.Secrets[0]) != "EXISTING" {
		t.Errorf("bad deployment: %+v", dep)
	}
	// Unknown fields survive on the raw binding object.
	if !strings.Contains(string(dep.Secrets[0]), "unknown_field") {
		t.Errorf("unknown field lost: %s", dep.Secrets[0])
	}
}

func TestGetDeploymentParsesDocumentedIdentityAndActivity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"dep-1","name":"mistral-review-worker","is_active":false,"worker_count":0,"active_worker_count":0,"created_at":"2026-01-01T00:00:00Z","last_heartbeat":"2026-01-01T00:00:00Z","managed":{"service_id":"svc-1","name":"mistral-review-worker","spec":{"type":"workflows_worker","secrets":[]},"status":{"phase":"provisioning"},"stopped":false},"workers":[]}`)
	}))
	defer srv.Close()
	c := NewClient("k")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	dep, err := c.GetDeployment(context.Background(), "mistral-review-worker")
	if err != nil {
		t.Fatal(err)
	}
	if dep.ID != "dep-1" || !dep.IsActivePresent || dep.IsActive || !dep.WorkerCountPresent || dep.WorkerCount != 0 || !dep.ActiveWorkerCountPresent || dep.ActiveWorkerCount != 0 {
		t.Fatalf("detail identity/activity was not parsed: %+v", dep.DeploymentSummary)
	}
	if !dep.ManagedPresent || dep.ManagedNull || !dep.ManagedObject || dep.ManagedMalformed {
		t.Fatalf("managed object was not parsed: %+v", dep.DeploymentSummary)
	}
	if !dep.StatusPresent || !dep.StatusObject || dep.StatusPhase != "provisioning" {
		t.Fatalf("managed.status was not parsed: %+v", dep.DeploymentSummary)
	}
	if !dep.StoppedPresent || dep.Stopped {
		t.Fatalf("managed.stopped was not parsed: %+v", dep.DeploymentSummary)
	}
	if !dep.SecretsPresent || len(dep.Secrets) != 0 {
		t.Fatalf("empty managed.spec.secrets list should be present and empty: %+v", dep)
	}
}

// TestGetDeploymentUnknownShapes proves the callers can detect an unusable
// response: absent/null/malformed managed, spec or secrets, malformed
// entries, and legacy top-level spec/status shapes — all must report
// SecretsPresent=false so no replacing PATCH is ever sent on them.
func TestGetDeploymentUnknownShapes(t *testing.T) {
	for name, body := range map[string]string{
		"no managed":             `{"name": "d"}`,
		"null managed":           `{"name": "d", "managed": null}`,
		"managed not object":     `{"name": "d", "managed": "active"}`,
		"no spec":                `{"name": "d", "managed": {"service_id": "svc-1"}}`,
		"null spec":              `{"name": "d", "managed": {"spec": null}}`,
		"no secrets key":         `{"name": "d", "managed": {"spec": {}}}`,
		"null secrets":           `{"name": "d", "managed": {"spec": {"secrets": null}}}`,
		"secrets not array":      `{"name": "d", "managed": {"spec": {"secrets": {"a": 1}}}}`,
		"entry no env var":       `{"name": "d", "managed": {"spec": {"secrets": [{"reference": "secret:workspace:x"}]}}}`,
		"entry no ref":           `{"name": "d", "managed": {"spec": {"secrets": [{"env_var_name": "X"}]}}}`,
		"entry not object":       `{"name": "d", "managed": {"spec": {"secrets": ["x"]}}}`,
		"legacy top-level spec":  `{"name": "d", "spec": {"secrets": [{"env_var_name": "X", "reference": "secret:workspace:x"}]}}`,
		"legacy top-level spec2": `{"name": "d", "managed": {"spec": {}}, "spec": {"secrets": [{"env_var_name": "X", "reference": "secret:workspace:x"}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, body)
			}))
			defer srv.Close()
			c := NewClient("k")
			c.BaseURL = srv.URL
			c.HTTP = srv.Client()
			dep, err := c.GetDeployment(context.Background(), "d")
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if dep.SecretsPresent {
				t.Errorf("shape %q must report SecretsPresent=false", name)
			}
		})
	}
	// An empty but well-formed managed.spec.secrets list IS a known answer.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"name": "d", "managed": {"spec": {"secrets": []}}}`)
	}))
	defer srv.Close()
	c := NewClient("k")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	dep, err := c.GetDeployment(context.Background(), "d")
	if err != nil {
		t.Fatal(err)
	}
	if !dep.SecretsPresent || len(dep.Secrets) != 0 {
		t.Errorf("empty list should be present and empty: %+v", dep)
	}
}

func TestTriggerEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/triggers/tr-1/events" {
			t.Errorf("path = %s", r.URL.Path)
		}
		// Documented TriggerEventList shape: {"data": [TriggerEvent...]}.
		fmt.Fprint(w, `{"data": [{"event_id": "ev-1", "trigger_id": "tr-1", "source_id": "wh-1", "status": "TRIGGERED", "received_at": "2025-01-01T00:00:00Z", "submitted_at": "2025-01-01T00:00:01Z", "triggered_at": "2025-01-01T00:00:02Z"}]}`)
	}))
	defer srv.Close()
	c := NewClient("k")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	events, err := c.TriggerEvents(context.Background(), "tr-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ID != "ev-1" || events[0].Status != "TRIGGERED" {
		t.Fatalf("bad events: %+v", events)
	}
	if events[0].CreatedAt != "2025-01-01T00:00:00Z" {
		t.Errorf("CreatedAt should carry the documented received_at, got %q", events[0].CreatedAt)
	}
}

// TestTriggerEventsTimestampFallback verifies the documented nullable
// timestamps: submitted_at and triggered_at are used when received_at is
// absent, in that order.
func TestTriggerEventsTimestampFallback(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"submitted_at":  {`{"data": [{"event_id": "ev-2", "status": "SUBMITTED", "submitted_at": "2025-01-02T00:00:00Z"}]}`, "2025-01-02T00:00:00Z"},
		"triggered_at":  {`{"data": [{"event_id": "ev-3", "status": "TRIGGERED", "triggered_at": "2025-01-03T00:00:00Z"}]}`, "2025-01-03T00:00:00Z"},
		"received wins": {`{"data": [{"event_id": "ev-4", "status": "TRIGGERED", "received_at": "2025-01-04T00:00:00Z", "submitted_at": "2025-01-04T00:00:01Z"}]}`, "2025-01-04T00:00:00Z"},
		"none":          {`{"data": [{"event_id": "ev-5", "status": "SKIPPED"}]}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			c := NewClient("k")
			c.BaseURL = srv.URL
			c.HTTP = srv.Client()
			events, err := c.TriggerEvents(context.Background(), "tr-1")
			if err != nil {
				t.Fatal(err)
			}
			if len(events) != 1 || events[0].CreatedAt != tc.want {
				t.Errorf("CreatedAt = %q, want %q (events: %+v)", events[0].CreatedAt, tc.want, events)
			}
		})
	}
}

func TestTriggerEventsWrappedShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"events": [{"id": "ev-9", "status": "running"}]}`)
	}))
	defer srv.Close()
	c := NewClient("k")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	events, err := c.TriggerEvents(context.Background(), "tr-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ID != "ev-9" {
		t.Errorf("bad events: %+v", events)
	}
}

func TestMissingAPIKey(t *testing.T) {
	c := NewClient("")
	c.BaseURL = "http://127.0.0.1:1"
	if err := c.PatchDeploymentSecrets(context.Background(), "x", nil); err == nil || !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
		t.Fatalf("expected missing key error, got %v", err)
	}
}

func TestErrorIncludesStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom-topsecret", http.StatusForbidden)
	}))
	defer srv.Close()
	c := NewClient("k")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()
	_, err := c.CreateWebhook(context.Background(), "n", "s")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected status in error, got %v", err)
	}
	// The response body must never reach the error: it may contain secrets.
	if strings.Contains(err.Error(), "boom") || strings.Contains(err.Error(), "topsecret") {
		t.Errorf("error leaks the response body: %v", err)
	}
}

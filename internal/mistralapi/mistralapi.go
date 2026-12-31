// Package mistralapi implements only the Mistral API calls documented in the
// worker repository README, docs/provisioning.md and the public OpenAPI
// specification (https://docs.mistral.ai/openapi.yaml):
//
//	POST  /v1/webhooks                                  create a GitHub webhook
//	POST  /v1/triggers                                  create a start_workflow trigger
//	GET   /v1/triggers/<id>/events                      delivery history
//	GET   /v1/workflows/deployments                     list deployments (workspace_id envelope)
//	GET   /v1/workflows/deployments/<name>              read managed.spec.secrets bindings
//	PATCH /v1/workflows/deployments/<name>              replace spec.secrets bindings
//	PUT   /v1/secrets/workspaces/<ws>/<name>            write a workspace secret value
//
// No delete endpoint is called anywhere: deletion is a documented manual step.
//
// Response-shape contract verified against the published OpenAPI schemas:
//   - DeploymentResponse / DeploymentDetailResponse carry the managed service
//     state under "managed" (ManagedDeploymentResponse): the secret bindings
//     read back on GET live at managed.spec.secrets, the observed state at
//     managed.status and the explicit stopped flag at managed.stopped (a
//     sibling of managed.status). There is no top-level spec or status, and
//     workspace_id appears only on the deployments-list envelope.
//   - The PATCH request body is UpdateDeploymentRequest, whose spec is a
//     WorkflowsWorkerSpecUpdate: the written bindings therefore go to the
//     top-level spec.secrets of the request body (complete-set semantics:
//     send the full list to rebind, an empty list to unbind all, omit the
//     field to leave the bindings unchanged).
//   - PUT /v1/secrets/workspaces/{workspace_id}/{name} with body
//     {"value": "<secret>"} is documented at
//     https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths
//     ("Store the registry credentials") even though the published OpenAPI
//     document omits it; the body shape was verified against that page.
package mistralapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mistral-review/cli/internal/netutil"
)

// DefaultBaseURL is the Mistral API base URL.
const DefaultBaseURL = "https://api.mistral.ai"

// Client calls the Mistral API. The API key is read from the environment by
// the caller and never logged or persisted by this package.
type Client struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
	// DNSRetry bounds retries of pre-send DNS failures (transient resolver
	// glitches such as "lookup api.mistral.ai: no such host"). A DNS failure
	// happens before any byte is sent, so retrying is safe for every method;
	// ambiguous transport errors are never replayed. The zero value disables
	// retries; NewClient enables the default policy.
	DNSRetry netutil.RetryPolicy
}

// NewClient returns a Client with production defaults.
func NewClient(apiKey string) *Client {
	return &Client{
		BaseURL:  DefaultBaseURL,
		APIKey:   apiKey,
		HTTP:     &http.Client{Timeout: 60 * time.Second},
		DNSRetry: netutil.DefaultDNSRetry(),
	}
}

// Webhook is a Mistral webhook.
type Webhook struct {
	ID   string
	URL  string
	Name string
}

// Trigger is a Mistral trigger.
type Trigger struct {
	ID    string
	Title string
}

// SecretBinding is one entry of spec.secrets on a deployment, as the
// installer writes it. Bindings READ from a deployment are kept as raw JSON
// (see Deployment.Secrets) so unknown fields survive a merge-and-replace
// PATCH.
type SecretBinding struct {
	EnvVarName string `json:"env_var_name"`
	Reference  string `json:"reference"`
}

// NewBinding serializes one binding the installer writes.
func NewBinding(envVarName, reference string) json.RawMessage {
	data, _ := json.Marshal(SecretBinding{EnvVarName: envVarName, Reference: reference})
	return data
}

// BindingEnvVar extracts the env_var_name key of a raw binding object.
// It returns "" when the object is malformed; callers must have validated
// the list beforehand (GetDeployment does).
func BindingEnvVar(raw json.RawMessage) string {
	var b SecretBinding
	if err := json.Unmarshal(raw, &b); err != nil {
		return ""
	}
	return b.EnvVarName
}

// Deployment is the subset of a workflow deployment detail response
// (DeploymentDetailResponse) the installer reads. DeploymentSummary carries
// the documented stable identity and worker activity fields so callers can
// cross-check the detail response against a fresh deployments-list response.
// Secrets carries the raw binding objects read from managed.spec.secrets so
// that fields this CLI does not know are preserved when the list is merged
// and sent back. SecretsPresent reports whether the response actually
// carried a well-formed managed.spec.secrets list: without it the current
// bindings are UNKNOWN and a replacing PATCH must not be sent.
type Deployment struct {
	DeploymentSummary
	Secrets        []json.RawMessage
	SecretsPresent bool
	// SecretsNull distinguishes an explicit managed.spec.secrets null from an
	// absent or malformed list. The distinction lets callers detect contradictory
	// list/detail responses without ever treating null as permission for a
	// blind replacing PATCH.
	SecretsNull      bool
	SecretsAbsent    bool
	SecretsMalformed bool
}

// TriggerEvent is one delivery in a trigger's event history
// (GET /v1/triggers/<id>/events, response TriggerEventList{"data": [...]}).
// The documented TriggerEvent fields are event_id, status (a TriggerStatusValue
// such as SUBMITTED or TRIGGERED), received_at, submitted_at and triggered_at.
// CreatedAt carries the event timestamp for display: the documented
// received_at, falling back to submitted_at then triggered_at. Parsing stays
// defensive on this read-only path, but the documented keys take precedence
// and unknown fields are ignored.
type TriggerEvent struct {
	ID        string
	Status    string
	CreatedAt string
	Raw       map[string]any
}

// CreateWebhook creates a GitHub webhook with the given signing secret. The
// secret is sent directly to the Mistral API over HTTPS and never displayed.
func (c *Client) CreateWebhook(ctx context.Context, name, secret string) (*Webhook, error) {
	payload := map[string]any{
		"provider":   "github",
		"name":       name,
		"secret":     secret,
		"owner_type": "workspace",
	}
	var raw map[string]any
	if err := c.do(ctx, http.MethodPost, "/v1/webhooks", payload, &raw); err != nil {
		return nil, err
	}
	id := firstString(raw, "id", "webhook_id", "webhookId")
	url := firstString(raw, "url", "webhook_url", "webhookUrl")
	if id == "" {
		return nil, fmt.Errorf("mistral: webhook creation response has no id (unverified response schema; check Studio > Webhooks)")
	}
	return &Webhook{ID: id, URL: url, Name: name}, nil
}

// CreateTrigger creates a start_workflow trigger targeting the workflow name
// (not the deployment name). The action body follows the documented
// CreateTriggerAction schema: primitive_id is the target primitive — the
// official example at
// https://docs.mistral.ai/studio/workflows/building-workflows/triggers-and-webhooks
// states "primitive_id is the workflow name, and type is start_workflow" —
// and type is the documented TriggerActionType start_workflow. Filtering
// stays in the worker activity, so filters is null.
func (c *Client) CreateTrigger(ctx context.Context, title, webhookID, workflowName string) (*Trigger, error) {
	payload := map[string]any{
		"title":           title,
		"event_source_id": webhookID,
		"handler":         "workflows",
		"action": map[string]any{
			"primitive_id": workflowName,
			"type":         "start_workflow",
		},
		"owner_type": "workspace",
		"filters":    nil,
	}
	var raw map[string]any
	if err := c.do(ctx, http.MethodPost, "/v1/triggers", payload, &raw); err != nil {
		return nil, err
	}
	id := firstString(raw, "id", "trigger_id", "triggerId")
	if id == "" {
		return nil, fmt.Errorf("mistral: trigger creation response has no id (unverified response schema; check Studio > Triggers)")
	}
	return &Trigger{ID: id, Title: title}, nil
}

// GetDeployment reads a deployment detail response
// (GET /v1/workflows/deployments/<name>, schema DeploymentDetailResponse)
// and its current secret bindings from managed.spec.secrets. Callers must
// treat failure — or a response without a well-formed managed.spec.secrets
// list — as "unknown" and must NOT send a replacing PATCH. A legacy
// top-level "spec" or "status" shape is deliberately NOT read: the
// documented bindings live under the "managed" object only.
func (c *Client) GetDeployment(ctx context.Context, name string) (*Deployment, error) {
	var raw map[string]json.RawMessage
	if err := c.do(ctx, http.MethodGet, "/v1/workflows/deployments/"+name, nil, &raw); err != nil {
		return nil, err
	}
	identityData, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("mistral: encode deployment identity for parsing: %w", err)
	}
	var identity map[string]any
	if err := json.Unmarshal(identityData, &identity); err != nil {
		return nil, fmt.Errorf("mistral: parse deployment identity: %w", err)
	}
	dep := &Deployment{DeploymentSummary: parseDeploymentSummary(identity)}
	// Bindings live at managed.spec.secrets
	// (ManagedDeploymentResponse.spec = DeploymentWorkerSpecResponse).
	// Keep explicit null distinct from absent and malformed shapes so the
	// provisioning layer can detect contradictions and retain the unknown-list
	// refusal instead of blindly replacing bindings.
	managedRaw, ok := raw["managed"]
	if !ok {
		dep.SecretsAbsent = true
		return dep, nil
	}
	if string(bytes.TrimSpace(managedRaw)) == "null" {
		dep.SecretsAbsent = true
		return dep, nil
	}
	var managed map[string]json.RawMessage
	if err := json.Unmarshal(managedRaw, &managed); err != nil || managed == nil {
		dep.SecretsMalformed = true
		return dep, nil
	}
	specRaw, ok := managed["spec"]
	if !ok {
		dep.SecretsAbsent = true
		return dep, nil
	}
	if string(bytes.TrimSpace(specRaw)) == "null" {
		dep.SecretsMalformed = true
		return dep, nil
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(specRaw, &spec); err != nil || spec == nil {
		dep.SecretsMalformed = true
		return dep, nil
	}
	secretsRaw, ok := spec["secrets"]
	if !ok {
		dep.SecretsAbsent = true
		return dep, nil
	}
	if string(bytes.TrimSpace(secretsRaw)) == "null" {
		dep.SecretsNull = true
		return dep, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(secretsRaw, &items); err != nil || items == nil {
		dep.SecretsMalformed = true
		return dep, nil
	}
	// Every entry must be an object with a string env_var_name and a string
	// reference (DeploymentSecretBinding requires both); anything else means
	// the list cannot be merged safely.
	for _, item := range items {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(item, &obj); err != nil || obj == nil {
			dep.SecretsMalformed = true
			return dep, nil
		}
		var envVar, ref string
		if err := json.Unmarshal(obj["env_var_name"], &envVar); err != nil || envVar == "" {
			dep.SecretsMalformed = true
			return dep, nil
		}
		if err := json.Unmarshal(obj["reference"], &ref); err != nil || ref == "" {
			dep.SecretsMalformed = true
			return dep, nil
		}
	}
	dep.Secrets = items
	dep.SecretsPresent = true
	return dep, nil
}

// PatchDeploymentSecrets replaces the complete spec.secrets list with the
// given raw binding objects. The request body follows the documented
// UpdateDeploymentRequest schema: {"spec": {"secrets": [...]}} — the
// WorkflowsWorkerSpecUpdate.secrets field carries the complete set (send the
// full list to rebind, an empty list to unbind all, omit it to leave the
// bindings unchanged). The list REPLACES all existing bindings, so callers
// must merge the existing bindings first — and must not call it at all when
// the existing list is unknown. Secret values are write-only and never
// appear here.
func (c *Client) PatchDeploymentSecrets(ctx context.Context, name string, bindings []json.RawMessage) error {
	payload := map[string]any{
		"spec": map[string]any{
			"secrets": bindings,
		},
	}
	return c.do(ctx, http.MethodPatch, "/v1/workflows/deployments/"+name, payload, nil)
}

// TriggerEvents returns the delivery history of a trigger (documented
// endpoint, response schema TriggerEventList with a required "data" array).
// Parsing is defensive on this read-only path; the documented keys
// (event_id, status, received_at, submitted_at, triggered_at) take precedence.
func (c *Client) TriggerEvents(ctx context.Context, triggerID string) ([]TriggerEvent, error) {
	var raw any
	if err := c.do(ctx, http.MethodGet, "/v1/triggers/"+triggerID+"/events", nil, &raw); err != nil {
		return nil, err
	}
	items, ok := raw.([]any)
	if !ok {
		if obj, isObj := raw.(map[string]any); isObj {
			for _, key := range []string{"data", "events", "items"} {
				if arr, isArr := obj[key].([]any); isArr {
					items = arr
					ok = true
					break
				}
			}
		}
	}
	if !ok {
		return nil, fmt.Errorf("mistral: unexpected trigger events response shape")
	}
	events := make([]TriggerEvent, 0, len(items))
	for _, item := range items {
		obj, isObj := item.(map[string]any)
		if !isObj {
			continue
		}
		events = append(events, TriggerEvent{
			ID:        firstString(obj, "event_id", "id", "delivery_id"),
			Status:    firstString(obj, "status", "state", "result"),
			CreatedAt: firstString(obj, "received_at", "submitted_at", "triggered_at"),
			Raw:       obj,
		})
	}
	return events, nil
}

// do performs one authenticated JSON call. Errors carry the status code but
// NEVER the response body: error bodies may echo secret values back.
// Pre-send DNS failures are retried under the client's DNSRetry policy; a
// fresh request is built per attempt so bodies are never replayed from a
// consumed reader.
func (c *Client) do(ctx context.Context, method, path string, payload, out any) error {
	if c.APIKey == "" {
		return fmt.Errorf("mistral: MISTRAL_API_KEY is not set")
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	var data []byte
	if payload != nil {
		var err error
		data, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	url := strings.TrimRight(base, "/") + path
	newRequest := func() (*http.Request, error) {
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, method, url, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, nil
	}
	resp, err := c.DNSRetry.Do(ctx, client, newRequest)
	if err != nil {
		return fmt.Errorf("mistral: %s %s: %w", method, path, err)
	}
	//nolint:errcheck // the read result is what matters; a body close error after the read is not actionable here
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		// The response body is deliberately excluded: it may contain
		// secret values echoed back by the server.
		return fmt.Errorf("mistral: %s %s failed: status %d (response body withheld: it may contain secrets)", method, path, resp.StatusCode)
	}
	if out == nil || len(respBody) == 0 {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("mistral: %s %s: parse response: %w", method, path, err)
	}
	return nil
}

func firstString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			switch t := v.(type) {
			case string:
				if t != "" {
					return t
				}
			case float64:
				return fmt.Sprintf("%v", t)
			}
		}
	}
	return ""
}

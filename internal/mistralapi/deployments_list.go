// Deployments listing and key-workspace resolution (issues #11/#13).
//
// Verified contract (https://docs.mistral.ai/openapi.yaml, schemas
// DeploymentListResponse / DeploymentResponse / DeploymentDetailResponse /
// ManagedDeploymentResponse, checked against the published documentation):
//
//	GET /v1/workflows/deployments?limit=1
//	    Auth: Authorization: Bearer <MISTRAL_API_KEY> only — the documented
//	    curl example carries no other header.
//	    Response: {"deployments": [...], "next_cursor": string|null,
//	               "workspace_id": string} — all three fields are REQUIRED.
//	    workspace_id exists ONLY on this list envelope: neither a list item
//	    (DeploymentResponse) nor a detail response (DeploymentDetailResponse)
//	    carries it. Each item carries a "managed" object (or null) holding
//	    the managed service state: managed.spec, managed.status and
//	    managed.stopped (a sibling of managed.status, not a field of it).
//	    ManagedDeploymentResponse.REQUIRES managed.status: it is a
//	    DeploymentObservedState object whose phase field is optional and
//	    nullable, so {} and {"phase": null} are valid while an absent,
//	    null or non-object status violates the published schema.
//
// Because a Mistral API key belongs to exactly one workspace (official
// https://docs.mistral.ai/studio/apps/deploy, "Deploy with an API key"),
// the workspace_id of this response is the authoritative stable identifier
// of the workspace the provisioning key acts in. It is the only identity
// source available to this installer with a bare API key: the beta identity
// endpoints (GET /v1/users/me, /v1/whoami, /v1/users/me/workspaces) require
// a DashboardUserContextAuth session header the installer does not hold and
// are therefore deliberately NOT implemented here.
//
// The helpers below mirror the security properties of the package's do(): the response
// body of an error is never included in the returned error (it may echo
// secret values), reads are bounded, and the API key is never logged.
package mistralapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// StatusError is an HTTP error status from the Mistral API. The response
// body is deliberately excluded: it may contain secret values echoed back
// by the server. Status lets callers distinguish authentication/permission
// failures (401/403) from an absent endpoint (404) or a server/network
// failure, which require different remediation.
type StatusError struct {
	Method string
	Path   string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("mistral: %s %s failed: status %d (response body withheld: it may contain secrets)", e.Method, e.Path, e.Status)
}

// DeploymentSummary is one entry of the deployments list (DeploymentResponse)
// or the identity/activity subset of a detail response
// (DeploymentDetailResponse). Field parsing is defensive: only documented
// keys are read and unknown fields are ignored. ID and Name are the identity
// pair used for reconciliation. The worker fields come from the documented
// schema: is_active is a liveness/heartbeat signal, not an enabled/disabled
// flag; worker_count and active_worker_count distinguish a new zero-worker
// deployment from a registered worker that is no longer live.
//
// The managed service state lives under the documented "managed" key
// (ManagedDeploymentResponse, null for self-hosted deployments or when
// managed services are unavailable): managed.status is the REQUIRED observed
// state object (DeploymentObservedState, phase optional and nullable) and
// managed.stopped is the explicit stopped flag — a SIBLING of managed.status,
// not a field inside it. There is no top-level spec or status on these responses, and no
// workspace_id on items or detail: the workspace scope comes only from the
// list envelope (DeploymentList.WorkspaceID).
type DeploymentSummary struct {
	ID            string
	Name          string
	CreatedAt     string
	UpdatedAt     string
	LastHeartbeat string

	IsActive        bool
	IsActivePresent bool

	ActiveWorkerCount        int
	ActiveWorkerCountPresent bool
	WorkerCount              int
	WorkerCountPresent       bool

	// ManagedPresent records whether the response carried the "managed"
	// key. ManagedNull distinguishes an explicit null (self-hosted
	// deployment or unavailable managed services) from an absent key.
	// ManagedObject records a well-formed managed object; ManagedMalformed
	// records a present value that is neither an object nor null. The
	// automatic secret-mutation path fails closed on any absent, null or
	// malformed managed state: spec.secrets bindings only exist there.
	ManagedPresent   bool
	ManagedNull      bool
	ManagedObject    bool
	ManagedMalformed bool

	// StatusPresent records whether managed.status was carried. StatusObject
	// distinguishes the documented DeploymentObservedState object shape;
	// StatusPhase is managed.status.phase. ManagedDeploymentResponse
	// REQUIRES status: an absent status on a managed object violates the
	// published schema and is recorded as StatusMalformed so every consumer
	// fails closed — the automatic mutation path refuses it explicitly
	// before any PUT or PATCH. A present value that is not an object (or a
	// non-string phase) is malformed too. An empty object {} and a null
	// phase are valid: phase is optional and nullable in
	// DeploymentObservedState.
	StatusPresent   bool
	StatusObject    bool
	StatusMalformed bool
	StatusPhase     string

	// Stopped and StoppedPresent reflect managed.stopped, the documented
	// explicit stopped flag (default false). An absent flag means "not
	// stopped"; a present non-boolean value marks the managed state
	// malformed.
	Stopped        bool
	StoppedPresent bool

	// ManagedSecrets carries the raw managed.spec.secrets list when this
	// list/detail item explicitly contains one. The state flags distinguish a
	// present list, explicit null, an omitted field, and malformed data so the
	// provisioning layer can reject list/detail contradictions before PATCH.
	ManagedSecrets          []json.RawMessage
	ManagedSecretsPresent   bool
	ManagedSecretsNull      bool
	ManagedSecretsAbsent    bool
	ManagedSecretsMalformed bool
}

// DeploymentList is one page of the deployments list response.
type DeploymentList struct {
	Deployments []DeploymentSummary
	// WorkspaceID is the stable identifier of the workspace the results are
	// scoped to (documented required field). With a bare API key this is the
	// workspace the key belongs to.
	WorkspaceID string
	NextCursor  string
}

// getJSON performs one authenticated GET and decodes the response into out.
// Unlike the package's do() it returns a *StatusError carrying the HTTP
// status so callers can distinguish auth/permission failures from other
// failures. Error response bodies are never exposed.
func (c *Client) getJSON(ctx context.Context, path string, query url.Values, out any) error {
	if c.APIKey == "" {
		return fmt.Errorf("mistral: MISTRAL_API_KEY is not set")
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	u := strings.TrimRight(base, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	newRequest := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
		req.Header.Set("Accept", "application/json")
		return req, nil
	}
	resp, err := c.DNSRetry.Do(ctx, client, newRequest)
	if err != nil {
		return fmt.Errorf("mistral: GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return &StatusError{Method: http.MethodGet, Path: path, Status: resp.StatusCode}
	}
	if out == nil || len(respBody) == 0 {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("mistral: GET %s: parse response: %w", path, err)
	}
	return nil
}

// ListDeployments returns one page of deployments visible to the API key,
// optionally filtered by the documented query parameters (workspace_id,
// search, limit, cursor, active_only, ...). The response's top-level
// workspace_id is returned alongside the page.
func (c *Client) ListDeployments(ctx context.Context, query url.Values) (*DeploymentList, error) {
	var raw struct {
		Deployments []map[string]any `json:"deployments"`
		WorkspaceID string           `json:"workspace_id"`
		NextCursor  any              `json:"next_cursor"`
	}
	if err := c.getJSON(ctx, "/v1/workflows/deployments", query, &raw); err != nil {
		return nil, err
	}
	list := &DeploymentList{WorkspaceID: raw.WorkspaceID}
	if raw.NextCursor != nil {
		s, ok := raw.NextCursor.(string)
		if !ok {
			return nil, fmt.Errorf("mistral: GET /v1/workflows/deployments: invalid next_cursor type")
		}
		list.NextCursor = s
	}
	for _, item := range raw.Deployments {
		list.Deployments = append(list.Deployments, parseDeploymentSummary(item))
	}
	return list, nil
}

// parseDeploymentSummary parses the documented identity and worker-activity
// fields without treating malformed values as proof of identity or liveness.
// Only the documented DeploymentResponse/DeploymentDetailResponse keys are
// read: identity fields must be strings (numeric IDs are never coerced into
// stable identifiers), and the managed state is read exclusively from the
// "managed" object. Legacy or speculative shapes — a top-level "status",
// a top-level "spec", an item-level "workspace_id", camelCase or alias keys,
// a string status — are NOT parsed: on the mutation path they must fail
// closed instead of being mistaken for the documented contract.
func parseDeploymentSummary(item map[string]any) DeploymentSummary {
	d := DeploymentSummary{
		ID:            firstStringOnly(item, "id"),
		Name:          firstStringOnly(item, "name"),
		CreatedAt:     firstStringOnly(item, "created_at"),
		UpdatedAt:     firstStringOnly(item, "updated_at"),
		LastHeartbeat: firstStringOnly(item, "last_heartbeat"),
	}
	d.IsActive, d.IsActivePresent = firstBoolPresent(item, "is_active")
	d.ActiveWorkerCount, d.ActiveWorkerCountPresent = firstNonNegativeInt(item, "active_worker_count")
	d.WorkerCount, d.WorkerCountPresent = firstNonNegativeInt(item, "worker_count")

	raw, ok := item["managed"]
	if !ok {
		return d
	}
	d.ManagedPresent = true
	if raw == nil {
		d.ManagedNull = true
		return d
	}
	managed, isObject := raw.(map[string]any)
	if !isObject {
		d.ManagedMalformed = true
		return d
	}
	d.ManagedObject = true
	d.ManagedSecrets, d.ManagedSecretsPresent, d.ManagedSecretsNull, d.ManagedSecretsAbsent, d.ManagedSecretsMalformed = parseManagedSecretBindings(managed)
	statusRaw, statusExists := managed["status"]
	if !statusExists {
		// ManagedDeploymentResponse requires status (a
		// DeploymentObservedState object): an absent status on a managed
		// object violates the published schema. Record it as malformed so
		// every consumer fails closed; the automatic mutation path refuses
		// it explicitly before any PUT or PATCH.
		d.StatusMalformed = true
	} else {
		d.StatusPresent = true
		status, isObj := statusRaw.(map[string]any)
		switch {
		case statusRaw == nil:
			// managed.status is a required DeploymentObservedState object
			// in the documented schema, not a nullable field.
			d.StatusMalformed = true
		case !isObj:
			d.StatusMalformed = true
		default:
			d.StatusObject = true
			if phase, exists := status["phase"]; exists && phase != nil {
				text, isString := phase.(string)
				if !isString {
					d.StatusMalformed = true
				} else {
					d.StatusPhase = text
				}
			}
		}
	}
	if stoppedRaw, exists := managed["stopped"]; exists {
		value, isBool := stoppedRaw.(bool)
		if !isBool {
			d.ManagedMalformed = true
		} else {
			d.Stopped = value
			d.StoppedPresent = true
		}
	}
	return d
}

// parseManagedSecretBindings reads only the documented managed.spec.secrets
// shape. Raw objects are retained so semantic list/detail comparison includes
// unknown fields instead of reducing bindings to their env var names.
func parseManagedSecretBindings(managed map[string]any) (items []json.RawMessage, present, null, absent, malformed bool) {
	specValue, ok := managed["spec"]
	if !ok {
		return nil, false, false, true, false
	}
	spec, ok := specValue.(map[string]any)
	if !ok {
		return nil, false, false, false, true
	}
	secretsValue, ok := spec["secrets"]
	if !ok {
		return nil, false, false, true, false
	}
	if secretsValue == nil {
		return nil, false, true, false, false
	}
	entries, ok := secretsValue.([]any)
	if !ok {
		return nil, false, false, false, true
	}
	items = make([]json.RawMessage, 0, len(entries))
	for _, entry := range entries {
		object, ok := entry.(map[string]any)
		if !ok {
			return nil, false, false, false, true
		}
		envVar, envOK := object["env_var_name"].(string)
		reference, refOK := object["reference"].(string)
		if !envOK || envVar == "" || !refOK || reference == "" {
			return nil, false, false, false, true
		}
		raw, err := json.Marshal(entry)
		if err != nil {
			return nil, false, false, false, true
		}
		items = append(items, raw)
	}
	return items, true, false, false, false
}

func firstStringOnly(obj map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := obj[key]; ok {
			text, isString := value.(string)
			if !isString || text == "" {
				// A recognized identity field with an empty or wrong-typed
				// value must not fall through to an alias and become verified.
				return ""
			}
			return text
		}
	}
	return ""
}

// KeyWorkspaceID resolves the stable identifier of the workspace the API
// key belongs to, using the documented required workspace_id field of the
// deployments list response. It returns ("", nil) when the response carries
// no workspace_id — callers must treat that as unverified, never guess.
func (c *Client) KeyWorkspaceID(ctx context.Context) (string, error) {
	q := url.Values{"limit": {"1"}}
	list, err := c.ListDeployments(ctx, q)
	if err != nil {
		return "", err
	}
	return list.WorkspaceID, nil
}

// ListAllDeployments follows the cursor pagination of ListDeployments with
// the documented active_only=false filter, so inactive and zero-worker
// targets remain visible for identity verification. It fails closed when the
// workspace changes between pages or the page bound is reached with another
// cursor: a partial list is not safe for identity reconciliation.
func (c *Client) ListAllDeployments(ctx context.Context, maxPages int) (*DeploymentList, error) {
	if maxPages <= 0 {
		maxPages = 10
	}
	combined := &DeploymentList{}
	q := url.Values{"limit": {"100"}, "active_only": {"false"}}
	for page := 0; page < maxPages; page++ {
		list, err := c.ListDeployments(ctx, q)
		if err != nil {
			return nil, err
		}
		if list.WorkspaceID == "" {
			return nil, fmt.Errorf("mistral: GET /v1/workflows/deployments: response has no workspace_id")
		}
		if page == 0 {
			combined.WorkspaceID = list.WorkspaceID
		} else if list.WorkspaceID != combined.WorkspaceID {
			return nil, fmt.Errorf("mistral: GET /v1/workflows/deployments: workspace_id changed across cursor pages")
		}
		combined.Deployments = append(combined.Deployments, list.Deployments...)
		if list.NextCursor == "" {
			return combined, nil
		}
		q = url.Values{"limit": {"100"}, "active_only": {"false"}, "cursor": {list.NextCursor}}
	}
	return nil, fmt.Errorf("mistral: GET /v1/workflows/deployments: cursor pagination exceeded %d pages; refusing an incomplete deployment list", maxPages)
}

func firstBool(obj map[string]any, keys ...string) bool {
	value, _ := firstBoolPresent(obj, keys...)
	return value
}

func firstBoolPresent(obj map[string]any, keys ...string) (bool, bool) {
	for _, key := range keys {
		if value, ok := obj[key]; ok {
			if boolean, isBool := value.(bool); isBool {
				return boolean, true
			}
			// A recognized field with the wrong type is not evidence of
			// either state. Do not fall through to an alias and accidentally
			// turn malformed data into a verified value.
			return false, false
		}
	}
	return false, false
}

func firstNonNegativeInt(obj map[string]any, keys ...string) (int, bool) {
	for _, key := range keys {
		value, ok := obj[key]
		if !ok {
			continue
		}
		switch number := value.(type) {
		case float64:
			if number < 0 || number != math.Trunc(number) || number >= float64(^uint(0)>>1) {
				return 0, false
			}
			return int(number), true
		case int:
			if number < 0 {
				return 0, false
			}
			return number, true
		default:
			return 0, false
		}
	}
	return 0, false
}

// Deployments listing and key-workspace resolution (issues #11/#13).
//
// Verified contract (https://docs.mistral.ai/api/endpoint/workflows/deployments,
// checked against the published documentation):
//
//	GET /v1/workflows/deployments?limit=1
//	    Auth: Authorization: Bearer <MISTRAL_API_KEY> only — the documented
//	    curl example carries no other header.
//	    Response: {"deployments": [...], "next_cursor": string|null,
//	               "workspace_id": string} — workspace_id is a REQUIRED
//	    top-level field: "Workspace ID the results are scoped to".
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

// DeploymentSummary is one entry of the deployments list. Field parsing is
// defensive: only documented keys are read and unknown fields are ignored.
// ID and Name are the identity pair used for reconciliation. The worker
// fields come from the documented DeploymentResponse schema: is_active is a
// liveness/heartbeat signal, not an enabled/disabled flag; worker_count and
// active_worker_count distinguish a new zero-worker deployment from a
// registered worker that is no longer live, and status.stopped records an
// explicit stopped state when the API provides it.
type DeploymentSummary struct {
	ID            string
	Name          string
	WorkspaceID   string
	CreatedAt     string
	UpdatedAt     string
	LastHeartbeat string

	IsActive        bool
	IsActivePresent bool

	ActiveWorkerCount        int
	ActiveWorkerCountPresent bool
	WorkerCount              int
	WorkerCountPresent       bool

	// StatusPresent records whether the response carried status. StatusObject
	// distinguishes the documented object shape from legacy/string fakes;
	// string status is never sufficient to prove a safe initial-provisioning
	// state. StatusStoppedPresent distinguishes an explicit false from an
	// omitted field (the documented default is false).
	StatusPresent        bool
	StatusObject         bool
	StatusMalformed      bool
	StatusStopped        bool
	StatusStoppedPresent bool
	StatusPhase          string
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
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
// Identity fields must be strings; numeric IDs are never coerced into stable
// identifiers. The aliases retained here are for older synthetic fakes only;
// the documented names take precedence.
func parseDeploymentSummary(item map[string]any) DeploymentSummary {
	d := DeploymentSummary{
		ID:            firstStringOnly(item, "id", "deployment_id"),
		Name:          firstStringOnly(item, "name", "deployment_name"),
		WorkspaceID:   firstStringOnly(item, "workspace_id", "workspaceId"),
		CreatedAt:     firstString(item, "created_at", "createdAt"),
		UpdatedAt:     firstString(item, "updated_at", "updatedAt"),
		LastHeartbeat: firstStringOnly(item, "last_heartbeat", "lastHeartbeat"),
	}
	d.IsActive, d.IsActivePresent = firstBoolPresent(item, "is_active", "isActive", "active")
	d.ActiveWorkerCount, d.ActiveWorkerCountPresent = firstNonNegativeInt(item, "active_worker_count", "activeWorkerCount")
	d.WorkerCount, d.WorkerCountPresent = firstNonNegativeInt(item, "worker_count", "workerCount")
	if raw, ok := item["status"]; ok {
		d.StatusPresent = true
		if raw == nil {
			d.StatusMalformed = true
		} else {
			switch status := raw.(type) {
			case map[string]any:
				d.StatusObject = true
				if phase, exists := status["phase"]; exists && phase != nil {
					text, isString := phase.(string)
					if !isString {
						d.StatusMalformed = true
					} else {
						d.StatusPhase = text
					}
				}
				if stopped, exists := status["stopped"]; exists {
					value, isBool := stopped.(bool)
					if !isBool {
						d.StatusMalformed = true
					} else {
						d.StatusStopped = value
						d.StatusStoppedPresent = true
					}
				}
			case string:
				// Kept only so older fakes fail closed on an inactive string;
				// this is not treated as the documented object schema.
				if strings.TrimSpace(status) == "" {
					d.StatusMalformed = true
				} else {
					d.StatusPhase = status
				}
			default:
				d.StatusMalformed = true
			}
		}
	}
	return d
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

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
// This file adds new methods only; mistralapi.go is untouched. The helper
// below mirrors the security properties of the package's do(): the response
// body of an error is never included in the returned error (it may echo
// secret values), reads are bounded, and the API key is never logged.
package mistralapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
// defensive: only the documented keys are read and unknown fields are
// ignored. ID and Name are the identity pair used for reconciliation.
type DeploymentSummary struct {
	ID        string
	Name      string
	CreatedAt string
	UpdatedAt string
	IsActive  bool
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
	if s, ok := raw.NextCursor.(string); ok {
		list.NextCursor = s
	}
	for _, item := range raw.Deployments {
		list.Deployments = append(list.Deployments, DeploymentSummary{
			ID:        firstString(item, "id", "deployment_id"),
			Name:      firstString(item, "name", "deployment_name"),
			CreatedAt: firstString(item, "created_at", "createdAt"),
			UpdatedAt: firstString(item, "updated_at", "updatedAt"),
			IsActive:  firstBool(item, "is_active", "isActive", "active"),
		})
	}
	return list, nil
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

// ListAllDeployments follows the cursor pagination of ListDeployments and
// returns every deployment visible to the key (bounded to maxPages pages as
// a runaway-cursor guard). The workspace_id of the first page is returned.
func (c *Client) ListAllDeployments(ctx context.Context, maxPages int) (*DeploymentList, error) {
	if maxPages <= 0 {
		maxPages = 10
	}
	combined := &DeploymentList{}
	q := url.Values{"limit": {"100"}}
	for page := 0; page < maxPages; page++ {
		list, err := c.ListDeployments(ctx, q)
		if err != nil {
			return nil, err
		}
		if page == 0 {
			combined.WorkspaceID = list.WorkspaceID
		}
		combined.Deployments = append(combined.Deployments, list.Deployments...)
		if list.NextCursor == "" {
			return combined, nil
		}
		q = url.Values{"limit": {"100"}, "cursor": {list.NextCursor}}
	}
	return combined, nil
}

func firstBool(obj map[string]any, keys ...string) bool {
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			if b, isBool := v.(bool); isBool {
				return b
			}
		}
	}
	return false
}

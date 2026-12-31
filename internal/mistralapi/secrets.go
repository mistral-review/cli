// Workspace secret values — documented endpoints only.
//
// Verified against the official Mistral documentation (see
// docs/workspace-secrets.md for the full verification notes):
//
//   - PUT /v1/secrets/workspaces/{workspace_id}/{name} with Bearer
//     authentication and JSON body {"value": "<secret>"} — documented in
//     "Store the registry credentials" at
//     https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths.
//     The published OpenAPI document (https://docs.mistral.ai/openapi.yaml)
//     omits this endpoint; the path and the {"value": ...} body shape were
//     verified against the deploy-paths page's curl example, which also
//     derives the workspace id from the deployments-list envelope's
//     top-level workspace_id.
//   - Limits and semantics at https://docs.mistral.ai/studio/secrets: names
//     up to 256 characters (letters, digits, '-' and '_', normalized to
//     lowercase upstream, unique within the workspace), values up to 64 KiB,
//     values are write-only, setting a new value creates a new version, and
//     writing requires the Developer workspace role.
//
// NOT documented anywhere and therefore deliberately NOT implemented here:
// any endpoint to list workspace secrets or to read a secret value back.
// Collision safety therefore relies on the caller's local per-operation
// metadata and explicit confirmation gates, never on invented reads.
package mistralapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const (
	// MaxWorkspaceSecretNameLength is the documented name limit
	// (https://docs.mistral.ai/studio/secrets).
	MaxWorkspaceSecretNameLength = 256
	// MaxWorkspaceSecretValueBytes is the documented 64 KiB value limit.
	MaxWorkspaceSecretValueBytes = 64 * 1024
)

// workspaceSecretNamePattern matches the documented name charset AFTER the
// upstream lowercase normalization. The CLI refuses names that are not
// already lowercase instead of relying on silent normalization, so the name
// it writes is exactly the name it later references.
var workspaceSecretNamePattern = regexp.MustCompile(`^[a-z0-9_-]{1,256}$`)

// ValidateWorkspaceSecretName fails closed on names outside the documented
// contract: empty, too long, uppercase (upstream normalizes to lowercase,
// which would make the written name differ from the referenced one), or
// containing characters other than lowercase letters, digits, '-' and '_'.
func ValidateWorkspaceSecretName(name string) error {
	if name == "" {
		return fmt.Errorf("mistral: workspace secret name is empty")
	}
	if len(name) > MaxWorkspaceSecretNameLength {
		return fmt.Errorf("mistral: workspace secret name %q exceeds the documented %d character limit", name, MaxWorkspaceSecretNameLength)
	}
	if !workspaceSecretNamePattern.MatchString(name) {
		return fmt.Errorf("mistral: workspace secret name %q is outside the documented charset (lowercase letters, digits, '-' and '_'; upstream normalizes names to lowercase, so the CLI requires already-lowercase names to keep write and reference identical)", name)
	}
	return nil
}

// ValidateWorkspaceID checks URL-path safety only. No format is invented:
// any non-empty identifier without whitespace, control characters or path
// separators is accepted and path-escaped when used.
func ValidateWorkspaceID(id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("mistral: workspace ID is empty")
	}
	if len(id) > 128 {
		return fmt.Errorf("mistral: workspace ID is unreasonably long (%d bytes)", len(id))
	}
	for _, r := range id {
		if r < 0x21 || r == 0x7f || strings.ContainsRune("/?#%\\", r) {
			return fmt.Errorf("mistral: workspace ID %q contains characters that are unsafe in a URL path", id)
		}
	}
	return nil
}

// WorkspaceSecretWriteError describes a failed PUT without exposing the
// request value or response body. StatusCode is zero when no HTTP status was
// received. OutcomeUnknown reports whether the caller must reconcile before
// retrying: explicit 4xx rejections (except 408 and 429) are definite, while
// transport failures, timeouts and 5xx responses may have applied the write.
type WorkspaceSecretWriteError struct {
	StatusCode int
	Err        error
}

func (e *WorkspaceSecretWriteError) Error() string {
	if e == nil || e.Err == nil {
		return "mistral: workspace secret write failed"
	}
	return e.Err.Error()
}

func (e *WorkspaceSecretWriteError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// OutcomeUnknown reports whether retrying could duplicate or rotate a write
// whose result the caller cannot prove.
func (e *WorkspaceSecretWriteError) OutcomeUnknown() bool {
	if e == nil {
		return true
	}
	return e.StatusCode == 0 || e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode == http.StatusTooManyRequests || e.StatusCode >= 500
}

// WorkspaceSecretWriteOutcomeUnknown classifies an error returned by
// PutWorkspaceSecret. Unknown error types fail closed as uncertain.
func WorkspaceSecretWriteOutcomeUnknown(err error) bool {
	var writeErr *WorkspaceSecretWriteError
	if errors.As(err, &writeErr) {
		return writeErr.OutcomeUnknown()
	}
	return true
}

// PutWorkspaceSecret creates the workspace secret or sets a new version of
// it: PUT /v1/secrets/workspaces/{workspaceID}/{name} with the JSON body
// {"value": value}, as documented in "Store the registry credentials" at
// https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths.
//
// The value travels only inside the JSON request body over HTTPS. It never
// appears in the URL, in error messages or in logs, and error response
// bodies are withheld because they may echo secret values back.
// Multiline values (e.g. a PEM private key) are preserved by JSON encoding.
// Setting a value on an existing name creates a new version upstream; the
// caller is responsible for the collision gates (see the provision package).
func (c *Client) PutWorkspaceSecret(ctx context.Context, workspaceID, name, value string) error {
	if err := ValidateWorkspaceID(workspaceID); err != nil {
		return err
	}
	if err := ValidateWorkspaceSecretName(name); err != nil {
		return err
	}
	if value == "" {
		return fmt.Errorf("mistral: refusing to write an empty value for workspace secret %q", name)
	}
	if len(value) > MaxWorkspaceSecretValueBytes {
		return fmt.Errorf("mistral: value for workspace secret %q exceeds the documented %d byte limit (%d bytes)", name, MaxWorkspaceSecretValueBytes, len(value))
	}
	if c.APIKey == "" {
		return fmt.Errorf("mistral: MISTRAL_API_KEY is not set")
	}
	path := "/v1/secrets/workspaces/" + url.PathEscape(workspaceID) + "/" + url.PathEscape(name)
	payload, err := json.Marshal(map[string]any{"value": value})
	if err != nil {
		return fmt.Errorf("mistral: encode workspace secret %q: %w", name, err)
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	endpoint := strings.TrimRight(base, "/") + path
	newRequest := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	}
	resp, err := c.DNSRetry.Do(ctx, client, newRequest)
	if err != nil {
		return &WorkspaceSecretWriteError{Err: fmt.Errorf("mistral: PUT %s: %w", path, err)}
	}
	//nolint:errcheck // the read result is what matters; a body close error after the read is not actionable here
	defer resp.Body.Close()
	// The response schema is unused and the body may echo the value. Drain a
	// bounded amount for connection reuse, but never include it in errors.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode >= 400 {
		return &WorkspaceSecretWriteError{
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("mistral: PUT %s failed: status %d (response body withheld: it may contain secrets)", path, resp.StatusCode),
		}
	}
	return nil
}

// Workspace secret values — documented endpoints only.
//
// Verified against the official Mistral documentation (see
// docs/workspace-secrets.md for the full verification notes):
//
//   - PUT /v1/secrets/workspaces/{workspace_id}/{name} with Bearer
//     authentication and JSON body {"value": "<secret>"} — documented in
//     "Store the registry credentials" at
//     https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths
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
	"context"
	"fmt"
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

// PutWorkspaceSecret creates the workspace secret or sets a new version of
// it: PUT /v1/secrets/workspaces/{workspaceID}/{name} with the JSON body
// {"value": value}, as documented in "Store the registry credentials" at
// https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths.
//
// The value travels only inside the JSON request body over HTTPS. It never
// appears in the URL, in error messages or in logs, and error response
// bodies are withheld by do because they may echo secret values back.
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
	path := "/v1/secrets/workspaces/" + url.PathEscape(workspaceID) + "/" + url.PathEscape(name)
	return c.do(ctx, http.MethodPut, path, map[string]any{"value": value}, nil)
}

// Stable target resolution from the Mistral CLI (issues #11/#13).
//
// The installer previously parsed the HUMAN-READABLE `mistral context show`
// output and persisted display names only. A renamed workspace leaves the
// CLI session holding a stale display name, which made `mistral apps deploy`
// fail with "No workspace matching ..." (exit 7). This file resolves the
// session target through the structured `mistral context show --json` when
// available and keeps stable IDs alongside the display names.
//
// The exact JSON schema of `mistral context show --json` is NOT part of the
// verified contract (it cannot be exercised without real credentials), so
// the parser below is deliberately defensive: it accepts several common
// shapes and extracts an ID only when one is explicitly present as a
// string. When no ID is available the target is name-only and callers must
// treat it as unverified — never guess an ID. The human-readable parse
// remains as a fallback for older CLIs.
package preflight

import (
	"encoding/json"
	"fmt"
	"strings"
)

// CLITarget is the Mistral CLI session target: the organization and
// workspace the CLI would deploy into. IDs are empty when the structured
// output did not carry them (unverified).
type CLITarget struct {
	OrganizationName string
	OrganizationID   string
	WorkspaceName    string
	WorkspaceID      string
}

// HasIDs reports whether both stable identifiers were resolved.
func (t *CLITarget) HasIDs() bool {
	return t != nil && t.OrganizationID != "" && t.WorkspaceID != ""
}

// MistralTarget resolves the current CLI session target. It prefers the
// structured `mistral context show --json` and falls back to the
// human-readable `mistral context show` parse when the JSON output is
// unavailable or unparseable (older CLI, unexpected schema).
func MistralTarget(r Runner) (*CLITarget, error) {
	if out, err := r.Output("mistral", "context", "show", "--json"); err == nil {
		if t, ok := parseContextJSON([]byte(out)); ok {
			return t, nil
		}
	}
	org, workspace, err := MistralContext(r)
	if err != nil {
		return nil, err
	}
	return &CLITarget{OrganizationName: org, WorkspaceName: workspace}, nil
}

// parseContextJSON defensively parses `mistral context show --json` output.
// It returns ok=false when no organization/workspace pair can be extracted.
// Recognized shapes (synthetic examples, not a verified schema):
//
//	{"organization": {"id": "o1", "name": "Org"}, "workspace": {"id": "w1", "name": "Ws"}}
//	{"organization": "Org", "workspace": "Ws"}
//	{"organizationId": "o1", "organizationName": "Org", "workspaceId": "w1", "workspaceName": "Ws"}
//	{"context": {...same shapes nested...}}
func parseContextJSON(data []byte) (*CLITarget, bool) {
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, false
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	// Unwrap a single nesting level used by some CLIs ("context", "active",
	// "current").
	for _, key := range []string{"context", "active", "current"} {
		if inner, isObj := obj[key].(map[string]any); isObj {
			obj = inner
			break
		}
	}
	t := &CLITarget{}
	t.OrganizationName, t.OrganizationID = parseNameID(obj,
		[]string{"organization", "org"},
		[]string{"organizationId", "organization_id", "orgId", "org_id"},
		[]string{"organizationName", "organization_name", "orgName", "org_name"})
	t.WorkspaceName, t.WorkspaceID = parseNameID(obj,
		[]string{"workspace"},
		[]string{"workspaceId", "workspace_id"},
		[]string{"workspaceName", "workspace_name"})
	if t.OrganizationName == "" || t.WorkspaceName == "" {
		return nil, false
	}
	return t, true
}

// parseNameID extracts a display name and an optional stable ID for one
// side of the target. Nested objects ("organization": {"id", "name"}) are
// tried first, then plain string values, then flat sibling fields. An ID is
// returned only when explicitly present as a non-empty string.
func parseNameID(obj map[string]any, nestedKeys, idKeys, nameKeys []string) (name, id string) {
	for _, key := range nestedKeys {
		v, ok := obj[key]
		if !ok {
			continue
		}
		switch t := v.(type) {
		case map[string]any:
			name = firstNonEmptyString(t, "name", "display_name", "displayName")
			id = firstNonEmptyString(t, "id", "workspace_id", "organization_id", "uuid")
		case string:
			if name == "" {
				name = strings.TrimSpace(t)
			}
		}
		if name != "" {
			break
		}
	}
	if id == "" {
		id = firstNonEmptyString(obj, idKeys...)
	}
	if name == "" {
		name = firstNonEmptyString(obj, nameKeys...)
	}
	return name, id
}

func firstNonEmptyString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			if s, isStr := v.(string); isStr && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// DeployCapabilities describes the `mistral apps deploy` flags the installer
// relies on, verified from the CLI's own help output (read-only).
type DeployCapabilities struct {
	// FromDisk reports whether --from-disk is advertised.
	FromDisk bool
	// JSON reports whether --json is advertised.
	JSON bool
	// OrganizationFlag / WorkspaceFlag report whether the target flags are
	// advertised as accepting a value.
	OrganizationFlag bool
	WorkspaceFlag    bool
	// Verified is false when the help output could not be obtained or
	// parsed: the capabilities are then UNKNOWN, not absent.
	Verified bool
}

// DeployCapabilitiesOf runs `mistral apps deploy --help` and checks the
// flags the installer needs. It is read-only. When the help cannot be
// parsed the result is unverified (Verified=false) and callers must not
// conclude the flags are missing.
func DeployCapabilitiesOf(r Runner) DeployCapabilities {
	out, err := r.Output("mistral", "apps", "deploy", "--help")
	if err != nil {
		return DeployCapabilities{Verified: false}
	}
	c := DeployCapabilities{Verified: true}
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "--from-disk"):
			c.FromDisk = true
		case strings.HasPrefix(trimmed, "--json"):
			c.JSON = true
		case strings.HasPrefix(trimmed, "--organization"):
			c.OrganizationFlag = true
		case strings.HasPrefix(trimmed, "--workspace"):
			c.WorkspaceFlag = true
		}
	}
	// A help text that mentions none of the expected flags is not a
	// recognizable `apps deploy` help (e.g. a stub or an error message):
	// treat it as unverified rather than as "all flags absent".
	if !c.FromDisk && !c.JSON && !c.OrganizationFlag && !c.WorkspaceFlag {
		return DeployCapabilities{Verified: false}
	}
	return c
}

// Require returns an error describing the first missing capability the
// installer needs, or nil. Unverified capabilities are NOT reported as
// missing: the caller decides whether to warn.
func (c DeployCapabilities) Require(fromDisk bool) error {
	if !c.Verified {
		return nil
	}
	var missing []string
	if !c.OrganizationFlag {
		missing = append(missing, "--organization")
	}
	if !c.WorkspaceFlag {
		missing = append(missing, "--workspace")
	}
	if !c.JSON {
		missing = append(missing, "--json")
	}
	if fromDisk && !c.FromDisk {
		missing = append(missing, "--from-disk")
	}
	if len(missing) > 0 {
		return fmt.Errorf("the installed Mistral CLI does not advertise the required `mistral apps deploy` flags: %s; upgrade the Mistral CLI (mistral upgrade) and rerun setup", strings.Join(missing, ", "))
	}
	return nil
}

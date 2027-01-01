package directdeploy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// parseArchiveUpload strictly parses the documented initiation response
// (DeploymentArchiveUploadResponse: archive_id, upload_url, upload_headers
// all required). Present, null, absent and malformed are distinguished for
// every field and anything outside the documented shape fails closed. All
// error texts are package-fixed: response-derived values (including header
// names) are never echoed, because errors may be logged and responses may
// carry secret material.
//
// upload_headers must be an object of string to string. Header names are
// validated as RFC 7230 tokens, refused when credential-like or
// transport-reserved (validateUploadHeader), and case-insensitive collisions
// are refused deterministically BEFORE canonicalization could silently
// collapse them. Null and non-string header values are refused rather than
// coerced. upload_url must be an absolute http(s) URL with a host and no
// userinfo (the https/loopback policy itself is enforced by Uploader.Upload
// at send time).
func parseArchiveUpload(body []byte) (*ArchiveUpload, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		// Fixed text: the JSON error would quote response bytes.
		return nil, errors.New("directdeploy: initiation response is not valid JSON")
	}
	if raw == nil {
		return nil, errors.New("directdeploy: initiation response is not an object")
	}
	uploadURL, err := requiredString(raw, "upload_url")
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(uploadURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return nil, errors.New("directdeploy: upload_url is not an absolute http(s) URL")
	}
	if err := refuseUserinfo(parsed); err != nil {
		return nil, err
	}
	archiveID, err := requiredString(raw, "archive_id")
	if err != nil {
		return nil, err
	}
	headersRaw, present := raw["upload_headers"]
	if !present {
		return nil, errors.New("directdeploy: upload_headers absent from initiation response")
	}
	if isJSONNull(headersRaw) {
		return nil, errors.New("directdeploy: upload_headers is null")
	}
	var headerMap map[string]json.RawMessage
	if err := json.Unmarshal(headersRaw, &headerMap); err != nil || headerMap == nil {
		return nil, errors.New("directdeploy: upload_headers is not an object")
	}
	// Sorted iteration makes every refusal deterministic regardless of Go's
	// map order, including which collision is detected first.
	names := make([]string, 0, len(headerMap))
	for name := range headerMap {
		names = append(names, name)
	}
	sort.Strings(names)
	headers := make(http.Header, len(headerMap))
	seen := make(map[string]string, len(headerMap)) // canonical name -> first raw name
	for _, name := range names {
		rawValue := headerMap[name]
		if isJSONNull(rawValue) {
			return nil, errors.New("directdeploy: upload_headers contains a null header value")
		}
		var value string
		if err := json.Unmarshal(rawValue, &value); err != nil {
			return nil, errors.New("directdeploy: upload_headers contains a non-string header value")
		}
		if err := validateUploadHeader(name, value); err != nil {
			return nil, err
		}
		canonical := http.CanonicalHeaderKey(name)
		if _, dup := seen[canonical]; dup {
			// Two raw names canonicalize to the same key; accepting either
			// would silently drop the other depending on map order.
			return nil, errors.New("directdeploy: upload_headers contains case-insensitive duplicate header names")
		}
		seen[canonical] = name
		// Names are canonicalized at this trust boundary: HTTP header names
		// are case-insensitive and HTTP/2 lowercases them on the wire
		// regardless of what the client stores, so the guarantee is the same
		// SET of headers with the same VALUES, nothing added and nothing
		// removed by this package — not byte-identical name case.
		// Canonicalizing also keeps http.Header.Get/Set working for consumers.
		headers[canonical] = []string{value}
	}
	return &ArchiveUpload{UploadURL: uploadURL, UploadHeaders: headers, ArchiveID: archiveID}, nil
}

// isJSONNull reports whether raw is the JSON literal null.
func isJSONNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// validateUploadHeader refuses header names that must never be forwarded to
// the signed host, so a compromised or buggy initiation response cannot make
// the upload leak credentials or produce an incoherent request. It is applied
// both when parsing the initiation response and again in Uploader.Upload, so
// a hand-constructed ArchiveUpload cannot bypass it. Error texts are fixed
// and never echo the response-derived name or value.
//
// Refused categories:
//   - credential-like names (authorization, proxy-authorization, cookie,
//     set-cookie, x-api-key): the provisioning key or session material must
//     never reach the signed host;
//   - transport-reserved names (host, user-agent, content-length,
//     transfer-encoding, trailer): net/http writes these from dedicated
//     request fields and excludes them from the header map by EXACT stored
//     key (Go 1.27.5 src/net/http/request.go:100-106 reqWriteExcludeHeader;
//     src/net/http/header.go:167-185 "Keys are not canonicalized before
//     checking the exclude map"). A canonical name would be silently dropped
//     and a case variant would be sent as a DUPLICATE alongside the
//     transport-written one — either way the header cannot go out as
//     returned, so the refusal is case-insensitive and fails closed;
//   - names that are not RFC 7230 tokens (empty, spaces, separators, CR/LF):
//     header injection and malformed requests;
//   - values containing CR/LF: header injection.
func validateUploadHeader(name, value string) error {
	switch strings.ToLower(name) {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "x-api-key":
		return errors.New("directdeploy: upload_headers refuses a credential-like header name")
	case "host", "user-agent", "content-length", "transfer-encoding", "trailer":
		return errors.New("directdeploy: upload_headers refuses a transport-reserved header name (net/http writes it from dedicated request fields)")
	}
	if !validHeaderName(name) {
		return errors.New("directdeploy: upload_headers contains an invalid header name")
	}
	if strings.ContainsAny(value, "\r\n") {
		return errors.New("directdeploy: upload_headers contains an invalid header value")
	}
	return nil
}

// validHeaderName reports whether name is a valid RFC 7230 header field name
// (1*tchar).
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isTchar(name[i]) {
			return false
		}
	}
	return true
}

func isTchar(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// requiredString extracts a required non-empty string field, distinguishing
// absent, null, malformed and empty. The key is a package constant; response
// values are never echoed.
func requiredString(raw map[string]json.RawMessage, key string) (string, error) {
	data, present := raw[key]
	if !present {
		return "", fmt.Errorf("directdeploy: %s absent from response", key)
	}
	if isJSONNull(data) {
		return "", fmt.Errorf("directdeploy: %s is null", key)
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return "", fmt.Errorf("directdeploy: %s is not a string", key)
	}
	if s == "" {
		return "", fmt.Errorf("directdeploy: %s is empty", key)
	}
	return s, nil
}

// CreatedDeployment is the strictly parsed create response
// (ManagedDeploymentResponse). Only documented fields are read; unknown
// fields are ignored. RolloutStatus is an opaque string|null: the documented
// schema does not enumerate phases or terminal states, so this package does
// NOT invent an enumeration and does not poll. There is deliberately NO
// deployment ID field: the create response schema carries service_id but no
// top-level id, so the stable deployment ID must come from a follow-up
// list/detail read (existing mistralapi) — that behavior is UNKNOWN until
// live validation, and no id field is invented here.
type CreatedDeployment struct {
	Name      string
	ServiceID string

	IsHardened        bool
	IsHardenedPresent bool

	RolloutStatus        string
	RolloutStatusPresent bool
	RolloutStatusNull    bool

	RuntimePrincipalType    string
	RuntimePrincipalPresent bool
	RuntimePrincipalNull    bool

	ArchiveIDEcho        string
	ArchiveIDEchoPresent bool
}

// parseCreatedDeployment strictly parses the documented create response
// (ManagedDeploymentResponse) and validates it against the request that was
// sent. The published schema marks SEVEN fields as required: service_id,
// name, spec, resources, status, created_at, updated_at. This parser enforces
// service_id, name and the spec object plus the echo checks below, and
// deliberately does NOT check resources, status, created_at or updated_at:
// this increment never uses those fields, and refusing a response over an
// unused field would only manufacture false ErrOutcomeUnknown outcomes
// without catching any real incoherence. Whether the live API always populates
// them is a live-validation unknown. The enforced checks:
//   - service_id: required, non-empty string;
//   - name: required, and must equal the requested name;
//   - spec: required object, whose archive_id must be present, a string, and
//     equal to the requested archive_id;
//   - is_hardened: NOT required by the schema (default false) — when present
//     it must be a boolean equal to the requested hardened decision; absence
//     is recorded as unconfirmed, not as a mismatch;
//   - rollout_status: optional opaque string|null (no phase enumeration, no
//     polling); runtime_principal_type: optional deprecated enum
//     api_key|service_account|user|null.
//
// The spec.archive_id echo requirement is deliberately stricter than the
// schema minimum (the schema marks the response field nullable): a create
// response that does not confirm the archive it was asked to build from is
// refused fail-closed and classified ErrOutcomeUnknown by the caller, rather
// than accepted as a coherent creation. Whether the live API always echoes
// it is a live-validation unknown. All error texts are package-fixed;
// response values are never echoed.
func parseCreatedDeployment(body []byte, req *CreateRequest) (*CreatedDeployment, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errors.New("directdeploy: create response is not valid JSON")
	}
	if raw == nil {
		return nil, errors.New("directdeploy: create response is not an object")
	}
	d := &CreatedDeployment{}
	name, err := requiredString(raw, "name")
	if err != nil {
		return nil, err
	}
	if name != req.Name {
		return nil, errors.New("directdeploy: create response echoes a different name than requested")
	}
	d.Name = name
	serviceID, err := requiredString(raw, "service_id")
	if err != nil {
		return nil, err
	}
	d.ServiceID = serviceID

	// is_hardened: not required by the schema (default false); when present
	// it must be a boolean matching the explicit decision that was sent.
	if data, ok := raw["is_hardened"]; ok {
		if isJSONNull(data) {
			return nil, errors.New("directdeploy: is_hardened is null")
		}
		var b bool
		if err := json.Unmarshal(data, &b); err != nil {
			return nil, errors.New("directdeploy: is_hardened is not a boolean")
		}
		if b != req.Hardened {
			return nil, errors.New("directdeploy: create response echoes a different is_hardened than requested")
		}
		d.IsHardened = b
		d.IsHardenedPresent = true
	}

	// rollout_status: documented string|null, opaque. No phase enumeration or
	// terminal-state list exists in the documented contract, so none is
	// invented here and no polling is implemented.
	if data, ok := raw["rollout_status"]; ok {
		d.RolloutStatusPresent = true
		if isJSONNull(data) {
			d.RolloutStatusNull = true
		} else {
			var s string
			if err := json.Unmarshal(data, &s); err != nil {
				return nil, errors.New("directdeploy: rollout_status is neither string nor null")
			}
			d.RolloutStatus = s
		}
	}

	// runtime_principal_type: documented (deprecated) nullable enum
	// api_key|service_account|user. A present value outside the enum is
	// malformed; null is recorded distinctly from absent. The offending value
	// is NOT echoed: response data must never be reflected into errors.
	if data, ok := raw["runtime_principal_type"]; ok {
		d.RuntimePrincipalPresent = true
		if isJSONNull(data) {
			d.RuntimePrincipalNull = true
		} else {
			var s string
			if err := json.Unmarshal(data, &s); err != nil {
				return nil, errors.New("directdeploy: runtime_principal_type is not a string")
			}
			switch s {
			case "api_key", "service_account", "user":
				d.RuntimePrincipalType = s
			default:
				return nil, errors.New("directdeploy: runtime_principal_type outside the documented enum")
			}
		}
	}

	// spec: required by the published schema. It must be an object whose
	// archive_id echoes the requested archive (fail-closed, see the function
	// doc).
	specRaw, ok := raw["spec"]
	if !ok {
		return nil, errors.New("directdeploy: create response spec absent")
	}
	if isJSONNull(specRaw) {
		return nil, errors.New("directdeploy: create response spec is null")
	}
	var spec map[string]json.RawMessage
	if err := json.Unmarshal(specRaw, &spec); err != nil || spec == nil {
		return nil, errors.New("directdeploy: create response spec is not an object")
	}
	archRaw, ok := spec["archive_id"]
	if !ok {
		return nil, errors.New("directdeploy: create response spec.archive_id absent")
	}
	if isJSONNull(archRaw) {
		return nil, errors.New("directdeploy: create response spec.archive_id is null")
	}
	var arch string
	if err := json.Unmarshal(archRaw, &arch); err != nil {
		return nil, errors.New("directdeploy: create response spec.archive_id is not a string")
	}
	if arch != req.Spec.ArchiveID {
		return nil, errors.New("directdeploy: create response echoes a different archive_id than requested")
	}
	d.ArchiveIDEcho = arch
	d.ArchiveIDEchoPresent = true
	return d, nil
}

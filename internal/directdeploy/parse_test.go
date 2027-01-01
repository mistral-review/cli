package directdeploy

import (
	"fmt"
	"strings"
	"testing"
)

const (
	fakeUploadURL = "https://signed.example.invalid/upload/FAKE_SIGNATURE_789"
	fakeArchiveID = "arch-fake-001"
)

func validInitiationBody() string {
	return `{
		"upload_url": "` + fakeUploadURL + `",
		"upload_headers": {"x-ms-blob-type": "BlockBlob", "x-custom": "v"},
		"archive_id": "` + fakeArchiveID + `"
	}`
}

// createBodyFor builds a schema-valid create response echoing req.
func createBodyFor(req *CreateRequest) string {
	return fmt.Sprintf(`{
		"name": %q,
		"service_id": "svc-fake-1",
		"is_hardened": %v,
		"rollout_status": "pending",
		"runtime_principal_type": "service_account",
		"spec": {"archive_id": %q, "dockerfile_path": %q}
	}`, req.Name, req.Hardened, req.Spec.ArchiveID, req.Spec.DockerfilePath)
}

func mustCreateRequest(t *testing.T, hardened bool) *CreateRequest {
	t.Helper()
	req, err := NewCreateRequest(fakeDeployName, fakeArchiveID, hardened)
	if err != nil {
		t.Fatalf("NewCreateRequest: %v", err)
	}
	return req
}

func TestParseArchiveUploadValid(t *testing.T) {
	t.Parallel()
	up, err := parseArchiveUpload([]byte(validInitiationBody()))
	if err != nil {
		t.Fatalf("valid initiation response rejected: %v", err)
	}
	if up.UploadURL != fakeUploadURL {
		t.Errorf("UploadURL = %q", up.UploadURL)
	}
	if up.ArchiveID != fakeArchiveID {
		t.Errorf("ArchiveID = %q", up.ArchiveID)
	}
	// Names are canonicalized at the parse boundary, so Get works; the
	// guarantee is the same header set with the same values.
	if got := up.UploadHeaders.Get("x-ms-blob-type"); got != "BlockBlob" {
		t.Errorf("x-ms-blob-type = %q", got)
	}
	if got := up.UploadHeaders.Get("x-custom"); got != "v" {
		t.Errorf("x-custom = %q", got)
	}
	if len(up.UploadHeaders) != 2 {
		t.Errorf("expected exactly the 2 returned headers, got %v", up.UploadHeaders)
	}
}

func TestParseArchiveUploadRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
		want string
	}{
		{"not json", `not json`, "not valid JSON"},
		{"array", `[]`, "not valid JSON"},
		{"null", `null`, "not an object"},
		{"upload_url absent", `{"upload_headers": {}, "archive_id": "a"}`, "upload_url absent"},
		{"upload_url null", `{"upload_url": null, "upload_headers": {}, "archive_id": "a"}`, "upload_url is null"},
		{"upload_url empty", `{"upload_url": "", "upload_headers": {}, "archive_id": "a"}`, "upload_url is empty"},
		{"upload_url non-string", `{"upload_url": 42, "upload_headers": {}, "archive_id": "a"}`, "upload_url is not a string"},
		{"upload_url relative", `{"upload_url": "/upload/x", "upload_headers": {}, "archive_id": "a"}`, "not an absolute http(s) URL"},
		{"upload_url ftp", `{"upload_url": "ftp://h/x", "upload_headers": {}, "archive_id": "a"}`, "not an absolute http(s) URL"},
		{"upload_url userinfo", `{"upload_url": "https://user:pw@signed.example.invalid/x", "upload_headers": {}, "archive_id": "a"}`, "userinfo"},
		{"archive_id absent", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {}}`, "archive_id absent"},
		{"archive_id null", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {}, "archive_id": null}`, "archive_id is null"},
		{"archive_id empty", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {}, "archive_id": ""}`, "archive_id is empty"},
		{"archive_id non-string", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {}, "archive_id": 7}`, "archive_id is not a string"},
		{"upload_headers absent", `{"upload_url": "` + fakeUploadURL + `", "archive_id": "a"}`, "upload_headers absent"},
		{"upload_headers null", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": null, "archive_id": "a"}`, "upload_headers is null"},
		{"upload_headers non-object", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": "x", "archive_id": "a"}`, "upload_headers is not an object"},
		{"upload_headers array value", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"x": ["a"]}, "archive_id": "a"}`, "non-string header value"},
		{"upload_headers number value", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"x": 5}, "archive_id": "a"}`, "non-string header value"},
		{"upload_headers null value", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"x": null}, "archive_id": "a"}`, "null header value"},
		{"authorization header", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"Authorization": "Bearer x"}, "archive_id": "a"}`, "credential-like header name"},
		{"authorization lowercase", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"authorization": "x"}, "archive_id": "a"}`, "credential-like header name"},
		{"cookie header", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"Cookie": "a=b"}, "archive_id": "a"}`, "credential-like header name"},
		{"set-cookie header", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"Set-Cookie": "a=b"}, "archive_id": "a"}`, "credential-like header name"},
		{"x-api-key header", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"X-Api-Key": "k"}, "archive_id": "a"}`, "credential-like header name"},
		{"proxy-authorization header", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"Proxy-Authorization": "x"}, "archive_id": "a"}`, "credential-like header name"},
		{"host header", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"Host": "evil.example"}, "archive_id": "a"}`, "transport-reserved header name"},
		{"host header lowercase", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"host": "evil.example"}, "archive_id": "a"}`, "transport-reserved header name"},
		{"content-length header", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"Content-Length": "1"}, "archive_id": "a"}`, "transport-reserved header name"},
		{"content-length lowercase", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"content-length": "1"}, "archive_id": "a"}`, "transport-reserved header name"},
		{"user-agent header", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"User-Agent": "x"}, "archive_id": "a"}`, "transport-reserved header name"},
		{"transfer-encoding header", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"Transfer-Encoding": "chunked"}, "archive_id": "a"}`, "transport-reserved header name"},
		{"trailer header", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"Trailer": "x"}, "archive_id": "a"}`, "transport-reserved header name"},
		{"empty header name", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"": "v"}, "archive_id": "a"}`, "invalid header name"},
		{"header name with space", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"bad name": "v"}, "archive_id": "a"}`, "invalid header name"},
		{"header name with separator", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"bad(name)": "v"}, "archive_id": "a"}`, "invalid header name"},
		{"header name CRLF", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"x\r\nInjected": "v"}, "archive_id": "a"}`, "invalid header name"},
		{"header value CRLF", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"x": "a\r\nb"}, "archive_id": "a"}`, "invalid header value"},
		{"case-insensitive collision", `{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"X-Foo": "a", "x-foo": "b"}, "archive_id": "a"}`, "case-insensitive duplicate header names"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseArchiveUpload([]byte(tc.body))
			if err == nil {
				t.Fatalf("expected refusal, got success")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

// TestParseArchiveUploadCollisionDeterministic proves the collision refusal
// does not depend on Go's randomized map iteration order (N1): the same input
// must be refused identically on every run.
func TestParseArchiveUploadCollisionDeterministic(t *testing.T) {
	t.Parallel()
	body := []byte(`{"upload_url": "` + fakeUploadURL + `", "upload_headers": {"X-Foo": "a", "x-foo": "b", "X-FOO": "c"}, "archive_id": "a"}`)
	var first string
	for i := 0; i < 200; i++ {
		_, err := parseArchiveUpload(body)
		if err == nil {
			t.Fatalf("iteration %d: collision accepted", i)
		}
		if !strings.Contains(err.Error(), "case-insensitive duplicate header names") {
			t.Fatalf("iteration %d: unexpected error %q", i, err.Error())
		}
		if i == 0 {
			first = err.Error()
		} else if err.Error() != first {
			t.Fatalf("iteration %d: nondeterministic error %q vs %q", i, err.Error(), first)
		}
	}
}

func TestParseArchiveUploadEmptyHeadersAllowed(t *testing.T) {
	t.Parallel()
	up, err := parseArchiveUpload([]byte(`{"upload_url": "` + fakeUploadURL + `", "upload_headers": {}, "archive_id": "a"}`))
	if err != nil {
		t.Fatalf("empty upload_headers object rejected: %v", err)
	}
	if len(up.UploadHeaders) != 0 {
		t.Errorf("expected no headers, got %v", up.UploadHeaders)
	}
}

func TestValidHeaderName(t *testing.T) {
	t.Parallel()
	valid := []string{"x", "X-Custom_1.2", "!#$%&'*+-.^_`|~", "x-ms-blob-type", "112"}
	invalid := []string{"", "bad name", "a:b", "a@b", "a,b", "a;b", "a\\b", `a"b`, "a/b", "a[b]", "a?b", "a=b", "a{b}", "a\tb", "a\nb", "a\rb", "("}
	for _, name := range valid {
		if !validHeaderName(name) {
			t.Errorf("validHeaderName(%q) = false, want true", name)
		}
	}
	for _, name := range invalid {
		if validHeaderName(name) {
			t.Errorf("validHeaderName(%q) = true, want false", name)
		}
	}
}

func TestParseCreatedDeploymentValid(t *testing.T) {
	t.Parallel()
	for _, hardened := range []bool{true, false} {
		req := mustCreateRequest(t, hardened)
		d, err := parseCreatedDeployment([]byte(createBodyFor(req)), req)
		if err != nil {
			t.Fatalf("hardened=%v: valid create response rejected: %v", hardened, err)
		}
		if d.Name != fakeDeployName {
			t.Errorf("Name = %q", d.Name)
		}
		if d.ServiceID != "svc-fake-1" {
			t.Errorf("ServiceID = %q", d.ServiceID)
		}
		if !d.IsHardenedPresent || d.IsHardened != hardened {
			t.Errorf("IsHardened present=%v value=%v, want present=%v", d.IsHardenedPresent, d.IsHardened, hardened)
		}
		if !d.RolloutStatusPresent || d.RolloutStatusNull || d.RolloutStatus != "pending" {
			t.Errorf("RolloutStatus present=%v null=%v value=%q", d.RolloutStatusPresent, d.RolloutStatusNull, d.RolloutStatus)
		}
		if !d.RuntimePrincipalPresent || d.RuntimePrincipalNull || d.RuntimePrincipalType != "service_account" {
			t.Errorf("RuntimePrincipal present=%v null=%v value=%q", d.RuntimePrincipalPresent, d.RuntimePrincipalNull, d.RuntimePrincipalType)
		}
		if !d.ArchiveIDEchoPresent || d.ArchiveIDEcho != fakeArchiveID {
			t.Errorf("ArchiveIDEcho present=%v value=%q", d.ArchiveIDEchoPresent, d.ArchiveIDEcho)
		}
	}
}

func TestParseCreatedDeploymentRefusals(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, true)
	cases := []struct {
		name string
		body string
		want string
	}{
		{"not json", `not json`, "not valid JSON"},
		{"array", `[]`, "not valid JSON"},
		{"null", `null`, "not an object"},
		{"name absent", `{"service_id": "s", "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "name absent"},
		{"name null", `{"name": null, "service_id": "s", "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "name is null"},
		{"name empty", `{"name": "", "service_id": "s", "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "name is empty"},
		{"name mismatch", `{"name": "other-name", "service_id": "s", "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "echoes a different name"},
		{"service_id absent", `{"name": "` + fakeDeployName + `", "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "service_id absent"},
		{"service_id null", `{"name": "` + fakeDeployName + `", "service_id": null, "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "service_id is null"},
		{"is_hardened null", `{"name": "` + fakeDeployName + `", "service_id": "s", "is_hardened": null, "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "is_hardened is null"},
		{"is_hardened non-bool", `{"name": "` + fakeDeployName + `", "service_id": "s", "is_hardened": "yes", "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "is_hardened is not a boolean"},
		{"is_hardened mismatch", `{"name": "` + fakeDeployName + `", "service_id": "s", "is_hardened": false, "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "echoes a different is_hardened"},
		{"rollout_status number", `{"name": "` + fakeDeployName + `", "service_id": "s", "rollout_status": 3, "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "rollout_status is neither string nor null"},
		{"rollout_status object", `{"name": "` + fakeDeployName + `", "service_id": "s", "rollout_status": {}, "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "rollout_status is neither string nor null"},
		{"runtime_principal_type outside enum", `{"name": "` + fakeDeployName + `", "service_id": "s", "runtime_principal_type": "root", "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "outside the documented enum"},
		{"runtime_principal_type non-string", `{"name": "` + fakeDeployName + `", "service_id": "s", "runtime_principal_type": 1, "spec": {"archive_id": "` + fakeArchiveID + `"}}`, "runtime_principal_type is not a string"},
		{"spec absent", `{"name": "` + fakeDeployName + `", "service_id": "s"}`, "spec absent"},
		{"spec null", `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": null}`, "spec is null"},
		{"spec non-object", `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": "x"}`, "spec is not an object"},
		{"spec archive_id absent", `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": {}}`, "spec.archive_id absent"},
		{"spec archive_id null", `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": {"archive_id": null}}`, "spec.archive_id is null"},
		{"spec archive_id non-string", `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": {"archive_id": 5}}`, "spec.archive_id is not a string"},
		{"archive_id echo mismatch", `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": {"archive_id": "arch-OTHER"}}`, "echoes a different archive_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseCreatedDeployment([]byte(tc.body), req)
			if err == nil {
				t.Fatalf("expected refusal, got success")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

// TestParseCreatedDeploymentAbsentAndNullDistinctions keeps the present /
// null / absent distinction for the fields the published schema leaves
// optional (is_hardened, rollout_status, runtime_principal_type). The previous
// version of this test accepted a response with NO spec object at all; that
// encoded the false leniency the design review flagged (N3: the published
// schema requires spec), so a spec-carrying body is used here and missing
// spec is asserted as a refusal in TestParseCreatedDeploymentRefusals.
func TestParseCreatedDeploymentAbsentAndNullDistinctions(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, true)

	// Optional fields absent: recorded as not present, not coerced.
	body := `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": {"archive_id": "` + fakeArchiveID + `"}}`
	d, err := parseCreatedDeployment([]byte(body), req)
	if err != nil {
		t.Fatalf("response with absent optional fields rejected: %v", err)
	}
	if d.IsHardenedPresent {
		t.Errorf("is_hardened absent but recorded present")
	}
	if d.RolloutStatusPresent {
		t.Errorf("rollout_status absent but recorded present")
	}
	if d.RuntimePrincipalPresent {
		t.Errorf("runtime_principal_type absent but recorded present")
	}

	// Explicit nulls are recorded distinctly from absent.
	body = `{"name": "` + fakeDeployName + `", "service_id": "s", "rollout_status": null, "runtime_principal_type": null, "spec": {"archive_id": "` + fakeArchiveID + `"}}`
	d, err = parseCreatedDeployment([]byte(body), req)
	if err != nil {
		t.Fatalf("null-field response rejected: %v", err)
	}
	if !d.RolloutStatusPresent || !d.RolloutStatusNull {
		t.Errorf("rollout_status null not recorded distinctly: present=%v null=%v", d.RolloutStatusPresent, d.RolloutStatusNull)
	}
	if !d.RuntimePrincipalPresent || !d.RuntimePrincipalNull {
		t.Errorf("runtime_principal_type null not recorded distinctly: present=%v null=%v", d.RuntimePrincipalPresent, d.RuntimePrincipalNull)
	}
}

// TestParseCreatedDeploymentIsHardenedAbsent proves is_hardened may be absent
// (the published schema does not require it) while still being validated when
// present (mismatch refusal is in TestParseCreatedDeploymentRefusals).
func TestParseCreatedDeploymentIsHardenedAbsent(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, true)
	body := `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": {"archive_id": "` + fakeArchiveID + `"}}`
	d, err := parseCreatedDeployment([]byte(body), req)
	if err != nil {
		t.Fatalf("response without is_hardened rejected: %v", err)
	}
	if d.IsHardenedPresent {
		t.Errorf("is_hardened absent but recorded present")
	}
}

// TestParseCreatedDeploymentEchoCheckAlwaysOn replaces the original
// TestParseCreatedDeploymentEchoCheckDisabled, which encoded the false
// behavior that the archive_id echo check could be disabled (the old parser
// took a wantArchiveID string where empty disabled the check). The parser now
// takes the request itself and ALWAYS validates the echoes; this test proves
// there is no input that skips the check.
func TestParseCreatedDeploymentEchoCheckAlwaysOn(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	mismatched := `{"name": "` + fakeDeployName + `", "service_id": "s", "spec": {"archive_id": "arch-OTHER"}}`
	if _, err := parseCreatedDeployment([]byte(mismatched), req); err == nil {
		t.Errorf("archive_id echo mismatch accepted; the echo check must always be on")
	}
	nameMismatch := `{"name": "other", "service_id": "s", "spec": {"archive_id": "` + fakeArchiveID + `"}}`
	if _, err := parseCreatedDeployment([]byte(nameMismatch), req); err == nil {
		t.Errorf("name echo mismatch accepted; the echo check must always be on")
	}
}

func TestParseCreatedDeploymentUnknownFieldsIgnored(t *testing.T) {
	t.Parallel()
	req := mustCreateRequest(t, false)
	// Undocumented fields, including a hypothetical top-level "id", must be
	// ignored rather than parsed into an invented deployment ID. The body
	// carries the required spec so it is otherwise schema-valid.
	body := `{"name": "` + fakeDeployName + `", "service_id": "s", "id": "dep-invented", "unknown_field": {"a": 1}, "spec": {"archive_id": "` + fakeArchiveID + `", "extra": true}}`
	d, err := parseCreatedDeployment([]byte(body), req)
	if err != nil {
		t.Fatalf("response with unknown fields rejected: %v", err)
	}
	if d.Name != fakeDeployName || d.ServiceID != "s" {
		t.Errorf("documented fields not parsed: %+v", d)
	}
	if !d.ArchiveIDEchoPresent || d.ArchiveIDEcho != fakeArchiveID {
		t.Errorf("ArchiveIDEcho present=%v value=%q", d.ArchiveIDEchoPresent, d.ArchiveIDEcho)
	}
}

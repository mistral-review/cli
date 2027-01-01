// Package directdeploy implements the DOCUMENTED portion of the direct REST
// deployment contract evaluated in CLI issue #23, as a hypothetical client
// with strict parsers. It is deliberately NOT wired into any command:
// setup, update, prompts apply/reset, doctor, uninstall, preflight, release
// and the production deploy path continue to wrap the external Mistral CLI
// (`mistral apps deploy`), which remains the only deployment mechanism and
// keeps the `mistral login` dependency. No live validation or adoption has
// occurred; see docs/deployment-identity.md ("Direct REST deploy").
//
// Transport design (issue #23 design review): every request is sent through
// the client's Transport.RoundTrip exactly ONCE (doOnce), never through
// http.Client.Do. Client-level redirect following, cookie-jar injection,
// URL-userinfo Basic auth and Client.Timeout all live in Client.do/send
// (Go 1.27.5 src/net/http/client.go:182-184, 253-258) and are therefore
// bypassed by construction; a 3xx response comes back as an ordinary
// response and is never followed. The guarantee holds for the standard
// transport configuration; a deliberately malicious custom RoundTripper
// cannot be defended against and is out of scope. The request context and
// its timeout are owned by each call site (Uploader.Upload,
// Client.InitiateArchive, Client.CreateDeployment), so the deadline covers
// request construction, the RoundTrip AND the response-body read/close;
// doOnce never cancels it (R1).
//
// Outcome classification (ErrOutcomeUnknown): local validation refusals are
// definite errors; an already-ended context is returned directly as a
// definite not-sent error (doOnce's pre-send check, N5). A request that was
// sent can have been acted on, so transport failures, unreadable bodies, 3xx,
// 408, 5xx and every parse/echo failure after a 2xx are classified AMBIGUOUS
// via errors.Is(err, ErrOutcomeUnknown), while 4xx other than 408 is a
// definite refusal (*StatusError). Transport failures MAY be unknown even
// when no bytes were sent (connection refused, unsupported scheme) — a
// transport error cannot prove the request never arrived. Context
// cancellation/deadline keep matching through errors.Is. Nothing is retried
// automatically. Non-2xx response bodies are closed without draining (N8):
// the call site ends the context first so the transport closes the
// connection and body.Close cannot block on a held-open body. Error messages
// are built only from package-fixed strings and numeric status codes:
// response bodies, request URLs (signed upload URLs carry signature query
// strings), Location headers, raw status/header text and response values
// never appear in errors.
//
// Covered here, each point tested against loopback httptest fakes with fake,
// non-secret values:
//   - archive initiation: POST /v1/workflows/deployments/archives with
//     {"size": <bytes>}, the documented 256 MiB maximum plus caller-stricter
//     limits, and strict upload_url/upload_headers/archive_id parsing;
//   - signed upload: PUT to the returned URL with only the returned headers,
//     never Authorization/Bearer/cookie or the provisioning key, userinfo
//     refused, plain HTTP loopback-only, https otherwise, no retry;
//   - create: POST /v1/workflows/deployments with spec.archive_id,
//     dockerfile_path=deploy/docker/Dockerfile.worker, build_directory unset
//     and an explicit hardened decision, plus a fail-closed response parser
//     that requires the published spec object and validates the name,
//     is_hardened and spec.archive_id echoes against the request;
//   - deployment-block construction compatible with the existing
//     release.ReadDeploymentBlock / ValidateDeploymentBlock /
//     ReinjectDeploymentBlock contract.
//
// Documented in the public OpenAPI (https://docs.mistral.ai/openapi.yaml)
// but NOT implemented in this increment and NOT live-validated: PATCH
// /v1/workflows/deployments/{name} with spec.archive_id
// (WorkflowsWorkerSpecUpdate: "Rebuild the worker from this archive, dropping
// 'repository_url' and 'revision'", 202 response). Still UNKNOWN without an
// authorized live disposable target: bare-key create/patch permissions,
// duplicate-name/idempotency behavior, signed-URL expiry/host/signature
// guarantees (including coverage of transport-added headers), archive_id
// lifetime/retry binding, rollout phase enumeration or bounded polling,
// timeout reconciliation beyond the ambiguous classification, a stable
// deployment ID on create (the create schema carries service_id but no
// top-level id), and any packer parity (gitignore/.env/checksum equivalence
// is NOT claimed). Secret bindings, identity reconciliation, archive
// refusals and overlay staging are REUSED from internal/mistralapi,
// internal/provision/deployidentity.go, internal/release and
// internal/prompts by any future wiring — they are not reimplemented here.
package directdeploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the Mistral API base URL for initiation and create
	// calls (the signed upload host is separate and returned per-archive).
	DefaultBaseURL = "https://api.mistral.ai"

	// ArchiveInitiatePath is the documented archive-initiation endpoint.
	ArchiveInitiatePath = "/v1/workflows/deployments/archives"

	// DeploymentsPath is the documented deployment create endpoint.
	DeploymentsPath = "/v1/workflows/deployments"

	// MaxArchiveBytes is the documented maximum archive size (256 MiB, schema
	// maximum 268435456) for initiation and upload. Callers pass a stricter
	// limit where they have one; the existing release download limit
	// (200 MiB, internal/release) is independent and unchanged.
	MaxArchiveBytes = 256 << 20

	// WorkerDockerfilePath is the Dockerfile path inside this worker's release
	// archive layout. The official project-structure documentation states that
	// API deploys of the CLI scaffold layout must set dockerfile_path to
	// deploy/docker/Dockerfile.worker, with build_directory unset because the
	// archive is the whole build context.
	WorkerDockerfilePath = "deploy/docker/Dockerfile.worker"

	// maxResponseBytes bounds every response body read. Error bodies are never
	// included in returned errors regardless.
	maxResponseBytes = 4 << 20

	// apiTimeout replaces http.Client.Timeout for the API calls (doOnce
	// derives a context timeout instead).
	apiTimeout = 60 * time.Second

	// uploadTimeout replaces http.Client.Timeout for the signed upload.
	uploadTimeout = 5 * time.Minute
)

// Fixed operation labels used in errors. They are package constants, never
// URLs: signed upload URLs (with signature query strings) must never appear
// in error text.
const (
	opInitiate = "archive initiation POST " + ArchiveInitiatePath
	opCreate   = "deployment create POST " + DeploymentsPath
	opUpload   = "signed archive upload PUT"
)

// ErrOutcomeUnknown is matched (via errors.Is) by every failure whose remote
// outcome cannot be determined: the request may have reached the server and
// been acted on, so retrying blindly could duplicate a resource. Reconcile
// first (before/after deployment snapshots for creates, a freshly
// initiated archive for uploads). 4xx responses other than 408 are definite
// refusals and do NOT match this sentinel.
var ErrOutcomeUnknown = errors.New("directdeploy: outcome unknown")

// StatusError is a DEFINITE HTTP refusal: a 4xx status other than 408. The
// server refused the request, so the outcome is not ambiguous. The response
// body is deliberately excluded (it may echo secret values).
type StatusError struct {
	Op     string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("directdeploy: %s failed: status %d (response body withheld: it may contain secrets)", e.Op, e.Status)
}

// unknownError classifies an AMBIGUOUS outcome (errors.Is matches
// ErrOutcomeUnknown). Its message is built only from package-fixed strings
// and numeric status codes. Raw transport errors are never stored: their
// text can embed request URLs, Location headers or raw status-line text, so
// only context cancellation/deadline sentinels are preserved for errors.Is.
type unknownError struct {
	op     string
	status int    // HTTP status when a response was received, else 0
	reason string // package-fixed text ("transport error", ...), may be empty
	safe   error  // package-fixed parse error text, or nil
	ctxErr error  // nil, context.Canceled or context.DeadlineExceeded
}

func (e *unknownError) Error() string {
	var b strings.Builder
	b.WriteString("directdeploy: ")
	b.WriteString(e.op)
	b.WriteString(": outcome unknown")
	if e.status != 0 {
		fmt.Fprintf(&b, " (HTTP status %d)", e.status)
	}
	if e.reason != "" {
		b.WriteString(": ")
		b.WriteString(e.reason)
	}
	if e.safe != nil {
		b.WriteString(": ")
		b.WriteString(e.safe.Error())
	}
	b.WriteString(" — the request may have reached the server and been acted on; do not retry blindly, reconcile or re-initiate first")
	return b.String()
}

// Unwrap exposes only the preserved context sentinel or the package-fixed
// parse error, never a raw transport error.
func (e *unknownError) Unwrap() error {
	if e.ctxErr != nil {
		return e.ctxErr
	}
	return e.safe
}

func (e *unknownError) Is(target error) bool { return target == ErrOutcomeUnknown }

// HTTPStatus returns the HTTP status code when the ambiguous outcome included
// a response, and 0 when no response was received (transport failure).
func (e *unknownError) HTTPStatus() int { return e.status }

// unknownStatus classifies a received non-2xx status as ambiguous (3xx, 408,
// 5xx): the server received the request and may have acted on it.
func unknownStatus(op string, status int) error {
	return &unknownError{op: op, status: status}
}

// unknownCause classifies a failure with no usable response (transport error,
// unreadable body). reason is package-fixed text; cause is consulted ONLY for
// context cancellation/deadline sentinels — its text is deliberately dropped.
func unknownCause(op string, status int, reason string, cause error) error {
	e := &unknownError{op: op, status: status, reason: reason}
	switch {
	case errors.Is(cause, context.Canceled):
		e.ctxErr = context.Canceled
	case errors.Is(cause, context.DeadlineExceeded):
		e.ctxErr = context.DeadlineExceeded
	}
	return e
}

// unknownParse classifies a parse/echo refusal of a 2xx response as ambiguous:
// the resource may exist with content this package refuses to use. safeErr
// must be a package-fixed error (parse errors never echo response data).
func unknownParse(op string, status int, safeErr error) error {
	return &unknownError{op: op, status: status, safe: safeErr}
}

// classifyStatus maps a received non-2xx status to the package semantics:
// 4xx other than 408 is a definite refusal (*StatusError); 3xx, 408 and 5xx
// are ambiguous (the request may have been acted on).
func classifyStatus(op string, status int) error {
	if status >= 400 && status < 500 && status != http.StatusRequestTimeout {
		return &StatusError{Op: op, Status: status}
	}
	return unknownStatus(op, status)
}

// doOnce performs exactly one RoundTrip through the client's transport and
// returns the raw response, or the transport error. It deliberately bypasses
// http.Client.Do: redirect following, cookie-jar injection, URL-userinfo
// Basic auth and Client.Timeout enforcement all live in Client.do/send and
// are skipped; a 3xx response is returned as an ordinary response and never
// followed. The client's Transport is used when set, otherwise
// http.DefaultTransport. The guarantee holds for the standard transport
// configuration; a deliberately malicious custom RoundTripper is out of scope.
//
// Context ownership (R1/N5): the CALLER owns the request context and its
// timeout — doOnce never derives, cancels or replaces it, so the caller's
// deadline covers request construction, the RoundTrip AND the subsequent
// response-body read/close. Before sending, doOnce checks req.Context().Err()
// and returns a notSentError wrapping it: an already-ended context means the
// request is definitely NOT sent, so callers keep it a definite local
// cancellation instead of mislabeling it a remote ambiguous outcome. A bare
// context sentinel cannot be used for this signal because RoundTrip itself
// can return one (transport.go:2995 waitForAvailability).
//
// The caller owns resp.Body on success; on error the transport has already
// closed the request body.
func doOnce(client *http.Client, req *http.Request) (*http.Response, error) {
	if err := req.Context().Err(); err != nil {
		return nil, &notSentError{err: err}
	}
	rt := http.DefaultTransport
	if client != nil && client.Transport != nil {
		rt = client.Transport
	}
	return rt.RoundTrip(req)
}

// notSentError marks a failure that occurred before any bytes were sent: the
// pre-send context check in doOnce. Callers return it directly — a definite
// local cancellation — instead of classifying it as a remote ambiguous
// outcome (ErrOutcomeUnknown). It unwraps to the context sentinel so
// errors.Is(err, context.Canceled/DeadlineExceeded) keeps matching.
type notSentError struct{ err error }

func (e *notSentError) Error() string {
	return "directdeploy: request not sent: context already ended: " + e.err.Error()
}

func (e *notSentError) Unwrap() error { return e.err }

// contextCause prefers the caller's context error when the context has ended,
// so errors.Is keeps matching context.Canceled/DeadlineExceeded
// deterministically regardless of how the transport or a body read wraps its
// failure (some paths return a bare ctx.Err(), transport.go:2995; others wrap
// their own errors).
func contextCause(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

// classifySendError maps a doOnce failure: a not-sent context end stays a
// definite local error (N5); anything else is a remote-ambiguous transport
// failure. Note a transport failure MAY be unknown even when no bytes were
// sent (connection refused, unsupported scheme): a transport error cannot
// prove the request never arrived, so the conservative classification stands.
func classifySendError(ctx context.Context, op string, err error) error {
	var notSent *notSentError
	if errors.As(err, &notSent) {
		return err
	}
	return unknownCause(op, 0, "transport error", contextCause(ctx, err))
}

// refuseUserinfo rejects URLs carrying user:password@host information.
// Credentials must never be embedded in URLs; the check text is fixed and
// never echoes the userinfo. Called at parse time, in Upload, and on the API
// request URLs before sending.
func refuseUserinfo(u *url.URL) error {
	if u != nil && u.User != nil {
		return errors.New("directdeploy: URL userinfo (user:password@host) is refused; credentials must never be embedded in URLs")
	}
	return nil
}

// isLoopbackHost reports whether host (a bare hostname without port or
// brackets) is a loopback name or address: "localhost" (any case), or an IP
// in 127.0.0.0/8 or ::1.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateUploadURL enforces the signed-upload URL policy at send time:
// absolute http(s) URL with a host, no userinfo, https required unless
// AllowPlainHTTP — and plain HTTP is loopback-only even when the flag is set.
func validateUploadURL(u *url.URL, allowPlainHTTP bool) error {
	if u == nil || u.Host == "" {
		return errors.New("directdeploy: signed upload URL must be absolute with a host")
	}
	if err := refuseUserinfo(u); err != nil {
		return err
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if !allowPlainHTTP {
			return errors.New("directdeploy: signed upload URL must be https (plain HTTP is loopback-fake only)")
		}
		if !isLoopbackHost(u.Hostname()) {
			return errors.New("directdeploy: plain-HTTP signed upload URLs are refused outside loopback hosts even when AllowPlainHTTP is set")
		}
		return nil
	default:
		return errors.New("directdeploy: signed upload URL scheme must be http or https")
	}
}

// Client performs the api.mistral.ai calls of the hypothetical direct flow
// (archive initiation and deployment create). It holds the API key for those
// calls only; the key never reaches the signed upload host because Upload is
// a method of Uploader, which holds no key material. The key is never logged.
// The HTTP client's Transport is used when set (http.DefaultTransport
// otherwise); its Jar, CheckRedirect and Timeout are not consulted (doOnce).
type Client struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
}

// Uploader performs the signed archive upload. It intentionally holds NO API
// key or credential material: the only headers it ever sends are the ones the
// initiation response returned (plus what the standard transport itself
// writes: Host, Content-Length and possibly Accept-Encoding — see Upload).
// The HTTP client's Transport is used when set; its Jar, CheckRedirect and
// Timeout are not consulted (doOnce).
type Uploader struct {
	HTTP *http.Client
	// AllowPlainHTTP permits plain-HTTP signed upload URLs, and only for
	// loopback hosts (localhost, 127.0.0.0/8, ::1). It exists for loopback
	// httptest fakes; production must leave it false so signed URLs are
	// required to be https.
	AllowPlainHTTP bool
}

// ArchiveUpload is the strictly parsed initiation response: the signed upload
// URL, the exact headers to send with the PUT, and the archive ID to reference
// in the create request.
type ArchiveUpload struct {
	UploadURL     string
	UploadHeaders http.Header
	ArchiveID     string
}

// InitiateArchive POSTs the documented initiation body {"size": <bytes>} to
// ArchiveInitiatePath and strictly parses the response. size must be positive
// and within maxBytes; maxBytes must be in (0, MaxArchiveBytes] — callers pass
// their stricter local limit.
//
// Timeout ownership (R1): the caller-derived context below covers request
// construction, the RoundTrip AND the response-body read/close, so delayed or
// large valid bodies succeed; doOnce never cancels it.
//
// Classification (N5): local validation refusals above are definite errors.
// An already-ended context is returned directly as a definite not-sent error
// (doOnce's pre-send check). Transport failures are classified with
// ErrOutcomeUnknown — they MAY be unknown even when no bytes were sent
// (connection refused, unsupported scheme), because a transport error cannot
// prove the request never arrived. Once the POST is sent, every failure —
// unreadable body, 3xx, 408, 5xx, parse refusal — is ambiguous because the
// endpoint can create an archive resource. No retry is attempted.
func (c *Client) InitiateArchive(ctx context.Context, size, maxBytes int64) (*ArchiveUpload, error) {
	if size <= 0 {
		return nil, fmt.Errorf("directdeploy: archive size must be positive, got %d", size)
	}
	if maxBytes <= 0 || maxBytes > MaxArchiveBytes {
		return nil, fmt.Errorf("directdeploy: maxBytes %d outside (0, %d]", maxBytes, MaxArchiveBytes)
	}
	if size > maxBytes {
		return nil, fmt.Errorf("directdeploy: archive size %d exceeds limit %d", size, maxBytes)
	}
	if c.APIKey == "" {
		return nil, errors.New("directdeploy: MISTRAL_API_KEY is not set")
	}
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	payload, err := json.Marshal(map[string]int64{"size": size})
	if err != nil {
		return nil, fmt.Errorf("directdeploy: encode initiation body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+ArchiveInitiatePath, bytes.NewReader(payload))
	if err != nil {
		// Fixed text: the parse error would echo the URL.
		return nil, errors.New("directdeploy: build initiation request: invalid URL")
	}
	if err := refuseUserinfo(req.URL); err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := doOnce(c.HTTP, req)
	if err != nil {
		return nil, classifySendError(ctx, opInitiate, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// N8: close WITHOUT draining. Ending the context first makes the
		// transport close the connection (readLoop watches ctx.Done(),
		// transport.go:2646-2650), so body.Close's internal drain aborts
		// instead of blocking on a held-open body. The deferred Close and
		// cancel are then no-ops.
		cancel()
		_ = resp.Body.Close()
		return nil, classifyStatus(opInitiate, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, unknownCause(opInitiate, resp.StatusCode, "response body unreadable", contextCause(ctx, err))
	}
	up, err := parseArchiveUpload(body)
	if err != nil {
		return nil, unknownParse(opInitiate, resp.StatusCode, err)
	}
	return up, nil
}

// Upload PUTs the archive bytes to the signed URL returned by initiation,
// sending ONLY the headers that response returned (re-validated here so a
// hand-constructed ArchiveUpload cannot bypass the parse-time refusals). It
// never sets Authorization, Cookie or any credential header and holds no key
// material, so the provisioning key cannot reach the signed host. The request
// goes through doOnce: redirects are never followed regardless of the
// client's policies, and any non-2xx status is an error classified by
// classifyStatus. No retry is attempted: a transport failure mid-upload has
// an UNKNOWN outcome (the host may have received bytes) and is classified
// with ErrOutcomeUnknown, directing re-initiation of a fresh archive because
// archive_id lifetime and retry binding are undocumented.
//
// Timeout ownership (R1) and body handling (N8): the caller-derived context
// covers request construction, the RoundTrip and the body close. The upload
// response body is never read — no drain for connection reuse — and the
// context is ended before Close so body.Close cannot block on a held-open
// body (its internal drain aborts when the transport closes the connection,
// transport.go:2646-2650).
//
// Classification (N5): local validation refusals (size, URL policy, userinfo,
// header re-validation) are definite errors. An already-ended context is
// returned directly as a definite not-sent error. Transport failures are
// classified with ErrOutcomeUnknown — they MAY be unknown even when no bytes
// were sent, because a transport error cannot prove the request never
// arrived.
//
// Header-set honesty: the package adds no headers itself and suppresses the
// transport's default User-Agent (a present-but-blank value is not sent,
// Go 1.27.5 src/net/http/request.go:700-704). The standard transport still
// writes Host and Content-Length from the request fields and may add
// Accept-Encoding: gzip (src/net/http/transport.go:3027-3044, not suppressible
// via request headers); whether the signed host's signature covers
// transport-written headers is a live-validation unknown, so no byte-identical
// header set is claimed. Transport-level nuance: Go's transport never retries
// on a fresh connection (shouldRetryRequest returns false when the connection
// is not reused, src/net/http/transport.go:858-867).
func (u *Uploader) Upload(ctx context.Context, upload *ArchiveUpload, body io.Reader, size int64) error {
	if upload == nil {
		return errors.New("directdeploy: nil archive upload")
	}
	if size <= 0 || size > MaxArchiveBytes {
		return fmt.Errorf("directdeploy: upload size %d outside (0, %d]", size, MaxArchiveBytes)
	}
	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	parsed, err := url.Parse(upload.UploadURL)
	if err != nil {
		// Fixed text: the parse error would echo the URL.
		return errors.New("directdeploy: invalid signed upload URL")
	}
	if err := validateUploadURL(parsed, u.AllowPlainHTTP); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, upload.UploadURL, body)
	if err != nil {
		return errors.New("directdeploy: build signed upload request: invalid URL")
	}
	req.ContentLength = size
	// ONLY the returned headers (canonicalized at parse time; direct
	// assignment preserves them). validateUploadHeader is re-applied here so
	// a hand-constructed ArchiveUpload cannot bypass the credential-like and
	// transport-reserved refusals enforced at parse time.
	for name, values := range upload.UploadHeaders {
		for _, value := range values {
			if err := validateUploadHeader(name, value); err != nil {
				return err
			}
		}
		req.Header[name] = append([]string(nil), values...)
	}
	// Suppress the transport's default User-Agent so the signed header set
	// stays minimal (request.go:700-704: a present-but-blank value is not
	// sent). Accept-Encoding may still be added by the transport — documented
	// above, not claimed away.
	req.Header["User-Agent"] = []string{""}
	resp, err := doOnce(u.HTTP, req)
	if err != nil {
		return classifySendError(ctx, opUpload, err)
	}
	defer func() { _ = resp.Body.Close() }()
	// N8: never read the upload response body. End the context first so the
	// transport closes the connection and body.Close's internal drain aborts
	// instead of blocking on a held-open body; the deferred Close and cancel
	// are then no-ops.
	cancel()
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return classifyStatus(opUpload, resp.StatusCode)
	}
	return nil
}

// CreateRequest is the documented create body for an archive-source
// deployment (CreateDeploymentRequest in the public OpenAPI). Hardened is
// always serialized: an explicit decision, never a silent default, because
// the published schema default (false) and the Studio-default description
// contradict. build_directory is deliberately absent from the serialized
// shape (no such field exists) because the documented contract requires it
// to be unset when archive_id is used.
type CreateRequest struct {
	Name     string     `json:"name"`
	Hardened bool       `json:"hardened"`
	Spec     CreateSpec `json:"spec"`
}

// CreateSpec is the documented worker spec input for an archive source
// (DeploymentWorkerSpecInput): the archive is the whole build context, so
// dockerfile_path is relative to its root and build_directory must be unset.
type CreateSpec struct {
	ArchiveID      string `json:"archive_id"`
	DockerfilePath string `json:"dockerfile_path"`
}

// NewCreateRequest builds the create body for this worker's archive layout.
// hardened is an EXPLICIT decision: the published schema defaults it to false
// while other documentation describes Studio-created deployments as hardened
// by default, so this package never relies on either default — the caller must
// choose. requested_roles is deliberately omitted: the documented default
// (workflow_executor only) matches this worker's service-account model, and
// any additional role would be an explicit product decision requiring live
// validation of grantability for a bare key.
func NewCreateRequest(name, archiveID string, hardened bool) (*CreateRequest, error) {
	if name == "" {
		return nil, errors.New("directdeploy: deployment name is required")
	}
	if archiveID == "" {
		return nil, errors.New("directdeploy: archive_id is required")
	}
	return &CreateRequest{
		Name:     name,
		Hardened: hardened,
		Spec: CreateSpec{
			ArchiveID:      archiveID,
			DockerfilePath: WorkerDockerfilePath,
		},
	}, nil
}

// CreateDeployment POSTs the create body to DeploymentsPath and strictly
// parses the response against the request (name, is_hardened and
// spec.archive_id echoes must match; the published spec object is required).
//
// Timeout ownership (R1): the caller-derived context below covers request
// construction, the RoundTrip AND the response-body read/close, so delayed or
// large valid bodies succeed; doOnce never cancels it.
//
// Classification (N5): local validation refusals are definite errors. An
// already-ended context is returned directly as a definite not-sent error
// (doOnce's pre-send check). Transport failures are classified with
// ErrOutcomeUnknown — they MAY be unknown even when no bytes were sent,
// because a transport error cannot prove the request never arrived. Once the
// POST is sent, every failure — unreadable body, 3xx, 408, 5xx, or any
// parse/echo failure after a 2xx — is ambiguous, because the deployment may
// already exist; 4xx other than 408 is a definite refusal. No retry is
// attempted: duplicate-name and idempotency behavior is undocumented, so an
// ambiguous create must be reconciled through the existing before/after
// snapshot reconciliation (internal/provision/deployidentity.go) rather than
// replayed. PATCH archive-update is documented in the public OpenAPI
// (WorkflowsWorkerSpecUpdate.archive_id) but deliberately NOT implemented in
// this increment and not live-validated.
func (c *Client) CreateDeployment(ctx context.Context, req *CreateRequest) (*CreatedDeployment, error) {
	if req == nil {
		return nil, errors.New("directdeploy: nil create request")
	}
	if c.APIKey == "" {
		return nil, errors.New("directdeploy: MISTRAL_API_KEY is not set")
	}
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("directdeploy: encode create body: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+DeploymentsPath, bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("directdeploy: build create request: invalid URL")
	}
	if err := refuseUserinfo(httpReq.URL); err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := doOnce(c.HTTP, httpReq)
	if err != nil {
		return nil, classifySendError(ctx, opCreate, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// N8: close WITHOUT draining — end the context first so the
		// transport closes the connection and body.Close's internal drain
		// aborts instead of blocking on a held-open body (see InitiateArchive).
		cancel()
		_ = resp.Body.Close()
		return nil, classifyStatus(opCreate, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, unknownCause(opCreate, resp.StatusCode, "response body unreadable", contextCause(ctx, err))
	}
	created, err := parseCreatedDeployment(body, req)
	if err != nil {
		return nil, unknownParse(opCreate, resp.StatusCode, err)
	}
	return created, nil
}

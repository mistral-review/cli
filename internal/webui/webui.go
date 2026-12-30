// Package webui is the embedded local web assistant. It listens on the
// loopback interface only (127.0.0.1, random port) and implements the
// provision.UI and provision.Browser interfaces.
//
// Security model:
//   - loopback bind only; the Host header must match the listener address
//     exactly (DNS-rebinding protection);
//   - every state-changing request requires the per-session random token
//     (256 bits) and, when present, an Origin header matching the server
//     origin (CSRF protection);
//   - every rendered prompt carries a unique random identifier; form
//     submissions must present the identifier of the currently pending
//     prompt, so stale, repeated or out-of-order submissions (double
//     clicks, multiple tabs, reload/back) never advance a different
//     confirmation. The abort form carries the same identifier when a
//     prompt is pending;
//   - the GitHub manifest callback state is random, single-use, expiring
//     after one hour and compared in constant time;
//   - strict CSP (no scripts, no external resources), nosniff,
//     same-origin referrer policy, frame-ancestors 'none';
//   - no credential value is ever rendered into a page: the assistant only
//     talks to the loopback server, and the engine talks directly to
//     api.github.com / api.mistral.ai. Credentials are never transmitted to
//     the project site or any third party;
//   - the pages are plain HTML forms: fully keyboard accessible, no
//     JavaScript required.
package webui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/provision"
)

//go:embed templates
var templatesFS embed.FS

// ErrStateExpired is returned when a manifest callback state has expired.
var ErrStateExpired = errors.New("webui: manifest state expired")

// ErrStateInvalid is returned when a manifest callback state is unknown,
// already used or mismatched.
var ErrStateInvalid = errors.New("webui: invalid or already-used manifest state")

const (
	maxLogLines = 200
	maxLogLine  = 500
)

// prompt is one blocking interaction request from the engine.
type prompt struct {
	// id uniquely identifies this prompt instance. It is rendered into the
	// form as a hidden field and validated on submission: a form that
	// presents a different id than the currently pending prompt is stale
	// (double click, another tab, reload/back) and is rejected without
	// consuming the pending prompt.
	id           string
	kind         string // "confirm", "ask", "manual"
	message      string
	defaultValue string
	manual       *provision.ManualStep
	reply        chan promptReply
}

type promptReply struct {
	confirmed bool
	value     string
}

// recoveryReason identifies why a submission was refused, for the recovery
// page. It never carries user input or sensitive values.
type recoveryReason string

const (
	recoveryBadToken   recoveryReason = "bad_token"
	recoveryBadOrigin  recoveryReason = "bad_origin"
	recoveryStalePrompt recoveryReason = "stale_prompt"
	recoveryNoPrompt   recoveryReason = "no_prompt"
	recoveryBadForm    recoveryReason = "bad_form"
)

type manifestEntry struct {
	value     string
	expiresAt time.Time
	codeCh    chan string
	// delivered records that the single callback delivery already happened.
	// The entry stays registered until WaitForManifestCode consumes the code
	// or abandons the wait, so a callback that arrives before the wait still
	// delivers exactly once.
	delivered bool
}

type registration struct {
	manifestJSON string
	state        string
	creationURL  string
}

// StepView is one step row on the status page.
type StepView struct {
	ID     string
	Status string
}

// Server is the loopback web assistant.
type Server struct {
	mu         sync.Mutex
	ln         net.Listener
	baseURL    string
	token      string
	pending    *prompt
	logLines   []string
	states     map[string]*manifestEntry
	regs       map[string]*registration
	statusFunc func() []StepView
	openFunc   func(url string) error
	abortFunc  func()
	now        func() time.Time
	closed     chan struct{}
	closeOnce  sync.Once
	templates  *template.Template
}

// New starts a loopback listener on a random port and returns the server.
// The listener is bound to 127.0.0.1 only.
func New() (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("webui: loopback listen: %w", err)
	}
	tokenBuf := make([]byte, 32)
	if _, err := rand.Read(tokenBuf); err != nil {
		ln.Close()
		return nil, fmt.Errorf("webui: generate session token: %w", err)
	}
	tmpl, err := template.ParseFS(templatesFS, "templates/*.html")
	if err != nil {
		ln.Close()
		return nil, fmt.Errorf("webui: parse templates: %w", err)
	}
	s := &Server{
		ln:        ln,
		baseURL:   "http://" + ln.Addr().String(),
		token:     hex.EncodeToString(tokenBuf),
		states:    map[string]*manifestEntry{},
		regs:      map[string]*registration{},
		now:       time.Now,
		closed:    make(chan struct{}),
		templates: tmpl,
	}
	return s, nil
}

// SetStatusFunc installs the status provider for the home page.
func (s *Server) SetStatusFunc(f func() []StepView) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statusFunc = f
}

// SetOpenFunc installs the browser opener (injectable for tests).
func (s *Server) SetOpenFunc(f func(url string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.openFunc = f
}

// SetAbortFunc installs the abort handler called by the "Abort setup" button.
// It typically cancels the setup context: the current step stays resumable.
func (s *Server) SetAbortFunc(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.abortFunc = f
}

// SetNow overrides the clock (tests).
func (s *Server) SetNow(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
}

// URL returns the loopback base URL of the assistant.
func (s *Server) URL() string { return s.baseURL }

// Token returns the session token (used by tests; never rendered to third parties).
func (s *Server) Token() string { return s.token }

// Start serves HTTP in a background goroutine.
func (s *Server) Start() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleHome)
	mux.HandleFunc("/api/respond", s.handleRespond)
	mux.HandleFunc("/api/abort", s.handleAbort)
	mux.HandleFunc("/github/manifest/register", s.handleRegister)
	mux.HandleFunc("/github/manifest/callback", s.handleCallback)
	srv := &http.Server{
		Handler:           s.secure(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = srv.Serve(s.ln)
	}()
}

// Close shuts the assistant down and fails any pending prompt.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.closed)
		s.ln.Close()
		s.mu.Lock()
		if s.pending != nil {
			p := s.pending
			s.pending = nil
			p.reply <- promptReply{}
		}
		s.mu.Unlock()
	})
}

// ---------------------------------------------------------------------------
// provision.UI implementation
// ---------------------------------------------------------------------------

// Confirm implements provision.UI.
func (s *Server) Confirm(ctx context.Context, message string) (bool, error) {
	reply, err := s.ask(ctx, &prompt{kind: "confirm", message: message, reply: make(chan promptReply, 1)})
	if err != nil {
		return false, err
	}
	return reply.confirmed, nil
}

// Ask implements provision.UI.
func (s *Server) Ask(ctx context.Context, message, defaultValue string) (string, error) {
	reply, err := s.ask(ctx, &prompt{kind: "ask", message: message, defaultValue: defaultValue, reply: make(chan promptReply, 1)})
	if err != nil {
		return "", err
	}
	return reply.value, nil
}

// Show implements provision.UI. Messages are appended to the visible log.
func (s *Server) Show(ctx context.Context, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, line := range strings.Split(strings.TrimRight(message, "\n"), "\n") {
		if len(line) > maxLogLine {
			line = line[:maxLogLine] + "..."
		}
		s.logLines = append(s.logLines, line)
	}
	if len(s.logLines) > maxLogLines {
		s.logLines = s.logLines[len(s.logLines)-maxLogLines:]
	}
}

// Manual implements provision.UI.
func (s *Server) Manual(ctx context.Context, step provision.ManualStep) error {
	st := step
	_, err := s.ask(ctx, &prompt{kind: "manual", manual: &st, reply: make(chan promptReply, 1)})
	return err
}

// Fail implements provision.UI.
func (s *Server) Fail(ctx context.Context, err error) {
	s.Show(ctx, "ERROR: "+err.Error())
}

func (s *Server) ask(ctx context.Context, p *prompt) (promptReply, error) {
	// Generate a unique identifier for this prompt instance. Rendered into
	// the form as a hidden field, it lets the server distinguish the current
	// prompt from stale forms (double clicks, other tabs, reload/back).
	idBuf := make([]byte, 16)
	if _, err := rand.Read(idBuf); err != nil {
		return promptReply{}, fmt.Errorf("webui: generate prompt id: %w", err)
	}
	p.id = hex.EncodeToString(idBuf)
	s.mu.Lock()
	if s.pending != nil {
		s.mu.Unlock()
		return promptReply{}, fmt.Errorf("webui: another prompt is already pending")
	}
	s.pending = p
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.pending == p {
			s.pending = nil
		}
		s.mu.Unlock()
	}()
	select {
	case reply := <-p.reply:
		return reply, nil
	case <-ctx.Done():
		return promptReply{}, ctx.Err()
	case <-s.closed:
		return promptReply{}, fmt.Errorf("webui: assistant closed")
	}
}

// ---------------------------------------------------------------------------
// provision.Browser implementation
// ---------------------------------------------------------------------------

// Open implements provision.Browser.
func (s *Server) Open(u string) error {
	s.mu.Lock()
	f := s.openFunc
	s.mu.Unlock()
	if f == nil {
		return nil
	}
	return f(u)
}

// CallbackURL implements provision.Browser.
func (s *Server) CallbackURL() string { return s.baseURL + "/github/manifest/callback" }

// RegisterManifestState implements provision.Browser. The state is
// single-use and expires at the given time.
func (s *Server) RegisterManifestState(state string, expiresAt time.Time) error {
	if state == "" {
		return fmt.Errorf("webui: empty manifest state")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.states[state] = &manifestEntry{value: state, expiresAt: expiresAt, codeCh: make(chan string, 1)}
	return nil
}

// WaitForManifestCode implements provision.Browser. It blocks until the
// callback delivers a code, the context ends, or the state expires. The
// delivery may happen before this wait starts: the entry stays registered
// until the code is consumed here or the wait is abandoned, and every exit
// path removes the entry exactly once.
func (s *Server) WaitForManifestCode(ctx context.Context, state string) (string, error) {
	s.mu.Lock()
	entry, ok := s.states[state]
	now := s.now()
	s.mu.Unlock()
	if !ok {
		return "", ErrStateInvalid
	}
	wait := entry.expiresAt.Sub(now)
	if wait <= 0 {
		s.forgetManifestState(state, entry)
		return "", ErrStateExpired
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case code := <-entry.codeCh:
		s.forgetManifestState(state, entry)
		return code, nil
	case <-ctx.Done():
		s.forgetManifestState(state, entry)
		return "", ctx.Err()
	case <-timer.C:
		s.forgetManifestState(state, entry)
		return "", ErrStateExpired
	case <-s.closed:
		s.forgetManifestState(state, entry)
		return "", fmt.Errorf("webui: assistant closed")
	}
}

// forgetManifestState removes the entry when it is still the registered one,
// so a stale waiter never drops a re-registered state.
func (s *Server) forgetManifestState(state string, entry *manifestEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states[state] == entry {
		delete(s.states, state)
	}
}

// RegistrationURL implements provision.Browser. It stores the registration
// page content and returns its loopback URL.
func (s *Server) RegistrationURL(manifest github.Manifest, state, creationURL string) (string, error) {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", err
	}
	idBuf := make([]byte, 16)
	if _, err := rand.Read(idBuf); err != nil {
		return "", err
	}
	id := hex.EncodeToString(idBuf)
	s.mu.Lock()
	s.regs[id] = &registration{manifestJSON: string(data), state: state, creationURL: creationURL}
	s.mu.Unlock()
	return s.baseURL + "/github/manifest/register?id=" + id, nil
}

// ---------------------------------------------------------------------------
// HTTP handlers
// ---------------------------------------------------------------------------

// secure wraps the mux with Host validation and security headers.
func (s *Server) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != s.ln.Addr().String() {
			http.Error(w, "forbidden: unexpected Host header", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https://github.com; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// same-origin (not no-referrer): a native form POST from the assistant
		// page to itself must carry a matching Origin header. Under no-referrer
		// some browsers send "Origin: null" on form submissions, which the CSRF
		// check rightly rejects — locking out legitimate users. same-origin
		// still prevents any referrer leakage to third-party sites.
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

type homeData struct {
	BaseURL string
	Token   string
	Steps   []StepView
	Pending *pendingView
	Log     []string
}

type pendingView struct {
	ID           string
	Kind         string
	Message      string
	DefaultValue string
	Manual       *provision.ManualStep
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	data := homeData{BaseURL: s.baseURL, Token: s.token, Log: append([]string(nil), s.logLines...)}
	if s.statusFunc != nil {
		data.Steps = s.statusFunc()
	}
	if s.pending != nil {
		pv := &pendingView{
			ID:           s.pending.id,
			Kind:         s.pending.kind,
			Message:      s.pending.message,
			DefaultValue: s.pending.defaultValue,
			Manual:       s.pending.manual,
		}
		data.Pending = pv
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.templates.ExecuteTemplate(w, "home.html", data); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

func (s *Server) handleRespond(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/respond" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if reason := s.actionRequestFailure(r); reason != "" {
		s.renderRecovery(w, reason)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderRecovery(w, recoveryBadForm)
		return
	}
	promptID := r.Form.Get("prompt_id")
	answer := r.Form.Get("answer")
	value := r.Form.Get("value")
	s.mu.Lock()
	p := s.pending
	switch {
	case p == nil:
		// No prompt is pending: nothing to consume, nothing to advance.
		s.mu.Unlock()
		s.renderRecovery(w, recoveryNoPrompt)
		return
	case subtle.ConstantTimeCompare([]byte(promptID), []byte(p.id)) != 1:
		// Stale, repeated or out-of-order submission: the form presents a
		// prompt identifier that does not match the currently pending prompt
		// (double click, another tab, reload/back). Reject without consuming
		// the pending prompt so the legitimate form can still be submitted.
		s.mu.Unlock()
		s.renderRecovery(w, recoveryStalePrompt)
		return
	default:
		// Valid submission for the currently pending prompt: consume it.
		s.pending = nil
		s.mu.Unlock()
	}
	p.reply <- promptReply{confirmed: answer == "yes", value: value}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// actionRequestFailure returns the reason a state-changing request is
// refused, or "" when it is valid. It enforces the session token and the
// Origin header.
func (s *Server) actionRequestFailure(r *http.Request) recoveryReason {
	token := r.Header.Get("X-Mistral-Review-Token")
	if token == "" {
		token = r.FormValue("token")
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) != 1 {
		return recoveryBadToken
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.baseURL {
		return recoveryBadOrigin
	}
	return ""
}

// renderRecovery serves a usable, non-sensitive recovery page after a
// refused submission. It never echoes tokens, credentials, submitted values
// or sensitive headers — only a fixed reason string and a link back to the
// current setup step.
func (s *Server) renderRecovery(w http.ResponseWriter, reason recoveryReason) {
	status := http.StatusForbidden
	if reason == recoveryStalePrompt || reason == recoveryNoPrompt {
		status = http.StatusConflict
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	data := struct {
		BaseURL string
		Reason  string
	}{
		BaseURL: s.baseURL,
		Reason:  string(reason),
	}
	if err := s.templates.ExecuteTemplate(w, "recovery.html", data); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

// handleAbort implements the explicit refusal path: the user aborts the
// running setup from the assistant page. The engine context is cancelled and
// the current step remains resumable. When a prompt is pending, the form must
// present its identifier: an abort submitted from a stale page (double click,
// another tab, reload/back) is refused without side effects.
func (s *Server) handleAbort(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/abort" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if reason := s.actionRequestFailure(r); reason != "" {
		s.renderRecovery(w, reason)
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderRecovery(w, recoveryBadForm)
		return
	}
	promptID := r.Form.Get("prompt_id")
	s.mu.Lock()
	if s.pending != nil && subtle.ConstantTimeCompare([]byte(promptID), []byte(s.pending.id)) != 1 {
		// Stale abort: the page this form was rendered from no longer
		// reflects the current prompt. Refuse without side effects.
		s.mu.Unlock()
		s.renderRecovery(w, recoveryStalePrompt)
		return
	}
	f := s.abortFunc
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if f == nil {
		fmt.Fprintln(w, "no abort handler installed")
		return
	}
	go f()
	fmt.Fprintln(w, "abort requested; the current step will stop and stay resumable. You can close this page.")
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("id")
	s.mu.Lock()
	reg, ok := s.regs[id]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "unknown registration page", http.StatusNotFound)
		return
	}
	data := struct {
		ActionURL    string
		ManifestJSON string
	}{
		ActionURL:    reg.creationURL + "?state=" + url.QueryEscape(reg.state),
		ManifestJSON: reg.manifestJSON,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.templates.ExecuteTemplate(w, "register.html", data); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

func (s *Server) handleCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	code := r.URL.Query().Get("code")
	stateParam := r.URL.Query().Get("state")
	s.mu.Lock()
	entry, ok := s.states[stateParam]
	if ok {
		// Constant-time comparison of the presented state against the stored
		// value.
		if subtle.ConstantTimeCompare([]byte(stateParam), []byte(entry.value)) != 1 {
			ok = false
		}
	}
	if ok && s.now().After(entry.expiresAt) {
		delete(s.states, stateParam)
		ok = false
	}
	if ok && entry.delivered {
		// Duplicate or replay: the single delivery already happened.
		ok = false
	}
	var errMsg string
	switch {
	case !ok:
		errMsg = "invalid, expired or already-used state"
	case code == "":
		// A callback without a code (for example the user denied on GitHub)
		// is refused without consuming the state: a correct callback can
		// still deliver until the state expires.
		errMsg = "missing code"
	default:
		// Single delivery, marked and sent while holding the lock: the
		// channel is buffered (cap 1) and this is its only send, so it never
		// blocks. The entry stays registered until WaitForManifestCode
		// consumes the code or abandons the wait, so a callback that arrives
		// before the wait still delivers.
		entry.delivered = true
		entry.codeCh <- code
	}
	s.mu.Unlock()
	if errMsg != "" {
		http.Error(w, errMsg, http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.templates.ExecuteTemplate(w, "callback.html", struct{ BaseURL string }{BaseURL: s.baseURL}); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

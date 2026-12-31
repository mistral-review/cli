package webui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/state"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	s, err := New()
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	s.Start()
	t.Cleanup(s.Close)
	return s
}

func TestBindsLoopbackOnly(t *testing.T) {
	s := newTestServer(t)
	addr := s.ln.Addr().String()
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Errorf("listener address = %q, want 127.0.0.1:port", addr)
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		t.Errorf("listener IP %q is not loopback", host)
	}
}

func TestHostHeaderValidation(t *testing.T) {
	s := newTestServer(t)
	req, _ := http.NewRequest(http.MethodGet, s.URL()+"/", nil)
	req.Host = "evil.example.com"
	client := &http.Client{}
	r, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Errorf("evil Host status = %d, want 403", r.StatusCode)
	}
}

func TestSecurityHeaders(t *testing.T) {
	s := newTestServer(t)
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "frame-ancestors 'none'", "form-action 'self' https://github.com"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q: %s", want, csp)
		}
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing nosniff")
	}
	if resp.Header.Get("Referrer-Policy") != "same-origin" {
		t.Errorf("Referrer-Policy = %q, want same-origin", resp.Header.Get("Referrer-Policy"))
	}
}

func TestRespondRequiresTokenAndOrigin(t *testing.T) {
	s := newTestServer(t)
	// Start a pending confirm.
	confirmResult := make(chan bool, 1)
	go func() {
		ok, _ := s.Confirm(context.Background(), "Proceed?")
		confirmResult <- ok
	}()
	waitForPending(t, s)
	promptID := pendingPromptID(t, s)

	noRedirect := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	post := func(token, origin string) *http.Response {
		form := url.Values{"answer": {"yes"}, "prompt_id": {promptID}}
		if token != "" {
			form.Set("token", token)
		}
		req, _ := http.NewRequest(http.MethodPost, s.URL()+"/api/respond", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// No token.
	if resp := post("", ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("no token status = %d", resp.StatusCode)
	}
	// Wrong token.
	if resp := post("wrong", ""); resp.StatusCode != http.StatusForbidden {
		t.Errorf("wrong token status = %d", resp.StatusCode)
	}
	// Good token but evil origin.
	if resp := post(s.Token(), "https://evil.example.com"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("evil origin status = %d", resp.StatusCode)
	}
	// Good token + good origin (or no origin header at all).
	resp := post(s.Token(), s.URL())
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("valid respond status = %d, want 303", resp.StatusCode)
	}
	resp.Body.Close()
	select {
	case ok := <-confirmResult:
		if !ok {
			t.Error("confirm should be true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("confirm never answered")
	}
}

func TestAskFlowViaHTTP(t *testing.T) {
	s := newTestServer(t)
	askResult := make(chan string, 1)
	go func() {
		v, _ := s.Ask(context.Background(), "Your name?", "default-name")
		askResult <- v
	}()
	waitForPending(t, s)
	promptID := pendingPromptID(t, s)

	// The home page renders the prompt with its default value and a label.
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	for _, want := range []string{"Your name?", `value="default-name"`, `for="answer-value"`, "Abort setup", `name="prompt_id" value="` + promptID + `"`} {
		if !strings.Contains(html, want) {
			t.Errorf("home page missing %q", want)
		}
	}

	form := url.Values{"answer": {"yes"}, "value": {"octocat"}, "token": {s.Token()}, "prompt_id": {promptID}}
	resp, err = http.PostForm(s.URL()+"/api/respond", form)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	select {
	case v := <-askResult:
		if v != "octocat" {
			t.Errorf("ask result = %q", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ask never answered")
	}
}

func TestManifestCallbackSingleUseState(t *testing.T) {
	s := newTestServer(t)
	state := "test-state-abc123"
	if err := s.RegisterManifestState(state, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Wrong state.
	resp, err := http.Get(s.URL() + "/github/manifest/callback?code=x&state=wrong")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("wrong state status = %d", resp.StatusCode)
	}

	// Correct state delivers the code to WaitForManifestCode.
	codeCh := make(chan string, 1)
	go func() {
		code, err := s.WaitForManifestCode(context.Background(), state)
		if err != nil {
			t.Errorf("wait: %v", err)
		}
		codeCh <- code
	}()
	resp, err = http.Get(s.URL() + "/github/manifest/callback?code=secret-code-123&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("callback status = %d", resp.StatusCode)
	}
	// The code must never be rendered in the response page.
	if strings.Contains(string(body), "secret-code-123") {
		t.Error("callback page leaks the code")
	}
	select {
	case code := <-codeCh:
		if code != "secret-code-123" {
			t.Errorf("delivered code = %q", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("code never delivered")
	}

	// Single-use: the same state is rejected on reuse.
	resp, err = http.Get(s.URL() + "/github/manifest/callback?code=again&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("reused state status = %d, want 400", resp.StatusCode)
	}
}

func TestManifestCallbackExpiredState(t *testing.T) {
	s := newTestServer(t)
	s.SetNow(func() time.Time { return time.Now().Add(2 * time.Hour) })
	state := "expired-state"
	if err := s.RegisterManifestState(state, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(s.URL() + "/github/manifest/callback?code=x&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expired state status = %d, want 400", resp.StatusCode)
	}
	if _, err := s.WaitForManifestCode(context.Background(), state); err == nil {
		t.Error("wait on consumed state should fail")
	}
}

func TestWaitForManifestCodeExpiry(t *testing.T) {
	s := newTestServer(t)
	state := "short-lived"
	if err := s.RegisterManifestState(state, time.Now().Add(50*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	_, err := s.WaitForManifestCode(context.Background(), state)
	if !errors.Is(err, ErrStateExpired) {
		t.Errorf("err = %v, want ErrStateExpired", err)
	}
}

// TestManifestCallbackDeliveredBeforeWait covers the order where the browser
// redirect lands before WaitForManifestCode starts (fast callback right after
// Open). The delivery must still reach the wait, exactly once.
func TestManifestCallbackDeliveredBeforeWait(t *testing.T) {
	s := newTestServer(t)
	state := "early-callback-state"
	if err := s.RegisterManifestState(state, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The callback completes fully before the wait starts.
	resp, err := http.Get(s.URL() + "/github/manifest/callback?code=early-code&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d, want 200", resp.StatusCode)
	}
	code, err := s.WaitForManifestCode(context.Background(), state)
	if err != nil {
		t.Fatalf("wait after early callback: %v", err)
	}
	if code != "early-code" {
		t.Errorf("delivered code = %q, want %q", code, "early-code")
	}
	// Consumed exactly once: a replayed callback and a second wait are refused.
	resp, err = http.Get(s.URL() + "/github/manifest/callback?code=replay&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("replayed callback status = %d, want 400", resp.StatusCode)
	}
	if _, err := s.WaitForManifestCode(context.Background(), state); !errors.Is(err, ErrStateInvalid) {
		t.Errorf("second wait err = %v, want ErrStateInvalid", err)
	}
}

// TestManifestCallbackDeliveredWhileWaiting covers the order where the waiter
// is already blocked when the callback lands. Either interleaving of the two
// goroutines must deliver the same single code.
func TestManifestCallbackDeliveredWhileWaiting(t *testing.T) {
	s := newTestServer(t)
	state := "waiting-state"
	if err := s.RegisterManifestState(state, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	type waitResult struct {
		code string
		err  error
	}
	resultCh := make(chan waitResult, 1)
	go func() {
		code, err := s.WaitForManifestCode(context.Background(), state)
		resultCh <- waitResult{code, err}
	}()
	resp, err := http.Get(s.URL() + "/github/manifest/callback?code=streamed-code&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d, want 200", resp.StatusCode)
	}
	select {
	case r := <-resultCh:
		if r.err != nil {
			t.Fatalf("wait: %v", r.err)
		}
		if r.code != "streamed-code" {
			t.Errorf("delivered code = %q, want %q", r.code, "streamed-code")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("code never delivered")
	}
}

// TestManifestCallbackEmptyCodeKeepsState proves a callback without a code is
// refused without consuming the state: a correct callback can still deliver.
func TestManifestCallbackEmptyCodeKeepsState(t *testing.T) {
	s := newTestServer(t)
	state := "empty-code-state"
	if err := s.RegisterManifestState(state, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(s.URL() + "/github/manifest/callback?state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty-code callback status = %d, want 400", resp.StatusCode)
	}
	// The state is still valid: the correct callback delivers.
	resp, err = http.Get(s.URL() + "/github/manifest/callback?code=real-code&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback after empty-code refusal status = %d, want 200", resp.StatusCode)
	}
	code, err := s.WaitForManifestCode(context.Background(), state)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if code != "real-code" {
		t.Errorf("delivered code = %q, want %q", code, "real-code")
	}
}

// TestManifestCallbackConcurrentDuplicates fires many callbacks for the same
// state concurrently: exactly one may deliver, and the wait consumes exactly
// one code, whatever the goroutine interleaving.
func TestManifestCallbackConcurrentDuplicates(t *testing.T) {
	s := newTestServer(t)
	state := "concurrent-state"
	if err := s.RegisterManifestState(state, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	const n = 8
	start := make(chan struct{})
	statuses := make(chan int, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			resp, err := http.Get(fmt.Sprintf("%s/github/manifest/callback?code=code-%d&state=%s", s.URL(), i, state))
			if err != nil {
				statuses <- -1
				return
			}
			resp.Body.Close()
			statuses <- resp.StatusCode
		}(i)
	}
	close(start)
	wg.Wait()
	close(statuses)
	okCount := 0
	for status := range statuses {
		switch status {
		case http.StatusOK:
			okCount++
		case http.StatusBadRequest:
		default:
			t.Errorf("unexpected callback status %d", status)
		}
	}
	if okCount != 1 {
		t.Errorf("successful callbacks = %d, want exactly 1", okCount)
	}
	code, err := s.WaitForManifestCode(context.Background(), state)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !strings.HasPrefix(code, "code-") {
		t.Errorf("delivered code = %q, want one of code-0..code-%d", code, n-1)
	}
	// The single consumption is over: any further wait or callback is refused.
	if _, err := s.WaitForManifestCode(context.Background(), state); !errors.Is(err, ErrStateInvalid) {
		t.Errorf("second wait err = %v, want ErrStateInvalid", err)
	}
	resp, err := http.Get(s.URL() + "/github/manifest/callback?code=late&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("callback after consumption status = %d, want 400", resp.StatusCode)
	}
}

// TestWaitForManifestCodeAbandonCleansUp proves that abandoning the wait
// (context cancellation) removes the state: a late callback is refused and a
// new wait fails fast, wherever the cancellation lands relative to the lookup.
func TestWaitForManifestCodeAbandonCleansUp(t *testing.T) {
	s := newTestServer(t)
	state := "abandoned-state"
	if err := s.RegisterManifestState(state, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	waitErr := make(chan error, 1)
	go func() {
		_, err := s.WaitForManifestCode(ctx, state)
		waitErr <- err
	}()
	cancel()
	if err := <-waitErr; !errors.Is(err, context.Canceled) {
		t.Errorf("wait err = %v, want context.Canceled", err)
	}
	// Cleanup after abandon: the state is gone.
	resp, err := http.Get(s.URL() + "/github/manifest/callback?code=late&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("callback after abandon status = %d, want 400", resp.StatusCode)
	}
	if _, err := s.WaitForManifestCode(context.Background(), state); !errors.Is(err, ErrStateInvalid) {
		t.Errorf("wait on abandoned state err = %v, want ErrStateInvalid", err)
	}
}

// TestWaitForManifestCodeExpiredAtStartCleansUp proves a state already expired
// when the wait starts is refused, removed, and never deliverable afterwards.
// The injected clock makes the expiry deterministic.
func TestWaitForManifestCodeExpiredAtStartCleansUp(t *testing.T) {
	s := newTestServer(t)
	state := "expired-at-start-state"
	if err := s.RegisterManifestState(state, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s.SetNow(func() time.Time { return time.Now().Add(2 * time.Hour) })
	if _, err := s.WaitForManifestCode(context.Background(), state); !errors.Is(err, ErrStateExpired) {
		t.Errorf("wait err = %v, want ErrStateExpired", err)
	}
	resp, err := http.Get(s.URL() + "/github/manifest/callback?code=late&state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("callback on cleaned-up expired state status = %d, want 400", resp.StatusCode)
	}
}

func TestRegistrationPage(t *testing.T) {
	s := newTestServer(t)
	manifest := github.BuildManifest("my-app", "https://github.com/octocat", github.TemporaryHookURL, s.CallbackURL(), []string{"issue_comment"})
	regURL, err := s.RegistrationURL(manifest, "state-xyz", "https://github.com/settings/apps/new")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(regURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	html := string(body)
	for _, want := range []string{
		`action="https://github.com/settings/apps/new?state=state-xyz"`,
		"my-app",
		"issue_comment",
		"Create GitHub App on github.com",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("registration page missing %q", want)
		}
	}
	// No credential material in the manifest page.
	if strings.Contains(html, "PRIVATE KEY") || strings.Contains(html, "secret") {
		t.Error("registration page contains credential-like material")
	}
}

func TestAbortEndpoint(t *testing.T) {
	s := newTestServer(t)
	aborted := make(chan struct{}, 1)
	s.SetAbortFunc(func() { aborted <- struct{}{} })

	// Without token: forbidden.
	resp, err := http.PostForm(s.URL()+"/api/abort", url.Values{})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("abort without token status = %d", resp.StatusCode)
	}

	// With token, no pending prompt: triggers the abort handler.
	resp, err = http.PostForm(s.URL()+"/api/abort", url.Values{"token": {s.Token()}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("abort status = %d", resp.StatusCode)
	}
	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("abort handler not called")
	}
}

// TestAbortWithPendingPromptRequiresMatchingPromptID proves that when a
// prompt is pending, the abort form must present its identifier: a stale
// abort (wrong or missing prompt_id) is refused without side effects, and
// the correct one goes through.
func TestAbortWithPendingPromptRequiresMatchingPromptID(t *testing.T) {
	s := newTestServer(t)
	aborted := make(chan struct{}, 1)
	s.SetAbortFunc(func() { aborted <- struct{}{} })

	confirmResult := make(chan bool, 1)
	go func() {
		ok, _ := s.Confirm(context.Background(), "Proceed?")
		confirmResult <- ok
	}()
	waitForPending(t, s)
	promptID := pendingPromptID(t, s)

	// Abort with wrong prompt_id: refused, handler not called.
	resp, err := http.PostForm(s.URL()+"/api/abort", url.Values{"token": {s.Token()}, "prompt_id": {"wrong-id"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("abort with wrong prompt_id status = %d, want 409", resp.StatusCode)
	}
	select {
	case <-aborted:
		t.Fatal("abort handler called despite wrong prompt_id")
	case <-time.After(100 * time.Millisecond):
	}

	// Abort with missing prompt_id: refused, handler not called.
	resp, err = http.PostForm(s.URL()+"/api/abort", url.Values{"token": {s.Token()}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("abort with missing prompt_id status = %d, want 409", resp.StatusCode)
	}
	select {
	case <-aborted:
		t.Fatal("abort handler called despite missing prompt_id")
	case <-time.After(100 * time.Millisecond):
	}

	// The pending prompt is still there (not consumed by the refused aborts).
	if got := pendingPromptID(t, s); got != promptID {
		t.Fatalf("pending prompt changed after refused aborts: got %q, want %q", got, promptID)
	}

	// Abort with the correct prompt_id: goes through.
	resp, err = http.PostForm(s.URL()+"/api/abort", url.Values{"token": {s.Token()}, "prompt_id": {promptID}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("abort with correct prompt_id status = %d, want 200", resp.StatusCode)
	}
	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("abort handler not called with correct prompt_id")
	}
}

func TestShowLogCapped(t *testing.T) {
	s := newTestServer(t)
	for i := 0; i < 300; i++ {
		s.Show(context.Background(), "line")
	}
	s.mu.Lock()
	n := len(s.logLines)
	s.mu.Unlock()
	if n > maxLogLines {
		t.Errorf("log lines = %d, want <= %d", n, maxLogLines)
	}
}

func TestManualPromptRendersInstructions(t *testing.T) {
	s := newTestServer(t)
	done := make(chan error, 1)
	go func() {
		done <- s.Manual(context.Background(), provision.ManualStep{
			Title:        "Do the thing",
			Instructions: []string{"step one", "step two"},
			Links:        []provision.Link{{Label: "Open", URL: "https://example.com"}},
			ConfirmLabel: "Done",
		})
	}()
	waitForPending(t, s)
	promptID := pendingPromptID(t, s)
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	for _, want := range []string{"Do the thing", "step one", "step two", "https://example.com", "Done", `name="prompt_id" value="` + promptID + `"`} {
		if !strings.Contains(html, want) {
			t.Errorf("manual page missing %q", want)
		}
	}
	// Confirm it.
	resp, err = http.PostForm(s.URL()+"/api/respond", url.Values{"answer": {"yes"}, "token": {s.Token()}, "prompt_id": {promptID}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("manual: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("manual never answered")
	}
}

func waitForPending(t *testing.T, s *Server) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		pending := s.pending != nil
		s.mu.Unlock()
		if pending {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no pending prompt appeared")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// noRedirectClient returns a client that does not follow redirects, so
// tests can assert the 303 status of a successful submission.
func noRedirectClient() *http.Client {
	return &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// pendingPromptID returns the identifier of the currently pending prompt.
func pendingPromptID(t *testing.T, s *Server) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		t.Fatal("no pending prompt")
	}
	return s.pending.id
}

// ---------------------------------------------------------------------------
// Prompt-ID safety tests (issue #10)
// ---------------------------------------------------------------------------

// TestStalePromptIDRejected proves that a submission carrying a prompt
// identifier that does not match the currently pending prompt is rejected
// with a recovery page and does NOT consume the pending prompt: the
// legitimate form can still be submitted afterwards.
func TestStalePromptIDRejected(t *testing.T) {
	s := newTestServer(t)
	noRedirect := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	confirmResult := make(chan bool, 1)
	go func() {
		ok, _ := s.Confirm(context.Background(), "Proceed?")
		confirmResult <- ok
	}()
	waitForPending(t, s)
	promptID := pendingPromptID(t, s)

	// Submit with a wrong (stale) prompt_id.
	resp, err := noRedirect.PostForm(s.URL()+"/api/respond", url.Values{
		"answer":    {"yes"},
		"token":     {s.Token()},
		"prompt_id": {"stale-wrong-id"},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("stale prompt_id status = %d, want 409", resp.StatusCode)
	}
	if !strings.Contains(string(body), "no longer current") {
		t.Error("recovery page does not explain the stale form")
	}

	// The pending prompt must NOT have been consumed.
	if got := pendingPromptID(t, s); got != promptID {
		t.Fatalf("pending prompt consumed by stale submission: got %q, want %q", got, promptID)
	}

	// The legitimate submission still works.
	resp, err = noRedirect.PostForm(s.URL()+"/api/respond", url.Values{
		"answer":    {"yes"},
		"token":     {s.Token()},
		"prompt_id": {promptID},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("legitimate submit status = %d, want 303", resp.StatusCode)
	}
	select {
	case ok := <-confirmResult:
		if !ok {
			t.Error("confirm should be true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("confirm never answered")
	}
}

// TestRepeatedSubmissionRejected proves that a double-click (the same form
// submitted twice) is rejected the second time: the first submission consumes
// the prompt, the second finds no pending prompt and is refused.
func TestRepeatedSubmissionRejected(t *testing.T) {
	s := newTestServer(t)
	noRedirect := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	confirmResult := make(chan bool, 1)
	go func() {
		ok, _ := s.Confirm(context.Background(), "Proceed?")
		confirmResult <- ok
	}()
	waitForPending(t, s)
	promptID := pendingPromptID(t, s)

	form := url.Values{"answer": {"yes"}, "token": {s.Token()}, "prompt_id": {promptID}}

	// First submission: accepted.
	resp, err := noRedirect.PostForm(s.URL()+"/api/respond", form)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("first submit status = %d, want 303", resp.StatusCode)
	}
	select {
	case <-confirmResult:
	case <-time.After(2 * time.Second):
		t.Fatal("confirm never answered")
	}

	// Second submission (double-click): rejected, no pending prompt.
	resp, err = noRedirect.PostForm(s.URL()+"/api/respond", form)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("repeated submit status = %d, want 409", resp.StatusCode)
	}
	if !strings.Contains(string(body), "No step is waiting") {
		t.Error("recovery page does not explain that no step is pending")
	}
}

// TestOutOfOrderSubmissionRejected proves that a form rendered for prompt A
// cannot advance prompt B: after prompt A is answered and prompt B becomes
// pending, a late submission with A's identifier is rejected without
// consuming B.
func TestOutOfOrderSubmissionRejected(t *testing.T) {
	s := newTestServer(t)

	// First prompt.
	firstResult := make(chan bool, 1)
	go func() {
		ok, _ := s.Confirm(context.Background(), "First?")
		firstResult <- ok
	}()
	waitForPending(t, s)
	firstID := pendingPromptID(t, s)

	// Answer the first prompt.
	resp, err := http.PostForm(s.URL()+"/api/respond", url.Values{
		"answer": {"yes"}, "token": {s.Token()}, "prompt_id": {firstID},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	select {
	case <-firstResult:
	case <-time.After(2 * time.Second):
		t.Fatal("first confirm never answered")
	}

	// Second prompt becomes pending.
	secondResult := make(chan bool, 1)
	go func() {
		ok, _ := s.Confirm(context.Background(), "Second?")
		secondResult <- ok
	}()
	waitForPending(t, s)
	secondID := pendingPromptID(t, s)
	if secondID == firstID {
		t.Fatal("prompt IDs must be unique per prompt instance")
	}

	// Late submission with the FIRST prompt's id: rejected, second not consumed.
	resp, err = http.PostForm(s.URL()+"/api/respond", url.Values{
		"answer": {"yes"}, "token": {s.Token()}, "prompt_id": {firstID},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("out-of-order submit status = %d, want 409", resp.StatusCode)
	}
	if got := pendingPromptID(t, s); got != secondID {
		t.Fatalf("second prompt consumed by out-of-order submission: got %q, want %q", got, secondID)
	}

	// The second prompt can still be answered correctly.
	resp, err = http.PostForm(s.URL()+"/api/respond", url.Values{
		"answer": {"yes"}, "token": {s.Token()}, "prompt_id": {secondID},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	select {
	case ok := <-secondResult:
		if !ok {
			t.Error("second confirm should be true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second confirm never answered")
	}
}

// TestMissingPromptIDRejected proves that a submission without a prompt_id
// is rejected even when a prompt is pending: the identifier is mandatory.
func TestMissingPromptIDRejected(t *testing.T) {
	s := newTestServer(t)
	confirmResult := make(chan bool, 1)
	go func() {
		ok, _ := s.Confirm(context.Background(), "Proceed?")
		confirmResult <- ok
	}()
	waitForPending(t, s)
	promptID := pendingPromptID(t, s)

	// Submit without prompt_id.
	resp, err := http.PostForm(s.URL()+"/api/respond", url.Values{
		"answer": {"yes"}, "token": {s.Token()},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("missing prompt_id status = %d, want 409", resp.StatusCode)
	}

	// The pending prompt must NOT have been consumed.
	if got := pendingPromptID(t, s); got != promptID {
		t.Fatalf("pending prompt consumed by missing-id submission: got %q, want %q", got, promptID)
	}

	// Clean up: answer the prompt so the goroutine does not leak.
	http.PostForm(s.URL()+"/api/respond", url.Values{
		"answer": {"no"}, "token": {s.Token()}, "prompt_id": {promptID},
	})
	select {
	case <-confirmResult:
	case <-time.After(2 * time.Second):
	}
}

// TestRecoveryPageRendersForEachReason proves the recovery page renders a
// usable, non-sensitive message for each refusal reason and never echoes
// tokens, credentials or submitted values.
func TestRecoveryPageRendersForEachReason(t *testing.T) {
	s := newTestServer(t)
	secretToken := s.Token()

	confirmResult := make(chan bool, 1)
	go func() {
		ok, _ := s.Confirm(context.Background(), "Proceed?")
		confirmResult <- ok
	}()
	waitForPending(t, s)
	promptID := pendingPromptID(t, s)

	cases := []struct {
		name       string
		form       url.Values
		wantStatus int
		wantText   string
	}{
		{
			name:       "bad token",
			form:       url.Values{"answer": {"yes"}, "token": {"wrong"}, "prompt_id": {promptID}},
			wantStatus: http.StatusForbidden,
			wantText:   "could not be verified",
		},
		{
			name:       "stale prompt",
			form:       url.Values{"answer": {"yes"}, "token": {secretToken}, "prompt_id": {"stale"}},
			wantStatus: http.StatusConflict,
			wantText:   "no longer current",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.PostForm(s.URL()+"/api/respond", tc.form)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			html := string(body)
			if !strings.Contains(html, tc.wantText) {
				t.Errorf("recovery page missing %q", tc.wantText)
			}
			if !strings.Contains(html, "Return to the setup assistant") {
				t.Error("recovery page missing link back to the assistant")
			}
			// Never echo the token or submitted values.
			if strings.Contains(html, secretToken) {
				t.Error("recovery page leaks the session token")
			}
			if strings.Contains(html, "stale") && tc.name == "bad token" {
				t.Error("recovery page echoes submitted prompt_id")
			}
		})
	}

	// Clean up the pending prompt.
	http.PostForm(s.URL()+"/api/respond", url.Values{
		"answer": {"no"}, "token": {secretToken}, "prompt_id": {promptID},
	})
	select {
	case <-confirmResult:
	case <-time.After(2 * time.Second):
	}
}

// TestAllFormsCarryPromptID proves that every form rendered on the home page
// (manual, confirm, ask, abort) carries the pending prompt's identifier when
// a prompt is pending, and that the abort form omits it when none is pending.
func TestAllFormsCarryPromptID(t *testing.T) {
	s := newTestServer(t)

	// No pending prompt: abort form must NOT carry a prompt_id.
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	if strings.Contains(html, `name="prompt_id"`) {
		t.Error("abort form carries prompt_id when no prompt is pending")
	}

	// With a pending confirm prompt: all forms must carry the prompt_id.
	confirmResult := make(chan bool, 1)
	go func() {
		ok, _ := s.Confirm(context.Background(), "Proceed?")
		confirmResult <- ok
	}()
	waitForPending(t, s)
	promptID := pendingPromptID(t, s)

	resp, err = http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	html = string(body)

	// Count occurrences: confirm form + abort form = at least 2.
	count := strings.Count(html, `name="prompt_id" value="`+promptID+`"`)
	if count < 2 {
		t.Errorf("prompt_id %q appears %d times, want at least 2 (respond form + abort form)", promptID, count)
	}

	// Clean up.
	http.PostForm(s.URL()+"/api/respond", url.Values{
		"answer": {"no"}, "token": {s.Token()}, "prompt_id": {promptID},
	})
	select {
	case <-confirmResult:
	case <-time.After(2 * time.Second):
	}
}

// ---------------------------------------------------------------------------
// Malformed-answer validation (issue #7 hardening)
// ---------------------------------------------------------------------------

// TestMalformedAnswerRejectedBeforeConsuming proves that a submission whose
// answer does not match the pending prompt's kind is refused with a recovery
// page BEFORE the prompt is consumed: the legitimate form can still be
// submitted afterwards.
func TestMalformedAnswerRejectedBeforeConsuming(t *testing.T) {
	cases := []struct {
		name  string
		kind  string
		start func(s *Server, result chan<- string)
		form  func(promptID, token string) url.Values
	}{
		{
			name: "confirm with unexpected answer",
			kind: "confirm",
			start: func(s *Server, result chan<- string) {
				ok, _ := s.Confirm(context.Background(), "Proceed?")
				result <- fmt.Sprintf("%v", ok)
			},
			form: func(promptID, token string) url.Values {
				return url.Values{"answer": {"maybe"}, "token": {token}, "prompt_id": {promptID}}
			},
		},
		{
			name: "confirm with missing answer",
			kind: "confirm",
			start: func(s *Server, result chan<- string) {
				ok, _ := s.Confirm(context.Background(), "Proceed?")
				result <- fmt.Sprintf("%v", ok)
			},
			form: func(promptID, token string) url.Values {
				return url.Values{"token": {token}, "prompt_id": {promptID}}
			},
		},
		{
			name: "manual with refusal answer",
			kind: "manual",
			start: func(s *Server, result chan<- string) {
				err := s.Manual(context.Background(), provision.ManualStep{
					Title: "Do the thing", Instructions: []string{"step one"}, ConfirmLabel: "Done",
				})
				result <- fmt.Sprintf("%v", err)
			},
			form: func(promptID, token string) url.Values {
				return url.Values{"answer": {"no"}, "token": {token}, "prompt_id": {promptID}}
			},
		},
		{
			name: "ask without value field",
			kind: "ask",
			start: func(s *Server, result chan<- string) {
				v, _ := s.Ask(context.Background(), "Your name?", "default")
				result <- v
			},
			form: func(promptID, token string) url.Values {
				return url.Values{"answer": {"yes"}, "token": {token}, "prompt_id": {promptID}}
			},
		},
		{
			name: "ask with refusal answer",
			kind: "ask",
			start: func(s *Server, result chan<- string) {
				v, _ := s.Ask(context.Background(), "Your name?", "default")
				result <- v
			},
			form: func(promptID, token string) url.Values {
				return url.Values{"answer": {"no"}, "value": {"x"}, "token": {token}, "prompt_id": {promptID}}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			result := make(chan string, 1)
			go tc.start(s, result)
			waitForPending(t, s)
			promptID := pendingPromptID(t, s)

			resp, err := noRedirectClient().PostForm(s.URL()+"/api/respond", tc.form(promptID, s.Token()))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("malformed answer status = %d, want 400", resp.StatusCode)
			}
			if !strings.Contains(string(body), "incomplete") {
				t.Error("recovery page does not explain the malformed submission")
			}
			if strings.Contains(string(body), s.Token()) {
				t.Error("recovery page leaks the session token")
			}

			// The pending prompt must NOT have been consumed.
			if got := pendingPromptID(t, s); got != promptID {
				t.Fatalf("pending prompt consumed by malformed submission: got %q, want %q", got, promptID)
			}

			// The legitimate submission still works.
			var valid url.Values
			switch tc.kind {
			case "confirm":
				valid = url.Values{"answer": {"yes"}, "token": {s.Token()}, "prompt_id": {promptID}}
			case "manual":
				valid = url.Values{"answer": {"yes"}, "token": {s.Token()}, "prompt_id": {promptID}}
			case "ask":
				valid = url.Values{"answer": {"yes"}, "value": {"octocat"}, "token": {s.Token()}, "prompt_id": {promptID}}
			}
			resp, err = noRedirectClient().PostForm(s.URL()+"/api/respond", valid)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusSeeOther {
				t.Errorf("legitimate submit status = %d, want 303", resp.StatusCode)
			}
			select {
			case <-result:
			case <-time.After(2 * time.Second):
				t.Fatal("prompt never answered after malformed attempt")
			}
		})
	}
}

// TestAskEmptyValueAccepted proves that an ask submitted with a present but
// empty value field is well-formed (the engine validates the content) and
// consumes the prompt.
func TestAskEmptyValueAccepted(t *testing.T) {
	s := newTestServer(t)
	result := make(chan string, 1)
	go func() {
		v, _ := s.Ask(context.Background(), "Your name?", "default")
		result <- v
	}()
	waitForPending(t, s)
	promptID := pendingPromptID(t, s)

	resp, err := noRedirectClient().PostForm(s.URL()+"/api/respond", url.Values{
		"answer": {"yes"}, "value": {""}, "token": {s.Token()}, "prompt_id": {promptID},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("empty-value ask status = %d, want 303", resp.StatusCode)
	}
	select {
	case v := <-result:
		if v != "" {
			t.Errorf("ask result = %q, want empty", v)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ask never answered")
	}
}

// ---------------------------------------------------------------------------
// Abort identifier rules (issue #7 hardening)
// ---------------------------------------------------------------------------

// TestAbortStaleNonemptyIDWithoutPending proves that an abort carrying a
// nonempty prompt identifier while NO prompt is pending is refused (it can
// only come from a stale page), while the intentional abort while idle —
// empty identifier — keeps working.
func TestAbortStaleNonemptyIDWithoutPending(t *testing.T) {
	s := newTestServer(t)
	aborted := make(chan struct{}, 1)
	s.SetAbortFunc(func() { aborted <- struct{}{} })

	// Nonempty prompt_id, no pending prompt: refused, handler not called.
	resp, err := http.PostForm(s.URL()+"/api/abort", url.Values{
		"token": {s.Token()}, "prompt_id": {"stale-id-from-an-old-page"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("abort with nonempty id and no pending status = %d, want 409", resp.StatusCode)
	}
	select {
	case <-aborted:
		t.Fatal("abort handler called despite stale nonempty id")
	case <-time.After(100 * time.Millisecond):
	}

	// Intentional abort while idle: empty identifier, no pending prompt.
	resp, err = http.PostForm(s.URL()+"/api/abort", url.Values{"token": {s.Token()}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("intentional idle abort status = %d, want 200", resp.StatusCode)
	}
	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("abort handler not called for intentional idle abort")
	}
}

// ---------------------------------------------------------------------------
// Embedded assets (issue #7)
// ---------------------------------------------------------------------------

// TestAssetsServedSameOrigin proves the embedded stylesheet, fonts and pixel
// art are served same-origin with correct content types, behind the same
// Host validation as the rest of the assistant.
func TestAssetsServedSameOrigin(t *testing.T) {
	s := newTestServer(t)
	cases := []struct {
		path        string
		wantType    string
		wantContain string
	}{
		{"/assets/setup.css", "text/css", "--sun:"},
		{"/assets/fonts/bourrasque.woff2", "font/woff2", ""},
		{"/assets/fonts/atkinson-hyperlegible-next.woff2", "font/woff2", ""},
		{"/assets/art/logo.svg", "image/svg+xml", "<svg"},
		{"/assets/art/windsock-gust.png", "image/png", ""},
	}
	for _, tc := range cases {
		resp, err := http.Get(s.URL() + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200", tc.path, resp.StatusCode)
			continue
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, tc.wantType) {
			t.Errorf("GET %s Content-Type = %q, want prefix %q", tc.path, ct, tc.wantType)
		}
		if tc.wantContain != "" && !strings.Contains(string(body), tc.wantContain) {
			t.Errorf("GET %s body missing %q", tc.path, tc.wantContain)
		}
	}

	// Host validation applies to assets too.
	req, _ := http.NewRequest(http.MethodGet, s.URL()+"/assets/setup.css", nil)
	req.Host = "evil.example.com"
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("asset with evil Host status = %d, want 403", resp.StatusCode)
	}
}

// TestAssetsPathTraversalBlocked proves that cleaned paths cannot escape the
// embedded assets tree. A raw request is used so the client cannot normalize
// the path before it reaches the server.
func TestAssetsPathTraversalBlocked(t *testing.T) {
	s := newTestServer(t)
	addr := s.ln.Addr().String()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, err = fmt.Fprintf(conn, "GET /assets/../templates/home.html HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	head := string(raw)
	if strings.Contains(head, " 200 ") {
		t.Errorf("traversal request returned 200: %.200s", head)
	}
	if strings.Contains(head, "skip-link") {
		t.Error("traversal request leaked template content")
	}
}

// ---------------------------------------------------------------------------
// Home page states and design integration (issue #7)
// ---------------------------------------------------------------------------

// TestHomePageWelcomeState proves the fresh assistant renders the welcome
// screen on the shared stylesheet with automatic same-origin status refresh
// and no prompt identifier anywhere.
func TestHomePageWelcomeState(t *testing.T) {
	s := newTestServer(t)
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	for _, want := range []string{
		`<link rel="stylesheet" href="/assets/setup.css">`,
		`<meta http-equiv="refresh"`,
		"Set up Mistral Review",
		"Two sign-ins, two different jobs",
		`/assets/art/logo.svg`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("welcome page missing %q", want)
		}
	}
	if strings.Contains(html, `name="prompt_id"`) {
		t.Error("welcome page carries a prompt_id")
	}
}

// TestHomePagePromptStateNoRefresh proves that a page with a pending prompt
// does not auto-refresh (the user is acting) and renders the action card.
func TestHomePagePromptStateNoRefresh(t *testing.T) {
	s := newTestServer(t)
	confirmResult := make(chan bool, 1)
	go func() {
		ok, _ := s.Confirm(context.Background(), "Proceed?")
		confirmResult <- ok
	}()
	waitForPending(t, s)
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	if strings.Contains(html, `<meta http-equiv="refresh"`) {
		t.Error("prompt page auto-refreshes while the user must act")
	}
	for _, want := range []string{"Action required", "Please confirm", "Proceed?", "Abort setup"} {
		if !strings.Contains(html, want) {
			t.Errorf("prompt page missing %q", want)
		}
	}
	// Clean up.
	http.PostForm(s.URL()+"/api/respond", url.Values{
		"answer": {"no"}, "token": {s.Token()}, "prompt_id": {pendingPromptID(t, s)},
	})
	select {
	case <-confirmResult:
	case <-time.After(2 * time.Second):
	}
}

// TestHomePageStageIndicator proves the engine's internal step identifiers
// are aggregated into the user-facing stages with states, modes and a
// current marker.
func TestHomePageStageIndicator(t *testing.T) {
	s := newTestServer(t)
	s.SetStatusFunc(func() []StepView {
		return []StepView{
			{ID: "preflight", Status: "done"},
			{ID: "config", Status: "done"},
			{ID: "release", Status: "done"},
			{ID: "deploy", Status: "in_progress"},
			{ID: "github_app", Status: "done"},
			{ID: "secrets", Status: "pending"},
			{ID: "webhook", Status: "pending"},
			{ID: "trigger", Status: "pending"},
			{ID: "hook_url", Status: "pending"},
			{ID: "install", Status: "pending"},
			{ID: "verify", Status: "pending"},
		}
	})
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	for _, want := range []string{
		"Preflight", "Configuration", "GitHub App", "Deployment", "Secrets",
		"Webhook &amp; trigger", "Installation", "Verification",
		`aria-current="step"`,
		"Step 4 of 8",
		"In progress",
		"Automatic",
		"Working",
		"Elapsed:",
		`<meta http-equiv="refresh"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("stage page missing %q", want)
		}
	}
	// The current stage is Deployment (release done, deploy in progress).
	if !strings.Contains(html, `step--current`) {
		t.Error("no current stage rendered")
	}
}

// TestHomePageDoneState proves a fully completed stage list renders the
// completion screen without auto-refresh and without an abort form.
func TestHomePageDoneState(t *testing.T) {
	s := newTestServer(t)
	s.SetStatusFunc(func() []StepView {
		steps := []StepView{}
		for _, id := range []string{"preflight", "config", "release", "github_app", "deploy", "secrets", "webhook", "trigger", "hook_url", "install", "verify"} {
			steps = append(steps, StepView{ID: id, Status: "done"})
		}
		return steps
	})
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	for _, want := range []string{"Setup complete", "All 8 stages complete", "mistral-review doctor", "mistral-review uninstall"} {
		if !strings.Contains(html, want) {
			t.Errorf("done page missing %q", want)
		}
	}
	if strings.Contains(html, `<meta http-equiv="refresh"`) {
		t.Error("done page auto-refreshes")
	}
	if strings.Contains(html, "Abort setup") {
		t.Error("done page still offers abort")
	}
}

// TestCSPAllowsSameOriginAssets proves the CSP permits the same-origin
// stylesheet, fonts and images while still blocking everything else.
func TestCSPAllowsSameOriginAssets(t *testing.T) {
	s := newTestServer(t)
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{
		"default-src 'none'",
		"style-src 'self'",
		"font-src 'self'",
		"img-src 'self'",
		"form-action 'self' https://github.com",
		"frame-ancestors 'none'",
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q: %s", want, csp)
		}
	}
	if strings.Contains(csp, "unsafe-inline") {
		t.Errorf("CSP still allows unsafe-inline: %s", csp)
	}
}

// ---------------------------------------------------------------------------
// Step indicator statuses and coverage (issue #7)
// ---------------------------------------------------------------------------

// TestNormalizeStatusCoversStoreStatuses proves every status the state store
// defines maps onto a sensible indicator state, including the resume
// vocabulary: a skipped step counts as done, a step waiting on a manual
// action is current, and a failed step is an error.
func TestNormalizeStatusCoversStoreStatuses(t *testing.T) {
	cases := map[string]string{
		state.StatusPending:       "upcoming",
		state.StatusInProgress:    "current",
		state.StatusDone:          "done",
		state.StatusFailed:        "error",
		state.StatusWaitingManual: "current",
		state.StatusSkipped:       "done",
		"completed":               "done",
		"error":                   "error",
		"something-unknown":       "upcoming",
		"":                        "upcoming",
	}
	for status, want := range cases {
		if got := normalizeStatus(status); got != want {
			t.Errorf("normalizeStatus(%q) = %q, want %q", status, got, want)
		}
	}
}

// TestStageTableCoversEverySetupStep guards the indicator against drift: every
// engine step id appears in exactly one user-facing stage, and every stage
// references real step ids.
func TestStageTableCoversEverySetupStep(t *testing.T) {
	covered := map[string]int{}
	for _, def := range stageTable {
		if len(def.steps) == 0 {
			t.Errorf("stage %q has no steps", def.id)
		}
		for _, id := range def.steps {
			covered[id]++
		}
	}
	for _, id := range provision.SetupSteps {
		if covered[id] != 1 {
			t.Errorf("step %q covered %d times, want exactly 1", id, covered[id])
		}
	}
	for id, n := range covered {
		found := false
		for _, step := range provision.SetupSteps {
			if step == id {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("stage table references unknown step %q (%d times)", id, n)
		}
	}
}

// ---------------------------------------------------------------------------
// Real binary lifecycle (issue #7): final page and bounded shutdown
// ---------------------------------------------------------------------------

// freshClient returns a client that never reuses connections, so post-close
// HTTP assertions cannot be served by a lingering keep-alive connection.
func freshClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
}

// getHome fetches the home page with a fresh client.
func getHome(t *testing.T, s *Server) (int, string) {
	t.Helper()
	resp, err := freshClient().Get(s.URL() + "/")
	if err != nil {
		t.Fatalf("get home: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// waitClosedWithin asserts the server closes within the given bound.
func waitClosedWithin(t *testing.T, s *Server, bound time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	done := make(chan struct{})
	go func() { s.WaitClosed(context.Background()); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("server did not close within %v", bound)
	}
}

// assertStillServing asserts the assistant still answers requests.
func assertStillServing(t *testing.T, s *Server) {
	t.Helper()
	code, _ := getHome(t, s)
	if code != http.StatusOK {
		t.Fatalf("home status = %d, want 200 (server should still be alive)", code)
	}
}

// TestFinishSuccessRendersFinalDonePage proves that once the run finished
// successfully, the home page renders the completion screen with the close
// form — authoritative over a lagging stage list — with no auto-refresh and
// no abort form.
func TestFinishSuccessRendersFinalDonePage(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour) // shutdown driven by the test
	// A lagging stage list must not matter: the recorded outcome wins.
	s.SetStatusFunc(func() []StepView {
		return []StepView{{ID: "preflight", Status: "pending"}}
	})
	s.Finish(nil)

	code, html := getHome(t, s)
	if code != http.StatusOK {
		t.Fatalf("home status = %d, want 200", code)
	}
	for _, want := range []string{
		"Setup complete",
		`action="/api/close"`,
		"Close the assistant",
		`name="token" value="` + s.Token() + `"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("final done page missing %q", want)
		}
	}
	if strings.Contains(html, `http-equiv="refresh"`) {
		t.Error("final done page auto-refreshes")
	}
	if strings.Contains(html, "Abort setup") {
		t.Error("final done page still offers abort")
	}
}

// TestFinishErrorRendersResumePage proves a failed run renders the error
// screen with the engine's message and the resume instructions, reachable
// without JavaScript.
func TestFinishErrorRendersResumePage(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour)
	s.SetStatusFunc(func() []StepView {
		steps := []StepView{}
		for _, id := range provision.SetupSteps {
			status := state.StatusDone
			if id == provision.StepDeploy {
				status = state.StatusFailed
			}
			steps = append(steps, StepView{ID: id, Status: status})
		}
		return steps
	})
	s.Show(context.Background(), "deploying the worker")
	s.Finish(errors.New("step deploy: synthetic failure"))

	_, html := getHome(t, s)
	for _, want := range []string{
		"Setup stopped",
		"The setup failed",
		"step deploy: synthetic failure",
		"Resume the setup",
		"mistral-review setup",
		"mistral-review doctor",
		`action="/api/close"`,
		// The stage indicator and the log stay visible on the error page.
		"Deployment",
		"Failed — action needed",
		"deploying the worker",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("error page missing %q", want)
		}
	}
	if strings.Contains(html, `http-equiv="refresh"`) {
		t.Error("error page auto-refreshes")
	}
	if strings.Contains(html, "Abort setup") {
		t.Error("error page still offers abort")
	}
}

// TestFinishAbortedRendersAbortCopy proves an interrupted run (abort button,
// Ctrl-C) is presented as an abort, not as a failure.
func TestFinishAbortedRendersAbortCopy(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour)
	s.Finish(fmt.Errorf("step config interrupted: %w", context.Canceled))

	_, html := getHome(t, s)
	if !strings.Contains(html, "Setup aborted") {
		t.Error("aborted run does not render the abort copy")
	}
	if !strings.Contains(html, "step config interrupted") {
		t.Error("aborted run does not render the engine message")
	}
	if !strings.Contains(html, "mistral-review setup") {
		t.Error("aborted run does not render the resume command")
	}
}

// TestFinalPageEscapesErrorMessage proves the engine's error message is
// HTML-escaped when rendered: no markup injection through an error string.
func TestFinalPageEscapesErrorMessage(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour)
	s.Finish(errors.New(`step deploy: <script>alert(1)</script> "quoted"`))

	_, html := getHome(t, s)
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Error("error message rendered as raw HTML")
	}
	if !strings.Contains(html, "&lt;script&gt;") {
		t.Error("error message not HTML-escaped")
	}
}

// TestFinishIsIdempotent proves only the first Finish counts: a late second
// call cannot flip a success into an error.
func TestFinishIsIdempotent(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour)
	s.Finish(nil)
	s.Finish(errors.New("late second outcome"))

	_, html := getHome(t, s)
	if !strings.Contains(html, "Setup complete") {
		t.Error("second Finish overrode the first outcome")
	}
	if strings.Contains(html, "late second outcome") {
		t.Error("second Finish message rendered")
	}
}

// TestDonePageWithoutFinishHasNoCloseForm proves the close form only exists
// on pages of a run whose outcome was recorded: an all-done stage list alone
// (transient state, harness) renders no close form.
func TestDonePageWithoutFinishHasNoCloseForm(t *testing.T) {
	s := newTestServer(t)
	s.SetStatusFunc(func() []StepView {
		steps := []StepView{}
		for _, id := range provision.SetupSteps {
			steps = append(steps, StepView{ID: id, Status: state.StatusDone})
		}
		return steps
	})
	_, html := getHome(t, s)
	if !strings.Contains(html, "Setup complete") {
		t.Fatal("all-done stage list does not render the completion screen")
	}
	if strings.Contains(html, "/api/close") {
		t.Error("close form rendered without a recorded final outcome")
	}
}

// TestBoundedShutdownAfterFinalPageServed proves the bounded shutdown: once
// the final page has been served, the server stays alive for the grace window
// and then closes itself — no indefinite hang.
func TestBoundedShutdownAfterFinalPageServed(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(200*time.Millisecond, 5*time.Second)
	s.Finish(nil)

	// Serving the final page starts the grace countdown.
	code, html := getHome(t, s)
	if code != http.StatusOK || !strings.Contains(html, "Setup complete") {
		t.Fatalf("final page not served: status=%d", code)
	}
	// Within the grace window the server is still alive.
	assertStillServing(t, s)
	// After the grace window it closes itself.
	waitClosedWithin(t, s, 3*time.Second)
}

// TestBoundedShutdownHardCapWithoutServe proves the hard cap: even when the
// final page is never served (the user walked away from the browser), the
// server closes itself within the cap.
func TestBoundedShutdownHardCapWithoutServe(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, 200*time.Millisecond)
	start := time.Now()
	s.Finish(nil)
	waitClosedWithin(t, s, 3*time.Second)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("hard cap took %v, want well under 2s", elapsed)
	}
}

// TestUserCloseShutsDownImmediately proves the "Close the assistant" button:
// a token- and origin-checked POST on the final page closes the server at
// once, without waiting for the grace window or the hard cap.
func TestUserCloseShutsDownImmediately(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour) // long windows: only the click closes
	s.Finish(nil)

	code, html := getHome(t, s)
	if code != http.StatusOK || !strings.Contains(html, "Setup complete") {
		t.Fatalf("final page not served: status=%d", code)
	}

	start := time.Now()
	resp, err := freshClient().PostForm(s.URL()+"/api/close", url.Values{"token": {s.Token()}})
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("close status = %d, want 200", resp.StatusCode)
	}
	if !strings.Contains(string(body), "The assistant is closed") {
		t.Error("closing page does not confirm the shutdown")
	}
	if strings.Contains(string(body), s.Token()) {
		t.Error("closing page leaks the session token")
	}
	waitClosedWithin(t, s, 3*time.Second)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("user close took %v, want well under 2s", elapsed)
	}
}

// TestCloseEndpointRefusals proves the close endpoint keeps the CSRF
// properties of every state-changing endpoint and refuses to close while the
// run is still live: wrong token, foreign origin, wrong method and pre-finish
// calls all leave the server alive.
func TestCloseEndpointRefusals(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour)

	post := func(token, origin string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, s.URL()+"/api/close", strings.NewReader(url.Values{"token": {token}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := freshClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Before Finish: refused with 409, server stays alive.
	resp := post(s.Token(), "")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("pre-finish close status = %d, want 409", resp.StatusCode)
	}
	if !strings.Contains(string(body), "still running") {
		t.Error("pre-finish recovery page does not explain the refusal")
	}
	assertStillServing(t, s)

	// Wrong token: 403.
	resp = post("wrong", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("wrong-token close status = %d, want 403", resp.StatusCode)
	}
	// Foreign origin: 403.
	resp = post(s.Token(), "https://evil.example.com")
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign-origin close status = %d, want 403", resp.StatusCode)
	}
	// Wrong method: 405.
	resp, err := freshClient().Get(s.URL() + "/api/close")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET close status = %d, want 405", resp.StatusCode)
	}
	assertStillServing(t, s)

	// After Finish the same refusals hold and the server stays alive.
	s.Finish(nil)
	resp = post("wrong", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("post-finish wrong-token close status = %d, want 403", resp.StatusCode)
	}
	resp = post(s.Token(), "https://evil.example.com")
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("post-finish foreign-origin close status = %d, want 403", resp.StatusCode)
	}
	assertStillServing(t, s)
}

// TestWaitClosedReturnsOnContextDone proves a second Ctrl-C during the
// final-page window interrupts the wait instead of blocking until the cap.
func TestWaitClosedReturnsOnContextDone(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour)
	s.Finish(nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	s.WaitClosed(ctx)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("WaitClosed took %v after context cancel, want immediate", elapsed)
	}
	// The server itself is still alive: only the wait was interrupted.
	assertStillServing(t, s)
}

// ---------------------------------------------------------------------------
// Visit signal and run kinds (setup vs update)
// ---------------------------------------------------------------------------

// TestVisitedSignal proves the visit tracking that gates the final-page
// window: only a served home page counts — assets, API endpoints, refused
// submissions and manifest callback simulations over plain HTTP must not
// mark a browser as connected.
func TestVisitedSignal(t *testing.T) {
	s := newTestServer(t)
	if s.Visited() {
		t.Fatal("fresh server reports a visit")
	}
	for _, path := range []string{"/assets/setup.css", "/api/close", "/github/manifest/callback?code=x&state=y", "/nonexistent"} {
		resp, err := freshClient().Get(s.URL() + path)
		if err != nil {
			t.Fatalf("get %s: %v", path, err)
		}
		resp.Body.Close()
	}
	if s.Visited() {
		t.Fatal("non-home requests marked the server as visited")
	}
	resp, err := freshClient().PostForm(s.URL()+"/api/respond", url.Values{"token": {"wrong"}})
	if err != nil {
		t.Fatalf("post respond: %v", err)
	}
	resp.Body.Close()
	if s.Visited() {
		t.Fatal("a refused API POST marked the server as visited")
	}
	code, _ := getHome(t, s)
	if code != http.StatusOK {
		t.Fatalf("home status = %d, want 200", code)
	}
	if !s.Visited() {
		t.Fatal("home page render did not mark the visit")
	}
}

// TestUpdateStageTableCoversUpdateSteps proves the update indicator covers
// exactly the steps `mistral-review update` re-runs (mirrors
// provision.Engine.Update; internal/cli lists the same steps for the
// terminal UI and the status provider), so no setup-only stage appears as
// forever upcoming on an update page.
func TestUpdateStageTableCoversUpdateSteps(t *testing.T) {
	want := []string{
		provision.StepPreflight, provision.StepRelease, provision.StepDeploy,
		provision.StepSecrets, provision.StepVerify,
	}
	covered := map[string]int{}
	for _, def := range updateStageTable {
		if len(def.steps) == 0 {
			t.Errorf("stage %q has no steps", def.id)
		}
		for _, id := range def.steps {
			covered[id]++
		}
	}
	for _, id := range want {
		if covered[id] != 1 {
			t.Errorf("step %q covered %d times, want exactly 1", id, covered[id])
		}
	}
	if len(covered) != len(want) {
		t.Errorf("update stage table covers %v, want exactly %v", covered, want)
	}
}

// TestUpdateRunInfoRendersUpdateCopy proves an update run renders update
// copy everywhere: the error page names the update, its resume command and
// the update stages only — never setup instructions.
func TestUpdateRunInfoRendersUpdateCopy(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour)
	s.SetRunInfo("update", "mistral-review update --release-version 0.1.1")
	s.SetStatusFunc(func() []StepView {
		return []StepView{
			{ID: provision.StepPreflight, Status: state.StatusDone},
			{ID: provision.StepRelease, Status: state.StatusDone},
			{ID: provision.StepDeploy, Status: state.StatusFailed},
			{ID: provision.StepSecrets, Status: state.StatusPending},
			{ID: provision.StepVerify, Status: state.StatusPending},
		}
	})
	s.Finish(errors.New("step deploy: synthetic failure"))

	_, html := getHome(t, s)
	for _, want := range []string{
		"Update stopped",
		"The update failed",
		"step deploy: synthetic failure",
		"Resume the update",
		"mistral-review update --release-version 0.1.1",
		`action="/api/close"`,
		// The indicator shows the update stages only.
		"Preflight", "Deployment", "Secrets", "Verification",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("update error page missing %q", want)
		}
	}
	for _, unwanted := range []string{
		"Setup stopped", "The setup failed", "Resume the setup",
		"Configuration", "GitHub App", "Webhook", "Installation",
	} {
		if strings.Contains(html, unwanted) {
			t.Errorf("update error page shows setup copy %q", unwanted)
		}
	}
	if strings.Contains(html, `http-equiv="refresh"`) {
		t.Error("update error page auto-refreshes")
	}
}

// TestUpdateFinishSuccessRendersUpdateDonePage proves a successful update
// renders the update completion copy, not the setup one.
func TestUpdateFinishSuccessRendersUpdateDonePage(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour)
	s.SetRunInfo("update", "mistral-review update --release-version 0.1.1")
	s.Finish(nil)

	_, html := getHome(t, s)
	for _, want := range []string{"Update complete", "After the update", `action="/api/close"`} {
		if !strings.Contains(html, want) {
			t.Errorf("update done page missing %q", want)
		}
	}
	for _, unwanted := range []string{"Setup complete", "Make your first review"} {
		if strings.Contains(html, unwanted) {
			t.Errorf("update done page shows setup copy %q", unwanted)
		}
	}
}

// TestUpdateAbortButtonNamesUpdate proves the abort form of a live update
// run names the update and its resume command.
func TestUpdateAbortButtonNamesUpdate(t *testing.T) {
	s := newTestServer(t)
	s.SetRunInfo("update", "mistral-review update --release-version 0.1.1")
	confirmDone := make(chan struct{})
	go func() {
		_, _ = s.Confirm(context.Background(), "Proceed with the update?")
		close(confirmDone)
	}()
	waitForPending(t, s)

	_, html := getHome(t, s)
	for _, want := range []string{"Stop the update", "Abort update", "mistral-review update --release-version 0.1.1"} {
		if !strings.Contains(html, want) {
			t.Errorf("update prompt page missing %q", want)
		}
	}
	if strings.Contains(html, "Abort setup") {
		t.Error("update prompt page shows the setup abort label")
	}
	s.Close() // fails the pending prompt
	<-confirmDone
}

// TestSetRunInfoFallsBackToSetup proves an unknown kind can never render
// another command's instructions: it falls back to the setup copy.
func TestSetRunInfoFallsBackToSetup(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour)
	s.SetRunInfo("publish", "")
	s.Finish(nil)

	_, html := getHome(t, s)
	if !strings.Contains(html, "Setup complete") {
		t.Error("unknown kind did not fall back to the setup copy")
	}
	if strings.Contains(html, "publish") {
		t.Error("unknown kind leaked into the page")
	}
}

// TestCloseResponseCompleteBeforeShutdown proves the close confirmation is
// written as one complete, explicitly-sized response BEFORE the shutdown is
// signaled: the process may exit immediately after, and a chunked or
// unflushed response could be cut mid-delivery.
func TestCloseResponseCompleteBeforeShutdown(t *testing.T) {
	s := newTestServer(t)
	s.SetFinalWindow(time.Hour, time.Hour) // only the close click ends it
	s.Finish(nil)

	resp, err := freshClient().PostForm(s.URL()+"/api/close", url.Values{"token": {s.Token()}})
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("close status = %d, want 200", resp.StatusCode)
	}
	if cl := resp.Header.Get("Content-Length"); cl == "" {
		t.Error("close response has no Content-Length (a chunked response can be cut by the immediate shutdown)")
	} else if cl != strconv.Itoa(len(body)) {
		t.Errorf("Content-Length = %s, body is %d bytes", cl, len(body))
	}
	if !strings.HasSuffix(strings.TrimSpace(string(body)), "</html>") {
		t.Error("close response body is truncated (missing </html>)")
	}
	if !strings.Contains(string(body), "The assistant is closed") {
		t.Error("close response missing the confirmation copy")
	}
	waitClosedWithin(t, s, 3*time.Second)
}

// TestAbortCancellationOrderedBeforeAcknowledgement proves the abort handler
// is invoked synchronously BEFORE the confirmation is written: cancellation
// must be ordered before the acknowledgement, so a client that has received
// the 200 already observes the cancelled context (a blocked step released on
// the strength of the response unwinds as interrupted, not as an ordinary
// failure). The acknowledgement itself is still delivered complete.
func TestAbortCancellationOrderedBeforeAcknowledgement(t *testing.T) {
	s := newTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ran := make(chan struct{})
	release := make(chan struct{})
	s.SetAbortFunc(func() {
		cancel()
		close(ran)
		<-release
	})

	// Park the abort handler: while it is still running, no response byte may
	// reach the client — the handler is invoked before the confirmation is
	// written, not in a detached goroutine after it.
	type result struct {
		resp *http.Response
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		resp, err := freshClient().PostForm(s.URL()+"/api/abort", url.Values{"token": {s.Token()}})
		resCh <- result{resp, err}
	}()
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("abort handler never ran")
	}
	select {
	case r := <-resCh:
		t.Fatalf("response observable while the abort handler was still running: %v", r.err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)

	// Once the handler returns, the acknowledgement arrives complete.
	var r result
	select {
	case r = <-resCh:
	case <-time.After(2 * time.Second):
		t.Fatal("acknowledgement never arrived after the abort handler returned")
	}
	if r.err != nil {
		t.Fatalf("abort: %v", r.err)
	}
	body, _ := io.ReadAll(r.resp.Body)
	r.resp.Body.Close()
	if r.resp.StatusCode != http.StatusOK {
		t.Fatalf("abort status = %d, want 200", r.resp.StatusCode)
	}
	if !strings.Contains(string(body), "abort requested") {
		t.Errorf("abort response = %q", body)
	}
	// The client received the acknowledgement only after the handler ran: the
	// cancelled context is already observable at this point.
	if ctx.Err() == nil {
		t.Error("acknowledgement received before the cancellation took effect")
	}
}

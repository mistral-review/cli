package webui

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/github"
	"github.com/mistral-review/cli/internal/provision"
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
	if resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Error("missing no-referrer")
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

	noRedirect := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	post := func(token, origin string) *http.Response {
		form := url.Values{"answer": {"yes"}}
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

	// The home page renders the prompt with its default value and a label.
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	for _, want := range []string{"Your name?", `value="default-name"`, `for="answer-value"`, "Abort setup"} {
		if !strings.Contains(html, want) {
			t.Errorf("home page missing %q", want)
		}
	}

	form := url.Values{"answer": {"yes"}, "value": {"octocat"}, "token": {s.Token()}}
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
	if err != ErrStateExpired {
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
	if _, err := s.WaitForManifestCode(context.Background(), state); err != ErrStateInvalid {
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
	if _, err := s.WaitForManifestCode(context.Background(), state); err != ErrStateInvalid {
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
	if err := <-waitErr; err != context.Canceled {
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
	if _, err := s.WaitForManifestCode(context.Background(), state); err != ErrStateInvalid {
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
	if _, err := s.WaitForManifestCode(context.Background(), state); err != ErrStateExpired {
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

	// With token: triggers the abort handler.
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
	resp, err := http.Get(s.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(body)
	for _, want := range []string{"Do the thing", "step one", "step two", "https://example.com", "Done"} {
		if !strings.Contains(html, want) {
			t.Errorf("manual page missing %q", want)
		}
	}
	// Confirm it.
	resp, err = http.PostForm(s.URL()+"/api/respond", url.Values{"answer": {"yes"}, "token": {s.Token()}})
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

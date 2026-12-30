package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/state"
	"github.com/mistral-review/cli/internal/terminalui"
)

// TestEnsureKeyEnvPresent verifies the automation path: an exported key is
// used as-is, never displayed, and the cleanup does not clear a key we did
// not set.
func TestEnsureKeyEnvPresent(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "test-key")
	var stdout, stderr bytes.Buffer
	ui := terminalui.New(strings.NewReader(""), &stdout)
	cleanup, err := ensureProvisioningKey(context.Background(), ui, &stdout, &stderr)
	if err != nil {
		t.Fatalf("ensureProvisioningKey: %v", err)
	}
	cleanup()
	if os.Getenv("MISTRAL_API_KEY") != "test-key" {
		t.Errorf("cleanup cleared a key it did not set")
	}
	out := stdout.String()
	if strings.Contains(out, "test-key") {
		t.Errorf("key value leaked into output:\n%s", out)
	}
	if !strings.Contains(out, "never displayed") {
		t.Errorf("missing in-memory note:\n%s", out)
	}
}

// TestEnsureKeyNonTTY verifies the noninteractive path: without an env key
// and without a terminal, setup refuses with actionable guidance instead of
// reading a secret from a pipe.
func TestEnsureKeyNonTTY(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "")
	var stdout, stderr bytes.Buffer
	ui := terminalui.New(strings.NewReader("piped-secret\n"), &stdout)
	_, err := ensureProvisioningKey(context.Background(), ui, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected an error without env key on non-TTY stdin")
	}
	if !strings.Contains(err.Error(), "MISTRAL_API_KEY") {
		t.Errorf("error should name the env var: %v", err)
	}
	all := stdout.String() + stderr.String()
	for _, want := range []string{"export MISTRAL_API_KEY", keyCreationURL, "never echoed"} {
		if !strings.Contains(all, want) {
			t.Errorf("guidance missing %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "piped-secret") {
		t.Errorf("piped secret leaked into output")
	}
	if os.Getenv("MISTRAL_API_KEY") != "" {
		t.Errorf("env should stay unset on the refusal path")
	}
}

// TestEnsureKeyPrompted verifies the hidden local prompt: the typed key is
// held in the process environment (memory only), never echoed, and the
// cleanup clears it.
func TestEnsureKeyPrompted(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "")
	t.Cleanup(func() { os.Unsetenv("MISTRAL_API_KEY") })

	old := promptHiddenKey
	defer func() { promptHiddenKey = old }()
	promptHiddenKey = func(ctx context.Context, ui *terminalui.UI, prompt string) (string, error) {
		if !strings.Contains(prompt, "hidden") {
			t.Errorf("prompt should announce hidden input: %q", prompt)
		}
		return "typed-secret-key", nil
	}

	var stdout, stderr bytes.Buffer
	ui := terminalui.New(strings.NewReader(""), &stdout)
	cleanup, err := ensureProvisioningKey(context.Background(), ui, &stdout, &stderr)
	if err != nil {
		t.Fatalf("ensureProvisioningKey: %v", err)
	}
	if os.Getenv("MISTRAL_API_KEY") != "typed-secret-key" {
		t.Errorf("prompted key not held in the process environment")
	}
	if strings.Contains(stdout.String()+stderr.String(), "typed-secret-key") {
		t.Errorf("prompted key leaked into output:\n%s%s", stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "memory") {
		t.Errorf("missing in-memory lifetime note:\n%s", stdout.String())
	}
	cleanup()
	if os.Getenv("MISTRAL_API_KEY") != "" {
		t.Errorf("cleanup did not clear the prompted key")
	}
}

// TestEnsureKeyPromptCancelled verifies that a cancelled hidden prompt
// (Ctrl-C) aborts with guidance and sets nothing.
func TestEnsureKeyPromptCancelled(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "")
	old := promptHiddenKey
	defer func() { promptHiddenKey = old }()
	promptHiddenKey = func(ctx context.Context, ui *terminalui.UI, prompt string) (string, error) {
		return "", context.Canceled
	}
	var stdout, stderr bytes.Buffer
	ui := terminalui.New(strings.NewReader(""), &stdout)
	_, err := ensureProvisioningKey(context.Background(), ui, &stdout, &stderr)
	if err == nil {
		t.Fatal("expected an error on cancelled prompt")
	}
	if os.Getenv("MISTRAL_API_KEY") != "" {
		t.Errorf("env should stay unset after cancellation")
	}
	if !strings.Contains(stderr.String(), "export MISTRAL_API_KEY") {
		t.Errorf("missing remediation guidance:\n%s", stderr.String())
	}
}

// TestEnsureKeyEmptyRefused verifies an empty answer is refused.
func TestEnsureKeyEmptyRefused(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "")
	old := promptHiddenKey
	defer func() { promptHiddenKey = old }()
	promptHiddenKey = func(ctx context.Context, ui *terminalui.UI, prompt string) (string, error) {
		return "   ", nil
	}
	var stdout, stderr bytes.Buffer
	ui := terminalui.New(strings.NewReader(""), &stdout)
	if _, err := ensureProvisioningKey(context.Background(), ui, &stdout, &stderr); err == nil {
		t.Fatal("expected an error for an empty key")
	}
	if os.Getenv("MISTRAL_API_KEY") != "" {
		t.Errorf("env should stay unset for an empty key")
	}
}

// TestRunSetupMissingKeyNonTTY drives the real entrypoint without a key on
// non-TTY stdin: it must fail fast with guidance, before starting the
// loopback assistant or touching remote services.
func TestRunSetupMissingKeyNonTTY(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "")
	var stdout, stderr bytes.Buffer
	code := Run([]string{"setup", "--home", filepath.Join(t.TempDir(), "home"), "--ui", "terminal"}, strings.NewReader(""), &stdout, &stderr)
	if code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	all := stdout.String() + stderr.String()
	if !strings.Contains(all, "MISTRAL_API_KEY") {
		t.Errorf("output should explain the missing key:\n%s", all)
	}
	if !strings.Contains(all, keyCreationURL) {
		t.Errorf("output should link the key creation page:\n%s", all)
	}
	if strings.Contains(all, "Local web assistant listening") {
		t.Errorf("assistant should not start when the key is missing:\n%s", all)
	}
}

// TestRunSetupBriefingAndStages drives a setup that stops at the first
// refusal and asserts the entrypoint wiring: briefing, key note, numbered
// stages, plain output without ANSI. Fake upstream services are used so no
// real network call happens.
func TestRunSetupBriefingAndStages(t *testing.T) {
	services := newE2EServices(t)
	t.Setenv("MISTRAL_API_KEY", "test-key")
	oldRunner := newRunner
	defer func() { newRunner = oldRunner }()
	newRunner = func() preflight.Runner { return fakeRunner{} }

	var stdout, stderr bytes.Buffer
	// Refuse the deployment target at the first confirm.
	code := Run([]string{
		"setup",
		"--home", filepath.Join(t.TempDir(), "home"),
		"--release-base-url", services.relSrv.URL,
		"--github-api-url", services.ghSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
		"--ui", "terminal", "--no-browser",
	}, strings.NewReader("n\n"), &stdout, &stderr)
	if code != 1 {
		t.Errorf("exit = %d, want 1 (target refused)", code)
	}
	out := stdout.String()
	for _, want := range []string{
		"Mistral Review",
		"Setup - terminal",
		"Mode:",
		"Key:",
		"Billing:",
		"process-only",
		"MISTRAL_API_KEY is set",
		"[1/11] Preflight",
		"Confirm the deployment target",
		"ERROR Preflight",
		"unset MISTRAL_API_KEY",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Two authentications are involved") {
		t.Errorf("default briefing retained the long authentication wall:\n%s", out)
	}
	if got := strings.Count(out+stderr.String(), "target refused by user"); got != 1 {
		t.Errorf("failure rendered %d times, want exactly once:\n%s%s", got, out, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Setup stopped") || !strings.Contains(stderr.String(), "Rerun `mistral-review setup`") {
		t.Errorf("missing concise outcome/resume command:\n%s", stderr.String())
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("non-TTY output contains ANSI sequences: %q", out)
	}
	if strings.Contains(out+stderr.String(), "test-key") {
		t.Errorf("key value leaked into output")
	}
}

// TestRunSetupEOFCancelsCleanly simulates the input disappearing mid-prompt
// (closed pipe, SSH disconnect): the run must stop with an error, leave the
// step resumable, and never hang. Fake upstream services are used so no real
// network call happens.
func TestRunSetupEOFCancelsCleanly(t *testing.T) {
	services := newE2EServices(t)
	t.Setenv("MISTRAL_API_KEY", "test-key")
	oldRunner := newRunner
	defer func() { newRunner = oldRunner }()
	newRunner = func() preflight.Runner { return fakeRunner{} }

	home := filepath.Join(t.TempDir(), "home")
	pr, pw := io.Pipe()
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- Run([]string{
			"setup",
			"--home", home,
			"--release-base-url", services.relSrv.URL,
			"--github-api-url", services.ghSrv.URL,
			"--mistral-api-url", services.iSrv.URL,
			"--ui", "terminal", "--no-browser",
		}, pr, stdout, stderr)
	}()

	// Wait until the first prompt is on screen, then drop the input.
	waitForOutput(t, stdout, "Confirm the deployment target")
	pw.Close()

	select {
	case code := <-done:
		if code != 1 {
			t.Errorf("exit = %d, want 1", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("setup hung after stdin EOF")
	}
	if !strings.Contains(stderr.String(), "Setup stopped") {
		t.Errorf("missing stop message:\n%s", stderr.String())
	}
	// The interrupted step stays resumable: no resource was created and the
	// state records the step as not done.
	st, err := state.NewStore(home).Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	rec := st.Steps["preflight"]
	if rec == nil || rec.Status == state.StatusDone {
		t.Errorf("preflight should not be done after EOF: %+v", rec)
	}
}

// TestRunSetupInterruptSignal sends a real SIGINT to the process while a
// prompt is blocked: the signal context must cancel the prompt and the run
// must exit promptly (the Ctrl-C path). Skipped on Windows where signaling
// self is unsupported. Fake upstream services are used so no real network
// call happens.
func TestRunSetupInterruptSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sending os.Interrupt to self is not supported on Windows")
	}
	services := newE2EServices(t)
	t.Setenv("MISTRAL_API_KEY", "test-key")
	oldRunner := newRunner
	defer func() { newRunner = oldRunner }()
	newRunner = func() preflight.Runner { return fakeRunner{} }

	home := filepath.Join(t.TempDir(), "home")
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()
	stdout := &syncBuffer{}
	stderr := &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- Run([]string{
			"setup",
			"--home", home,
			"--release-base-url", services.relSrv.URL,
			"--github-api-url", services.ghSrv.URL,
			"--mistral-api-url", services.iSrv.URL,
			"--ui", "terminal", "--no-browser",
		}, pr, stdout, stderr)
	}()

	waitForOutput(t, stdout, "Confirm the deployment target")
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal: %v", err)
	}

	select {
	case code := <-done:
		if code != 1 {
			t.Errorf("exit = %d, want 1", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("setup did not stop after SIGINT")
	}
	all := stdout.String() + stderr.String()
	if !strings.Contains(all, "interrupted") {
		t.Errorf("output should report the interruption:\n%s", all)
	}
}

// waitForOutput polls a concurrency-safe buffer until it contains want.
func waitForOutput(t *testing.T, buf *syncBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(buf.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("output never contained %q:\n%s", want, buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestUpdateMissingKeyNonTTY verifies update refuses early without a key on
// non-TTY stdin.
func TestUpdateMissingKeyNonTTY(t *testing.T) {
	t.Setenv("MISTRAL_API_KEY", "")
	var stdout, stderr bytes.Buffer
	code := Run([]string{"update", "--home", filepath.Join(t.TempDir(), "home"), "--release-version", "0.1.1"}, strings.NewReader(""), &stdout, &stderr)
	if code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	if !strings.Contains(stdout.String()+stderr.String(), "MISTRAL_API_KEY") {
		t.Errorf("output should explain the missing key:\n%s%s", stdout.String(), stderr.String())
	}
}

// TestHelpMentionsModes verifies the advertised mode choice and key handling
// in --help (issue #8/#9 discoverability).
func TestHelpMentionsModes(t *testing.T) {
	var out bytes.Buffer
	if code := Run([]string{"help"}, strings.NewReader(""), &out, &bytes.Buffer{}); code != 0 {
		t.Fatalf("exit = %d", code)
	}
	for _, want := range []string{"--ui web|terminal", "MISTRAL_API_KEY", "NO_COLOR", "MISTRAL_REVIEW_ACCESSIBLE", "--no-browser", "--verbose", "hidden"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("help missing %q:\n%s", want, out.String())
		}
	}
}

// TestBriefingDistinguishesRuntimeAuthentications verifies the issue #8
// finding fix: the briefing and the key footnotes must distinguish GitHub App
// authentication (worker -> GitHub) from the managed Mistral runtime
// (worker -> Mistral models), and must never claim that runtime
// authentication uses the GitHub App secrets.
func TestBriefingDistinguishesRuntimeAuthentications(t *testing.T) {
	var briefing bytes.Buffer
	printSetupBriefing(&briefing, "terminal", true)
	briefingText := briefing.String()

	for _, want := range []string{
		"GitHub App authentication",
		"managed Mistral runtime",
		"runtime identity",
		"Two authentications are involved",
	} {
		if !strings.Contains(briefingText, want) {
			t.Errorf("briefing missing %q:\n%s", want, briefingText)
		}
	}
	for _, conflated := range []string{
		"runtime authentication uses the GitHub App secrets",
	} {
		if strings.Contains(briefingText, conflated) {
			t.Errorf("briefing conflates GitHub App authentication with the managed runtime: %q", conflated)
		}
	}

	var footnotes bytes.Buffer
	printKeyFootnotes(&footnotes, true)
	footnotesText := footnotes.String()
	if !strings.Contains(footnotesText, "GitHub App authentication") || !strings.Contains(footnotesText, "managed") {
		t.Errorf("footnotes must name both runtime authentications:\n%s", footnotesText)
	}
	if strings.Contains(footnotesText, "runtime authentication uses the GitHub App secrets") {
		t.Errorf("footnotes conflate GitHub App authentication with the managed runtime:\n%s", footnotesText)
	}
}

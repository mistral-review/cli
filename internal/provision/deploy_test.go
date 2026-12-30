package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The actual sanitized error output observed in issue #11 (Mistral CLI
// v0.26.1, workspace renamed after login): exit 7, worker skipped.
const issue11ErrorJSON = `{"ok":false,"modules":[{"name":"worker","outcome":"skipped"}],"error":{"code":"invalid","exitCode":7,"message":"No workspace matching \"Default Workspace\". You can use: <renamed workspace>."}}`

func TestParseDeployResultSuccessPureJSON(t *testing.T) {
	name, err := parseDeployResult([]byte(`{"ok":true,"deployment_name":"mistral-review-worker"}`), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if name != "mistral-review-worker" {
		t.Errorf("name = %q", name)
	}
}

func TestParseDeployResultSuccessMixedWithProgress(t *testing.T) {
	// Issue #13: a JSON result mixed with progress lines must still parse.
	stdout := "Deploying app...\nUploading archive (1.2 MB)...\n" +
		`{"ok":true,"deployment":{"name":"mistral-review-worker","id":"dep-1"}}` + "\nBuild started.\n"
	name, err := parseDeployResult([]byte(stdout), []byte("some stderr progress\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if name != "mistral-review-worker" {
		t.Errorf("name = %q", name)
	}
}

func TestParseDeployResultModulesArrayShape(t *testing.T) {
	// The modules array shape observed in issue #11/#13 outputs. The
	// module's own name ("worker") must NEVER be returned as the
	// deployment name.
	stdout := `{"ok":true,"modules":[{"name":"worker","outcome":"deployed","deployment":"mistral-review-worker"}]}`
	name, err := parseDeployResult([]byte(stdout), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if name != "mistral-review-worker" {
		t.Errorf("name = %q, want the deployment name, not the module name", name)
	}
}

func TestParseDeployResultModulesArrayWithoutDeploymentKey(t *testing.T) {
	// Modules carry only their own names: no deployment name is
	// discoverable and "" must be returned (the caller reconciles or
	// asks) — the module name must not leak through.
	stdout := `{"ok":true,"modules":[{"name":"worker","outcome":"deployed"}]}`
	name, err := parseDeployResult([]byte(stdout), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if name != "" {
		t.Errorf("name = %q, want empty (module name is not a deployment name)", name)
	}
}

func TestParseDeployResultNestedShapes(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"name":"root-name"}`, "root-name"},
		{`{"result":{"name":"result-name"}}`, "result-name"},
		{`{"app":{"name":"app-name"}}`, "app-name"},
		{`{"app_name":"app-name-2"}`, "app-name-2"},
		{`{"deploymentName":"dn"}`, "dn"},
		{`[{"deployment_name":"arr-name"}]`, "arr-name"},
		{`{"data":{"deployment":{"name":"deep"}}}`, "deep"},
		{`{"ok":true}`, ""},
		{`not json at all`, ""},
		{``, ""},
	} {
		name, err := parseDeployResult([]byte(tc.in), nil, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.in, err)
		}
		if name != tc.want {
			t.Errorf("input %s: name = %q, want %q", tc.in, name, tc.want)
		}
	}
}

func TestParseDeployResultIssue11StructuredError(t *testing.T) {
	// The actual sanitized v0.26.1 failure from issue #11.
	runErr := errors.New("exit status 7")
	name, err := parseDeployResult([]byte(issue11ErrorJSON), nil, runErr)
	if name != "" {
		t.Errorf("name = %q, want empty on failure", name)
	}
	var depErr *DeployError
	if !errors.As(err, &depErr) {
		t.Fatalf("expected *DeployError, got %T: %v", err, err)
	}
	if depErr.Code != "invalid" || depErr.ExitCode != 7 {
		t.Errorf("structured fields = code %q exitCode %d", depErr.Code, depErr.ExitCode)
	}
	if !strings.Contains(depErr.Message, "No workspace matching") {
		t.Errorf("message = %q", depErr.Message)
	}
	if !strings.Contains(depErr.Recovery(), "revalidate the target") {
		t.Errorf("recovery = %q", depErr.Recovery())
	}
	// The raw JSON must not be embedded verbatim in the error text.
	if strings.Contains(err.Error(), `"modules"`) {
		t.Errorf("error embeds raw output: %v", err)
	}
}

func TestParseDeployResultErrorOnStderr(t *testing.T) {
	// The structured error may travel on the stderr channel while stdout
	// carries progress.
	runErr := errors.New("exit status 1")
	_, err := parseDeployResult([]byte("progress\n"), []byte(issue11ErrorJSON), runErr)
	var depErr *DeployError
	if !errors.As(err, &depErr) {
		t.Fatalf("expected *DeployError, got %T", err)
	}
	if depErr.ExitCode != 7 || depErr.Code != "invalid" {
		t.Errorf("structured fields = %+v", depErr)
	}
	if depErr.StdoutLen == 0 || depErr.StderrLen == 0 {
		t.Errorf("captured lengths not recorded: %+v", depErr)
	}
}

func TestParseDeployResultUnstructuredErrorWithholdsOutput(t *testing.T) {
	// No structured error: the raw output (which may contain secrets) must
	// be withheld and the error must point at local inspection.
	secret := "sk-secret-value-123"
	runErr := errors.New("exit status 2")
	_, err := parseDeployResult([]byte("token "+secret+"\n"), []byte("more "+secret), runErr)
	var depErr *DeployError
	if !errors.As(err, &depErr) {
		t.Fatalf("expected *DeployError, got %T", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error leaks raw output: %v", err)
	}
	if !strings.Contains(err.Error(), "raw output withheld") {
		t.Errorf("error must explain the withholding: %v", err)
	}
	if depErr.Recovery() == "" {
		t.Error("a recovery action must always be provided")
	}
}

func TestParseDeployResultMessageBounded(t *testing.T) {
	long := strings.Repeat("x", 1000)
	doc := fmt.Sprintf(`{"error":{"code":"invalid","exitCode":3,"message":%q}}`, long)
	_, err := parseDeployResult([]byte(doc), nil, errors.New("exit status 3"))
	var depErr *DeployError
	if !errors.As(err, &depErr) {
		t.Fatalf("expected *DeployError, got %T", err)
	}
	if len(depErr.Message) > maxStructuredMessage {
		t.Errorf("message not bounded: %d chars", len(depErr.Message))
	}
}

func TestParseDeployResultExitCodeString(t *testing.T) {
	doc := `{"error":{"code":"invalid","exitCode":"7","message":"boom"}}`
	_, err := parseDeployResult([]byte(doc), nil, errors.New("exit status 7"))
	var depErr *DeployError
	if !errors.As(err, &depErr) {
		t.Fatalf("expected *DeployError, got %T", err)
	}
	if depErr.ExitCode != 7 {
		t.Errorf("exitCode = %d", depErr.ExitCode)
	}
}

func TestDeployErrorRecoveryMapping(t *testing.T) {
	cases := []struct {
		msg  string
		want string
	}{
		{`No workspace matching "Default Workspace".`, "revalidate the target"},
		{"unauthorized: check your api key", "mistral login"},
		{"build failed somehow", "rerun the deploy command manually"},
	}
	for _, tc := range cases {
		depErr := &DeployError{Stage: "deploy", ExitCode: 7, Message: tc.msg, Err: errors.New("exit status 7")}
		if !strings.Contains(depErr.Recovery(), tc.want) {
			t.Errorf("message %q: recovery %q should contain %q", tc.msg, depErr.Recovery(), tc.want)
		}
	}
}

func TestBuildDeployArgs(t *testing.T) {
	args := buildDeployArgs("org-id", "ws-id", true)
	joined := strings.Join(args, " ")
	for _, want := range []string{"apps", "deploy", "--organization org-id", "--workspace ws-id", "--json", "--from-disk"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q missing %q", joined, want)
		}
	}
	if strings.Contains(strings.Join(buildDeployArgs("o", "w", false), " "), "--from-disk") {
		t.Error("--from-disk must be omitted when fromDisk is false")
	}
}

// TestExecDeploySeparatesStdoutStderr proves end-to-end (non-Windows only)
// that ExecDeploy captures the two streams separately: a fake `mistral`
// that writes a JSON result on stdout and noise on stderr must yield the
// parsed name, and a failing fake must yield a structured DeployError
// without leaking the stderr noise.
func TestExecDeploySeparatesStdoutStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fake mistral is not portable to Windows")
	}
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(dir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"echo 'progress line on stdout'\n" +
		"echo 'noise on stderr that must not be parsed as JSON' >&2\n" +
		"echo '{\"ok\":true,\"deployment_name\":\"from-stdout\"}'\n"
	if err := os.WriteFile(filepath.Join(binDir, "mistral"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	name, err := ExecDeploy(context.Background(), workDir, "org", "ws", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if name != "from-stdout" {
		t.Errorf("name = %q", name)
	}

	failScript := "#!/bin/sh\n" +
		"echo '{\"ok\":false,\"error\":{\"code\":\"invalid\",\"exitCode\":7,\"message\":\"No workspace matching \\\"Old\\\".\"}}' >&2\n" +
		"echo 'secret-noise' >&2\n" +
		"exit 7\n"
	if err := os.WriteFile(filepath.Join(binDir, "mistral"), []byte(failScript), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = ExecDeploy(context.Background(), workDir, "org", "ws", true, nil)
	var depErr *DeployError
	if !errors.As(err, &depErr) {
		t.Fatalf("expected *DeployError, got %T: %v", err, err)
	}
	if depErr.ExitCode != 7 {
		t.Errorf("exitCode = %d", depErr.ExitCode)
	}
	if strings.Contains(err.Error(), "secret-noise") {
		t.Errorf("stderr noise leaked into the error: %v", err)
	}
}

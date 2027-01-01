package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/selfupdate"
	"github.com/mistral-review/cli/internal/state"
)

func TestSelfUpdateDispatchThroughRunDoesNotTouchHome(t *testing.T) {
	home := t.TempDir()
	// Malformed sentinels are tripwires for accidental state or credential
	// loads. Comparing their bytes and the directory entries afterwards
	// detects writes as well. The real engine's verification-subprocess tests
	// separately cover plain `version` execution and credential filtering.
	sentinels := map[string][]byte{
		state.StateFile:       []byte("{not valid state JSON\n"),
		state.CredentialsFile: []byte("{not valid credentials JSON\n"),
	}
	for name, body := range sentinels {
		if err := os.WriteFile(filepath.Join(home, name), body, 0o600); err != nil {
			t.Fatalf("write %s sentinel: %v", name, err)
		}
	}
	t.Setenv("MISTRAL_REVIEW_HOME", home)
	t.Setenv("MISTRAL_API_KEY", "fake-mistral-key")
	t.Setenv("GITHUB_TOKEN", "fake-github-token")

	executable := filepath.Join(t.TempDir(), "mistral-review")
	oldExecutable := selfUpdateExecutablePath
	oldRun := selfUpdateRun
	t.Cleanup(func() {
		selfUpdateExecutablePath = oldExecutable
		selfUpdateRun = oldRun
	})
	selfUpdateExecutablePath = func() (string, error) { return executable, nil }

	var stdout, stderr bytes.Buffer
	called := false
	selfUpdateRun = func(ctx context.Context, opts selfupdate.Options) error {
		called = true
		if ctx == nil {
			t.Error("self-update received a nil context")
		}
		if opts.CurrentVersion != Version {
			t.Errorf("CurrentVersion = %q, want %q", opts.CurrentVersion, Version)
		}
		if opts.RequestedVersion != "1.2.3" {
			t.Errorf("RequestedVersion = %q, want 1.2.3", opts.RequestedVersion)
		}
		if opts.ExecutablePath != executable {
			t.Errorf("ExecutablePath = %q, want %q", opts.ExecutablePath, executable)
		}
		if opts.Stdout != &stdout || opts.Stderr != &stderr {
			t.Error("stdout/stderr were not forwarded to self-update")
		}
		fmt.Fprint(opts.Stdout, "fake self-update stdout\n")
		fmt.Fprint(opts.Stderr, "fake self-update stderr\n")
		return nil
	}

	code := Run([]string{"self-update", "--version", "1.2.3"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("self-update exit = %d, want 0; stderr = %q", code, stderr.String())
	}
	if !called {
		t.Fatal("Run did not dispatch self-update to selfUpdateRun")
	}
	if !strings.Contains(stdout.String(), "fake self-update stdout") || !strings.Contains(stderr.String(), "fake self-update stderr") {
		t.Errorf("self-update writers were not preserved: stdout = %q, stderr = %q", stdout.String(), stderr.String())
	}

	// The verification subprocess invokes exactly `version`. Exercise that
	// dispatch against the same malformed sentinels; internal/selfupdate's
	// tests execute the real subprocess with its filtered environment.
	var versionOut, versionErr bytes.Buffer
	if code := Run([]string{"version"}, strings.NewReader(""), &versionOut, &versionErr); code != 0 {
		t.Fatalf("version verification dispatch exit = %d, stderr = %q", code, versionErr.String())
	}
	if got, want := versionOut.String(), "mistral-review "+Version+"\n"; got != want {
		t.Errorf("version verification output = %q, want %q", got, want)
	}

	for name, want := range sentinels {
		got, err := os.ReadFile(filepath.Join(home, name))
		if err != nil {
			t.Fatalf("read %s sentinel after self-update: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s changed during self-update", name)
		}
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(sentinels) {
		t.Errorf("self-update created files in the state home: %v", entries)
	}

	var helpOut, helpErr bytes.Buffer
	if code := Run([]string{"help"}, strings.NewReader(""), &helpOut, &helpErr); code != 0 {
		t.Fatalf("help exit = %d, stderr = %q", code, helpErr.String())
	}
	if !strings.Contains(helpOut.String(), "self-update [--version X.Y.Z|X.Y.Z-suffix]") {
		t.Errorf("usage missing self-update syntax:\n%s", helpOut.String())
	}
}

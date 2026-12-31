package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/state"
)

type cliUpdateDeployCall struct {
	org       string
	workspace string
}

func newCLIUpdateFixture(t *testing.T) (string, *e2eServices, *[]cliUpdateDeployCall) {
	t.Helper()
	useReleasedCLIVersion(t)
	// --no-browser: the setup fixture must never invoke the real OS opener.
	// The process-wide TestMain guard is fail-closed as a second layer, but
	// the fixture itself must not ask for a browser at all.
	_, _, code, home, services := runScriptedSetupFixture(t, "--no-browser")
	if code != 0 {
		t.Fatalf("setup exit code = %d", code)
	}

	oldRunner, oldDeploy := newRunner, deployFunc
	t.Cleanup(func() { newRunner, deployFunc = oldRunner, oldDeploy })
	newRunner = func() preflight.Runner { return fakeRunner{} }
	calls := &[]cliUpdateDeployCall{}
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		*calls = append(*calls, cliUpdateDeployCall{org: org, workspace: workspace})
		writeE2EDeploymentBlock(t, workDir)
		services.markDeployed()
		return "mistral-review-worker", nil
	}
	return home, services, calls
}

func runCLIUpdate(t *testing.T, home string, services *e2eServices, input string, extraArgs ...string) (int, string, string) {
	t.Helper()
	args := []string{
		"update", "--home", home,
		"--release-base-url", services.relSrv.URL,
		"--github-api-url", services.ghSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
		"--ui", "terminal", "--no-browser",
	}
	args = append(args, extraArgs...)
	var stdout, stderr bytes.Buffer
	code := Run(args, strings.NewReader(input), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func assertCLIResourcesUnchanged(t *testing.T, services *e2eServices, before map[string]int) {
	t.Helper()
	for key, want := range before {
		if got := services.count(key); got != want {
			t.Errorf("resource call %s changed from %d to %d", key, want, got)
		}
	}
}

func cliResourceCounts(services *e2eServices) map[string]int {
	counts := map[string]int{}
	for _, key := range []string{"conversions", "webhooks", "triggers", "hookconfig.PATCH", "installations"} {
		counts[key] = services.count(key)
	}
	return counts
}

func TestCLIUpdateDeclineAllowsRediscoveryAndPinSwitch(t *testing.T) {
	home, services, calls := newCLIUpdateFixture(t)
	beforeResources := cliResourceCounts(services)
	store := state.NewStore(home)
	beforeState, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	beforeDeploy := *beforeState.Steps[provision.StepDeploy]

	// Discovery selects v0.1.1. Refusing the billed prompt is a clean
	// pre-mutation cancellation: no deploy, no pending pin, and the prior
	// completed setup records are restored.
	code, stdout, stderr := runCLIUpdate(t, home, services, "n\n")
	if code != 1 {
		t.Fatalf("declined update exit = %d, want non-zero\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	combined := stdout + stderr
	if !strings.Contains(combined, "Update declined") || !strings.Contains(combined, "no update target remains pinned") || strings.Contains(combined, "Update finished") {
		t.Fatalf("decline was reported as a misleading outcome:\n%s", combined)
	}
	if len(*calls) != 0 {
		t.Fatalf("deploy calls after refusal = %v, want none", *calls)
	}
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.PendingReleaseVersion != "" {
		t.Fatalf("clean refusal left pending version %q", st.Resources.PendingReleaseVersion)
	}
	for _, id := range provision.SetupSteps {
		if beforeState.Steps[id] != nil && beforeState.Steps[id].Status == state.StatusDone && (st.Steps[id] == nil || st.Steps[id].Status != state.StatusDone) {
			t.Errorf("clean refusal did not restore setup step %s", id)
		}
	}
	if rec := st.Steps[provision.StepDeploy]; rec == nil || rec.Status != state.StatusDone || rec.Attempts != beforeDeploy.Attempts || rec.RemoteCalled != beforeDeploy.RemoteCalled {
		t.Fatalf("declined deploy record = %+v, want prior record %+v", rec, beforeDeploy)
	}
	assertCLIResourcesUnchanged(t, services, beforeResources)

	// Publish a newer compatible release. Omitting the pin must discover it,
	// not reuse the refused v0.1.1 target; declining again still writes nothing.
	services.addWorkerRelease("0.1.2")
	code, stdout, stderr = runCLIUpdate(t, home, services, "n\n")
	combined = stdout + stderr
	if code != 1 || !strings.Contains(combined, "v0.1.2") || !strings.Contains(combined, "Update declined") {
		t.Fatalf("newer discovery did not follow clean refusal: exit=%d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if len(*calls) != 0 {
		t.Fatalf("newer discovery deployed before consent: %v", *calls)
	}
	st, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.PendingReleaseVersion != "" {
		t.Fatalf("second clean refusal left pending version %q", st.Resources.PendingReleaseVersion)
	}
	assertCLIResourcesUnchanged(t, services, beforeResources)

	// An explicit different pin is also allowed. Accepting the billed prompt
	// is the first point at which the deploy function may be called.
	code, stdout, stderr = runCLIUpdate(t, home, services, "y\nn\n", "--release-version", "0.1.1")
	if code != 0 {
		t.Fatalf("explicit pin switch exit = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if len(*calls) != 1 {
		t.Fatalf("deploy calls after accepted pin switch = %v, want exactly one", *calls)
	}
	if (*calls)[0].org != "org-1" || (*calls)[0].workspace != "ws-1" {
		t.Errorf("pin switch target = %+v, want stable org-1/ws-1", (*calls)[0])
	}
	st, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.ReleaseVersion != "0.1.1" || st.Resources.PendingReleaseVersion != "" {
		t.Errorf("completed release/pending = %q/%q", st.Resources.ReleaseVersion, st.Resources.PendingReleaseVersion)
	}
	assertCLIResourcesUnchanged(t, services, beforeResources)
}

func TestCLIUpdateUpToDateTerminalAndWebOutcome(t *testing.T) {
	home, services, calls := newCLIUpdateFixture(t)
	code, stdout, stderr := runCLIUpdate(t, home, services, "y\nn\n")
	if code != 0 {
		t.Fatalf("initial update exit = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}

	// A subsequent discovery is a true no-op, not a generic successful
	// redeployment, and it needs no prompt input.
	code, stdout, stderr = runCLIUpdate(t, home, services, "")
	if code != 0 {
		t.Fatalf("up-to-date exit = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	combined := stdout + stderr
	if !strings.Contains(combined, "already the latest") || strings.Contains(combined, "Update finished") {
		t.Errorf("up-to-date outcome is misleading:\n%s", combined)
	}
	if len(*calls) != 1 {
		t.Errorf("up-to-date run redeployed: %v", *calls)
	}

	// Exercise the same resolution through the web wiring without opening a
	// browser. Automation must exit immediately and retain the honest notice.
	var webOut, webErr bytes.Buffer
	code = Run([]string{
		"update", "--home", home,
		"--release-base-url", services.relSrv.URL,
		"--github-api-url", services.ghSrv.URL,
		"--mistral-api-url", services.iSrv.URL,
		"--ui", "web", "--no-browser",
	}, strings.NewReader(""), &webOut, &webErr)
	if code != 0 || !strings.Contains(webOut.String()+webErr.String(), "already the latest") {
		t.Errorf("web up-to-date exit = %d, output = %s%s", code, webOut.String(), webErr.String())
	}
}

func TestCLIUpdateFailedDownloadThenPinnedResume(t *testing.T) {
	home, services, calls := newCLIUpdateFixture(t)
	beforeResources := cliResourceCounts(services)
	services.mu.Lock()
	services.releaseFailures = 1
	services.mu.Unlock()

	code, stdout, stderr := runCLIUpdate(t, home, services, "")
	if code != 1 {
		t.Fatalf("failed download exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	combined := stdout + stderr
	if !strings.Contains(combined, "Update stopped") || !strings.Contains(combined, "mistral-review update --release-version 0.1.1") {
		t.Errorf("failed download lacks actionable pinned resume:\n%s", combined)
	}
	if len(*calls) != 0 {
		t.Fatalf("deploy called after download failure: %v", *calls)
	}
	st, err := state.NewStore(home).Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.PendingReleaseVersion != "0.1.1" || st.Resources.ReleaseVersion != "0.1.0" {
		t.Errorf("failed download pending/active = %q/%q", st.Resources.PendingReleaseVersion, st.Resources.ReleaseVersion)
	}

	// A rejected replacement pin must not leak into the recovery command.
	code, stdout, stderr = runCLIUpdate(t, home, services, "", "--release-version", "0.1.0")
	if code != 1 || !strings.Contains(stderr, "mistral-review update --release-version 0.1.1") || strings.Contains(stderr, "Rerun `mistral-review update --release-version 0.1.0`") {
		t.Errorf("wrong-pin recovery command is unsafe: exit=%d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}

	code, stdout, stderr = runCLIUpdate(t, home, services, "y\nn\n")
	if code != 0 {
		t.Fatalf("download retry exit = %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if len(*calls) != 1 {
		t.Fatalf("deploy calls after download retry = %v, want one", *calls)
	}
	assertCLIResourcesUnchanged(t, services, beforeResources)
}

func TestCLIUpdateLegacyAmbiguousRecoveryRequiresExplicitPin(t *testing.T) {
	home, services, calls := newCLIUpdateFixture(t)
	beforeResources := cliResourceCounts(services)
	store := state.NewStore(home)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an older CLI that recorded an ambiguous remote deploy but
	// did not yet have PendingReleaseVersion.
	st.Resources.PendingReleaseVersion = ""
	st.Steps[provision.StepDeploy] = &state.StepRecord{
		Status:       state.StatusFailed,
		RemoteCalled: true,
		UpdatedAt:    time.Now(),
	}
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := runCLIUpdate(t, home, services, "")
	combined := stdout + stderr
	if code != 1 {
		t.Fatalf("legacy ambiguous exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(combined, "mistral-review update --release-version <version>") {
		t.Errorf("legacy recovery does not require an explicit target:\n%s", combined)
	}
	if strings.Contains(combined, "Rerun `mistral-review update` to resume") {
		t.Errorf("legacy recovery printed a bare retry that would fail again:\n%s", combined)
	}
	if len(*calls) != 0 {
		t.Errorf("legacy ambiguous resolution called deploy: %v", *calls)
	}
	assertCLIResourcesUnchanged(t, services, beforeResources)
}

func TestVersionWorkerDetailPreservesDefaultContract(t *testing.T) {
	useReleasedCLIVersion(t)
	home := t.TempDir() + "/home"
	store := state.NewStore(home)
	st := state.NewState(time.Now())
	st.Resources.ReleaseVersion = "0.1.1"
	st.Resources.PendingReleaseVersion = "0.1.2"
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := Run([]string{"version"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("version exit = %d, stderr = %s", code, stderr.String())
	}
	if got, want := stdout.String(), "mistral-review 0.1.0\n"; got != want {
		t.Fatalf("default version output = %q, want exact %q", got, want)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Run([]string{"version", "--home", home, "--worker"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("version --worker exit = %d, stderr = %s", code, stderr.String())
	}
	for _, want := range []string{"mistral-review 0.1.0\n", "worker: v0.1.1", "remote deployment version unverified", "interrupted target v0.1.2"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("version --worker output missing %q:\n%s", want, stdout.String())
		}
	}
}

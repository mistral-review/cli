package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/state"
)

func newUpdateResumeHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}
	return h
}

func runUpdateVersion(h *harness, version string) error {
	return h.newEngine(h.t).Update(context.Background(), UpdateOptions{ReleaseVersion: version, FromDisk: true})
}

func TestUpdateFailedDownloadRetriesSameVersion(t *testing.T) {
	h := newUpdateResumeHarness(t)
	h.fs.releaseAbsent = true
	if err := runUpdateVersion(h, "0.1.1"); err == nil {
		t.Fatal("expected the fake release download to fail")
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.PendingReleaseVersion != "0.1.1" || st.Resources.ReleaseVersion != "0.1.0" {
		t.Fatalf("interrupted target/active version = %q/%q, want 0.1.1/0.1.0", st.Resources.PendingReleaseVersion, st.Resources.ReleaseVersion)
	}

	// A different pin is not a resume and must not replace the recorded
	// target, even after a safe download failure.
	if err := runUpdateVersion(h, "0.1.0"); err == nil || !strings.Contains(err.Error(), "refusing to switch") {
		t.Fatalf("expected version-switch refusal, got %v", err)
	}

	h.fs.releaseAbsent = false
	if err := runUpdateVersion(h, "0.1.1"); err != nil {
		t.Fatalf("safe retry: %v", err)
	}
	st, err = h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.ReleaseVersion != "0.1.1" || st.Resources.PendingReleaseVersion != "" {
		t.Fatalf("completed version/pending = %q/%q", st.Resources.ReleaseVersion, st.Resources.PendingReleaseVersion)
	}
	if got := len(h.fs.deployCalls); got != 2 { // setup + one successful update
		t.Fatalf("deploy calls = %d, want 2", got)
	}
	for _, key := range []string{"github.conversions", "mistral.webhooks", "mistral.triggers"} {
		if got := h.fs.count(key); got != 1 {
			t.Errorf("%s count = %d, want no duplicate resources", key, got)
		}
	}
}

func TestUpdateDeclinedDeployRetriesWithoutRemoteCall(t *testing.T) {
	h := newUpdateResumeHarness(t)
	h.ui.confirmAnswers["Deploy the worker"] = false
	err := runUpdateVersion(h, "0.1.1")
	if !errors.Is(err, ErrDeploymentDeclined) {
		t.Fatalf("expected ErrDeploymentDeclined, got %v", err)
	}
	if got := len(h.fs.deployCalls); got != 1 {
		t.Fatalf("deploy calls after refusal = %d, want setup only", got)
	}
	st, loadErr := h.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if rec := st.Steps[StepDeploy]; rec == nil || rec.RemoteCalled {
		t.Fatalf("declined deploy marker = %+v, want no remote call", rec)
	}

	h.ui.confirmAnswers["Deploy the worker"] = true
	if err := runUpdateVersion(h, "0.1.1"); err != nil {
		t.Fatalf("retry after refusal: %v", err)
	}
	if got := len(h.fs.deployCalls); got != 2 {
		t.Fatalf("deploy calls after retry = %d, want setup + one update", got)
	}
	if got := h.fs.deployCalls[1].org; got != "org-1" {
		t.Errorf("retry organization = %q, want stable org-1", got)
	}
	if got := h.fs.deployCalls[1].workspace; got != "ws-1" {
		t.Errorf("retry workspace = %q, want stable ws-1", got)
	}
}

func TestUpdateAmbiguousDeployRequiresExplicitReconciliation(t *testing.T) {
	h := newUpdateResumeHarness(t)
	realDeploy := h.deps.Deploy
	failDeploy := true
	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		name, err := realDeploy(ctx, workDir, org, workspace, fromDisk, log)
		if failDeploy {
			// The fake remote accepted the deploy before the client received
			// an error: retrying without reconciliation could duplicate work.
			return name, fmt.Errorf("ambiguous deploy outcome")
		}
		return name, err
	}
	if err := runUpdateVersion(h, "0.1.1"); err == nil {
		t.Fatal("expected ambiguous deploy failure")
	}
	before := len(h.fs.deployCalls)
	if before != 2 { // setup + the ambiguous attempt
		t.Fatalf("deploy calls before retry = %d, want 2", before)
	}

	h.ui.confirmAnswers["Reconciliation required for update step deploy"] = false
	if err := runUpdateVersion(h, "0.1.1"); err == nil || !strings.Contains(err.Error(), "reconciliation") {
		t.Fatalf("expected reconciliation refusal, got %v", err)
	}
	if got := len(h.fs.deployCalls); got != before {
		t.Fatalf("refused reconciliation replayed deploy: %d -> %d", before, got)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if rec := st.Steps[StepDeploy]; rec == nil || !rec.RemoteCalled {
		t.Fatalf("refusal erased ambiguous marker: %+v", rec)
	}

	// Explicit reconciliation authorizes one retry on the same stable target.
	failDeploy = false
	h.ui.confirmAnswers["Reconciliation required for update step deploy"] = true
	if err := runUpdateVersion(h, "0.1.1"); err != nil {
		t.Fatalf("explicitly reconciled retry: %v", err)
	}
	if got := len(h.fs.deployCalls); got != before+1 {
		t.Fatalf("deploy calls after authorized retry = %d, want %d", got, before+1)
	}
	last := h.fs.deployCalls[len(h.fs.deployCalls)-1]
	if last.org != "org-1" || last.workspace != "ws-1" {
		t.Errorf("retry changed target: %+v", last)
	}
	for _, key := range []string{"github.conversions", "mistral.webhooks", "mistral.triggers"} {
		if got := h.fs.count(key); got != 1 {
			t.Errorf("%s count = %d, want no duplicate resources", key, got)
		}
	}
}

func TestUpdateLaterFailureDoesNotRedeployCompletedDeploy(t *testing.T) {
	h := newUpdateResumeHarness(t)
	// Fail the detail GET used by the secrets stage, after the deploy stage
	// has committed the staged release. The deploy itself must not be repeated
	// when this safe failure is retried.
	h.fs.deploymentGetFails = true
	if err := runUpdateVersion(h, "0.1.1"); err == nil {
		t.Fatal("expected the secrets-stage read failure")
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if rec := st.Steps[StepDeploy]; rec == nil || rec.Status != state.StatusDone {
		t.Fatalf("deploy status = %+v, want done", rec)
	}
	before := len(h.fs.deployCalls)

	h.fs.deploymentGetFails = false
	if err := runUpdateVersion(h, "0.1.1"); err != nil {
		t.Fatalf("retry after later-stage failure: %v", err)
	}
	if got := len(h.fs.deployCalls); got != before {
		t.Fatalf("completed deploy was replayed: %d -> %d", before, got)
	}
}

func TestUpdateLegacyAmbiguousStateAllowsExplicitReconciliation(t *testing.T) {
	h := newUpdateResumeHarness(t)
	realDeploy := h.deps.Deploy
	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		name, _ := realDeploy(ctx, workDir, org, workspace, fromDisk, log)
		return name, fmt.Errorf("ambiguous legacy deploy outcome")
	}
	if err := runUpdateVersion(h, "0.1.1"); err == nil {
		t.Fatal("expected ambiguous deploy failure")
	}
	// Simulate state written by an older CLI with no pending target field.
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Resources.PendingReleaseVersion = ""
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	h.deps.Deploy = realDeploy
	h.ui.confirmAnswers["Reconciliation required for update step deploy"] = true
	if err := runUpdateVersion(h, "0.1.1"); err != nil {
		t.Fatalf("explicit legacy reconciliation: %v", err)
	}
	st, err = h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.ReleaseVersion != "0.1.1" || st.Resources.PendingReleaseVersion != "" {
		t.Errorf("legacy completed release/pending = %q/%q", st.Resources.ReleaseVersion, st.Resources.PendingReleaseVersion)
	}
}

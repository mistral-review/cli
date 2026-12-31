package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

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

func TestPendingUpdateRemoteEvidenceIncludesCompletedWrites(t *testing.T) {
	st := state.NewState(time.Now())
	st.Steps[StepDeploy] = &state.StepRecord{Status: state.StatusDone, RemoteCalled: true, UpdatedAt: time.Now()}
	if pendingUpdateHasRemoteEvidence(st) {
		t.Fatal("baseline setup write without a pending target must not block a clean refusal")
	}
	st.Resources.PendingReleaseVersion = "0.1.1"
	if !pendingUpdateHasRemoteEvidence(st) {
		t.Fatal("completed remote write with a pending target must be preserved")
	}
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

func TestUpdateDeclinedDeployRequiresBilledConsentAndRestoresSetup(t *testing.T) {
	h := newUpdateResumeHarness(t)
	before, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	beforeDeploy := *before.Steps[StepDeploy]
	h.ui.confirmAnswers["Deploy the worker"] = false
	err = runUpdateVersion(h, "0.1.1")
	if !errors.Is(err, ErrDeploymentDeclined) {
		t.Fatalf("expected ErrDeploymentDeclined, got %v", err)
	}
	if got := len(h.fs.deployCalls); got != 1 {
		t.Fatalf("deploy calls after refusal = %d, want setup only", got)
	}
	if joined := strings.Join(h.ui.confirmCalls, "\n"); !strings.Contains(joined, "The workspace will be billed") {
		t.Fatalf("billed deploy confirmation was not asked: %s", joined)
	}
	st, loadErr := h.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if st.Resources.PendingReleaseVersion != "" {
		t.Fatalf("clean refusal left pending target %q, want none", st.Resources.PendingReleaseVersion)
	}
	for _, id := range SetupSteps {
		if before.Steps[id] != nil && before.Steps[id].Status == state.StatusDone && (st.Steps[id] == nil || st.Steps[id].Status != state.StatusDone) {
			t.Errorf("clean refusal did not restore completed step %s: before=%+v after=%+v", id, before.Steps[id], st.Steps[id])
		}
	}
	if rec := st.Steps[StepDeploy]; rec == nil || rec.Status != state.StatusDone || rec.Attempts != beforeDeploy.Attempts || rec.RemoteCalled != beforeDeploy.RemoteCalled {
		t.Fatalf("declined deploy record = %+v, want prior completed record %+v", rec, beforeDeploy)
	}
	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup after clean refusal: %v", err)
	}
	if got := len(h.fs.deployCalls); got != 1 {
		t.Fatalf("setup after clean refusal redeployed: %d calls, want setup only", got)
	}

	// The same target may be chosen again, but only after a fresh billed
	// confirmation; the refusal did not pin the worker permanently.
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

func TestUpdateAmbiguousDeclinePreservesPendingTarget(t *testing.T) {
	h := newUpdateResumeHarness(t)
	realDeploy := h.deps.Deploy
	failDeploy := true
	h.deps.Deploy = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		name, err := realDeploy(ctx, workDir, org, workspace, fromDisk, log)
		if failDeploy {
			return name, fmt.Errorf("ambiguous deploy outcome")
		}
		return name, err
	}
	if err := runUpdateVersion(h, "0.1.1"); err == nil {
		t.Fatal("expected the initial ambiguous deploy failure")
	}

	// Authorize reconciliation, then refuse the normal billed prompt. This is
	// not a clean pre-mutation refusal: the earlier remote outcome and target
	// must remain visible to the next process.
	failDeploy = false
	h.ui.confirmAnswers["Reconciliation required for update step deploy"] = true
	h.ui.confirmAnswers["Deploy the worker"] = false
	if err := runUpdateVersion(h, "0.1.1"); !errors.Is(err, ErrDeploymentDeclined) {
		t.Fatalf("expected declined reconciled retry, got %v", err)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Resources.PendingReleaseVersion != "0.1.1" {
		t.Fatalf("ambiguous decline cleared pending target: %q", st.Resources.PendingReleaseVersion)
	}
	if rec := st.Steps[StepDeploy]; rec == nil || !rec.RemoteCalled {
		t.Fatalf("ambiguous decline erased remote marker: %+v", rec)
	}
	before := len(h.fs.deployCalls)
	if err := runUpdateVersion(h, "0.1.0"); err == nil || !strings.Contains(err.Error(), "refusing to switch") {
		t.Fatalf("ambiguous pending target allowed a different pin: %v", err)
	}
	if got := len(h.fs.deployCalls); got != before {
		t.Fatalf("different pin caused a deploy: %d -> %d", before, got)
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

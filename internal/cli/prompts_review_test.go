package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/prompts"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// TestPromptsUpdateStepIDsMatchProvision pins the mirrored update step IDs
// against provision.UpdateSteps: the prompts package cannot import provision
// without creating a test import cycle (provision's internal tests import
// prompts), so internal/prompts/apply.go mirrors the list and this test
// fails if the two drift apart.

// End-to-end regression tests for the seven blocking findings of the
// independent review of PR #27 (head f60efd6). Every test drives the real
// dispatch through Run (runPromptsCmd / runCLIUpdate) with fake release
// services and a fake deploy target; no real account, credential, vault entry
// or billed deploy is involved. The tests assert the FIXED behavior, so on the
// reviewed head they fail at the exact bug the reviewer reproduced.

func TestPromptsUpdateStepIDsMatchProvision(t *testing.T) {
	if !reflect.DeepEqual(prompts.UpdateStepIDs, provision.UpdateSteps) {
		t.Errorf("prompts.UpdateStepIDs = %v, provision.UpdateSteps = %v — update the mirror in internal/prompts/apply.go", prompts.UpdateStepIDs, provision.UpdateSteps)
	}
}

// reviewDeployCall records one fake deploy invocation, including the overlay
// content present in the work directory at deploy time.
type reviewDeployCall struct {
	workDir         string
	org             string
	workspace       string
	generalOverlay  string // prompts/custom/review.md content; "" when absent
	securityOverlay string // prompts/custom/security.md content; "" when absent
	blockAtDeploy   string // raw "deployment" value in mistral.json WHEN the deploy was called; "" when absent
}

// reviewDeployFake is a configurable fake deploy target.
type reviewDeployFake struct {
	calls []reviewDeployCall
	block string // deployment block JSON written back into mistral.json; "" = the default org-1/ws-1 block
	name  string // deployment name returned to the caller; "" = "mistral-review-worker"
	err   error  // non-nil: the deploy fails before writing anything back
}

func (f *reviewDeployFake) install(t *testing.T) {
	t.Helper()
	old := deployFunc
	t.Cleanup(func() { deployFunc = old })
	deployFunc = func(ctx context.Context, workDir, org, workspace string, fromDisk bool, log io.Writer) (string, error) {
		call := reviewDeployCall{workDir: workDir, org: org, workspace: workspace}
		if data, err := os.ReadFile(filepath.Join(workDir, "prompts", "custom", "review.md")); err == nil {
			call.generalOverlay = string(data)
		}
		if data, err := os.ReadFile(filepath.Join(workDir, "prompts", "custom", "security.md")); err == nil {
			call.securityOverlay = string(data)
		}
		// Capture the deployment block the deploy tool is ABOUT to receive
		// (before this fake writes its own write-back).
		if data, err := os.ReadFile(filepath.Join(workDir, release.ManifestFile)); err == nil {
			var raw map[string]json.RawMessage
			if json.Unmarshal(data, &raw) == nil {
				if block, ok := raw["deployment"]; ok {
					call.blockAtDeploy = string(block)
				}
			}
		}
		f.calls = append(f.calls, call)
		if f.err != nil {
			return "", f.err
		}
		block := f.block
		if block == "" {
			block = `{"organizationId":"org-1","workspaceId":"ws-1","workflow":"mistral-review-worker"}`
		}
		manifestPath := filepath.Join(workDir, release.ManifestFile)
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			return "", err
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			return "", err
		}
		raw["deployment"] = json.RawMessage(block)
		out, err := json.MarshalIndent(raw, "", "  ")
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(manifestPath, out, 0o600); err != nil {
			return "", err
		}
		name := f.name
		if name == "" {
			name = "mistral-review-worker"
		}
		return name, nil
	}
}

// reviewLoadState loads the recorded state of home.
func reviewLoadState(t *testing.T, home string) *state.State {
	t.Helper()
	st, err := state.NewStore(home).Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	return st
}

// reviewPromptMetadata returns Config["promptOverrides"] decoded generically,
// so these tests compile against both the reviewed head and the fixed head
// (the strict Records signature changes between them).
func reviewPromptMetadata(t *testing.T, home string) map[string]any {
	t.Helper()
	st := reviewLoadState(t, home)
	raw, ok := st.Config[prompts.ConfigKeyPromptOverrides]
	if !ok || raw == nil {
		return map[string]any{}
	}
	data, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal prompt metadata: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode prompt metadata: %v", err)
	}
	return decoded
}

// reviewActiveRecordPresent reports whether mode has an active metadata record.
func reviewActiveRecordPresent(t *testing.T, home, mode string) bool {
	t.Helper()
	meta := reviewPromptMetadata(t, home)
	modeRec, ok := meta[mode].(map[string]any)
	if !ok {
		return false
	}
	active, ok := modeRec["active"].(map[string]any)
	return ok && active != nil
}

// reviewInitDraft creates the mode draft through the real command and then
// replaces its content with the given template.
func reviewInitDraft(t *testing.T, home, mode, content string) {
	t.Helper()
	if code, stdout, stderr := runPromptsCmd(t, home, "", "init", mode); code != 0 {
		t.Fatalf("init %s exit = %d\n%s%s", mode, code, stdout, stderr)
	}
	draftPath := filepath.Join(home, "prompts", mode+".md")
	if err := os.WriteFile(draftPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	reviewDraftA   = "# Reviewed draft A\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	reviewDraftB   = "# Reviewed draft B\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n\textra\n"
	reviewTampered = "# Tampered active copy\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
)

// ---------------------------------------------------------------------------
// Finding 1 (P1): apply and reset silently saved a different deployment target
// written back by the deploy tool.
// ---------------------------------------------------------------------------

func TestReviewF1ApplyRefusesMismatchedDeploymentTarget(t *testing.T) {
	home := cliPromptHome(t)
	fake := &reviewDeployFake{block: `{"organizationId":"org-9","workspaceId":"ws-OTHER","workflow":"mistral-review-worker"}`}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)

	code, stdout, stderr := runPromptsCmd(t, home, "y\n", "apply", "general")
	combined := stdout + stderr
	if code == 0 {
		t.Errorf("apply with a mismatched deploy write-back exited 0 — the different target was silently saved:\n%s", combined)
	}
	if !strings.Contains(combined, "org-9") || !strings.Contains(combined, "ws-OTHER") {
		t.Errorf("refusal does not name the returned target org-9/ws-OTHER:\n%s", combined)
	}
	if !strings.Contains(combined, "org-1") || !strings.Contains(combined, "ws-1") {
		t.Errorf("refusal does not name the recorded target org-1/ws-1:\n%s", combined)
	}

	st := reviewLoadState(t, home)
	var ref release.DeploymentRef
	if err := json.Unmarshal(st.Resources.DeploymentBlock, &ref); err != nil {
		t.Fatalf("parse recorded block: %v", err)
	}
	if ref.OrganizationID != "org-1" || ref.WorkspaceID != "ws-1" {
		t.Errorf("recorded deployment block was overwritten with the mismatched target: %s", st.Resources.DeploymentBlock)
	}
	if reviewActiveRecordPresent(t, home, prompts.ModeGeneral) {
		t.Error("active override metadata was recorded despite the refused target")
	}
	if _, err := os.Lstat(filepath.Join(home, "prompts", "active", "general.md")); !os.IsNotExist(err) {
		t.Error("active overlay copy was written despite the refused target")
	}
	rec := st.Steps["prompts_apply_general"]
	if rec == nil || !rec.RemoteCalled || rec.Status == state.StatusDone {
		t.Errorf("apply attempt was not left ambiguous: %+v", rec)
	}
	data, err := os.ReadFile(filepath.Join(home, "prompts", "general.md"))
	if err != nil || string(data) != reviewDraftA {
		t.Errorf("draft not preserved: %q, %v", data, err)
	}
}

func TestReviewF1ResetRefusesMismatchedDeploymentTarget(t *testing.T) {
	home := cliPromptHome(t)
	fake := &reviewDeployFake{}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)
	if code, stdout, stderr := runPromptsCmd(t, home, "y\n", "apply", "general"); code != 0 {
		t.Fatalf("setup apply exit = %d\n%s%s", code, stdout, stderr)
	}

	// The reset deploy writes back a different target.
	fake.block = `{"organizationId":"org-9","workspaceId":"ws-OTHER","workflow":"mistral-review-worker"}`
	fake.calls = nil
	code, stdout, stderr := runPromptsCmd(t, home, "y\n", "reset", "general")
	combined := stdout + stderr
	if code == 0 {
		t.Errorf("reset with a mismatched deploy write-back exited 0 — the different target was silently saved:\n%s", combined)
	}
	if !strings.Contains(combined, "org-9") || !strings.Contains(combined, "ws-OTHER") {
		t.Errorf("refusal does not name the returned target:\n%s", combined)
	}
	st := reviewLoadState(t, home)
	var ref release.DeploymentRef
	if err := json.Unmarshal(st.Resources.DeploymentBlock, &ref); err != nil {
		t.Fatalf("parse recorded block: %v", err)
	}
	if ref.OrganizationID != "org-1" || ref.WorkspaceID != "ws-1" {
		t.Errorf("recorded deployment block was overwritten: %s", st.Resources.DeploymentBlock)
	}
	// The last confirmed active set survives the failed reset.
	if !reviewActiveRecordPresent(t, home, prompts.ModeGeneral) {
		t.Error("active override metadata was dropped by the failed reset")
	}
	if data, err := os.ReadFile(filepath.Join(home, "prompts", "active", "general.md")); err != nil || string(data) != reviewDraftA {
		t.Errorf("active overlay copy not preserved: %q, %v", data, err)
	}
	rec := st.Steps["prompts_reset_general"]
	if rec == nil || !rec.RemoteCalled || rec.Status == state.StatusDone {
		t.Errorf("reset attempt was not left ambiguous: %+v", rec)
	}
}

func TestReviewF1DeploymentNameMismatchWarns(t *testing.T) {
	home := cliPromptHome(t)
	fake := &reviewDeployFake{name: "renamed-deployment"}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)

	code, stdout, stderr := runPromptsCmd(t, home, "y\n", "apply", "general")
	combined := stdout + stderr
	if code != 0 {
		t.Fatalf("apply with only a name mismatch should succeed, exit = %d\n%s", code, combined)
	}
	if !strings.Contains(combined, "Warning") || !strings.Contains(combined, "renamed-deployment") || !strings.Contains(combined, "mistral-review-worker") {
		t.Errorf("apply did not warn about the deployment name mismatch:\n%s", combined)
	}
	st := reviewLoadState(t, home)
	if st.Resources.DeploymentName != "mistral-review-worker" {
		t.Errorf("recorded deployment name changed to %q", st.Resources.DeploymentName)
	}
}

// After a refused apply, a later reset must reconcile the ambiguous attempt
// and deploy to the RECORDED target, never the mismatched one.
func TestReviewF1LaterResetUsesRecordedTarget(t *testing.T) {
	home := cliPromptHome(t)
	fake := &reviewDeployFake{block: `{"organizationId":"org-9","workspaceId":"ws-OTHER","workflow":"mistral-review-worker"}`}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)

	code, _, _ := runPromptsCmd(t, home, "y\n", "apply", "general")
	if code == 0 {
		t.Errorf("apply with mismatched write-back exited 0 (see TestReviewF1ApplyRefusesMismatchedDeploymentTarget)")
	}

	// The deploy tool now behaves; the reset must still target org-1/ws-1.
	fake.block = ""
	fake.calls = nil
	code, stdout, stderr := runPromptsCmd(t, home, "y\ny\n", "reset", "general")
	combined := stdout + stderr
	if code != 0 {
		t.Fatalf("reset after refused apply exit = %d\n%s", code, combined)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("reset deploy calls = %d, want 1", len(fake.calls))
	}
	if fake.calls[0].org != "org-1" || fake.calls[0].workspace != "ws-1" {
		t.Errorf("reset deployed to %s/%s — the mismatched target leaked into a later command", fake.calls[0].org, fake.calls[0].workspace)
	}
	if fake.calls[0].generalOverlay != "" {
		t.Errorf("reset did not redeploy the built-in default: overlay %q", fake.calls[0].generalOverlay)
	}
}

// ---------------------------------------------------------------------------
// Finding 2 (P1): an unconfirmed draft left in the work directory by a failed
// apply was deployed by a same-version update.
// ---------------------------------------------------------------------------

func TestReviewF2SameVersionUpdateDoesNotDeployUnconfirmedDraft(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{err: errors.New("fake deploy failure")}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)

	code, _, _ := runPromptsCmd(t, home, "y\n", "apply", "general")
	if code == 0 {
		t.Fatal("apply should have failed during deploy")
	}

	fake.err = nil
	fake.calls = nil
	code, stdout, stderr := runCLIUpdate(t, home, services, "y\nn\n", "--release-version", "0.1.0")
	combined := stdout + stderr
	if code != 0 {
		t.Fatalf("same-version update exit = %d\n%s", code, combined)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("update deploy calls = %d, want 1", len(fake.calls))
	}
	if fake.calls[0].generalOverlay != "" {
		t.Errorf("same-version update deployed the UNCONFIRMED draft left by the failed apply: %q", fake.calls[0].generalOverlay)
	}
	// No active override was ever confirmed: show --active reports the default.
	code, stdout, _ = runPromptsCmd(t, home, "", "show", "general", "--active")
	if code != 0 || stdout != e2eGeneralDefault {
		t.Errorf("show --active after update = code %d, %q; want the built-in default", code, stdout)
	}
}

func TestReviewF2SameVersionUpdateCarriesOnlyConfirmedActive(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{}
	fake.install(t)

	// Confirm a general active overlay first.
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)
	if code, stdout, stderr := runPromptsCmd(t, home, "y\n", "apply", "general"); code != 0 {
		t.Fatalf("general apply exit = %d\n%s%s", code, stdout, stderr)
	}
	// A security apply then fails during deploy, leaving its draft staged.
	reviewInitDraft(t, home, prompts.ModeSecurity, reviewDraftB)
	fake.err = errors.New("fake deploy failure")
	if code, _, _ := runPromptsCmd(t, home, "y\n", "apply", "security"); code == 0 {
		t.Fatal("security apply should have failed during deploy")
	}

	fake.err = nil
	fake.calls = nil
	code, stdout, stderr := runCLIUpdate(t, home, services, "y\nn\n", "--release-version", "0.1.0")
	if code != 0 {
		t.Fatalf("same-version update exit = %d\n%s%s", code, stdout, stderr)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("update deploy calls = %d, want 1", len(fake.calls))
	}
	if fake.calls[0].generalOverlay != reviewDraftA {
		t.Errorf("confirmed general active overlay not carried: %q", fake.calls[0].generalOverlay)
	}
	if fake.calls[0].securityOverlay != "" {
		t.Errorf("same-version update deployed the UNCONFIRMED security draft: %q", fake.calls[0].securityOverlay)
	}
}

// New-version updates fetch and extract fresh; this guard proves no draft
// leaks there either (it passed on the reviewed head too).
func TestReviewF2NewVersionUpdateNoDraftLeak(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)
	if code, stdout, stderr := runPromptsCmd(t, home, "y\n", "apply", "general"); code != 0 {
		t.Fatalf("general apply exit = %d\n%s%s", code, stdout, stderr)
	}
	reviewInitDraft(t, home, prompts.ModeSecurity, reviewDraftB)
	fake.err = errors.New("fake deploy failure")
	if code, _, _ := runPromptsCmd(t, home, "y\n", "apply", "security"); code == 0 {
		t.Fatal("security apply should have failed during deploy")
	}

	fake.err = nil
	fake.calls = nil
	code, stdout, stderr := runCLIUpdate(t, home, services, "y\nn\n", "--release-version", "0.1.1")
	if code != 0 {
		t.Fatalf("new-version update exit = %d\n%s%s", code, stdout, stderr)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("update deploy calls = %d, want 1", len(fake.calls))
	}
	if fake.calls[0].generalOverlay != reviewDraftA {
		t.Errorf("confirmed general active overlay not carried to v0.1.1: %q", fake.calls[0].generalOverlay)
	}
	if fake.calls[0].securityOverlay != "" {
		t.Errorf("new-version update deployed the unconfirmed security draft: %q", fake.calls[0].securityOverlay)
	}
}

// ---------------------------------------------------------------------------
// Finding 3 (P2): apply/reset ignored an unresolved interrupted update and
// silently downgraded the worker.
// ---------------------------------------------------------------------------

func TestReviewF3ApplyRefusedWhileUpdatePendingRemote(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{err: errors.New("fake deploy failure")}
	fake.install(t)

	// Update to 0.1.1 fails DURING deploy: 0.1.1 may already be live.
	code, stdout, stderr := runCLIUpdate(t, home, services, "y\n", "--release-version", "0.1.1")
	if code == 0 {
		t.Fatalf("update should have failed during deploy\n%s%s", stdout, stderr)
	}
	st := reviewLoadState(t, home)
	if st.Resources.PendingReleaseVersion != "0.1.1" {
		t.Fatalf("pending version = %q, want 0.1.1", st.Resources.PendingReleaseVersion)
	}
	if rec := st.Steps[provision.StepDeploy]; rec == nil || !rec.RemoteCalled {
		t.Fatalf("deploy step not marked remote-called: %+v", rec)
	}

	fake.err = nil
	fake.calls = nil
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)
	code, stdout, stderr = runPromptsCmd(t, home, "y\n", "apply", "general")
	combined := stdout + stderr
	if code == 0 {
		t.Errorf("apply ran while an update with a possible remote deploy is pending — silent downgrade:\n%s", combined)
	}
	if len(fake.calls) != 0 {
		t.Errorf("deploy called despite the pending update: %+v", fake.calls)
	}
	if !strings.Contains(combined, "0.1.1") || !strings.Contains(combined, "update") {
		t.Errorf("refusal does not point at the pending update to reconcile first:\n%s", combined)
	}

	// Permitted path: resume and reconcile the interrupted update, then apply.
	code, stdout, stderr = runCLIUpdate(t, home, services, "y\ny\nn\n", "--release-version", "0.1.1")
	if code != 0 {
		t.Fatalf("update resume exit = %d\n%s%s", code, stdout, stderr)
	}
	st = reviewLoadState(t, home)
	if st.Resources.PendingReleaseVersion != "" {
		t.Errorf("pending version not cleared after the reconciled resume: %q", st.Resources.PendingReleaseVersion)
	}
	fake.calls = nil
	code, stdout, stderr = runPromptsCmd(t, home, "y\n", "apply", "general")
	if code != 0 {
		t.Errorf("apply still refused after the update was reconciled:\n%s%s", stdout, stderr)
	}
	if len(fake.calls) != 1 {
		t.Errorf("apply after reconciliation deploy calls = %d, want 1", len(fake.calls))
	}
}

func TestReviewF3ResetRefusedWhileUpdatePendingRemote(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)
	if code, stdout, stderr := runPromptsCmd(t, home, "y\n", "apply", "general"); code != 0 {
		t.Fatalf("apply exit = %d\n%s%s", code, stdout, stderr)
	}

	fake.err = errors.New("fake deploy failure")
	code, stdout, stderr := runCLIUpdate(t, home, services, "y\n", "--release-version", "0.1.1")
	if code == 0 {
		t.Fatalf("update should have failed during deploy\n%s%s", stdout, stderr)
	}

	fake.err = nil
	fake.calls = nil
	code, stdout, stderr = runPromptsCmd(t, home, "y\n", "reset", "general")
	combined := stdout + stderr
	if code == 0 {
		t.Errorf("reset ran while an update with a possible remote deploy is pending — silent downgrade:\n%s", combined)
	}
	if len(fake.calls) != 0 {
		t.Errorf("deploy called despite the pending update: %+v", fake.calls)
	}
	if !strings.Contains(combined, "0.1.1") || !strings.Contains(combined, "update") {
		t.Errorf("refusal does not point at the pending update to reconcile first:\n%s", combined)
	}
}

// ---------------------------------------------------------------------------
// Finding 4 (P2): the last-confirmed overlay was not checked against its
// recorded hash, and malformed metadata was silently treated as empty.
// ---------------------------------------------------------------------------

func TestReviewF4TamperedActiveCopyRefused(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)
	if code, stdout, stderr := runPromptsCmd(t, home, "y\n", "apply", "general"); code != 0 {
		t.Fatalf("apply exit = %d\n%s%s", code, stdout, stderr)
	}

	// Tamper with the stored active copy (content remains contract-valid).
	activePath := filepath.Join(home, "prompts", "active", "general.md")
	if err := os.WriteFile(activePath, []byte(reviewTampered), 0o600); err != nil {
		t.Fatal(err)
	}

	// show --active must refuse instead of reporting altered content.
	code, stdout, stderr := runPromptsCmd(t, home, "", "show", "general", "--active")
	if code == 0 {
		t.Errorf("show --active reported the tampered copy:\n%s", stdout)
	}
	if !strings.Contains(stdout+stderr, "sha256") && !strings.Contains(stdout+stderr, "hash") {
		t.Errorf("show --active refusal does not explain the hash mismatch:\n%s%s", stdout, stderr)
	}

	// diff must refuse too (it reports the active content).
	code, stdout, stderr = runPromptsCmd(t, home, "", "diff", "general")
	if code == 0 {
		t.Errorf("diff reported the tampered active copy:\n%s%s", stdout, stderr)
	}

	// update must refuse BEFORE any remote call.
	fake.calls = nil
	code, stdout, stderr = runCLIUpdate(t, home, services, "y\nn\n", "--release-version", "0.1.0")
	if code == 0 {
		t.Errorf("update deployed the tampered active content:\n%s%s", stdout, stderr)
	}
	if len(fake.calls) != 0 {
		t.Errorf("deploy called with the tampered active copy: %+v", fake.calls)
	}

	// apply of the other mode must refuse: it would carry the tampered copy.
	reviewInitDraft(t, home, prompts.ModeSecurity, reviewDraftB)
	code, stdout, stderr = runPromptsCmd(t, home, "y\n", "apply", "security")
	if code == 0 {
		t.Errorf("apply carried the tampered general active copy:\n%s%s", stdout, stderr)
	}
	if len(fake.calls) != 0 {
		t.Errorf("deploy called during the refused apply: %+v", fake.calls)
	}
}

func TestReviewF4MalformedMetadataRefused(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)
	if code, stdout, stderr := runPromptsCmd(t, home, "y\n", "apply", "general"); code != 0 {
		t.Fatalf("apply exit = %d\n%s%s", code, stdout, stderr)
	}

	// Corrupt one metadata field: sha256 becomes a JSON number.
	store := state.NewStore(home)
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	raw, ok := st.Config[prompts.ConfigKeyPromptOverrides].(map[string]any)
	if !ok {
		t.Fatalf("promptOverrides shape = %T", st.Config[prompts.ConfigKeyPromptOverrides])
	}
	general, ok := raw[prompts.ModeGeneral].(map[string]any)
	if !ok {
		t.Fatalf("general record shape = %T", raw[prompts.ModeGeneral])
	}
	active, ok := general["active"].(map[string]any)
	if !ok {
		t.Fatalf("active record shape = %T", general["active"])
	}
	active["sha256"] = 12345
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	// show --active must refuse (malformed metadata), not report the default.
	code, stdout, stderr := runPromptsCmd(t, home, "", "show", "general", "--active")
	if code == 0 {
		t.Errorf("show --active silently dropped the malformed metadata and reported:\n%s%s", stdout, stderr)
	}

	// update must refuse before any remote call instead of dropping the
	// confirmed override silently.
	fake.calls = nil
	code, stdout, stderr = runCLIUpdate(t, home, services, "y\nn\n", "--release-version", "0.1.0")
	if code == 0 {
		t.Errorf("update silently dropped the confirmed override with malformed metadata:\n%s%s", stdout, stderr)
	}
	if len(fake.calls) != 0 {
		t.Errorf("deploy called despite malformed metadata: %+v", fake.calls)
	}
}

// ---------------------------------------------------------------------------
// Finding 5 (P2): the advised reset did nothing after a failed first apply.
// ---------------------------------------------------------------------------

func TestReviewF5ResetAfterFailedFirstApply(t *testing.T) {
	home := cliPromptHome(t)
	fake := &reviewDeployFake{err: errors.New("fake deploy failure")}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)

	code, stdout, stderr := runPromptsCmd(t, home, "y\n", "apply", "general")
	if code == 0 {
		t.Fatalf("apply should have failed during deploy\n%s%s", stdout, stderr)
	}

	// The deploy tool now behaves; reset must reconcile the ambiguous apply
	// and redeploy the built-in default.
	fake.err = nil
	fake.calls = nil
	code, stdout, stderr = runPromptsCmd(t, home, "y\ny\n", "reset", "general")
	combined := stdout + stderr
	if code != 0 {
		t.Fatalf("reset after ambiguous first apply exit = %d\n%s", code, combined)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("reset deploy calls = %d, want exactly one redeploy of the default (a draft that reached the remote stays live otherwise)", len(fake.calls))
	}
	if fake.calls[0].generalOverlay != "" {
		t.Errorf("reset did not redeploy the built-in default; overlay still present: %q", fake.calls[0].generalOverlay)
	}
	// The draft and the other mode are untouched.
	data, err := os.ReadFile(filepath.Join(home, "prompts", "general.md"))
	if err != nil || string(data) != reviewDraftA {
		t.Errorf("draft not preserved: %q, %v", data, err)
	}
	if _, err := os.Lstat(filepath.Join(home, "prompts", "security.md")); !os.IsNotExist(err) {
		t.Error("security mode touched by the general reset")
	}
	// Active state is cleared and the ambiguous apply is resolved.
	if reviewActiveRecordPresent(t, home, prompts.ModeGeneral) {
		t.Error("active record present after the reset")
	}
	st := reviewLoadState(t, home)
	if rec := st.Steps["prompts_apply_general"]; rec == nil || rec.Status != state.StatusDone {
		t.Errorf("ambiguous apply step not resolved by the successful reset: %+v", rec)
	}
	if rec := st.Steps["prompts_reset_general"]; rec == nil || rec.Status != state.StatusDone {
		t.Errorf("reset step not marked done: %+v", rec)
	}
	code, stdout, _ = runPromptsCmd(t, home, "", "show", "general", "--active")
	if code != 0 || stdout != cliGeneralDefault {
		t.Errorf("show --active after reset = code %d, %q; want the built-in default", code, stdout)
	}
}

func TestReviewF5ResetDeclinedConsentChangesNothing(t *testing.T) {
	home := cliPromptHome(t)
	fake := &reviewDeployFake{err: errors.New("fake deploy failure")}
	fake.install(t)
	reviewInitDraft(t, home, prompts.ModeGeneral, reviewDraftA)
	if code, _, _ := runPromptsCmd(t, home, "y\n", "apply", "general"); code == 0 {
		t.Fatal("apply should have failed during deploy")
	}

	fake.err = nil
	fake.calls = nil
	// Reconciliation accepted, billed consent declined (empty answer = No).
	code, stdout, stderr := runPromptsCmd(t, home, "y\n\n", "reset", "general")
	if code == 0 {
		t.Errorf("declined reset consent exited 0:\n%s%s", stdout, stderr)
	}
	if len(fake.calls) != 0 {
		t.Errorf("deploy called after declined consent: %+v", fake.calls)
	}
	st := reviewLoadState(t, home)
	if rec := st.Steps["prompts_apply_general"]; rec == nil || rec.Status == state.StatusDone || !rec.RemoteCalled {
		t.Errorf("ambiguous apply record changed after declined consent: %+v", rec)
	}
	data, err := os.ReadFile(filepath.Join(home, "prompts", "general.md"))
	if err != nil || string(data) != reviewDraftA {
		t.Errorf("draft not preserved: %q, %v", data, err)
	}
}

// Ordinary no-op reset (no active override, no ambiguous apply) stays accurate.
func TestReviewF5OrdinaryNoopResetAccurate(t *testing.T) {
	home := cliPromptHome(t)
	fake := &reviewDeployFake{}
	fake.install(t)
	code, stdout, stderr := runPromptsCmd(t, home, "", "reset", "general")
	if code != 0 {
		t.Errorf("ordinary no-op reset exit = %d\n%s%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "nothing to reset") {
		t.Errorf("no-op reset output = %q", stdout)
	}
	if len(fake.calls) != 0 {
		t.Errorf("no-op reset deployed: %+v", fake.calls)
	}
}

// ---------------------------------------------------------------------------
// Finding 6 (P2): the archive recovery advice did not work and hid a billed
// redeploy.
// ---------------------------------------------------------------------------

func TestReviewF6CorruptArchiveSameVersionUpdateHeals(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{}
	fake.install(t)
	st := reviewLoadState(t, home)
	archivePath := st.Resources.ArchivePath
	original, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath, []byte("corrupted archive bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The read path refuses with accurate, actionable advice.
	code, stdout, stderr := runPromptsCmd(t, home, "", "show", "general", "--default")
	combined := stdout + stderr
	if code == 0 {
		t.Errorf("show --default accepted a corrupt recorded archive:\n%s", stdout)
	}
	if !strings.Contains(combined, "update --release-version 0.1.0") {
		t.Errorf("advice does not name the recovery command:\n%s", combined)
	}
	if !strings.Contains(combined, "redeploy") {
		t.Errorf("advice does not disclose that the recovery update redeploys (billed):\n%s", combined)
	}

	// The advised recovery must be real: same-version update re-verifies,
	// re-fetches the corrupt archive and heals it.
	before := services.count("release.archive.0.1.0")
	code, stdout, stderr = runCLIUpdate(t, home, services, "y\nn\n", "--release-version", "0.1.0")
	if code != 0 {
		t.Fatalf("same-version update exit = %d\n%s%s", code, stdout, stderr)
	}
	if got := services.count("release.archive.0.1.0"); got != before+1 {
		t.Errorf("update did not re-fetch the archive (downloads %d → %d)", before, got)
	}
	healed, err := os.ReadFile(archivePath)
	if err != nil || !bytes.Equal(healed, original) {
		t.Errorf("recorded archive not healed by the advised update")
	}
	if len(fake.calls) != 1 {
		t.Errorf("deploy calls = %d, want 1 (the recovery update is a billed redeploy)", len(fake.calls))
	}
	code, _, _ = runPromptsCmd(t, home, "", "show", "general", "--default")
	if code != 0 {
		t.Errorf("show --default still fails after the healing update")
	}
}

func TestReviewF6MissingArchiveSameVersionUpdateHeals(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{}
	fake.install(t)
	st := reviewLoadState(t, home)
	archivePath := st.Resources.ArchivePath
	original, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(archivePath); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := runPromptsCmd(t, home, "", "show", "general", "--default")
	if code == 0 {
		t.Errorf("show --default accepted a missing recorded archive:\n%s", stdout+stderr)
	}

	before := services.count("release.archive.0.1.0")
	code, stdout, stderr = runCLIUpdate(t, home, services, "y\nn\n", "--release-version", "0.1.0")
	if code != 0 {
		t.Fatalf("same-version update exit = %d\n%s%s", code, stdout, stderr)
	}
	if got := services.count("release.archive.0.1.0"); got != before+1 {
		t.Errorf("update did not re-fetch the missing archive (downloads %d → %d)", before, got)
	}
	healed, err := os.ReadFile(archivePath)
	if err != nil || !bytes.Equal(healed, original) {
		t.Errorf("missing archive not restored by the advised update")
	}
	code, _, _ = runPromptsCmd(t, home, "", "show", "general", "--default")
	if code != 0 {
		t.Errorf("show --default still fails after the healing update")
	}
}

func TestReviewF6BadReplacementArchiveRefused(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{}
	fake.install(t)
	st := reviewLoadState(t, home)
	archivePath := st.Resources.ArchivePath
	if err := os.WriteFile(archivePath, []byte("corrupted archive bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The re-fetch itself fails: no deploy may happen.
	services.mu.Lock()
	services.releaseFailures = 1
	services.mu.Unlock()

	fake.calls = nil
	code, stdout, stderr := runCLIUpdate(t, home, services, "y\nn\n", "--release-version", "0.1.0")
	combined := stdout + stderr
	if code == 0 {
		t.Errorf("update with a failing re-fetch exited 0:\n%s", combined)
	}
	if len(fake.calls) != 0 {
		t.Errorf("deploy called although the archive could not be re-verified or re-fetched: %+v", fake.calls)
	}
	if data, err := os.ReadFile(archivePath); err != nil || string(data) != "corrupted archive bytes" {
		t.Errorf("archive unexpectedly changed despite the failed recovery: %q, %v", data, err)
	}
	if !strings.Contains(combined, "release") && !strings.Contains(combined, "fetch") && !strings.Contains(combined, "download") {
		t.Errorf("failure does not explain the archive recovery problem:\n%s", combined)
	}
}

// A moved home leaves the recorded archive path stale; the advice must be
// accurate and the update recovery must work from the moved location.
func TestReviewF6MovedHomeRecovery(t *testing.T) {
	home, services, _ := newCLIUpdateFixture(t)
	fake := &reviewDeployFake{}
	fake.install(t)

	moved := filepath.Join(filepath.Dir(home), "moved-home")
	if err := os.Rename(home, moved); err != nil {
		t.Fatal(err)
	}

	// The prompts read path reaches the stale archive path and refuses with
	// accurate advice (the prompts commands do not guess a new location).
	code, stdout, stderr := runPromptsCmd(t, moved, "", "show", "general", "--default")
	combined := stdout + stderr
	if code == 0 {
		t.Errorf("show --default worked from a moved home with a stale archive path:\n%s", stdout)
	}
	if !strings.Contains(combined, "update --release-version") {
		t.Errorf("moved-home refusal gives no recovery advice:\n%s", combined)
	}
	if !strings.Contains(combined, "redeploy") {
		t.Errorf("moved-home advice does not disclose the billed redeploy:\n%s", combined)
	}

	// Recovery: the update adopts the moved state directory and re-fetches.
	code, stdout, stderr = runCLIUpdate(t, moved, services, "y\nn\n", "--release-version", "0.1.0", "--adopt-state-dir")
	if code != 0 {
		t.Fatalf("moved-home update exit = %d\n%s%s", code, stdout, stderr)
	}
	code, stdout, stderr = runPromptsCmd(t, moved, "", "show", "general", "--default")
	if code != 0 {
		t.Errorf("show --default still fails after the moved-home recovery:\n%s%s", stdout, stderr)
	}
}

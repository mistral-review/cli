package prompts

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/release"
	"github.com/mistral-review/cli/internal/state"
)

// newApplierFixture builds a complete fake installation: recorded verified
// release archive, prompt store, fake deploy and fake consent.
type applierFixture struct {
	t        *testing.T
	store    *state.Store
	st       *state.State
	ps       *Store
	deploy   *fakeDeploy
	confirm  *fakeConfirm
	applier  *Applier
	stateDir string
	version  string
}

func newApplierFixture(t *testing.T) *applierFixture {
	t.Helper()
	dir := newStateDir(t)
	archivePath, sha := writeRecordedRelease(t, dir, "0.1.0", promptArchiveFiles(testGeneralDefault, testSecurityDefault, canonicalManifest))
	store, st := newPromptTestState(t, dir, "0.1.0", archivePath, sha)
	ps := NewStore(store)
	deploy := &fakeDeploy{}
	confirm := &fakeConfirm{answer: true}
	applier := &Applier{
		Store:    ps,
		States:   store,
		Deploy:   deploy.fn(t),
		Confirm:  confirm.fn(),
		FromDisk: true,
		Now:      func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
	}
	return &applierFixture{
		t:        t,
		store:    store,
		st:       st,
		ps:       ps,
		deploy:   deploy,
		confirm:  confirm,
		applier:  applier,
		stateDir: store.Dir(),
		version:  "0.1.0",
	}
}

// writeDraft creates a draft through the store and records its metadata.
func (f *applierFixture) writeDraft(mode, content string) {
	f.t.Helper()
	if err := f.ps.WriteNewDraft(mode, []byte(content)); err != nil {
		f.t.Fatalf("write draft: %v", err)
	}
	st, err := f.store.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.ps.SetDraftRecord(st, mode, &DraftRecord{
		Path:              f.ps.DraftPath(mode),
		BaseVersion:       f.version,
		BaseDefaultSHA256: TemplateSHA256(testGeneralDefault),
		SHA256:            TemplateSHA256(NormalizeTemplate(content)),
		UpdatedAt:         f.ps.nowRFC3339(),
	}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.Save(st); err != nil {
		f.t.Fatal(err)
	}
}

// recordActive simulates a previously confirmed active override.
func (f *applierFixture) recordActive(mode, content string) {
	f.t.Helper()
	if err := f.ps.WriteActive(mode, []byte(content)); err != nil {
		f.t.Fatalf("write active: %v", err)
	}
	st, err := f.store.Load()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.ps.SetActiveRecord(st, mode, &ActiveRecord{
		OverridePath:      OverridePaths[mode],
		BaseVersion:       f.version,
		BaseDefaultSHA256: TemplateSHA256(testGeneralDefault),
		SHA256:            TemplateSHA256(NormalizeTemplate(content)),
		AppliedAt:         f.ps.nowRFC3339(),
	}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.Save(st); err != nil {
		f.t.Fatal(err)
	}
}

func TestApplyHappyPath(t *testing.T) {
	f := newApplierFixture(t)
	draft := "# My general prompt\nMode {{REVIEW_MODE}}; bot {{BOT_NAME}}.\n"
	f.writeDraft(ModeGeneral, draft)
	// A security active overlay exists and must be carried unchanged.
	securityActive := "# Security custom\nMode {{REVIEW_MODE}}.\n"
	f.recordActive(ModeSecurity, securityActive)

	var out strings.Builder
	if err := f.applier.Apply(context.Background(), ModeGeneral, &out); err != nil {
		t.Fatalf("apply: %v", err)
	}

	// Consent was asked with the billed warning and the exact override path.
	if len(f.confirm.calls) != 1 {
		t.Fatalf("confirm calls = %d, want 1", len(f.confirm.calls))
	}
	msg := f.confirm.calls[0]
	for _, want := range []string{"BILLED REDEPLOY", OverridePaths[ModeGeneral], "org-1", "ws-1", "draft file is preserved"} {
		if !strings.Contains(msg, want) {
			t.Errorf("consent message missing %q:\n%s", want, msg)
		}
	}

	// Exactly one deploy, from the standard verified work dir, with the
	// recorded target IDs.
	if len(f.deploy.calls) != 1 {
		t.Fatalf("deploy calls = %d, want 1", len(f.deploy.calls))
	}
	call := f.deploy.calls[0]
	if call.org != "org-1" || call.workspace != "ws-1" {
		t.Errorf("deploy target = %q/%q", call.org, call.workspace)
	}
	if call.workDir != WorkDirForVersion(f.stateDir, "0.1.0") {
		t.Errorf("deploy workDir = %q", call.workDir)
	}
	// The overlay was written at the EXACT contract path immediately before
	// the deploy, normalized to LF; the other mode's active overlay was
	// carried; no other override path exists.
	if got := call.overlayData[OverridePaths[ModeGeneral]]; got != draft {
		t.Errorf("deployed general overlay = %q, want %q", got, draft)
	}
	if got := call.overlayData[OverridePaths[ModeSecurity]]; got != securityActive {
		t.Errorf("carried security overlay = %q, want %q", got, securityActive)
	}
	if _, err := os.Lstat(filepath.Join(call.workDir, "prompts", "custom", "other.md")); !os.IsNotExist(err) {
		t.Errorf("unexpected extra overlay file: %v", err)
	}

	// The deployment block was reinjected so the redeploy targets the same
	// deployment.
	block, err := release.ReadDeploymentBlock(call.workDir)
	if err != nil || !strings.Contains(string(block), "org-1") {
		t.Errorf("deployment block not reinjected: %s %v", block, err)
	}

	// State: active record + store copy recorded with base metadata; draft
	// preserved with its original base; step marked done.
	st, err := f.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	records, err := f.ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	active := records[ModeGeneral].Active
	if active == nil {
		t.Fatal("no active record after apply")
	}
	if active.BaseVersion != "0.1.0" || active.BaseDefaultSHA256 != TemplateSHA256(testGeneralDefault) || active.SHA256 != TemplateSHA256(draft) {
		t.Errorf("active record metadata wrong: %+v", active)
	}
	if active.OverridePath != OverridePaths[ModeGeneral] {
		t.Errorf("active override path = %q", active.OverridePath)
	}
	if records[ModeGeneral].Draft == nil || records[ModeGeneral].Draft.BaseVersion != "0.1.0" {
		t.Errorf("draft record lost or rebased: %+v", records[ModeGeneral].Draft)
	}
	if records[ModeSecurity].Active == nil {
		t.Error("security active record lost")
	}
	copyData, err := f.ps.ReadActive(ModeGeneral)
	if err != nil || string(copyData) != draft {
		t.Errorf("active store copy = %q, %v", copyData, err)
	}
	draftData, err := f.ps.ReadDraft(ModeGeneral)
	if err != nil || string(draftData) != draft {
		t.Errorf("draft changed: %q, %v", draftData, err)
	}
	if rec := st.Steps[applyStepID(ModeGeneral)]; rec == nil || rec.Status != state.StatusDone {
		t.Errorf("apply step record = %+v", rec)
	}
	if !strings.Contains(out.String(), "Applied the general prompt override") {
		t.Errorf("output missing success line: %s", out.String())
	}
}

func TestApplyDeclinedPreservesEverything(t *testing.T) {
	f := newApplierFixture(t)
	draft := "# My general prompt\nMode {{REVIEW_MODE}}.\n"
	f.writeDraft(ModeGeneral, draft)
	priorActive := "# Prior active\nMode {{REVIEW_MODE}}.\n"
	f.recordActive(ModeGeneral, priorActive)
	f.confirm.answer = false

	err := f.applier.Apply(context.Background(), ModeGeneral, &strings.Builder{})
	if !IsDeclined(err) {
		t.Fatalf("expected declined error, got %v", err)
	}
	if len(f.deploy.calls) != 0 {
		t.Fatalf("deploy called after refusal: %d", len(f.deploy.calls))
	}
	// Last confirmed active set and draft preserved; no step ambiguity.
	st, loadErr := f.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	records, err := f.ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	if records[ModeGeneral].Active == nil || records[ModeGeneral].Active.SHA256 != TemplateSHA256(priorActive) {
		t.Errorf("active set changed after declined apply: %+v", records[ModeGeneral].Active)
	}
	copyData, _ := f.ps.ReadActive(ModeGeneral)
	if string(copyData) != priorActive {
		t.Errorf("active copy changed: %q", copyData)
	}
	draftData, _ := f.ps.ReadDraft(ModeGeneral)
	if string(draftData) != draft {
		t.Errorf("draft changed: %q", draftData)
	}
	if rec := st.Steps[applyStepID(ModeGeneral)]; rec != nil && rec.RemoteCalled {
		t.Errorf("declined apply marked a remote call: %+v", rec)
	}
	// The work dir was not replaced by a staging extraction.
	if _, err := os.Lstat(filepath.Join(WorkDirForVersion(f.stateDir, "0.1.0"), "prompts", "custom", "review.md")); !os.IsNotExist(err) {
		t.Errorf("overlay written despite declined consent: %v", err)
	}
}

func TestApplyInvalidDraftRefusedBeforeConsent(t *testing.T) {
	f := newApplierFixture(t)
	f.writeDraft(ModeGeneral, "{{review_mode}}\n")
	err := f.applier.Apply(context.Background(), ModeGeneral, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "does not satisfy the contract") {
		t.Fatalf("invalid draft not refused: %v", err)
	}
	if len(f.confirm.calls) != 0 {
		t.Error("consent asked for an invalid draft")
	}
	if len(f.deploy.calls) != 0 {
		t.Error("deploy called for an invalid draft")
	}
}

func TestApplyDeployFailurePreservesLastConfirmedSet(t *testing.T) {
	f := newApplierFixture(t)
	draft := "# New draft\nMode {{REVIEW_MODE}}.\n"
	f.writeDraft(ModeGeneral, draft)
	priorActive := "# Prior active\nMode {{REVIEW_MODE}}.\n"
	f.recordActive(ModeGeneral, priorActive)
	f.deploy.failErr = errors.New("fake deploy boom")

	err := f.applier.Apply(context.Background(), ModeGeneral, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "last confirmed active set and all drafts are preserved") {
		t.Fatalf("expected preservation error, got %v", err)
	}
	if len(f.deploy.calls) != 1 {
		t.Fatalf("deploy calls = %d", len(f.deploy.calls))
	}
	st, loadErr := f.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	records, err := f.ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	// The last confirmed active set is preserved...
	if records[ModeGeneral].Active == nil || records[ModeGeneral].Active.SHA256 != TemplateSHA256(priorActive) {
		t.Errorf("active record changed after failed deploy: %+v", records[ModeGeneral].Active)
	}
	copyData, _ := f.ps.ReadActive(ModeGeneral)
	if string(copyData) != priorActive {
		t.Errorf("active copy changed after failed deploy: %q", copyData)
	}
	// ...and every draft survives.
	draftData, _ := f.ps.ReadDraft(ModeGeneral)
	if string(draftData) != draft {
		t.Errorf("draft lost after failed deploy: %q", draftData)
	}
	// The interrupted attempt is marked ambiguous for explicit
	// reconciliation on retry.
	rec := st.Steps[applyStepID(ModeGeneral)]
	if rec == nil || !rec.RemoteCalled || rec.Status == state.StatusDone {
		t.Errorf("failed apply not marked ambiguous: %+v", rec)
	}

	// Retry requires the explicit reconciliation confirmation first.
	f.deploy.failErr = nil
	f.confirm.answer = false
	err = f.applier.Apply(context.Background(), ModeGeneral, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "reconciliation") {
		t.Fatalf("retry without reconciliation not refused: %v", err)
	}
	if len(f.deploy.calls) != 1 {
		t.Errorf("deploy retried without reconciliation: %d calls", len(f.deploy.calls))
	}
	// The reconciliation refusal itself asked a separate question.
	if len(f.confirm.calls) != 2 || !strings.Contains(f.confirm.calls[1], "Reconciliation required") {
		t.Errorf("reconciliation prompt missing: %v", f.confirm.calls)
	}

	// With reconciliation confirmed, the retry proceeds.
	f.confirm.answer = true
	if err := f.applier.Apply(context.Background(), ModeGeneral, &strings.Builder{}); err != nil {
		t.Fatalf("reconciled retry: %v", err)
	}
	if len(f.deploy.calls) != 2 {
		t.Errorf("deploy calls after reconciled retry = %d", len(f.deploy.calls))
	}
}

func TestApplyModeIndependence(t *testing.T) {
	f := newApplierFixture(t)
	f.writeDraft(ModeGeneral, "# General draft\nMode {{REVIEW_MODE}}.\n")
	f.writeDraft(ModeSecurity, "# Security draft\nMode {{REVIEW_MODE}}.\n")

	// Applying general does not touch security state.
	if err := f.applier.Apply(context.Background(), ModeGeneral, &strings.Builder{}); err != nil {
		t.Fatalf("apply general: %v", err)
	}
	st, err := f.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	records, err := f.ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	if records[ModeGeneral].Active == nil {
		t.Error("general active missing")
	}
	if records[ModeSecurity].Active != nil {
		t.Error("security active appeared from a general apply")
	}
	if !f.ps.DraftExists(ModeSecurity) {
		t.Error("security draft lost")
	}
	if f.ps.ActiveCopyExists(ModeSecurity) {
		t.Error("security active copy appeared from a general apply")
	}
	// The general deploy carried no security overlay (none recorded).
	call := f.deploy.calls[0]
	if _, ok := call.overlayData[OverridePaths[ModeSecurity]]; ok {
		t.Error("security overlay written during general apply")
	}

	// Applying security now is independent.
	if err := f.applier.Apply(context.Background(), ModeSecurity, &strings.Builder{}); err != nil {
		t.Fatalf("apply security: %v", err)
	}
	st, _ = f.store.Load()
	records, err = f.ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	if records[ModeSecurity].Active == nil || records[ModeGeneral].Active == nil {
		t.Errorf("modes not independent after both applies: %+v", records)
	}
	// The security deploy carried the general active overlay unchanged.
	lastCall := f.deploy.calls[len(f.deploy.calls)-1]
	if got := lastCall.overlayData[OverridePaths[ModeGeneral]]; got != "# General draft\nMode {{REVIEW_MODE}}.\n" {
		t.Errorf("general overlay not carried into security apply: %q", got)
	}
}

func TestResetHappyPathPreservesDraftAndOtherMode(t *testing.T) {
	f := newApplierFixture(t)
	generalDraft := "# General draft\nMode {{REVIEW_MODE}}.\n"
	f.writeDraft(ModeGeneral, generalDraft)
	generalActive := "# General active\nMode {{REVIEW_MODE}}.\n"
	f.recordActive(ModeGeneral, generalActive)
	securityDraft := "# Security draft\nMode {{REVIEW_MODE}}.\n"
	f.writeDraft(ModeSecurity, securityDraft)
	securityActive := "# Security active\nMode {{REVIEW_MODE}}.\n"
	f.recordActive(ModeSecurity, securityActive)

	var out strings.Builder
	if err := f.applier.Reset(context.Background(), ModeGeneral, &out); err != nil {
		t.Fatalf("reset: %v", err)
	}

	// Consent mentioned the billed redeploy and the preserved draft.
	if len(f.confirm.calls) != 1 || !strings.Contains(f.confirm.calls[0], "BILLED REDEPLOY") || !strings.Contains(f.confirm.calls[0], "PRESERVED") {
		t.Errorf("reset consent message wrong: %v", f.confirm.calls)
	}
	// The redeploy carried ONLY the security overlay.
	if len(f.deploy.calls) != 1 {
		t.Fatalf("deploy calls = %d", len(f.deploy.calls))
	}
	call := f.deploy.calls[0]
	if _, ok := call.overlayData[OverridePaths[ModeGeneral]]; ok {
		t.Error("general overlay still written during its reset")
	}
	if got := call.overlayData[OverridePaths[ModeSecurity]]; got != securityActive {
		t.Errorf("security overlay not carried during general reset: %q", got)
	}

	// State: general active removed (record + copy), general draft
	// preserved, security fully intact.
	st, err := f.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	records, err := f.ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	if records[ModeGeneral].Active != nil {
		t.Errorf("general active record not cleared: %+v", records[ModeGeneral].Active)
	}
	if f.ps.ActiveCopyExists(ModeGeneral) {
		t.Error("general active copy not removed")
	}
	if records[ModeGeneral].Draft == nil {
		t.Error("general draft record lost during reset")
	}
	draftData, _ := f.ps.ReadDraft(ModeGeneral)
	if string(draftData) != generalDraft {
		t.Errorf("general draft changed during reset: %q", draftData)
	}
	if records[ModeSecurity].Active == nil || records[ModeSecurity].Draft == nil {
		t.Errorf("security state damaged during general reset: %+v", records[ModeSecurity])
	}
	securityCopy, _ := f.ps.ReadActive(ModeSecurity)
	if string(securityCopy) != securityActive {
		t.Errorf("security active copy changed: %q", securityCopy)
	}
	if rec := st.Steps[resetStepID(ModeGeneral)]; rec == nil || rec.Status != state.StatusDone {
		t.Errorf("reset step record = %+v", rec)
	}
}

func TestResetDeclinedAndFailedPreserveEverything(t *testing.T) {
	f := newApplierFixture(t)
	active := "# Active\nMode {{REVIEW_MODE}}.\n"
	f.recordActive(ModeGeneral, active)
	f.writeDraft(ModeGeneral, "# Draft\nMode {{REVIEW_MODE}}.\n")

	// Declined.
	f.confirm.answer = false
	if err := f.applier.Reset(context.Background(), ModeGeneral, &strings.Builder{}); !IsDeclined(err) {
		t.Fatalf("expected declined, got %v", err)
	}
	if len(f.deploy.calls) != 0 {
		t.Fatal("deploy called after declined reset")
	}
	assertActiveIntact(t, f, ModeGeneral, active)

	// Failed deploy.
	f.confirm.answer = true
	f.deploy.failErr = errors.New("boom")
	err := f.applier.Reset(context.Background(), ModeGeneral, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "preserved") {
		t.Fatalf("expected preservation error, got %v", err)
	}
	assertActiveIntact(t, f, ModeGeneral, active)
	st, _ := f.store.Load()
	if rec := st.Steps[resetStepID(ModeGeneral)]; rec == nil || !rec.RemoteCalled {
		t.Errorf("failed reset not marked ambiguous: %+v", rec)
	}
}

func assertActiveIntact(t *testing.T, f *applierFixture, mode, wantContent string) {
	t.Helper()
	st, err := f.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	records, err := f.ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	if records[mode].Active == nil || records[mode].Active.SHA256 != TemplateSHA256(wantContent) {
		t.Errorf("active record changed: %+v", records[mode].Active)
	}
	copyData, err := f.ps.ReadActive(mode)
	if err != nil || string(copyData) != wantContent {
		t.Errorf("active copy changed: %q %v", copyData, err)
	}
}

func TestResetSecurityIsIndependent(t *testing.T) {
	f := newApplierFixture(t)
	generalActive := "# General active\nMode {{REVIEW_MODE}}.\n"
	f.recordActive(ModeGeneral, generalActive)
	f.writeDraft(ModeGeneral, "# General draft\nMode {{REVIEW_MODE}}.\n")
	securityActive := "# Security active\nMode {{REVIEW_MODE}}.\n"
	f.recordActive(ModeSecurity, securityActive)
	f.writeDraft(ModeSecurity, "# Security draft\nMode {{REVIEW_MODE}}.\n")

	if err := f.applier.Reset(context.Background(), ModeSecurity, &strings.Builder{}); err != nil {
		t.Fatalf("reset security: %v", err)
	}
	// The security redeploy carried the GENERAL overlay and dropped only
	// the security one.
	if len(f.deploy.calls) != 1 {
		t.Fatalf("deploy calls = %d", len(f.deploy.calls))
	}
	call := f.deploy.calls[0]
	if got := call.overlayData[OverridePaths[ModeGeneral]]; got != generalActive {
		t.Errorf("general overlay not carried during security reset: %q", got)
	}
	if _, ok := call.overlayData[OverridePaths[ModeSecurity]]; ok {
		t.Error("security overlay still written during its reset")
	}
	st, err := f.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	records, err := f.ps.Records(st)
	if err != nil {
		t.Fatal(err)
	}
	if records[ModeSecurity].Active != nil || f.ps.ActiveCopyExists(ModeSecurity) {
		t.Error("security active state not removed")
	}
	if records[ModeSecurity].Draft == nil {
		t.Error("security draft record lost")
	}
	if records[ModeGeneral].Active == nil || records[ModeGeneral].Draft == nil {
		t.Errorf("general state damaged during security reset: %+v", records[ModeGeneral])
	}
	if copyData, _ := f.ps.ReadActive(ModeGeneral); string(copyData) != generalActive {
		t.Errorf("general active copy changed: %q", copyData)
	}
}

func TestResetWithoutActiveOverrideIsNoOp(t *testing.T) {
	f := newApplierFixture(t)
	f.writeDraft(ModeGeneral, "# Draft\nMode {{REVIEW_MODE}}.\n")
	var out strings.Builder
	if err := f.applier.Reset(context.Background(), ModeGeneral, &out); err != nil {
		t.Fatalf("reset without active: %v", err)
	}
	if len(f.deploy.calls) != 0 {
		t.Error("deploy called for a no-op reset")
	}
	if len(f.confirm.calls) != 0 {
		t.Error("consent asked for a no-op reset")
	}
	if !strings.Contains(out.String(), "nothing to reset") {
		t.Errorf("output missing no-op notice: %s", out.String())
	}
	if !f.ps.DraftExists(ModeGeneral) {
		t.Error("draft lost during no-op reset")
	}
}

func TestApplyRequiresInstallation(t *testing.T) {
	dir := newStateDir(t)
	store := state.NewStore(dir)
	if err := store.Save(state.NewState(time.Now())); err != nil {
		t.Fatal(err)
	}
	ps := NewStore(store)
	applier := &Applier{
		Store:   ps,
		States:  store,
		Deploy:  (&fakeDeploy{}).fn(t),
		Confirm: (&fakeConfirm{answer: true}).fn(),
	}
	if err := applier.Apply(context.Background(), ModeGeneral, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "no existing installation") {
		t.Errorf("apply without installation not refused: %v", err)
	}
	if err := applier.Reset(context.Background(), ModeGeneral, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "no existing installation") {
		t.Errorf("reset without installation not refused: %v", err)
	}
	// Unknown mode refused.
	if err := applier.Apply(context.Background(), "other", &strings.Builder{}); err == nil {
		t.Error("unknown mode accepted")
	}
}

func TestApplyWithoutDraftRefused(t *testing.T) {
	f := newApplierFixture(t)
	err := f.applier.Apply(context.Background(), ModeGeneral, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "no general draft") {
		t.Fatalf("apply without draft not refused: %v", err)
	}
	if len(f.confirm.calls) != 0 || len(f.deploy.calls) != 0 {
		t.Error("consent or deploy happened without a draft")
	}
}

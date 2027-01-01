package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/preflight"
	"github.com/mistral-review/cli/internal/prompts"
	"github.com/mistral-review/cli/internal/provision"
	"github.com/mistral-review/cli/internal/state"
)

// Follow-up regression tests for the two setup-path P2s found by the
// independent re-review of head 57b1dd6 (PR #27). Both drive the real
// dispatch through Run with fake services and a fake deploy target:
//
//   A — a resumed setup can deploy an unconfirmed draft left in the reused
//       work directory, because Carrier.Carry returns early when no active
//       override is recorded and setup skips the release step when it is
//       already done.
//   B — the same-version setup branch of stepRelease fresh-extracts the
//       release, wiping the recorded deployment block from mistral.json, so
//       the redeploy no longer updates the same deployment.
//
// The tests assert the FIXED behavior, so on 57b1dd6 they fail at the exact
// reviewer-reproduced bugs.

// runCLISetup runs `setup` through the real dispatch against the given fake
// services. Unlike runSetupWithHome it does not touch newRunner/deployFunc:
// the caller controls those seams.
func runCLISetup(t *testing.T, home string, services *e2eServices, input string, extraArgs ...string) (int, string, string) {
	t.Helper()
	args := []string{
		"setup", "--home", home,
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

// contextSwitchRunner delegates to fakeRunner but fails `mistral context
// show` (both the --json attempt and the text fallback) once more than
// failAfter context reads have succeeded. Each target revalidation reads the
// context twice (json attempt, then text fallback). The update skips the
// preflight step (already done from the original setup), so its only context
// reads happen at the deploy-step revalidation: failAfter=0 makes that
// revalidation fail BEFORE any remote call, simulating a Mistral context that
// is unreadable when the update reaches the deploy step (reviewer probe A
// step 1: the update stops before any remote call and tells the user to
// rerun setup, leaving release=done and deploy=failed without remote
// evidence).
type contextSwitchRunner struct {
	failAfter int
	calls     int
}

func (r *contextSwitchRunner) LookPath(file string) (string, error) {
	return fakeRunner{}.LookPath(file)
}

func (r *contextSwitchRunner) Output(name string, args ...string) (string, error) {
	if name == "mistral" && len(args) > 0 && args[0] == "context" {
		r.calls++
		if r.calls > r.failAfter {
			return "", errors.New("simulated context switch: no readable Mistral context")
		}
	}
	return fakeRunner{}.Output(name, args...)
}

// followUpASetupProbe drives reviewer probe A end to end and returns the
// setup run's result plus the deploy calls observed during it. mode is the
// mode whose apply fails and leaves the unconfirmed draft behind.
func followUpASetupProbe(t *testing.T, mode string) (code int, stdout, stderr string, calls []reviewDeployCall, home string) {
	t.Helper()
	home, services, _ := newCLIUpdateFixture(t)

	oldRunner := newRunner
	t.Cleanup(func() { newRunner = oldRunner })

	// Step 1: update to 0.1.1 while the Mistral context becomes unreadable
	// after the release fetch. The preflight-light revalidation passes; the
	// deploy-step revalidation fails BEFORE any remote call.
	sw := &contextSwitchRunner{failAfter: 0}
	newRunner = func() preflight.Runner { return sw }
	fake := &reviewDeployFake{}
	fake.install(t)

	code, stdout, stderr = runCLIUpdate(t, home, services, "", "--release-version", "0.1.1")
	combined := stdout + stderr
	if code == 0 {
		t.Fatalf("context-switched update should have failed\n%s", combined)
	}
	if !strings.Contains(combined, "rerun setup") && !strings.Contains(combined, "mistral-review setup") {
		t.Fatalf("context-switched update does not tell the user to rerun setup:\n%s", combined)
	}
	st := reviewLoadState(t, home)
	if rec := st.Steps[provision.StepRelease]; rec == nil || rec.Status != state.StatusDone {
		t.Fatalf("probe precondition: release step not done: %+v", rec)
	}
	if rec := st.Steps[provision.StepDeploy]; rec == nil || rec.Status == state.StatusDone || rec.RemoteCalled {
		t.Fatalf("probe precondition: deploy step must be failed without remote evidence: %+v", rec)
	}
	t.Logf("context reads before failure: %d", sw.calls)

	// Restore a working context.
	newRunner = func() preflight.Runner { return fakeRunner{} }

	// Step 2: prompts apply of `mode` is allowed (no remote evidence on the
	// pending update) and its deploy fails, leaving the unconfirmed draft in
	// the reused work directory.
	fake.err = errors.New("fake deploy failure")
	reviewInitDraft(t, home, mode, reviewDraftA)
	if code, _, _ = runPromptsCmd(t, home, "y\n", "apply", mode); code == 0 {
		t.Fatalf("apply should have failed during deploy")
	}
	st = reviewLoadState(t, home)
	workDir := st.Resources.WorkDir
	overlayRel := map[string]string{prompts.ModeGeneral: "review.md", prompts.ModeSecurity: "security.md"}[mode]
	stalePath := filepath.Join(workDir, "prompts", "custom", overlayRel)
	data, err := os.ReadFile(stalePath)
	if err != nil || string(data) != reviewDraftA {
		t.Fatalf("probe precondition: unconfirmed draft not left in the reused work dir at %s: %q, %v", stalePath, data, err)
	}
	if reviewActiveRecordPresent(t, home, mode) {
		t.Fatalf("probe precondition: no active record may exist for %s", mode)
	}

	// Step 3: setup rerun. The release step is done (skipped), so setup
	// reuses the work directory that still carries the unconfirmed draft.
	fake.err = nil
	fake.calls = nil
	code, stdout, stderr = runCLISetup(t, home, services, "y\nn\n")
	calls = append([]reviewDeployCall(nil), fake.calls...)
	return code, stdout, stderr, calls, home
}

func TestFollowUpASetupRerunDoesNotDeployUnconfirmedDraft(t *testing.T) {
	for _, mode := range []string{prompts.ModeGeneral, prompts.ModeSecurity} {
		t.Run(mode+" draft left by failed apply", func(t *testing.T) {
			code, stdout, stderr, calls, home := followUpASetupProbe(t, mode)
			combined := stdout + stderr
			if code != 0 {
				t.Fatalf("setup rerun exit = %d\n%s", code, combined)
			}
			if len(calls) == 0 {
				t.Fatalf("setup rerun deployed nothing\n%s", combined)
			}
			for _, call := range calls {
				if call.generalOverlay != "" {
					t.Errorf("setup rerun deployed an UNCONFIRMED general draft: %q", call.generalOverlay)
				}
				if call.securityOverlay != "" {
					t.Errorf("setup rerun deployed an UNCONFIRMED security draft: %q", call.securityOverlay)
				}
			}
			// Show active/default state stays coherent: no active override was
			// ever confirmed, so --active reports the built-in default.
			code, stdout, _ = runPromptsCmd(t, home, "", "show", mode, "--active")
			want := e2eGeneralDefault
			if mode == prompts.ModeSecurity {
				want = e2eSecurityDefault
			}
			if code != 0 || stdout != want {
				t.Errorf("show --active after setup = code %d, %q; want the built-in default", code, stdout)
			}
		})
	}

	// Control: without the failed apply, the setup rerun deploys no overlay
	// on both heads (guard against a fix that stages something new).
	t.Run("control without failed apply", func(t *testing.T) {
		home, services, _ := newCLIUpdateFixture(t)
		fake := &reviewDeployFake{}
		fake.install(t)
		fake.calls = nil
		code, stdout, stderr := runCLISetup(t, home, services, "y\nn\n")
		if code != 0 {
			t.Fatalf("control setup rerun exit = %d\n%s%s", code, stdout, stderr)
		}
		for _, call := range fake.calls {
			if call.generalOverlay != "" || call.securityOverlay != "" {
				t.Errorf("control setup rerun deployed an overlay: %+v", call)
			}
		}
	})
}

func TestFollowUpBSetupRerunReinjectsDeploymentBlock(t *testing.T) {
	newProbeHome := func(t *testing.T) (string, *e2eServices, *reviewDeployFake) {
		home, services, _ := newCLIUpdateFixture(t)
		fake := &reviewDeployFake{}
		fake.install(t)
		// Step 1: update to 0.1.1 whose download fails (release=failed,
		// deploy=pending, pending target 0.1.1).
		services.mu.Lock()
		services.releaseFailures = 1
		services.mu.Unlock()
		code, stdout, stderr := runCLIUpdate(t, home, services, "", "--release-version", "0.1.1")
		if code == 0 {
			t.Fatalf("download-failed update should have failed\n%s%s", stdout, stderr)
		}
		st := reviewLoadState(t, home)
		if rec := st.Steps[provision.StepRelease]; rec == nil || rec.Status == state.StatusDone {
			t.Fatalf("probe precondition: release step must not be done: %+v", rec)
		}
		return home, services, fake
	}

	t.Run("recorded block is reinjected", func(t *testing.T) {
		home, services, fake := newProbeHome(t)
		fake.calls = nil
		code, stdout, stderr := runCLISetup(t, home, services, "y\nn\n")
		combined := stdout + stderr
		if code != 0 {
			t.Fatalf("setup rerun exit = %d\n%s", code, combined)
		}
		if len(fake.calls) == 0 {
			t.Fatalf("setup rerun deployed nothing\n%s", combined)
		}
		for _, call := range fake.calls {
			var got map[string]string
			if err := json.Unmarshal([]byte(call.blockAtDeploy), &got); err != nil || got["organizationId"] != "org-1" || got["workspaceId"] != "ws-1" {
				t.Errorf("deploy received no recorded deployment block (block at deploy: %q) — the redeploy would create a NEW deployment instead of updating the same one\n%s", call.blockAtDeploy, combined)
			}
		}
	})

	t.Run("no recorded block is not fabricated", func(t *testing.T) {
		home, services, fake := newProbeHome(t)
		// Clear the recorded deployment block: setup must not invent one.
		store := state.NewStore(home)
		st, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		st.Resources.DeploymentBlock = nil
		if err := store.Save(st); err != nil {
			t.Fatal(err)
		}
		fake.calls = nil
		code, stdout, stderr := runCLISetup(t, home, services, "y\nn\n")
		combined := stdout + stderr
		if code != 0 {
			t.Fatalf("setup rerun without a recorded block exit = %d\n%s", code, combined)
		}
		for _, call := range fake.calls {
			if call.blockAtDeploy != "" {
				t.Errorf("setup fabricated a deployment block that was never recorded: %q", call.blockAtDeploy)
			}
		}
	})

	t.Run("normal update path unchanged", func(t *testing.T) {
		home, services, _ := newCLIUpdateFixture(t)
		fake := &reviewDeployFake{}
		fake.install(t)
		fake.calls = nil
		code, stdout, stderr := runCLIUpdate(t, home, services, "y\nn\n", "--release-version", "0.1.1")
		if code != 0 {
			t.Fatalf("normal update exit = %d\n%s%s", code, stdout, stderr)
		}
		if len(fake.calls) != 1 {
			t.Fatalf("normal update deploy calls = %d, want 1", len(fake.calls))
		}
		var got map[string]string
		if err := json.Unmarshal([]byte(fake.calls[0].blockAtDeploy), &got); err != nil || got["organizationId"] != "org-1" || got["workspaceId"] != "ws-1" {
			t.Errorf("normal update path no longer sends the recorded block: %q", fake.calls[0].blockAtDeploy)
		}
	})
}

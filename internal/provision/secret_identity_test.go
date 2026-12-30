package provision

import (
	"context"
	"strings"
	"testing"
)

type confirmHookUI struct {
	*fakeUI
	onConfirm func(string)
}

func (u *confirmHookUI) Confirm(ctx context.Context, message string) (bool, error) {
	if u.onConfirm != nil {
		u.onConfirm(message)
	}
	return u.fakeUI.Confirm(ctx, message)
}

func requireIdentityRefusal(t *testing.T, h *secretsHarness, eng *Engine, want string) {
	t.Helper()
	err := h.runSecretsStep(t, eng)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("expected identity refusal containing %q, got %v", want, err)
	}
	assertNoSecretMutations(t, h)
}

func requirePendingRegistration(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("pending worker registration was reported as successful provisioning")
	}
	if !strings.Contains(err.Error(), "pending") || !strings.Contains(err.Error(), "rerun") {
		t.Fatalf("pending registration did not produce a concise resumable error: %v", err)
	}
}

func TestAutomaticSecretTargetRefusesSameNameChangedID(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.deploymentID = "dep-recreated"
	eng := h.newEngine(t, defaultSecretsAnswers())
	requireIdentityRefusal(t, h, eng, "different ID")
}

func TestAutomaticSecretTargetRefusesMissingStableIDs(t *testing.T) {
	t.Run("deployment ID", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		eng := h.newEngine(t, defaultSecretsAnswers())
		eng.State().Resources.DeploymentID = ""
		requireIdentityRefusal(t, h, eng, "stable deployment ID is missing")
	})
	t.Run("deployment workspace ID", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		eng := h.newEngine(t, defaultSecretsAnswers())
		eng.State().Resources.DeploymentWorkspaceID = ""
		requireIdentityRefusal(t, h, eng, "stable deployment workspace ID is missing")
	})
	t.Run("confirmed workspace ID", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		eng := h.newEngine(t, defaultSecretsAnswers())
		eng.State().WorkspaceID = ""
		requireIdentityRefusal(t, h, eng, "confirmed local workspace ID is missing")
	})
}

func TestAutomaticSecretTargetRefusesWrongFreshWorkspace(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.deploymentWorkspaceID = "ws-other"
	eng := h.newEngine(t, defaultSecretsAnswers())
	requireIdentityRefusal(t, h, eng, "different workspace")
}

func TestAutomaticSecretTargetRefusesDuplicateName(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.listBody = `{
		"deployments": [
			{"id":"dep-1","name":"mistral-review-worker","is_active":true,"worker_count":1,"active_worker_count":1,"managed":{"service_id":"svc-1","name":"mistral-review-worker","spec":{"type":"workflows_worker"},"status":{"phase":"active"},"stopped":false}},
			{"id":"dep-2","name":"mistral-review-worker","is_active":true,"worker_count":1,"active_worker_count":1,"managed":{"service_id":"svc-2","name":"mistral-review-worker","spec":{"type":"workflows_worker"},"status":{"phase":"active"},"stopped":false}}
		],
		"next_cursor": null,
		"workspace_id": "ws-1"
	}`
	eng := h.newEngine(t, defaultSecretsAnswers())
	requireIdentityRefusal(t, h, eng, "duplicated")
}

func TestAutomaticSecretTargetResumeRefusesRecreatedDeployment(t *testing.T) {
	h := newSecretsHarness(t, true)
	eng := h.newEngine(t, defaultSecretsAnswers())
	if err := h.runSecretsStep(t, eng); err != nil {
		t.Fatalf("initial provisioning: %v", err)
	}
	putsBefore, patchesBefore := len(h.fs.puts()), len(h.fs.patches())
	h.resetSecretsStep(t)
	h.fs.deploymentID = "dep-recreated"
	eng2 := h.newEngine(t, defaultSecretsAnswers())
	err := h.runSecretsStep(t, eng2)
	if err == nil || !strings.Contains(err.Error(), "different ID") {
		t.Fatalf("expected resume to refuse the recreated same-name deployment, got %v", err)
	}
	if len(h.fs.puts()) != putsBefore || len(h.fs.patches()) != patchesBefore {
		t.Fatalf("resume mutated a changed identity: PUTs %d->%d PATCHes %d->%d", putsBefore, len(h.fs.puts()), patchesBefore, len(h.fs.patches()))
	}
}

func TestAutomaticSecretPatchRevalidatesAfterInteractiveConsent(t *testing.T) {
	h := newSecretsHarness(t, true)
	changed := false
	h.deps.UI = &confirmHookUI{fakeUI: h.ui, onConfirm: func(message string) {
		if !changed && strings.Contains(message, "Bind these environment variables") {
			changed = true
			// Model deletion/recreation while the user is reading the
			// confirmation. The next fresh list must reject the new ID.
			h.fs.mu.Lock()
			h.fs.deploymentID = "dep-recreated"
			h.fs.mu.Unlock()
		}
	}}
	eng := h.newEngine(t, defaultSecretsAnswers())
	err := h.runSecretsStep(t, eng)
	if !changed {
		t.Fatal("the binding confirmation was not reached")
	}
	if err == nil || !strings.Contains(err.Error(), "different ID") {
		t.Fatalf("expected post-consent identity refusal, got %v", err)
	}
	if len(h.fs.puts()) != len(expectedSecretNames) {
		t.Fatalf("PUT count = %d, want %d; the change was injected after the queue", len(h.fs.puts()), len(expectedSecretNames))
	}
	if len(h.fs.patches()) != 0 {
		t.Fatalf("PATCH was sent after the target identity changed: %d", len(h.fs.patches()))
	}
}

func TestAutomaticSecretTargetActivityDistinguishesInitialRegistration(t *testing.T) {
	t.Run("registered but inactive refuses", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		h.fs.deploymentActive = false
		h.fs.deploymentWorkerCount = 1
		h.fs.deploymentActiveWorkerCount = 0
		h.fs.deploymentPhase = "inactive"
		eng := h.newEngine(t, defaultSecretsAnswers())
		requireIdentityRefusal(t, h, eng, "inactive registered worker")
	})
	t.Run("zero worker explicitly inactive refuses", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		h.fs.deploymentActive = false
		h.fs.deploymentWorkerCount = 0
		h.fs.deploymentActiveWorkerCount = 0
		h.fs.deploymentPhase = "inactive"
		eng := h.newEngine(t, defaultSecretsAnswers())
		requireIdentityRefusal(t, h, eng, "not an initial-provisioning phase")
	})
	t.Run("active flag with inactive phase refuses", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		h.fs.deploymentPhase = "inactive"
		eng := h.newEngine(t, defaultSecretsAnswers())
		requireIdentityRefusal(t, h, eng, "contradictory worker activity")
	})
	t.Run("explicitly stopped refuses even with zero workers", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		h.fs.deploymentActive = false
		h.fs.deploymentWorkerCount = 0
		h.fs.deploymentActiveWorkerCount = 0
		h.fs.deploymentStopped = true
		h.fs.deploymentPhase = "stopped"
		eng := h.newEngine(t, defaultSecretsAnswers())
		requireIdentityRefusal(t, h, eng, "stopped")
	})
	t.Run("absent managed refuses", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		h.fs.deploymentManagedAbsent = true
		eng := h.newEngine(t, defaultSecretsAnswers())
		requireIdentityRefusal(t, h, eng, "managed")
	})
	t.Run("null managed refuses", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		h.fs.deploymentManagedNull = true
		eng := h.newEngine(t, defaultSecretsAnswers())
		requireIdentityRefusal(t, h, eng, "managed")
	})
	t.Run("zero worker awaiting initial secrets writes then reports pending", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		h.fs.deploymentActive = false
		h.fs.deploymentWorkerCount = 0
		h.fs.deploymentActiveWorkerCount = 0
		h.fs.deploymentStatusObject = true
		h.fs.deploymentStopped = false
		h.fs.deploymentPhase = "provisioning"
		eng := h.newEngine(t, defaultSecretsAnswers())
		err := h.runSecretsStep(t, eng)
		requirePendingRegistration(t, err)
		if len(h.fs.puts()) != len(expectedSecretNames) || len(h.fs.patches()) != 1 {
			t.Fatalf("initial provisioning mutations = %d PUTs, %d PATCHes", len(h.fs.puts()), len(h.fs.patches()))
		}
		if record := loadBindingRecFromStore(t, h.store); record == nil || !record.Verified || record.DeploymentID != testDeploymentID {
			t.Fatalf("initial binding was not verified against the stable ID: %+v", record)
		} else if !strings.Contains(record.Note, "no active worker") {
			t.Fatalf("initial registration was reported as an active worker: %+v", record)
		}
		if strings.Contains(h.ui.allOutput(), "A running worker") || strings.Contains(h.ui.allOutput(), "Workspace secrets provisioned") {
			t.Fatal("zero-worker initial provisioning was reported as running or successful")
		}
	})
	t.Run("zero worker without managed status refuses", func(t *testing.T) {
		// ManagedDeploymentResponse REQUIRES managed.status: an absent
		// status on a managed object is a schema violation and must not
		// authorize even a valid zero-worker initial provisioning.
		h := newSecretsHarness(t, true)
		h.fs.deploymentActive = false
		h.fs.deploymentWorkerCount = 0
		h.fs.deploymentActiveWorkerCount = 0
		h.fs.deploymentStatusObject = false
		h.fs.deploymentStopped = false
		eng := h.newEngine(t, defaultSecretsAnswers())
		requireIdentityRefusal(t, h, eng, "managed status is absent")
	})
	t.Run("zero worker with empty managed status object writes then reports pending", func(t *testing.T) {
		// phase is optional in DeploymentObservedState: an empty
		// managed.status object {} is valid for initial value/binding writes,
		// but it is not evidence that a worker subsequently registered.
		h := newSecretsHarness(t, true)
		h.fs.deploymentActive = false
		h.fs.deploymentWorkerCount = 0
		h.fs.deploymentActiveWorkerCount = 0
		h.fs.deploymentStatusObject = true
		h.fs.deploymentStatusEmpty = true
		h.fs.deploymentStopped = false
		eng := h.newEngine(t, defaultSecretsAnswers())
		err := h.runSecretsStep(t, eng)
		requirePendingRegistration(t, err)
		if len(h.fs.puts()) != len(expectedSecretNames) || len(h.fs.patches()) != 1 {
			t.Fatalf("initial provisioning mutations = %d PUTs, %d PATCHes", len(h.fs.puts()), len(h.fs.patches()))
		}
	})
	t.Run("zero worker with null managed status phase writes then reports pending", func(t *testing.T) {
		// phase is nullable in DeploymentObservedState: {"phase": null}
		// is valid for initial writes, not proof of active registration.
		h := newSecretsHarness(t, true)
		h.fs.deploymentActive = false
		h.fs.deploymentWorkerCount = 0
		h.fs.deploymentActiveWorkerCount = 0
		h.fs.deploymentStatusObject = true
		h.fs.deploymentStatusNullPhase = true
		h.fs.deploymentStopped = false
		eng := h.newEngine(t, defaultSecretsAnswers())
		err := h.runSecretsStep(t, eng)
		requirePendingRegistration(t, err)
		if len(h.fs.puts()) != len(expectedSecretNames) || len(h.fs.patches()) != 1 {
			t.Fatalf("initial provisioning mutations = %d PUTs, %d PATCHes", len(h.fs.puts()), len(h.fs.patches()))
		}
	})
}

func TestAutomaticSecretTargetRequiresDocumentedActiveField(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.listBody = `{"deployments":[{"id":"dep-1","name":"mistral-review-worker","worker_count":1,"active_worker_count":1,"managed":{"service_id":"svc-1","name":"mistral-review-worker","spec":{"type":"workflows_worker"},"status":{"phase":"active"},"stopped":false}}],"next_cursor":null,"workspace_id":"ws-1"}`
	eng := h.newEngine(t, defaultSecretsAnswers())
	requireIdentityRefusal(t, h, eng, "is_active")
}

func TestAutomaticSecretTargetRefusesMalformedStatus(t *testing.T) {
	h := newSecretsHarness(t, true)
	h.fs.listBody = `{"deployments":[{"id":"dep-1","name":"mistral-review-worker","is_active":true,"worker_count":1,"active_worker_count":1,"managed":{"service_id":"svc-1","name":"mistral-review-worker","spec":{"type":"workflows_worker"},"status":null,"stopped":false}}],"next_cursor":null,"workspace_id":"ws-1"}`
	eng := h.newEngine(t, defaultSecretsAnswers())
	requireIdentityRefusal(t, h, eng, "status is malformed")
}

// TestAutomaticSecretTargetRefusesDetailManagedStatus covers the detail read:
// the fresh list may be well-formed, but a detail response whose managed
// object lacks a valid schema-required status must still stop the flow
// before any PUT or PATCH.
func TestAutomaticSecretTargetRefusesDetailManagedStatus(t *testing.T) {
	t.Run("absent status in detail refuses", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		h.fs.getBody = `{"id":"dep-1","name":"mistral-review-worker","is_active":true,"worker_count":1,"active_worker_count":1,"managed":{"service_id":"svc-1","name":"mistral-review-worker","spec":{"type":"workflows_worker","secrets":[]}},"workers":[]}`
		eng := h.newEngine(t, defaultSecretsAnswers())
		requireIdentityRefusal(t, h, eng, "managed status is absent")
	})
	t.Run("malformed status in detail refuses", func(t *testing.T) {
		h := newSecretsHarness(t, true)
		h.fs.getBody = `{"id":"dep-1","name":"mistral-review-worker","is_active":true,"worker_count":1,"active_worker_count":1,"managed":{"service_id":"svc-1","name":"mistral-review-worker","spec":{"type":"workflows_worker","secrets":[]},"status":"active"},"workers":[]}`
		eng := h.newEngine(t, defaultSecretsAnswers())
		requireIdentityRefusal(t, h, eng, "managed status is malformed")
	})
}

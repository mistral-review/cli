package provision

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mistral-review/cli/internal/state"
)

// failOnceJSON fails the first marshal and succeeds on the recovery save.
// It injects a completion-save failure without changing production store APIs
// or relying on platform-specific directory permissions.
type failOnceJSON struct {
	calls int
}

func (f *failOnceJSON) MarshalJSON() ([]byte, error) {
	f.calls++
	if f.calls == 1 {
		return nil, errors.New("injected completion save failure")
	}
	return []byte(`"recovered"`), nil
}

func TestRunStepDoneSaveFailureReadOnlyHasHonestRetry(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	err := engine.runStep(context.Background(), StepPreflight, func(ctx context.Context) error {
		engine.st.Config["failOnce"] = &failOnceJSON{}
		return nil
	})
	if err == nil {
		t.Fatal("expected the injected completion save failure")
	}
	if !strings.Contains(err.Error(), "no remote call") || !strings.Contains(err.Error(), "read-only/local") {
		t.Fatalf("read-only retry advice is not honest: %v", err)
	}
	if strings.Contains(err.Error(), "ambiguous") || strings.Contains(err.Error(), "reconcile") {
		t.Fatalf("read-only failure was mislabeled as remote ambiguity: %v", err)
	}
	st, loadErr := h.store.Load()
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	rec := st.Steps[StepPreflight]
	if rec == nil || rec.Status != state.StatusPending || rec.RemoteCalled {
		t.Fatalf("read-only recovery record = %+v, want pending without remote marker", rec)
	}
}

func TestRunStepDoneSaveFailurePreservesPreviousAmbiguity(t *testing.T) {
	h := newHarness(t)
	st, err := h.store.LoadOrNew()
	if err != nil {
		t.Fatal(err)
	}
	st.Steps[StepDeploy] = &state.StepRecord{
		Status:       state.StatusFailed,
		RemoteCalled: true,
		UpdatedAt:    time.Now(),
	}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	engine := h.newEngine(t)
	err = engine.runStep(context.Background(), StepDeploy, func(ctx context.Context) error {
		// A reconciled read-back can succeed without a new remote call. The
		// previous ambiguity must nevertheless survive a failed done save.
		engine.st.Config["failOnce"] = &failOnceJSON{}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), "reconcile") {
		t.Fatalf("remote recovery advice = %v, want ambiguity and reconciliation", err)
	}
	st, err = h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	rec := st.Steps[StepDeploy]
	if rec == nil || rec.Status != state.StatusFailed || !rec.RemoteCalled {
		t.Fatalf("previous ambiguity was not persisted: %+v", rec)
	}
}

func TestRunStepDoneSaveFailurePersistsCurrentWriteAmbiguity(t *testing.T) {
	h := newHarness(t)
	engine := h.newEngine(t)
	err := engine.runStep(context.Background(), StepDeploy, func(ctx context.Context) error {
		if err := engine.markRemoteCall(StepDeploy); err != nil {
			return err
		}
		engine.st.Config["failOnce"] = &failOnceJSON{}
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("write recovery error = %v, want ambiguity", err)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	rec := st.Steps[StepDeploy]
	if rec == nil || rec.Status != state.StatusFailed || !rec.RemoteCalled {
		t.Fatalf("current write ambiguity was not persisted: %+v", rec)
	}
}

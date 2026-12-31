package doctor

import (
	"context"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/mistralapi"
)

// findFirstCheck returns the first check with the given name, or nil.
func findFirstCheck(r *Report, name string) *Check {
	checks := findCheck(r, name)
	if len(checks) == 0 {
		return nil
	}
	return &checks[0]
}

func TestDoctorWorkerVersionRecordedNotVerified(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Resources.ReleaseVersion = "0.1.0"
	st.Resources.DeploymentName = "mistral-review-worker"
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	report := Run(context.Background(), Deps{
		Store:   store,
		Runner:  fakeRunner{},
		GitHub:  nil,
		Mistral: nil,
	})

	check := findFirstCheck(report, "worker version")
	if check == nil {
		t.Fatal("worker version check not found")
	}
	if !strings.Contains(check.Detail, "recorded worker version v0.1.0") {
		t.Errorf("detail should mention recorded version, got: %s", check.Detail)
	}
	if !strings.Contains(check.Detail, "NOT verifiable") && !strings.Contains(check.Detail, "UNVERIFIED") {
		t.Errorf("detail should state remote version is not verifiable, got: %s", check.Detail)
	}
	// Must NOT claim the remote version is verified.
	if strings.Contains(check.Detail, "verified remote") || strings.Contains(check.Detail, "remote version verified") {
		t.Errorf("detail must not claim remote version is verified, got: %s", check.Detail)
	}
}

func TestDoctorWorkerVersionNoneRecorded(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Resources.ReleaseVersion = ""
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	report := Run(context.Background(), Deps{
		Store:   store,
		Runner:  fakeRunner{},
		GitHub:  nil,
		Mistral: nil,
	})

	check := findFirstCheck(report, "worker version")
	if check == nil {
		t.Fatal("worker version check not found")
	}
	if check.Status != StatusWarn {
		t.Errorf("status = %q, want WARN when no version recorded", check.Status)
	}
	if !strings.Contains(check.Detail, "no worker version recorded") {
		t.Errorf("detail should mention no version recorded, got: %s", check.Detail)
	}
}

func TestDoctorWorkerVersionWithDeploymentStillUnverified(t *testing.T) {
	store, _, _, _, mistralURL := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Resources.ReleaseVersion = "0.1.1"
	st.Resources.DeploymentName = "mistral-review-worker"
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	mistralClient := mistralapi.NewClient("test-key")
	mistralClient.BaseURL = mistralURL

	report := Run(context.Background(), Deps{
		Store:   store,
		Runner:  fakeRunner{},
		GitHub:  nil,
		Mistral: mistralClient,
	})

	check := findFirstCheck(report, "worker version")
	if check == nil {
		t.Fatal("worker version check not found")
	}
	// Even when the deployment is reachable, the version must NOT be
	// reported as verified: the API does not expose it.
	if !strings.Contains(check.Detail, "UNVERIFIED") && !strings.Contains(check.Detail, "NOT verifiable") {
		t.Errorf("detail should state remote version is unverified even when deployment is reachable, got: %s", check.Detail)
	}
}

func TestDoctorVersionDistinguishesRecordedFromRemote(t *testing.T) {
	store, _, _, _, _ := setupDoctorFixture(t, "https://hooks.mistral.example/wh-1")
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Resources.ReleaseVersion = "0.1.0"
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}

	report := Run(context.Background(), Deps{
		Store:   store,
		Runner:  fakeRunner{},
		GitHub:  nil,
		Mistral: nil,
	})

	check := findFirstCheck(report, "worker version")
	if check == nil {
		t.Fatal("worker version check not found")
	}
	detail := strings.ToLower(check.Detail)
	if !strings.Contains(detail, "recorded") {
		t.Errorf("detail should say 'recorded', got: %s", check.Detail)
	}
	honestMarkers := []string{"not verifiable", "unverified", "not verified", "cannot be verified"}
	found := false
	for _, m := range honestMarkers {
		if strings.Contains(detail, m) {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("detail should contain an honesty marker about remote version, got: %s", check.Detail)
	}
}

package webui

import (
	"html"
	"strings"
	"testing"
	"time"
)

func TestFinishInformationalRendersHonestUpdateOutcomes(t *testing.T) {
	tests := []struct {
		name    string
		message string
	}{
		{name: "no-op", message: "Worker v0.1.0 is already the latest compatible stable release. Nothing to do."},
		{name: "upgrade-required", message: "Worker v0.2.0 requires CLI >= v0.2.0. Upgrade the CLI first."},
		{name: "declined", message: "Update declined for worker v0.1.1; no deployment was made and no update target remains pinned."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t)
			s.SetFinalWindow(time.Hour, time.Hour)
			s.SetRunInfo("update", "mistral-review update")
			s.SetStatusFunc(func() []StepView {
				return []StepView{{ID: "deploy", Status: "done"}}
			})
			s.FinishInformational(tt.message)

			code, body := getHome(t, s)
			if code != 200 {
				t.Fatalf("home status = %d, want 200", code)
			}
			rendered := html.UnescapeString(body)
			for _, want := range []string{"Update status", tt.message, `action="/api/close"`} {
				if !strings.Contains(rendered, want) {
					t.Errorf("informational page missing %q", want)
				}
			}
			for _, unwanted := range []string{
				"Update complete",
				"Update stopped",
				"The update failed",
				"worker release is updated and verified",
				"All stages complete",
				`http-equiv="refresh"`,
			} {
				if strings.Contains(rendered, unwanted) {
					t.Errorf("informational page contains misleading copy %q", unwanted)
				}
			}
		})
	}
}

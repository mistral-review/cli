package provision

import (
	"strings"
	"testing"
)

// TestStepGitHubAppShowsOptionalBrandingLinks verifies the concise optional
// branding pointer shown right after App creation: the verified logo file and
// the settings URL for the ACTUAL slug and owner — non-blocking (a Show, not
// a confirmation) and with no auto-open.
func TestStepGitHubAppShowsOptionalBrandingLinks(t *testing.T) {
	h := newHarness(t)
	log := &eventLog{}
	h.deps.Browser = &recordingBrowser{fakeBrowser: h.browser, log: log}

	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}

	var branding string
	for _, s := range h.ui.shows {
		if strings.Contains(s, "Optional branding") {
			branding = s
		}
	}
	if branding == "" {
		t.Fatalf("no optional branding note shown; shows:\n%v", h.ui.shows)
	}
	for _, want := range []string{
		"no logo-upload API",
		brandLogoURL,
		"https://github.com/settings/apps/my-app", // user-owned App, actual slug
	} {
		if !strings.Contains(branding, want) {
			t.Errorf("branding note missing %q:\n%s", want, branding)
		}
	}
	// Non-blocking: no confirmation asked about branding, and nothing opened.
	for _, c := range h.ui.confirmCalls {
		if strings.Contains(strings.ToLower(c), "branding") || strings.Contains(strings.ToLower(c), "logo") {
			t.Errorf("branding triggered an extra confirmation: %q", c)
		}
	}
	for _, ev := range log.snapshot() {
		if strings.HasPrefix(ev, "open:") && (strings.Contains(ev, "settings/apps") || strings.Contains(ev, "logo.png")) {
			t.Errorf("branding auto-opened a browser page: %q", ev)
		}
	}
}

// TestStepGitHubAppBrandingUsesOrgSettingsURL verifies the settings link for
// an organization-owned App uses the /organizations/<org>/ path with the
// actual slug, in both the branding note and the setup summary.
func TestStepGitHubAppBrandingUsesOrgSettingsURL(t *testing.T) {
	h := newHarness(t)
	h.ui.askAnswers["owner type"] = "org"
	h.ui.askAnswers["owner login"] = "my-org"

	if err := h.runSetup(t, h.newEngine(t)); err != nil {
		t.Fatalf("setup: %v", err)
	}

	wantURL := "https://github.com/organizations/my-org/settings/apps/my-app"
	var branding, summary string
	for _, s := range h.ui.shows {
		if strings.Contains(s, "Optional branding") {
			branding = s
		}
		if strings.HasPrefix(s, "Setup summary") {
			summary = s
		}
	}
	if !strings.Contains(branding, wantURL) {
		t.Errorf("org branding note missing %q:\n%s", wantURL, branding)
	}
	if !strings.Contains(summary, wantURL) {
		t.Errorf("setup summary missing the org settings URL %q:\n%s", wantURL, summary)
	}
	if strings.Contains(branding, "https://github.com/settings/apps/my-app") {
		t.Errorf("org branding note used the user-settings path:\n%s", branding)
	}
}

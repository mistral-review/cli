package terminalui

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mistral-review/cli/internal/provision"
)

func manualStepWithLink() provision.ManualStep {
	return provision.ManualStep{
		Title:        "Install the GitHub App",
		Instructions: []string{"Open the page", "Confirm in the browser"},
		Links:        []provision.Link{{Label: "Install", URL: "https://example.example/install"}},
		ConfirmLabel: "I installed the App",
	}
}

func TestManualEnterConfirmsAndAbortStops(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("\nabort\n"), &out)
	step := manualStepWithLink()
	if err := u.Manual(context.Background(), step); err != nil {
		t.Errorf("Manual with Enter = %v, want nil", err)
	}
	if err := u.Manual(context.Background(), step); err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Errorf("Manual with abort = %v, want abort error", err)
	}
}

func TestManualReopenRequestReturnsSentinelWithoutConfirming(t *testing.T) {
	var out bytes.Buffer
	// "o" asks to reopen; the following Enter then confirms.
	u := newPlainUI(strings.NewReader("o\n\n"), &out)
	step := manualStepWithLink()
	err := u.Manual(context.Background(), step)
	if !errors.Is(err, provision.ErrManualReopen) {
		t.Fatalf("Manual with 'o' = %v, want ErrManualReopen", err)
	}
	if err := u.Manual(context.Background(), step); err != nil {
		t.Errorf("Manual after reopen with Enter = %v, want nil", err)
	}
	if !strings.Contains(out.String(), "reopen") {
		t.Errorf("prompt does not offer the reopen gesture:\n%s", out.String())
	}
}

func TestManualRejectsUnrelatedTextInsteadOfConfirming(t *testing.T) {
	var out bytes.Buffer
	// Garbage first, then a real Enter: the garbage must NOT confirm.
	u := newPlainUI(strings.NewReader("yes please\n\n"), &out)
	step := manualStepWithLink()
	if err := u.Manual(context.Background(), step); err != nil {
		t.Fatalf("Manual = %v, want nil after the real Enter", err)
	}
	got := out.String()
	if !strings.Contains(got, "Please press Enter once done") {
		t.Errorf("unrelated text was not rejected with a hint:\n%s", got)
	}
	// The prompt was presented twice: once for the garbage, once for Enter.
	if strings.Count(got, "Press Enter once done") != 2 {
		t.Errorf("prompt re-presentation count wrong:\n%s", got)
	}
}

func TestManualWithoutLinksOffersNoReopen(t *testing.T) {
	var out bytes.Buffer
	// "o" is unrelated text for a link-less step: rejected, then Enter.
	u := newPlainUI(strings.NewReader("o\n\n"), &out)
	step := provision.ManualStep{
		Title:        "Studio step",
		Instructions: []string{"Do it in Studio"},
		ConfirmLabel: "I did it",
	}
	if err := u.Manual(context.Background(), step); err != nil {
		t.Fatalf("Manual = %v, want nil after Enter", err)
	}
	got := out.String()
	if strings.Contains(got, "reopen") {
		t.Errorf("link-less step offered a reopen gesture:\n%s", got)
	}
	if !strings.Contains(got, "Please press Enter once done or type 'abort' to stop.") {
		t.Errorf("link-less rejection hint missing:\n%s", got)
	}
}

func TestManualReopenSentinelNotReturnedForAbort(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("abort\n"), &out)
	err := u.Manual(context.Background(), manualStepWithLink())
	if errors.Is(err, provision.ErrManualReopen) {
		t.Errorf("abort returned the reopen sentinel: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Errorf("abort = %v, want abort error", err)
	}
}

// TestBrandingNoteSurvivesDefaultTranscript proves the optional branding
// pointer shown after App creation is not compacted away by the default
// transcript filter, in plain and colored modes alike.
func TestBrandingNoteSurvivesDefaultTranscript(t *testing.T) {
	message := "Optional branding: GitHub has no logo-upload API, so upload the logo manually in the App settings: " +
		"https://github.com/settings/apps/my-app — verified logo file: " +
		"https://raw.githubusercontent.com/mistral-review/.github/main/profile/assets/logo.png"
	for _, mode := range []Mode{ModePlain, ModeInteractive} {
		var out bytes.Buffer
		u := newPlainUI(strings.NewReader(""), &out)
		u.mode = mode
		u.Show(context.Background(), message)
		got := out.String()
		for _, want := range []string{"Optional branding", "https://github.com/settings/apps/my-app", "logo.png"} {
			if !strings.Contains(got, want) {
				t.Errorf("mode %s: branding note lost %q:\n%s", mode, want, got)
			}
		}
		// Copyable URLs must stay intact on one line each.
		if !strings.Contains(got, "https://raw.githubusercontent.com/mistral-review/.github/main/profile/assets/logo.png") {
			t.Errorf("mode %s: logo URL was split across lines:\n%s", mode, got)
		}
	}
}

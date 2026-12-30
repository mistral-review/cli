package terminalui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"

	"github.com/mistral-review/cli/internal/provision"
)

func TestResumeCoalescesFiveSkippedStages(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	u.SetWidth(80)
	ctx := context.Background()
	ids := []string{
		provision.StepPreflight,
		provision.StepConfig,
		provision.StepRelease,
		provision.StepGitHubApp,
		provision.StepDeploy,
	}
	for _, id := range ids {
		// The engine workstream removed this duplicate Show call. Keeping the
		// rendering guard makes older engines and direct callers safe too.
		u.Show(ctx, fmt.Sprintf("Step %q already completed — skipping.", id))
		u.ReportStage(ctx, id, StageSkipped, "")
	}
	if out.Len() != 0 {
		t.Fatalf("skipped stages rendered before the current stage:\n%s", out.String())
	}

	u.ReportStage(ctx, provision.StepSecrets, StageStarted, "")
	u.Flush()
	got := out.String()
	want := "Resume: skipped 5: Preflight, Config, Release, GitHub App, Deploy"
	if !strings.Contains(got, want) {
		t.Errorf("resume line missing %q:\n%s", want, got)
	}
	if !strings.Contains(got, "> [6/11] Secrets") {
		t.Errorf("current stage is not clear:\n%s", got)
	}
	if strings.Count(got, "Resume:") != 1 || strings.Contains(got, "SKIP") || strings.Contains(got, "already completed") {
		t.Errorf("resume contains duplicate skip rendering:\n%s", got)
	}
	assertPlainLinesFit(t, got, 80)
}

func TestFlushTrailingSkippedStages(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	for _, id := range provision.SetupSteps {
		u.ReportStage(context.Background(), id, StageSkipped, "")
	}
	u.Flush()
	if got, want := out.String(), "Resume: all 11 stages already complete\n"; got != want {
		t.Errorf("trailing flush = %q, want %q", got, want)
	}
}

func TestCompactBriefingWidthAndVerboseDetail(t *testing.T) {
	for _, width := range []int{80, 120} {
		t.Run(fmt.Sprintf("width-%d", width), func(t *testing.T) {
			var out bytes.Buffer
			u := newPlainUI(strings.NewReader(""), &out)
			u.SetWidth(width)
			u.SetupBriefing("terminal", "https://console.mistral.ai/api-keys")
			got := out.String()
			for _, want := range []string{"Mistral Review", "Mode:", "Key:", "Billing:", "Auth:", "Details: --verbose or mistral-review help"} {
				if !strings.Contains(got, want) {
					t.Errorf("briefing missing %q:\n%s", want, got)
				}
			}
			if strings.Contains(got, "Two authentications are involved") {
				t.Errorf("default briefing contains the old long wall:\n%s", got)
			}
			if strings.Contains(got, "\x1b") {
				t.Errorf("plain briefing contains ANSI: %q", got)
			}
			if lines := strings.Count(got, "\n"); lines > 12 {
				t.Errorf("briefing has %d lines, want at most 12:\n%s", lines, got)
			}
			assertPlainLinesFit(t, got, width)
		})
	}

	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	u.SetVerbose(true)
	u.SetupBriefing("terminal", "https://console.mistral.ai/api-keys")
	got := out.String()
	for _, want := range []string{"Two authentications are involved", "GitHub App authentication", "managed Mistral runtime", "runtime identity", "https://console.mistral.ai/api-keys"} {
		if !strings.Contains(got, want) {
			t.Errorf("verbose briefing missing detail %q:\n%s", want, got)
		}
	}
}

func TestSafetyAndDecisionsSurviveCompacting(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("n\n"), &out)
	ctx := context.Background()
	u.ReportStage(ctx, provision.StepPreflight, StageStarted, "")
	u.Show(ctx, "Checking required tools and authenticated sessions (read-only).")
	u.Show(ctx, "Warning: never paste a secret into chat.")
	u.Show(ctx, "Rights note: a long permission explanation that belongs in verbose detail.")
	ok, err := u.Confirm(ctx, "Deploy to Test Workspace? The workspace will be billed.")
	if err != nil || ok {
		t.Fatalf("Confirm = %v, %v; want false, nil", ok, err)
	}
	got := out.String()
	for _, want := range []string{"Warning: never paste a secret into chat.", "Rights: owner approval", "never adopt or overwrite silently", "Deploy to Test Workspace?", "[y/N]"} {
		if !strings.Contains(got, want) {
			t.Errorf("safety/decision output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Checking required tools") {
		t.Errorf("routine narration was not compacted:\n%s", got)
	}
	if strings.Contains(got, "a long permission explanation") {
		t.Errorf("duplicate rights wall was not moved to verbose:\n%s", got)
	}

	var verboseOut bytes.Buffer
	verbose := newPlainUI(strings.NewReader(""), &verboseOut)
	verbose.SetVerbose(true)
	verbose.Show(ctx, "Rights note: a long permission explanation that belongs in verbose detail.")
	if !strings.Contains(verboseOut.String(), "a long permission explanation") {
		t.Errorf("verbose mode hid the full rights detail:\n%s", verboseOut.String())
	}
}

func TestManualCompactWithoutLosingInstructions(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("\n"), &out)
	u.SetWidth(60)
	step := provision.ManualStep{
		Title: "Create secrets",
		Instructions: []string{
			"Open Studio",
			"",
			"Paste the values",
			"Open Studio",
			"Warning: never paste secrets into chat",
		},
		Links: []provision.Link{
			{Label: "Open Studio", URL: "https://example.example/studio"},
			{Label: "Open Studio", URL: "https://example.example/studio"},
		},
		ConfirmLabel: "I created every secret",
	}
	if err := u.Manual(context.Background(), step); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"Manual: Create secrets", "1. Open Studio", "2. Paste the values", "Warning: never paste secrets into chat", "I created every secret"} {
		if !strings.Contains(got, want) {
			t.Errorf("manual output missing %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "1. Open Studio") != 1 || strings.Count(got, "https://example.example/studio") != 1 {
		t.Errorf("manual duplicates were not removed:\n%s", got)
	}
	if strings.Contains(got, "===") || strings.Contains(got, "\n\n") || strings.Contains(got, "3. \n") {
		t.Errorf("manual output retained blank/heavy framing:\n%s", got)
	}
	assertPlainLinesFit(t, got, 60)
}

func TestErrorShownDeduplicatesWrappedFailure(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	u.Fail(context.Background(), errors.New("boom\nreconcile before retry"))
	wrapped := fmt.Errorf("step preflight: boom\nreconcile before retry")
	if !u.ErrorShown(wrapped) {
		t.Fatal("wrapped engine error was not recognized as already shown")
	}
	got := out.String()
	if strings.Count(got, "boom") != 1 || !strings.Contains(got, "reconcile before retry") {
		t.Errorf("error was duplicated or recovery text was hidden:\n%s", got)
	}
}

func TestWrapPreservesCopyableTokens(t *testing.T) {
	url := "http://127.0.0.1:1234/github/manifest/register?id=abcdef0123456789"
	lines := wrapBlock("Open the registration page: "+url+" --verbose", 30)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, url) || !strings.Contains(joined, "--verbose") {
		t.Errorf("copyable token was split:\n%s", joined)
	}
	longWord := strings.Repeat("x", 25)
	lines = wrapBlock(longWord, 10)
	if got := strings.Join(lines, ""); got != longWord {
		t.Errorf("hard wrap changed ordinary word: %q", got)
	}
	for _, line := range lines {
		if ansi.StringWidth(line) > 10 {
			t.Errorf("ordinary word exceeds width: %q", line)
		}
	}
}

func TestNoColorAndAccessibleRendering(t *testing.T) {
	for _, mode := range []Mode{ModeInteractive, ModeAccessible} {
		t.Run(mode.String(), func(t *testing.T) {
			var out bytes.Buffer
			u := newPlainUI(strings.NewReader(""), &out)
			u.mode = mode
			u.color = false
			u.SetupBriefing("terminal", "https://console.mistral.ai/api-keys")
			u.ReportStage(context.Background(), provision.StepPreflight, StageSkipped, "")
			u.ReportStage(context.Background(), provision.StepSecrets, StageStarted, "")
			u.Flush()
			got := out.String()
			if strings.Contains(got, "\x1b") || strings.ContainsAny(got, "█▀▄→") {
				t.Errorf("NO_COLOR/accessible rendering emitted decorative ANSI/Unicode: %q", got)
			}
			for _, want := range []string{"Setup - terminal", "Resume: skipped 1: Preflight", "> [6/11] Secrets"} {
				if !strings.Contains(got, want) {
					t.Errorf("accessible rendering missing %q:\n%s", want, got)
				}
			}
		})
	}
}

func TestPixelMarkPlainFallbackAndWarmPalette(t *testing.T) {
	var out bytes.Buffer
	plain := newPlainUI(strings.NewReader(""), &out)
	rows := plain.pixelMark()
	if len(rows) != 4 {
		t.Fatalf("pixel mark has %d rows, want 4", len(rows))
	}
	joined := strings.Join(rows, "\n")
	if !strings.Contains(joined, "|") || !strings.Contains(joined, "#") || strings.ContainsAny(joined, "█▀▄") || strings.Contains(joined, "\x1b") {
		t.Errorf("plain mark is not an ASCII fallback: %q", joined)
	}

	oldProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	defer lipgloss.SetColorProfile(oldProfile)
	colored := newPlainUI(strings.NewReader(""), &out)
	colored.mode = ModeInteractive
	colored.color = true
	coloredMark := strings.Join(colored.pixelMark(), "\n")
	for _, want := range []string{"255;175;1", "255;130;4", "250;80;15"} {
		if !strings.Contains(coloredMark, want) {
			t.Errorf("colored mark missing original warm RGB %s: %q", want, coloredMark)
		}
	}
}

func assertPlainLinesFit(t *testing.T, text string, width int) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if ansi.StringWidth(line) > width {
			t.Errorf("line exceeds %d columns (%d): %q", width, ansi.StringWidth(line), line)
		}
	}
}

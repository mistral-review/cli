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
	want := "Resuming at Secrets: 5 steps complete"
	if !strings.Contains(got, want) {
		t.Errorf("resume line missing %q:\n%s", want, got)
	}
	if !strings.Contains(got, "> [6/11] Secrets") {
		t.Errorf("current stage is not clear:\n%s", got)
	}
	if strings.Count(got, "Resuming at") != 1 || strings.Contains(got, "SKIP") || strings.Contains(got, "already completed") {
		t.Errorf("resume contains duplicate skip rendering:\n%s", got)
	}
	// The default summary carries no per-stage inventory.
	for _, name := range []string{"Preflight", "Config", "Release", "GitHub App", "Deploy"} {
		if strings.Contains(got, name) {
			t.Errorf("default resume line inventories skipped stage %q:\n%s", name, got)
		}
	}
	assertPlainLinesFit(t, got, 80)

	// Verbose mode keeps the completed stage names in the same summary.
	var verboseOut bytes.Buffer
	verbose := newPlainUI(strings.NewReader(""), &verboseOut)
	verbose.SetVerbose(true)
	verbose.SetWidth(120)
	for _, id := range ids {
		verbose.ReportStage(ctx, id, StageSkipped, "")
	}
	verbose.ReportStage(ctx, provision.StepSecrets, StageStarted, "")
	verboseGot := verboseOut.String()
	verboseWant := "Resuming at Secrets: 5 steps complete (Preflight, Config, Release, GitHub App, Deploy)"
	if !strings.Contains(verboseGot, verboseWant) {
		t.Errorf("verbose resume inventory missing %q:\n%s", verboseWant, verboseGot)
	}
}

func TestFlushTrailingSkippedStages(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	for _, id := range provision.SetupSteps {
		u.ReportStage(context.Background(), id, StageSkipped, "")
	}
	u.Flush()
	if got, want := out.String(), "All 11 steps already complete\n"; got != want {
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
			for _, want := range []string{"Mistral Review", "Setup - terminal (browser only for GitHub/Studio)", "Billing:"} {
				if !strings.Contains(got, want) {
					t.Errorf("briefing missing %q:\n%s", want, got)
				}
			}
			// The mode lives in the subtitle only; the key line belongs to the
			// cli's key step; auth detail and help pointers are verbose-only.
			for _, unwanted := range []string{"Mode:", "Key:", "Auth:", "Details:", "Two authentications are involved"} {
				if strings.Contains(got, unwanted) {
					t.Errorf("default briefing retained boilerplate %q:\n%s", unwanted, got)
				}
			}
			if strings.Contains(got, "\x1b") {
				t.Errorf("plain briefing contains ANSI: %q", got)
			}
			if lines := strings.Count(got, "\n"); lines > 8 {
				t.Errorf("briefing has %d lines, want at most 8:\n%s", lines, got)
			}
			assertPlainLinesFit(t, got, width)
		})
	}

	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	u.SetVerbose(true)
	u.SetupBriefing("terminal", "https://console.mistral.ai/api-keys")
	got := out.String()
	for _, want := range []string{"Two authentications are involved", "GitHub App authentication", "managed Mistral runtime", "runtime identity", "same workspace", "https://console.mistral.ai/api-keys"} {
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
			for _, want := range []string{"Setup - terminal", "Resuming at Secrets: 1 step complete", "> [6/11] Secrets"} {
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

// TestBrandAlignsTitleAndSubtitle verifies the pixel-mark rows are padded to
// one visible width so the title and subtitle start in the same column, in
// both the ASCII fallback and the colored half-block rendering.
func TestBrandAlignsTitleAndSubtitle(t *testing.T) {
	check := func(t *testing.T, out string) {
		t.Helper()
		lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
		if len(lines) < 4 {
			t.Fatalf("brand has %d lines, want 4:\n%s", len(lines), out)
		}
		titleAt := strings.Index(lines[0], "Mistral Review")
		subtitleAt := strings.Index(lines[1], "Setup")
		if titleAt < 0 || subtitleAt < 0 {
			t.Fatalf("title or subtitle missing:\n%s", out)
		}
		titleCol := ansi.StringWidth(lines[0][:titleAt])
		subtitleCol := ansi.StringWidth(lines[1][:subtitleAt])
		if titleCol != subtitleCol {
			t.Errorf("title column %d != subtitle column %d:\n%s", titleCol, subtitleCol, out)
		}
	}

	t.Run("plain", func(t *testing.T) {
		var out bytes.Buffer
		u := newPlainUI(strings.NewReader(""), &out)
		u.SetupBriefing("terminal", "https://console.mistral.ai/api-keys")
		check(t, out.String())
	})

	t.Run("colored", func(t *testing.T) {
		oldProfile := lipgloss.ColorProfile()
		lipgloss.SetColorProfile(termenv.TrueColor)
		defer lipgloss.SetColorProfile(oldProfile)
		var out bytes.Buffer
		u := newPlainUI(strings.NewReader(""), &out)
		u.mode = ModeInteractive
		u.color = true
		u.SetupBriefing("terminal", "https://console.mistral.ai/api-keys")
		check(t, out.String())
	})
}

// TestShowKeepsActionableGuidanceVisible verifies the default transcript never
// suppresses a message because of its length or line count: a multi-line
// registration URL, an overlong single line and a routine-looking line that
// carries a warning all remain visible.
func TestShowKeepsActionableGuidanceVisible(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader(""), &out)
	u.SetWidth(80)
	ctx := context.Background()
	u.Show(ctx, "Instructions:\n  1. Open the registration page: https://example.example/register?id=abcdef0123456789\n  2. Review the manifest and click Create.")
	u.Show(ctx, strings.Repeat("ordinary guidance ", 20))
	u.Show(ctx, "tool mistral: MISSING - install the Mistral CLI and rerun")
	got := out.String()
	for _, want := range []string{
		"https://example.example/register?id=abcdef0123456789",
		"Review the manifest and click Create.",
		"ordinary guidance",
		"MISSING - install the Mistral CLI",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("actionable guidance hidden, missing %q:\n%s", want, got)
		}
	}
	assertPlainLinesFit(t, got, 80)

	// Known routine narration without any warning stays condensed.
	var routine bytes.Buffer
	ru := newPlainUI(strings.NewReader(""), &routine)
	ru.Show(ctx, "Checking required tools and authenticated sessions (read-only).")
	if strings.Contains(routine.String(), "Checking required tools") {
		t.Errorf("routine narration was not compacted:\n%s", routine.String())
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

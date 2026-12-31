package terminalui

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"

	"github.com/mistral-review/cli/internal/provision"
)

// runForm runs one Huh form bound to the UI's streams, width and theme,
// honoring ctx cancellation. Ctrl-C / esc maps to the onCancel hook and a
// context.Canceled error so the engine takes its interrupted (resumable)
// path instead of marking the step failed.
func (u *UI) runForm(ctx context.Context, fields ...huh.Field) error {
	form := huh.NewForm(huh.NewGroup(fields...)).
		WithInput(u.rawIn).
		WithOutput(u.out).
		WithWidth(u.width).
		WithShowHelp(false).
		WithShowErrors(true).
		WithTheme(u.formTheme())
	err := form.RunWithContext(ctx)
	if errors.Is(err, huh.ErrUserAborted) {
		if u.onCancel != nil {
			u.onCancel()
		}
		return fmt.Errorf("prompt aborted: %w", context.Canceled)
	}
	return err
}

// formTheme keeps Huh's interaction model but replaces the default Charm
// indigo/fuchsia palette and thick field frames with the Mistral Review
// palette resolved for the detected background and a single quiet indent.
// Primary text keeps the native terminal foreground; only accents are
// painted. No color is needed for the form to be usable; New selects the
// ASCII Lip Gloss profile for NO_COLOR/CLICOLOR=0.
func (u *UI) formTheme() *huh.Theme {
	t := huh.ThemeBase()
	t.Form.Base = lipgloss.NewStyle()
	t.Group.Base = lipgloss.NewStyle()
	t.FieldSeparator = lipgloss.NewStyle().SetString("\n")

	t.Focused.Base = lipgloss.NewStyle().PaddingLeft(1)
	t.Focused.Card = t.Focused.Base
	t.Focused.Title = lipgloss.NewStyle().Bold(true)
	t.Focused.Description = lipgloss.NewStyle()
	t.Focused.ErrorIndicator = lipgloss.NewStyle().SetString(" *")
	t.Focused.ErrorMessage = lipgloss.NewStyle().SetString(" *")
	t.Focused.SelectSelector = lipgloss.NewStyle().SetString(u.symbol("> ", "> "))
	t.Focused.NextIndicator = lipgloss.NewStyle().SetString(u.symbol("→", "->"))
	t.Focused.PrevIndicator = lipgloss.NewStyle().SetString(u.symbol("←", "<-"))
	t.Focused.MultiSelectSelector = lipgloss.NewStyle().SetString("> ")
	t.Focused.SelectedPrefix = lipgloss.NewStyle().SetString(u.symbol("✓ ", "[x] "))
	t.Focused.UnselectedPrefix = lipgloss.NewStyle().SetString(u.symbol("• ", "[ ] "))
	t.Focused.FocusedButton = lipgloss.NewStyle().Padding(0, 2).MarginRight(1)
	t.Focused.BlurredButton = lipgloss.NewStyle().Padding(0, 2).MarginRight(1)
	t.Focused.TextInput.Placeholder = lipgloss.NewStyle()
	t.Focused.TextInput.Cursor = lipgloss.NewStyle()
	t.Focused.TextInput.Prompt = lipgloss.NewStyle()
	t.Focused.TextInput.Text = lipgloss.NewStyle()
	t.Focused.Option = lipgloss.NewStyle()
	t.Focused.SelectedOption = lipgloss.NewStyle()
	t.Focused.UnselectedOption = lipgloss.NewStyle()

	if u.color {
		t.Focused.Title = t.Focused.Title.Foreground(lipgloss.Color(u.pal.amber))
		t.Focused.Description = t.Focused.Description.Foreground(lipgloss.Color(u.pal.muted))
		t.Focused.ErrorIndicator = t.Focused.ErrorIndicator.Foreground(lipgloss.Color(u.pal.err))
		t.Focused.ErrorMessage = t.Focused.ErrorMessage.Foreground(lipgloss.Color(u.pal.err))
		t.Focused.SelectSelector = t.Focused.SelectSelector.Foreground(lipgloss.Color(u.pal.orange))
		t.Focused.NextIndicator = t.Focused.NextIndicator.Foreground(lipgloss.Color(u.pal.orange))
		t.Focused.PrevIndicator = t.Focused.PrevIndicator.Foreground(lipgloss.Color(u.pal.orange))
		t.Focused.MultiSelectSelector = t.Focused.MultiSelectSelector.Foreground(lipgloss.Color(u.pal.orange))
		t.Focused.SelectedPrefix = t.Focused.SelectedPrefix.Foreground(lipgloss.Color(u.pal.ok))
		t.Focused.UnselectedPrefix = t.Focused.UnselectedPrefix.Foreground(lipgloss.Color(u.pal.muted))
		t.Focused.FocusedButton = t.Focused.FocusedButton.Foreground(lipgloss.Color(u.pal.buttonText)).Background(lipgloss.Color(u.pal.amber))
		t.Focused.BlurredButton = t.Focused.BlurredButton.Foreground(lipgloss.Color(u.pal.muted))
		t.Focused.TextInput.Cursor = t.Focused.TextInput.Cursor.Foreground(lipgloss.Color(u.pal.amber))
		t.Focused.TextInput.Prompt = t.Focused.TextInput.Prompt.Foreground(lipgloss.Color(u.pal.orange))
		// TextInput.Text, Option and SelectedOption keep the native
		// terminal foreground: primary text is never painted.
		t.Focused.SelectedOption = t.Focused.SelectedOption.Foreground(lipgloss.Color(u.pal.ok))
		t.Focused.UnselectedOption = t.Focused.UnselectedOption.Foreground(lipgloss.Color(u.pal.muted))
	}

	// There is one field per form in this UI, but keep blurred styles quiet
	// and frame-free as well so Huh never reintroduces a heavy card border.
	t.Blurred = t.Focused
	t.Blurred.Base = lipgloss.NewStyle().PaddingLeft(1)
	t.Blurred.Card = t.Blurred.Base
	t.Blurred.SelectSelector = lipgloss.NewStyle().SetString("  ")
	t.Blurred.MultiSelectSelector = lipgloss.NewStyle().SetString("  ")
	t.Blurred.NextIndicator = lipgloss.NewStyle()
	t.Blurred.PrevIndicator = lipgloss.NewStyle()
	t.Group.Title = t.Focused.Title
	t.Group.Description = t.Focused.Description
	return t
}

// confirmInteractive runs a Huh confirm. defaultYes preselects the
// affirmative button so Enter confirms it; the safety gates call it with
// defaultYes=false, keeping the zero value (No) as the displayed default so
// Enter never accepts a permissive or cost-incurring choice implicitly.
func (u *UI) confirmInteractive(ctx context.Context, message string, defaultYes bool) (bool, error) {
	value := defaultYes
	c := huh.NewConfirm().
		Title(message).
		Affirmative("Yes").
		Negative("No").
		Value(&value)
	if err := u.runForm(ctx, c); err != nil {
		return false, err
	}
	return value, nil
}

// askInteractive runs a Huh input prefilled with the displayed default.
func (u *UI) askInteractive(ctx context.Context, prompt, defaultValue string) (string, error) {
	value := defaultValue
	i := huh.NewInput().
		Title(prompt).
		Value(&value)
	if err := u.runForm(ctx, i); err != nil {
		return "", err
	}
	return strings.TrimSpace(value), nil
}

// selectInteractive runs a Huh select with defaultValue pre-selected.
func (u *UI) selectInteractive(ctx context.Context, title string, options []string, defaultValue string) (string, error) {
	value := defaultValue
	if indexOf(options, value) < 0 {
		value = options[0]
	}
	s := huh.NewSelect[string]().
		Title(title).
		Options(huh.NewOptions(options...)...).
		Value(&value)
	if err := u.runForm(ctx, s); err != nil {
		return "", err
	}
	return value, nil
}

// multiSelectInteractive runs a Huh multi-select with defaults pre-checked.
func (u *UI) multiSelectInteractive(ctx context.Context, title string, options []string, defaults []string) ([]string, error) {
	value := append([]string(nil), defaults...)
	m := huh.NewMultiSelect[string]().
		Title(title).
		Options(huh.NewOptions(options...)...).
		Value(&value)
	if err := u.runForm(ctx, m); err != nil {
		return nil, err
	}
	return value, nil
}

// hiddenInteractive runs a masked Huh input for a secret. The value is never
// rendered: EchoModePassword masks every character.
func (u *UI) hiddenInteractive(ctx context.Context, prompt string) (string, error) {
	var value string
	i := huh.NewInput().
		Title(prompt).
		EchoMode(huh.EchoModePassword).
		Value(&value).
		Validate(func(s string) error {
			if strings.TrimSpace(s) == "" {
				return fmt.Errorf("a value is required")
			}
			return nil
		})
	if err := u.runForm(ctx, i); err != nil {
		return "", err
	}
	return strings.TrimSpace(value), nil
}

var manualNumberPattern = regexp.MustCompile(`^\d+[.)]\s+`)

// renderManualBlock prints a compact manual step. Every non-empty instruction
// and every distinct link remains visible, including PEM and safety notes;
// only separator blanks, duplicate lines, and heavy framing are removed.
func (u *UI) renderManualBlock(step provision.ManualStep) {
	indent := u.stageIndent()
	title := "Manual: " + step.Title
	if u.decorative() {
		title = "Manual · " + step.Title
	}
	u.writeText(title, indent, u.pal.amber, true)

	seenInstructions := map[string]bool{}
	number := 1
	for _, raw := range step.Instructions {
		instruction := strings.TrimSpace(raw)
		if instruction == "" || seenInstructions[instruction] {
			continue
		}
		seenInstructions[instruction] = true
		switch {
		case strings.HasPrefix(instruction, "- "):
			bullet := "- "
			if u.decorative() {
				bullet = "• "
			}
			instruction = bullet + strings.TrimPrefix(instruction, "- ")
		case manualNumberPattern.MatchString(instruction):
			// Keep explicit engine numbering; never manufacture a number for
			// an empty separator line.
		default:
			instruction = fmt.Sprintf("%d. %s", number, instruction)
			number++
		}
		u.writeText(instruction, indent+"  ", u.messageColor(instruction), false)
	}

	seenLinks := map[string]bool{}
	for _, link := range step.Links {
		key := link.Label + "\x00" + link.URL
		if seenLinks[key] {
			continue
		}
		seenLinks[key] = true
		u.writeText(link.Label+": "+link.URL, indent+"  ", u.pal.muted, false)
	}
}

package terminalui

import (
	"context"
	"errors"
	"fmt"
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
		WithTheme(huh.ThemeCharm())
	err := form.RunWithContext(ctx)
	if errors.Is(err, huh.ErrUserAborted) {
		if u.onCancel != nil {
			u.onCancel()
		}
		return fmt.Errorf("prompt aborted: %w", context.Canceled)
	}
	return err
}

// confirmInteractive runs a Huh confirm. The zero value (No) is the
// displayed default, so Enter never accepts a permissive or cost-incurring
// choice implicitly.
func (u *UI) confirmInteractive(ctx context.Context, message string) (bool, error) {
	var value bool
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

// renderManualBlock prints a manual step. Plain mode keeps the historic
// format; color modes render a styled block with the same information.
func (u *UI) renderManualBlock(step provision.ManualStep) {
	if !u.color {
		fmt.Fprintf(u.out, "\n=== MANUAL STEP: %s ===\n", step.Title)
		for i, instruction := range step.Instructions {
			fmt.Fprintf(u.out, "%d. %s\n", i+1, instruction)
		}
		for _, link := range step.Links {
			fmt.Fprintf(u.out, "   %s: %s\n", link.Label, link.URL)
		}
		return
	}
	title := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("3")).Render("MANUAL STEP: " + step.Title)
	fmt.Fprintf(u.out, "\n%s\n", title)
	for i, instruction := range step.Instructions {
		fmt.Fprintf(u.out, "  %d. %s\n", i+1, instruction)
	}
	for _, link := range step.Links {
		fmt.Fprintf(u.out, "     %s: %s\n", lipgloss.NewStyle().Bold(true).Render(link.Label), link.URL)
	}
}

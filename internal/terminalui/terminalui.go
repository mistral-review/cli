// Package terminalui is a plain stdin/stdout implementation of provision.UI,
// used when the web assistant is disabled. The GitHub manifest callback
// still requires the loopback web assistant (provision.Browser).
package terminalui

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/mistral-review/cli/internal/provision"
)

// UI prompts on the terminal.
type UI struct {
	in  *bufio.Reader
	out io.Writer
}

// New returns a terminal UI reading from in and writing to out.
func New(in io.Reader, out io.Writer) *UI {
	return &UI{in: bufio.NewReader(in), out: out}
}

// Confirm implements provision.UI.
func (u *UI) Confirm(ctx context.Context, message string) (bool, error) {
	for {
		fmt.Fprintf(u.out, "%s [y/N] ", message)
		line, err := u.readLine(ctx)
		if err != nil {
			return false, err
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true, nil
		case "n", "no", "":
			return false, nil
		default:
			fmt.Fprintln(u.out, "Please answer y or n.")
		}
	}
}

// Ask implements provision.UI.
func (u *UI) Ask(ctx context.Context, prompt, defaultValue string) (string, error) {
	if defaultValue != "" {
		fmt.Fprintf(u.out, "%s [%s] ", prompt, defaultValue)
	} else {
		fmt.Fprintf(u.out, "%s ", prompt)
	}
	line, err := u.readLine(ctx)
	if err != nil {
		return "", err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return defaultValue, nil
	}
	return line, nil
}

// Show implements provision.UI.
func (u *UI) Show(ctx context.Context, message string) {
	fmt.Fprintln(u.out, message)
}

// Manual implements provision.UI.
func (u *UI) Manual(ctx context.Context, step provision.ManualStep) error {
	fmt.Fprintf(u.out, "\n=== MANUAL STEP: %s ===\n", step.Title)
	for i, instruction := range step.Instructions {
		fmt.Fprintf(u.out, "%d. %s\n", i+1, instruction)
	}
	for _, link := range step.Links {
		fmt.Fprintf(u.out, "   %s: %s\n", link.Label, link.URL)
	}
	fmt.Fprintf(u.out, "Press Enter once done (%s), or type 'abort' to stop. ", step.ConfirmLabel)
	line, err := u.readLine(ctx)
	if err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(line), "abort") {
		return fmt.Errorf("manual step %q aborted by user", step.Title)
	}
	return nil
}

// Fail implements provision.UI.
func (u *UI) Fail(ctx context.Context, err error) {
	fmt.Fprintf(u.out, "ERROR: %v\n", err)
}

func (u *UI) readLine(ctx context.Context) (string, error) {
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		line, err := u.in.ReadString('\n')
		ch <- result{line: line, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil && r.line == "" {
			return "", r.err
		}
		return strings.TrimRight(r.line, "\r\n"), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

package terminalui

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestPlainConfirmRoutineDefaultsToYes(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("\n"), &out)
	ok, err := u.ConfirmRoutine(context.Background(), "Create the webhook?")
	if err != nil || !ok {
		t.Errorf("ConfirmRoutine with empty answer = %v, %v; want true (Enter confirms Yes), nil", ok, err)
	}
	if !strings.Contains(out.String(), "[Y/n]") {
		t.Errorf("routine prompt missing the [Y/n] default marker:\n%s", out.String())
	}
}

func TestPlainConfirmRoutineAcceptsNo(t *testing.T) {
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("n\n"), &out)
	ok, err := u.ConfirmRoutine(context.Background(), "Create the webhook?")
	if err != nil || ok {
		t.Errorf("ConfirmRoutine with 'n' = %v, %v; want false, nil", ok, err)
	}
}

func TestPlainConfirmKeepsSafeDefaultNo(t *testing.T) {
	// Safety gates keep the historic default-No prompt: Enter must not
	// accept a permissive choice implicitly.
	var out bytes.Buffer
	u := newPlainUI(strings.NewReader("\n"), &out)
	ok, err := u.Confirm(context.Background(), "Allow ALL repositories?")
	if err != nil || ok {
		t.Errorf("Confirm with empty answer = %v, %v; want false (safe default), nil", ok, err)
	}
	if !strings.Contains(out.String(), "[y/N]") {
		t.Errorf("gate prompt missing the [y/N] default marker:\n%s", out.String())
	}
}

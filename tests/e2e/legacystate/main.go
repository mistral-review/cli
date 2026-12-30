// Command legacy-state-fixture is a test-only helper for the resume-legacy
// e2e journeys (tests/e2e/specs/resume-legacy.spec.mjs). It materializes the
// synthetic v0.1.0 fixture home — state.json + credentials.json — through the
// production state store, so the fixture carries the exact user-only
// permissions the installer itself persists: on Windows a protected DACL,
// which Node's mode/chmod cannot express (Node only toggles the read-only
// attribute, leaving the DACL inherited — the resume engine then refuses the
// home at the first MarkStep save).
//
// Usage:
//
//	legacy-state-fixture <home>     (fixture payload on stdin)
//
// The stdin payload is a JSON envelope {"state": "...", "credentials": "..."}
// carrying the exact file texts the Node fixture builder produced. The texts
// travel over stdin — never via process arguments or logs — so no fake
// credential value can leak into a process listing or test output, and the
// helper never prints the payload.
//
// The helper refuses any pre-existing home and requires the parent directory
// to exist, so it can never modify real user state or create directories
// outside the single new fixture directory. It creates the home and both
// files through internal/state (Save + SaveCredentials), replaces their
// contents IN PLACE with the exact v0.1.0-shaped texts (a truncate-write on
// the existing secured files preserves their permissions — the files are
// never recreated), then asserts the protected permissions the resume engine
// verifies on every save.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/mistral-review/cli/internal/state"
)

// envelope is the stdin payload: the exact state.json and credentials.json
// texts produced by the Node fixture builder in tests/e2e/helpers/legacy-state.mjs.
type envelope struct {
	State       string `json:"state"`
	Credentials string `json:"credentials"`
}

func main() {
	if err := run(os.Args[1:], os.Stdin); err != nil {
		fmt.Fprintf(os.Stderr, "legacy-state-fixture: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader) error {
	if len(args) != 1 || args[0] == "" {
		return fmt.Errorf("usage: legacy-state-fixture <home> (fixture payload on stdin)")
	}
	home := args[0]

	// The fixture home must be brand new: refuse anything that already exists
	// so the helper can never modify real user state or a pre-existing
	// directory, and require the parent to exist so it never creates
	// directories outside the single new fixture directory.
	if _, err := os.Lstat(home); err == nil {
		return fmt.Errorf("refusing existing path %q: the fixture home must not exist yet", home)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect fixture home %q: %w", home, err)
	}
	parent := filepath.Dir(home)
	if info, err := os.Stat(parent); err != nil || !info.IsDir() {
		return fmt.Errorf("fixture home parent %q must be an existing directory", parent)
	}

	var payload envelope
	if err := json.NewDecoder(stdin).Decode(&payload); err != nil {
		return fmt.Errorf("decode fixture payload from stdin: %w", err)
	}
	if payload.State == "" || payload.Credentials == "" {
		return fmt.Errorf("fixture payload must carry non-empty state and credentials texts")
	}

	// Create the home and both files through the production store: Save and
	// SaveCredentials run prepareDir (create + secure, or verify-only) and
	// writeJSON (secured temp file + atomic rename), which on Windows sets
	// the protected user-only DACL the resume engine later verifies.
	store := state.NewStore(home)
	if err := store.Save(state.NewState(time.Now())); err != nil {
		return fmt.Errorf("create secured fixture home: %w", err)
	}
	if err := store.SaveCredentials(&state.Credentials{}); err != nil {
		return fmt.Errorf("create secured credentials file: %w", err)
	}

	// Replace the contents IN PLACE: a truncate-write on the existing secured
	// files preserves their permissions and ACLs (the files are never
	// recreated), and the texts are the exact v0.1.0-shaped JSON the Node
	// builder produced.
	statePath := filepath.Join(home, state.StateFile)
	credentialsPath := filepath.Join(home, state.CredentialsFile)
	if err := os.WriteFile(statePath, []byte(payload.State), 0o600); err != nil {
		return fmt.Errorf("write legacy state in place: %w", err)
	}
	if err := os.WriteFile(credentialsPath, []byte(payload.Credentials), 0o600); err != nil {
		return fmt.Errorf("write legacy credentials in place: %w", err)
	}

	// Assert the protected permissions survived the in-place rewrite: the
	// resume engine refuses to save into a home that fails these checks.
	if err := state.CheckDirPermissions(home); err != nil {
		return fmt.Errorf("fixture home permissions: %w", err)
	}
	if err := state.CheckFilePermissions(statePath); err != nil {
		return fmt.Errorf("fixture state file permissions: %w", err)
	}
	if err := state.CheckFilePermissions(credentialsPath); err != nil {
		return fmt.Errorf("fixture credentials file permissions: %w", err)
	}
	return nil
}

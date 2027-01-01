// self-update command (issue #17, CLI part): install the latest stable CLI
// release — or an explicitly pinned one — over the running executable.
//
// The command is deliberately local and independent: it reads no state
// directory, uses no Mistral credentials and mutates no remote deployment.
// The only network calls are unauthenticated GETs to the official GitHub
// API (latest stable resolution) and the official release downloads, over
// HTTPS only. There are deliberately no flags or environment variables
// overriding the download sources: the official endpoints are hardcoded in
// internal/selfupdate, and the package's Options fields exist only as
// internal test seams. The heavy lifting lives in internal/selfupdate;
// this file only wires the --version flag, the running executable and
// cli.Version into it.
package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/mistral-review/cli/internal/selfupdate"
)

// Test seams: package-level factories overridable by tests, mirroring the
// other commands. Production uses the real implementations.
var (
	selfUpdateExecutablePath = func() (string, error) {
		p, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("self-update: locate the running executable: %w", err)
		}
		// Resolve symlinks so the real file is replaced, not the link.
		return filepath.EvalSymlinks(p)
	}
	selfUpdateRun = selfupdate.Run
)

// runSelfUpdate installs the latest stable CLI release over the running
// executable, or the release pinned with --version. A development build
// ("dev") is never replaced unless a version is explicitly pinned, and the
// latest-stable path never downgrades.
func runSelfUpdate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("self-update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	version := fs.String("version", "", "install a pinned release X.Y.Z (or an exact prerelease X.Y.Z-suffix) instead of the latest stable")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("self-update: unexpected argument %q", fs.Arg(0))
	}
	exe, err := selfUpdateExecutablePath()
	if err != nil {
		return err
	}
	return selfUpdateRun(ctx, selfupdate.Options{
		CurrentVersion:   Version,
		RequestedVersion: *version,
		ExecutablePath:   exe,
		Stdout:           stdout,
		Stderr:           stderr,
	})
}

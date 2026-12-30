//go:build !windows && !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !zos

package terminalui

import (
	"context"
	"errors"
	"os"
)

// readPasswordTTY is not implemented on this platform. It refuses rather
// than reading a secret with echo enabled; set MISTRAL_API_KEY in the
// environment instead.
func readPasswordTTY(ctx context.Context, f *os.File) (string, error) {
	return "", errors.New("terminalui: hidden input is not supported on this platform; set MISTRAL_API_KEY in the environment instead")
}

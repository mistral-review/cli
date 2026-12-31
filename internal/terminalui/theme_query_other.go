//go:build !darwin && !linux

package terminalui

import "os"

// queryTerminalBackground is unsupported on this platform: detection falls
// back to the COLORFGBG convention and then to a dark default, so the CLI
// never blocks on a terminal probe here.
func queryTerminalBackground(in, out *os.File) (dark bool, ok bool) {
	return false, false
}

// Command mistral-review is the local installer for the Mistral Review
// worker. See docs/provisioning.md for the provisioning procedure and
// docs/release-contract.md for the release contract.
package main

import (
	"os"

	"github.com/mistral-review/cli/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

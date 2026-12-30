# mistral-review CLI

Local installer for the **Mistral Review** worker: a GitHub App + Mistral
Workflows app that reviews pull requests on *your own* GitHub account and
Mistral workspace. The CLI provisions everything from your machine — the
worker runs on Mistral afterwards and your machine can be turned off.

```text
mistral-review setup      guided provisioning (local web assistant on 127.0.0.1)
mistral-review update     fetch a new worker release, redeploy, keep everything else
mistral-review doctor     read-only diagnostics (never displays secrets, never modifies)
mistral-review uninstall  inventory + confirmation + guided manual removal
```

Implements issue #4 of `nathan-mittelette/mistral-review-workflow`
(install, update and diagnose Mistral Review from a local CLI).

## Install

Prebuilt binaries are published on GitHub Releases for macOS, Linux and
Windows (amd64 / arm64). The installers are **user-space** — no sudo, no
administrator rights — and verify the downloaded archive's **SHA256**
against the release's `checksums.txt` **before** installing anything; an
existing installation is never replaced on failure.

### macOS / Linux

```bash
# latest stable release
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh

# pinned version
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | MISTRAL_REVIEW_VERSION=1.2.3 sh
```

Installs into `~/.local/bin` and prints the exact `PATH` line to add when
that directory is not on your `PATH` yet (it does not modify your dotfiles).

### Windows (PowerShell)

```powershell
# latest stable release
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex

# pinned version
$env:MISTRAL_REVIEW_VERSION = "1.2.3"
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
```

Installs into `%LOCALAPPDATA%\Programs\mistral-review` and appends it to the
**user** `PATH` (restart the terminal afterwards; pass `-NoPathUpdate` to opt
out).

Guarantees, the manual alternative and the release process:
[docs/distribution.md](docs/distribution.md). To build from source instead
(Go 1.24+): `go build -o mistral-review ./cmd/mistral-review`.

## Set up Mistral Review

Prerequisites — only what the CLI actually uses:

- the **Mistral CLI** (`mistral`) on `PATH`, authenticated (`mistral login`);
- **`MISTRAL_API_KEY`** in the environment: the documented Mistral API calls
  (webhook, trigger, secret bindings) use it as a Bearer token.

GitHub steps (App creation via the manifest flow, App settings, installation)
run **in your browser**; the GitHub API calls use the App JWT over HTTPS.
`gh`, `git` and `curl` are **not** required and are not checked.

Then:

```bash
export MISTRAL_API_KEY=...        # Mistral Console API key (never stored by the CLI)
mistral-review setup              # opens the local web assistant
```

The setup downloads and verifies a worker release (default `0.1.0`) from
`mistral-review/workflow` releases, creates a private GitHub App through the
manifest flow in your browser, deploys the worker on your confirmed
organization/workspace, and wires secrets, webhook, trigger and installation —
with manual confirmations exactly where browser/Studio interaction is
required. Rerunning `setup` resumes without duplicates.

The complete step-by-step path, with every manual confirmation, is
[docs/provisioning.md](docs/provisioning.md) — its header contains a
**prompt you can paste to an AI agent** to check your system, install the
CLI and guide you through the setup.

To update an existing installation to a new worker release:

```bash
mistral-review update --release-version 0.1.1
```

Note (worker 0.1.0+): `ALLOWED_REPOSITORIES` and `ALLOWED_TRIGGER_AUTHORS`
fail closed — the worker refuses every event while they are empty. The
installer always transmits explicit lists (selected repositories, authorized
authors) and uses `*` only when you explicitly choose global authorization
(repositories: installed repositories only).

## Status and limits

Code, tests and docs cover the simulated scope; **no real GitHub or Mistral
account has been driven end-to-end** — in particular the Mistral deploy and
API calls are untested against a real workspace. See
[docs/limits.md](docs/limits.md) for what is tested, what is not, and the
interfaces to verify before relying on them.

## Documentation

- [docs/provisioning.md](docs/provisioning.md) — the real provisioning path,
  step by step, with the manual confirmations and the AI-agent prompt.
- [docs/release-contract.md](docs/release-contract.md) — worker release
  contract (`vX.Y.Z`, `mistral-review-workflow_X.Y.Z.tar.gz` with
  `mistral.json` at the root, `checksums.txt`) and the CLI binary release
  contract.
- [docs/distribution.md](docs/distribution.md) — CLI binary distribution:
  GoReleaser archives, the gated release workflow, the ghcr.io OCI mirror,
  package visibility, and the `install.sh` / `install.ps1` installers.
- [docs/security.md](docs/security.md) — loopback-only assistant, origin and
  token validation, single-use callback state, credential handling.
- [docs/limits.md](docs/limits.md) — what is tested, what is not, and the
  interfaces to verify.

## Vibe skill

`skill/SKILL.md` is a user-invocable Vibe skill that delegates everything to
this CLI (one provisioning logic, not two). Install it with:

```bash
mkdir -p ~/.vibe/skills/mistral-review
cp skill/SKILL.md ~/.vibe/skills/mistral-review/SKILL.md
```

Then `/mistral-review` (or ask the agent to install/update/diagnose Mistral
Review) drives the binary. The skill never asks for credentials in chat.

## Development

```bash
go build ./...          # build
go vet ./...            # vet
go test ./...           # unit + simulated-service tests (no real accounts)
go test -race -count=1 ./...   # same, with the race detector, no cache
sh tests/install/run.sh       # install.sh tests against local fixtures (Linux/macOS)
pwsh -NoProfile -File tests/install/run.ps1   # install.ps1 tests (Windows; any OS with pwsh)
```

Tests use fake GitHub/Mistral/release HTTP services, scripted UIs and fake
runners. They cover the happy path, interruptions, resumptions, duplicate
guards, refusal paths, redaction, the web assistant security model, and the
concurrency between the web status page and the engine (under `-race`).
`internal/release` also runs the Fetcher against the **real** worker archive
from `../workflow/dist/` served over `httptest` (skipped cleanly when the
neighboring repository is absent).

Binary releases are produced by GoReleaser (`.goreleaser.yaml`) and published
only by the manual workflow in `.github/workflows/release.yaml`: dispatch
from `main` with a double-entry version confirmation, a stable `vX.Y.Z` tag
contained in `main`, a read-only build job that runs GoReleaser once, and an
isolated publish job (no checkout, no repository code) that pushes the same
bytes to the GitHub Release and the ghcr.io OCI mirror. The `release`
GitHub Environment applies whatever protection rules the repository
configures — currently no required reviewers, so it is not an approval gate.
Read-only CI for pull requests lives in `.github/workflows/ci.yaml` (build,
vet, race tests and installer tests on Linux, macOS and Windows runners).
See [docs/distribution.md](docs/distribution.md) and
[docs/release-contract.md](docs/release-contract.md).

## Layout

```text
cmd/mistral-review/        entry point
internal/cli/              command wiring (setup/update/doctor/uninstall)
internal/provision/        resumable provisioning state machine + real deploy helper
internal/webui/            embedded loopback web assistant (security model in docs/security.md)
internal/terminalui/       terminal fallback for prompts
internal/release/          release download, SHA256 verification, safe extraction
internal/github/           manifest flow, app JWT, hook config, installations
internal/mistralapi/       documented Mistral API calls only
internal/state/            local state + credentials store (0600)
internal/config/           answers, validation, worker env mapping
internal/preflight/        read-only tool/auth checks
internal/doctor/           read-only diagnostics
internal/uninstall/        inventory, confirmation, manual deletion guide
skill/                     Vibe skill delegating to this CLI
install.sh                 user installer, macOS/Linux
install.ps1                user installer, Windows
tests/install/             installer test suites + local fixture server
.github/workflows/         read-only PR CI + manual gated release workflow
docs/                      provisioning, release contract, distribution, security, limits
```

## License

**Apache-2.0** — see [LICENSE](LICENSE). By contributing, you agree that your
contributions are distributed under the same license.

- [CONTRIBUTING.md](CONTRIBUTING.md) — contribution workflow, checks to run
  before opening a PR, commit conventions.
- [SECURITY.md](SECURITY.md) — how to report a vulnerability privately
  (GitHub Private Vulnerability Reporting; never in public issues).
- [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) — community rules.

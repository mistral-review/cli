# AGENTS.md

Go CLI (`github.com/mistral-review/cli`, Go 1.24) that provisions, updates,
and diagnoses the Mistral Review worker from the local machine. The worker
itself runs on Mistral Apps afterwards; this repository is the local
installer only.

## Commands

- `go build -o mistral-review ./cmd/mistral-review`: build the binary.
- `go test -race ./...`: run the full test suite. This is the command the
  release workflow runs before any release; run it before calling a change
  done.
- `go vet ./...`: static checks.
- `sh tests/install/run.sh`: install.sh tests against local fixtures
  (Linux/macOS, no network).
- `pwsh -NoProfile -File tests/install/run.ps1`: install.ps1 tests against
  local fixtures (any OS with pwsh; the user-PATH test runs on Windows only).

## Repository layout

- `cmd/mistral-review/main.go`: entry point.
- `internal/cli/`: command dispatch (`setup`, `update`, `doctor`, `uninstall`).
- `internal/provision/`: guided provisioning and the local web assistant.
- `internal/config/`, `internal/state/`: configuration and local state.
- `internal/github/`: GitHub API calls (App JWT over HTTPS).
- `internal/release/`: fetch and verify worker release archives.
- `internal/doctor/`: read-only diagnostics.
- `internal/uninstall/`: inventory and guided removal.
- `internal/terminalui/`: terminal UI helpers.
- Tests live next to the code as `*_test.go` files.
- `docs/`: `security.md` (security model of the local web assistant),
  `release-contract.md` (release assets), `distribution.md` (binary
  distribution and release process), `provisioning.md`, `limits.md`.
- `skill/SKILL.md`: user-facing skill distributed with the binary.
- `install.sh` / `install.ps1`: user-space installers (macOS/Linux,
  Windows); `tests/install/`: their fixture-based test suites. Keep
  `install.ps1` ASCII-only (Windows PowerShell 5.1 reads scripts without a
  BOM as ANSI).
- `.goreleaser.yaml` and `.github/workflows/release.yaml`: manual release
  plumbing only. A maintainer must explicitly confirm publication from
  `main` for an existing stable `vX.Y.Z` tag contained in `main`; pushing a
  tag never publishes automatically.

## Rules

- Never print, log, or persist secrets. `MISTRAL_API_KEY` is read from the
  environment at call time; credentials live only in
  `~/.mistral-review/credentials.json` (0600, directory 0700). Read
  `docs/security.md` before touching anything that handles credentials.
- `doctor` is read-only: it never displays secrets and never modifies state.
- The local web assistant binds `127.0.0.1` only, validates the `Host`
  header, and requires the per-session token on every state-changing
  endpoint. Keep those properties; `docs/security.md` describes the model.
- Tests use simulated scopes and fake credentials; no real account is
  required, and none may appear in tests, fixtures, or logs.
- Governance files (`LICENSE`, `SECURITY.md`, `CONTRIBUTING.md`,
  `CODE_OF_CONDUCT.md`, `.github/`) are maintainer-managed; propose changes
  through a pull request, and see [CONTRIBUTING.md](CONTRIBUTING.md) for
  the checks to run.

# Contributing

Thanks for your interest in contributing to the Mistral Review CLI.

## Workflow

1. Fork the repository and create a branch from `main`.
2. Make your change. Keep it focused: one concern per pull request.
3. Run the checks below and make sure they pass.
4. Open a pull request from your fork against `main`.

By contributing, you agree that your contributions are distributed under
the project's [Apache-2.0 license](LICENSE).

## Development setup

Prerequisites:

- Go 1.27.5 or newer (see [go.mod](go.mod)).
- golangci-lint and govulncheck, in the versions pinned in
  [.github/workflows/ci.yaml](.github/workflows/ci.yaml).
- Node.js 22.17 or newer and pnpm for the browser suites. Their one-time setup
  is in [docs/e2e.md](docs/e2e.md) and
  [tests/webui/README.md](tests/webui/README.md).

```bash
go build -o mistral-review ./cmd/mistral-review   # build the binary
```

## Checks to run before opening a PR

```bash
go test -race ./...   # full test suite — the same command the release workflow runs
go vet ./...          # static checks
govulncheck ./...     # known vulnerabilities in dependencies

# Lint with the same golangci-lint configuration CI enforces (v2, pinned in
# .github/workflows/ci.yaml). The repository has build-tagged files, so lint
# once per target OS:
for goos in linux darwin windows; do
  GOOS=$goos CGO_ENABLED=0 golangci-lint run ./...
done

pnpm --dir tests/e2e test                     # compiled-CLI journeys
(cd tests/webui && node browser-check.mjs)    # local web assistant in browsers
sh tests/install/run.sh                       # install.sh (Linux/macOS)
pwsh -NoProfile -File tests/install/run.ps1   # install.ps1 (needs pwsh)
sh tests/release/test_oci_tag_guard.sh        # release workflow tag guard
```

CI runs these checks on every pull request, on Linux, macOS and Windows where
it applies. If you cannot run one of them locally, say so in the pull request
and rely on CI.

Tests live next to the code as `*_test.go` files and use simulated scopes:
no real Mistral or GitHub account is required, and none may appear in
tests or fixtures.

## Commit messages

Follow Conventional Commits: `<type>(<scope>): <description>` with a type
such as `feat`, `fix`, `refactor`, `docs`, `test`, or `chore`.

## Secrets and credentials

- Never commit secrets. The CLI reads `MISTRAL_API_KEY` from the
  environment at call time and never persists it. GitHub App credentials
  are stored in the OS credential vault by default (macOS Keychain,
  Windows Credential Manager, Linux Secret Service), scoped to a random
  per-installation ID. The explicit `--credentials-backend file` fallback
  stores them in `vault-credentials.json` (0600, directory 0700) inside
  the state directory. Legacy installs may still have
  `~/.mistral-review/credentials.json`. Never copy any of these or their
  contents into the repo, tests, logs, issues, or PRs.
- Read [docs/security.md](docs/security.md) before changing anything that
  handles credentials, the local web assistant, or the GitHub callback flow.
- Release plumbing (`.goreleaser.yaml`, `.github/workflows/release.yaml`)
  is manual only: a maintainer must explicitly confirm publication from
  `main` for an existing stable `vX.Y.Z` or prerelease `vX.Y.Z-suffix` tag
  contained in `main`. Pushing a tag does not publish automatically; never
  publish from a contribution branch.

## Code of conduct

This project follows the [Code of Conduct](CODE_OF_CONDUCT.md).

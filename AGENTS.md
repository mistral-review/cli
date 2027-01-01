# AGENTS.md

Go CLI (`github.com/mistral-review/cli`, Go 1.27.5) that provisions, updates,
and diagnoses the Mistral Review worker from the local machine. The worker
itself runs on Mistral Apps afterwards; this repository is the local
installer only. Deployment currently wraps the external Mistral CLI; direct
REST deployment is an evaluation, not an implemented alternative.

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
- `internal/cli/`: command dispatch (`setup`, `update`, `doctor`, `uninstall`),
  setup briefing and the hidden local provisioning-key prompt.
- `internal/provision/`: guided provisioning, stable target/deployment
  identity, resumable state transitions and workspace-secret safety.
- `internal/config/`, `internal/state/`: configuration and local state.
- `internal/vault/`: injectable credential-store interface (Get/Set/Delete/Has)
  with mock and file backends; installation-scoped secret storage.
- `internal/github/`: GitHub API calls (App JWT over HTTPS).
- `internal/mistralapi/`: documented Mistral API calls, deployment listing and
  namespaced workspace-secret writes.
- `internal/directdeploy/`: hypothetical direct-REST deployment contract
  client (issue #23 evaluation) with strict parsers, tested only against
  loopback fakes — deliberately unwired; the external Mistral CLI remains the
  deployment mechanism.
- `internal/release/`: fetch and verify worker release archives.
- `internal/prompts/`: customized worker review prompt lifecycle (issue #26):
  the shared validation contract (mirroring the worker's prompts.py), the
  prompt store (drafts, last-confirmed active copies, Config["promptOverrides"]
  metadata), verified-archive reads, overlay staging, apply/reset
  orchestration with consent and reconciliation, and the update carry-forward
  carrier.
- `internal/doctor/`: read-only diagnostics, including identity and secret
  metadata warnings.
- `internal/uninstall/`: inventory, ownership-aware manual remote checklist,
  and guided local removal.
- `internal/terminalui/`: terminal UI helpers and plain/accessible modes.
- `internal/webui/`: embedded loopback web assistant and its security model.
- Tests live next to the code as `*_test.go` files.
- `docs/`: user and maintainer documentation:
  - `provisioning.md`: complete setup/update/doctor/uninstall procedure;
  - `terminal.md`: web/terminal modes, SSH and key cleanup;
  - `workspace-secrets.md`: namespaced secrets, legacy fallback and resume
    reconciliation;
  - `deployment-identity.md`: stable identities and the direct REST evaluation;
  - `security.md`: local web assistant and credential security;
  - `release-contract.md`: artifact and version compatibility contracts;
  - `custom-prompts.md`: customized worker review prompt lifecycle (issue #26);
  - `distribution.md`: binary distribution and release process;
  - `limits.md`: simulated versus live verification and known limits;
  - `e2e.md`: browser/process journey harness.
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
  environment at call time; a prompted key is held only in the process
  environment and cleared on exit. Credentials live in the installation-scoped
  vault backend (`internal/vault`): secret values (PEM, client secret, webhook
  secret) in the configured backend, non-secret metadata in `state.json`.
  The default `file` backend stores secrets in `vault-credentials.json`
  (0600, directory 0700, or the equivalent user-only ACL on Windows). Never
  silently fall back to plaintext on backend failure. Read
  `docs/security.md` before touching anything that handles credentials.
- `doctor` is read-only: it never displays secrets and never modifies state
  or remote resources. Its remote calls are `GET` requests.
- The local web assistant binds `127.0.0.1` only, validates the `Host`
  header, requires the per-session token on every state-changing endpoint,
  validates Origin when present, and binds each response to a unique prompt
  ID. Keep those properties; `docs/security.md` describes the model.
- Automatic workspace-secret writes require a confirmed stable
  `state.WorkspaceID`, a per-install namespace, explicit authorization and
  persisted operation/intent metadata. Never silently adopt legacy
  fixed-prefix resources or treat an intent/confirmation as ownership.
- The external Mistral CLI remains the deploy mechanism until the direct REST
  flow has authorized disposable-workspace validation, packing parity,
  rollout/identity checks and a migration path. Do not document it as live or
  adopted prematurely.
- Tests use simulated scopes and fake credentials; no real account is
  required, and none may appear in tests, fixtures, or logs. Documentation
  must distinguish simulated verification from live validation and must not
  contain internal coordination notes.
- Governance files (`LICENSE`, `SECURITY.md`, `CONTRIBUTING.md`,
  `CODE_OF_CONDUCT.md`, `.github/`) are maintainer-managed; propose changes
  through a pull request, and see [CONTRIBUTING.md](CONTRIBUTING.md) for
  the checks to run.

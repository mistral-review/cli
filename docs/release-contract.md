# Release contract

This document is the contract between the `mistral-review` CLI and the
artifacts it downloads. It allows the worker repository, CLI repository and
landing page to evolve independently without silently breaking installations.

## Worker releases (`mistral-review/workflow`)

| Element | Contract |
| --- | --- |
| Repository | `github.com/mistral-review/workflow` |
| Git tag | `vX.Y.Z` (semver, for example `v0.1.0`) |
| Archive asset | `mistral-review-workflow_X.Y.Z.tar.gz` |
| Checksum asset | `checksums.txt` (SHA256, `sha256sum` format: `<hex>  <filename>`) |
| First version | `0.1.0` |

Download URLs:

```text
https://github.com/mistral-review/workflow/releases/download/vX.Y.Z/mistral-review-workflow_X.Y.Z.tar.gz
https://github.com/mistral-review/workflow/releases/download/vX.Y.Z/checksums.txt
```

### Archive content rules

1. `mistral.json` sits **directly at the archive root**. The CLI refuses
   archives without it and requires `kind: "app"`.
2. The archive contains the worker application sources needed to build and run
   the `worker` module declared in `mistral.json`.
3. The archive must **not** contain:
   - **any `deployment` key** in `mistral.json` - populated, empty or `null`;
     key presence itself is refused, with no opt-in;
   - credential material: `.env` files (`.env.example` with names only is
     allowed), `*.pem`, `*.key`, `*.p12`, `*.pfx`, `id_rsa*`, `credentials*`,
     `.setup/` directories; the CLI refuses such archives;
   - symlinks or other non-regular entries; the CLI refuses them;
   - paths escaping the extraction root; the CLI refuses them.
4. Every user deploys the same archive on their own Mistral target; target
   identifiers are created locally during `setup` and never committed.

### Verification performed by the CLI

```text
download checksums.txt  ->  parse entry for the asset
     ->  download archive  ->  SHA256(archive) == checksums.txt entry
     ->  extract with path-traversal protection
     ->  mistral.json present at root, kind == "app", no "deployment" key
     ->  credential-file scan
     ->  only then is the directory used for deployment
```

The recorded SHA256 is stored in local state and re-verified by
`mistral-review doctor` to detect local corruption. After a successful deploy,
the valid `deployment` block written by the deploy tool into the work
directory's `mistral.json` is persisted in local state (outside the work
directory) and reinjected exclusively into the clean extraction of the next
`update`, so a redeploy targets the same deployment. If that block is absent
or incoherent, update refuses rather than guessing.

## CLI binary releases (`mistral-review/cli`)

Distribution (see `.goreleaser.yaml`, `.github/workflows/release.yaml` and
[distribution.md](distribution.md)):

| Element | Contract |
| --- | --- |
| Repository | `github.com/mistral-review/cli` |
| Git tag | `vX.Y.Z` (stable semver only; must be contained in `main`) |
| Assets | `mistral-review_X.Y.Z_<os>_<arch>.tar.gz` (darwin/linux) and `mistral-review_X.Y.Z_windows_<arch>.zip` (windows), binary at archive root, plus `checksums.txt`. Archives also carry `README.md`, `docs/`, `skill/SKILL.md`, the Apache-2.0 `LICENSE` and `NOTICE*` when present. |
| Platforms | darwin/amd64, darwin/arm64, linux/amd64, linux/arm64, windows/amd64, windows/arm64 |
| OCI mirror | `ghcr.io/mistral-review/mistral-review:X.Y.Z` - the same archive files and `checksums.txt` pushed with ORAS, artifact type `application/vnd.mistral-review.dist.v1`, annotated with the source repository. |
| Publication gate | Manual `workflow_dispatch` from `main` with version double entry, validation, a read-only build/test job, a six-leg native-artifact verify matrix (with an explicit matrix-target/Node-runtime match) and Ubuntu webui checks, then an isolated publish job. The `release` GitHub Environment applies whatever protection rules are configured; it is not assumed to be an approval gate. |

Download URLs (GitHub Releases):

```text
https://github.com/mistral-review/cli/releases/download/vX.Y.Z/mistral-review_X.Y.Z_<os>_<arch>.tar.gz
https://github.com/mistral-review/cli/releases/download/vX.Y.Z/mistral-review_X.Y.Z_windows_<arch>.zip
https://github.com/mistral-review/cli/releases/download/vX.Y.Z/checksums.txt
```

Install (user install, no sudo/admin, SHA256 verified before extraction, no
replacement of an existing install on failure):

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh
# Windows PowerShell
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
```

See [distribution.md](distribution.md) for pinned versions, the ghcr.io mirror
and public-visibility activation.

## Worker environment variables and bindings

The CLI uses the worker's existing variable names, including:

`TRIGGER_EVENTS`, `TRIGGER_ACTIONS`, `ALLOWED_REPOSITORIES`,
`ALLOWED_TRIGGER_AUTHORS`, `TRIGGER_KEYWORD`, `MISTRAL_MODEL`,
`MISTRAL_REASONING_EFFORT`, `REVIEW_MODE`, `POST_INLINE_COMMENTS`,
`POST_SUMMARY`, `REVIEW_PROMPT_PATH`, `SECURITY_PROMPT_PATH`,
`MAX_CHANGED_FILES`, `MAX_CONTEXT_FILES`, `MAX_FILE_CHARS`, `MAX_DIFF_CHARS`,
`MAX_FINDINGS`, `GITHUB_APP_ID`, `GITHUB_APP_PRIVATE_KEY`,
`GITHUB_APP_PRIVATE_KEY_PATH`, `GITHUB_APP_BOT_LOGIN`, `GITHUB_API_BASE`.

Every required override is delivered as a workspace-secret binding on the
deployment. New automatic installations use per-install names of the form
`mistral-review-<32-lowercase-hex>-<lowercase-env-var-with-dashes>` and
references `secret:workspace:<that-name>`. Legacy manual installations may
still use the fixed `mistral-review-<env-var-with-dashes>` names; those names
are recognized for reconciliation, not silently reused for new automatic
writes. See [workspace-secrets.md](workspace-secrets.md).

The webhook signing secret is never bound to the worker. The temporary
provisioning API key and GitHub App client secret are also excluded from
worker values.

**Fail-closed allowlists (worker 0.1.0+).** `ALLOWED_REPOSITORIES` and
`ALLOWED_TRIGGER_AUTHORS` refuse every event while empty or missing. The CLI
therefore always transmits both, as explicit comma-separated lists by default,
and as `*` only when the user explicitly chose global authorization
(repositories: installed repositories only). Typing `*` inside a list is
rejected. `TRIGGER_EVENTS`/`TRIGGER_ACTIONS` default to
`issue_comment`/`created` (mention-only); `pull_request` triggers are opt-in
on both sides.

## Version compatibility

### CLI and worker versions are independent

- The CLI validates versions against `X.Y.Z` and refuses other forms. `update`
  requires an explicit `--release-version`; there is no `latest` magic in
  worker URLs.
- The default worker version `0.1.0` is not the CLI's own version. Installing
  or upgrading a CLI binary does not install or upgrade a worker release.
  Verify the CLI assets and the requested worker assets independently before a
  new installation.
- No live compatibility guarantee is made for future worker lines such as
  0.2.0. The supported range must be revalidated when the worker contract
  changes; the old statement that one CLI major line automatically covers all
  0.1.x workers is not a substitute for that validation.

### Reading and migrating v0.1.0 installations

The state format remains `formatVersion: 1` after CLI v0.1.0, so a newer CLI
can read an old state file. Reading the file does not mean every old
resource can be migrated automatically:

- Old state may have display names but no stable `WorkspaceID`, `DeploymentID`
  or `DeploymentWorkspaceID`. On resume with the same `--home`, a newer
  `setup` recovers the stable target in the secrets step from the API key's
  deployment list and the CLI context, shows it for explicit confirmation and
  persists it only after consent; completed steps are preserved and nothing is
  recreated. An ambiguous or contradictory match stops for explicit
  reconciliation; no workspace is silently substituted. The published v0.1.0
  binary itself has no recovery and keeps the manual Studio secrets flow.
- Old installations may use manual fixed-prefix `mistral-review-*` secrets and
  bindings. Namespaced automatic provisioning refuses silent adoption or
  overwrite of those resources. Reconcile the exact names, bindings and state
  in Studio explicitly before using the automatic path.
- `update` requires a recorded deployment name and a valid recorded
  `deployment` block. If v0.1.0 state lacks either, update refuses and asks
  for setup/resume or manual reconciliation rather than guessing a billable
  target.
- Worker 0.1.0+ allowlists fail closed. An older configuration with empty
  `ALLOWED_REPOSITORIES` or `ALLOWED_TRIGGER_AUTHORS` bindings refuses every
  event until explicit lists or an explicit global choice are rebound.
- Upgrade the CLI binary separately from the worker. Use the same `--home` or
  `MISTRAL_REVIEW_HOME` when resuming; a different home starts a separate
  installation and cannot resume the old state.

The v0.1.0 web assistant also predates the current prompt-ID and Origin/referrer
fixes. After upgrading, start a fresh `mistral-review setup` process and use its
new pages, session token, prompt IDs and GitHub callback state. Do not reuse an
old browser tab or callback URL; local state and protected credentials are
reused by the new process, not the old browser session.

For the detailed migration and verification boundaries, see
[provisioning.md](provisioning.md), [deployment-identity.md](deployment-identity.md),
[workspace-secrets.md](workspace-secrets.md) and [limits.md](limits.md).

# Release contract

This document is the contract between the `mistral-review` CLI and the
artifacts it downloads. It allows the worker repository, CLI repository and
landing page to evolve independently without silently breaking installations.

## Worker releases (`mistral-review/workflow`)

| Element | Contract |
| --- | --- |
| Repository | `github.com/mistral-review/workflow` |
| Git tag | `vX.Y.Z` (semver, for example `v0.1.0`); an exact prerelease pin uses `vX.Y.Z-suffix` (for example `v0.3.0-rc.1`) with the suffix embedded verbatim in the asset names — discovery stays stable-only |
| Archive asset | `mistral-review-workflow_X.Y.Z.tar.gz` (`mistral-review-workflow_X.Y.Z-suffix.tar.gz` for an exact prerelease pin) |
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
| Git tag | `vX.Y.Z` (stable) or `vX.Y.Z-suffix` (an exact strict semver prerelease such as `v0.3.0-rc.1`; must be contained in `main`). Prereleases are published only through an explicit manual dispatch and are never automatic update candidates. |
| Assets | `mistral-review_X.Y.Z_<os>_<arch>.tar.gz` (darwin/linux) and `mistral-review_X.Y.Z_windows_<arch>.zip` (windows) — for a prerelease the suffix is embedded verbatim (`mistral-review_0.3.0-rc.1_darwin_arm64.tar.gz`) — binary at archive root, plus `checksums.txt`. Archives also carry `README.md`, `docs/`, `skill/SKILL.md`, the Apache-2.0 `LICENSE` and `NOTICE*` when present. |
| Platforms | darwin/amd64, darwin/arm64, linux/amd64, linux/arm64, windows/amd64, windows/arm64 |
| OCI mirror | `ghcr.io/mistral-review/mistral-review:X.Y.Z` (or `:X.Y.Z-suffix` for a prerelease — the exact version string) - the same archive files and `checksums.txt` pushed with ORAS, artifact type `application/vnd.mistral-review.dist.v1`, annotated with the source repository. |
| Publication gate | Manual `workflow_dispatch` from `main` with version double entry, validation, a read-only build/test job, a six-leg native-artifact verify matrix (with an explicit matrix-target/Node-runtime match) and Ubuntu webui checks, then an isolated publish job that marks the GitHub release as a prerelease exactly when the version carries a suffix. The `release` GitHub Environment applies whatever protection rules are configured; it is not assumed to be an approval gate. |

Download URLs (GitHub Releases):

```text
https://github.com/mistral-review/cli/releases/download/vX.Y.Z/mistral-review_X.Y.Z_<os>_<arch>.tar.gz
https://github.com/mistral-review/cli/releases/download/vX.Y.Z/mistral-review_X.Y.Z_windows_<arch>.zip
https://github.com/mistral-review/cli/releases/download/vX.Y.Z/checksums.txt
```

For an exact prerelease the same URLs carry the suffix verbatim, for example
`.../download/v0.3.0-rc.1/mistral-review_0.3.0-rc.1_darwin_arm64.tar.gz`.

Install (user install, no sudo/admin, SHA256 verified before extraction, no
replacement of an existing install on failure):

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh
# Windows PowerShell
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
# exact pins (stable X.Y.Z or strict semver prerelease X.Y.Z-suffix):
MISTRAL_REVIEW_VERSION=0.3.0-rc.1 sh install.sh        # macOS / Linux
$env:MISTRAL_REVIEW_VERSION = "0.3.0-rc.1"; irm .../install.ps1 | iex   # Windows
```

Every explicit pin is verified against the official release metadata before
anything is downloaded: the exact tag must exist and match, drafts are
always refused, and the release's `prerelease` flag must be consistent with
the requested suffix — a stable pin can never consume a prerelease release,
and a prerelease pin requires metadata marked prerelease. Automatic `stable`
resolution refuses draft and prerelease responses.

See [distribution.md](distribution.md) for pinned versions, the ghcr.io mirror
and public-visibility activation.

### CLI self-update (CLI v0.2.0+)

> **Availability:** published v0.1.0 has no `self-update`; bootstrap or
> upgrade it with `install.sh` / `install.ps1` above. The command is
> introduced in CLI v0.2.0.

```bash
mistral-review self-update                  # latest stable CLI
mistral-review self-update --version X.Y.Z  # exact official stable tag vX.Y.Z (bare version, no leading v)
mistral-review self-update --version X.Y.Z-suffix  # exact official prerelease tag (pin only, e.g. 0.3.0-rc.1)
```

Latest resolution uses the official GitHub `releases/latest` metadata and
refuses drafts, prereleases and malformed tags; a pin downloads that exact
official tag after verifying its release metadata (exact tag match, drafts
refused, prerelease flag consistent with the requested suffix). Prereleases
are exact pins only — never automatic candidates. Sources are hardcoded to
`mistral-review/cli` over HTTPS, with redirects restricted to GitHub/CDN
hosts: there is no alternate-source flag and no credential is attached. The
replacement contract:

```text
select exact darwin/linux/windows amd64/arm64 asset
  -> verify SHA256 against checksums.txt before extraction
  -> reject traversal, links and non-regular entries; require root binary
  -> stage next to the running executable
  -> staged `<binary> version` first line == "mistral-review <version>" exactly
     (the version string, prerelease suffix included)
  -> only then replace the intended executable
```

Any checksum, archive or staged-version failure aborts before replacement;
Unix uses an atomic rename. Windows renames the locked running image aside,
attempts rollback on failure and reports a preserved previous-binary path if
rollback itself fails; after success a `.mistral-review.old.*` file can remain
until process exit — remove it manually and never elevate. Only the running
executable changes: no state directory, credential, GitHub App, remote
deployment or worker release is read or mutated.

Latest resolution never downgrades and refuses to pick a target for a
development build (use a pin or the installer); an explicit older `--version`
pin prints a downgrade warning and proceeds as explicit intent. Comparisons
use semver precedence: a prerelease ranks below its own stable release, so a
running `0.3.0-rc.1` is offered the stable `0.3.0` once published, and
pinning `0.3.0-rc.1` over a running `0.3.0` is an explicit downgrade. This
CLI pin is separate from the worker `--release-version` / `--allow-downgrade`
policy below.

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

- CLI and worker versions use strict `X.Y.Z` forms, plus strict semver
  prerelease forms `X.Y.Z-suffix` (for example `0.3.0-rc.1`) on exact-pin
  paths only, but are released and installed independently. The same strict
  grammar applies on every path that accepts a version — install.sh,
  install.ps1, setup/update `--release-version`, self-update `--version` and
  the release fetcher: leading zeros in core or numeric prerelease
  identifiers and `+` build metadata are refused everywhere. Setup defaults
  to the recorded worker version — or `0.1.0` on a fresh install — so a
  plain rerun resumes the pinned installation; installing or upgrading a CLI
  binary does not install or upgrade a worker. Verify CLI and worker assets
  independently before a new installation.
- **Published v0.1.0:** `update` requires an explicit `--release-version X.Y.Z`
  and the CLI binary is upgraded by rerunning the installer; it has no
  `self-update`, discovery, `--allow-downgrade` or `version --worker`.
- **CLI v0.2.0:** `update` without a
  pin discovers the newest compatible stable worker; the explicit pin remains
  available. Discovery applies to `update`, not to the setup default.
- No live compatibility guarantee is made for future worker lines such as
  0.2.0; blanket compatibility across `0.1.x` or a CLI major line is not
  assumed. Revalidate the supported range when the worker contract changes.

### Worker discovery and explicit pins (CLI v0.2.0+)

Without a pin, `mistral-review update` queries the official
`mistral-review/workflow` releases: drafts, prereleases, malformed tags and
releases missing `mistral-review-workflow_X.Y.Z.tar.gz` or `checksums.txt`
are not candidates. The newest compatible stable release is shown as a plan;
nothing deploys without the existing target and billing confirmation.
Network/metadata failures are inconclusive errors, not proof that no release
exists.

Worker commands keep the `--github-api-url` (or `MISTRAL_REVIEW_GITHUB_API_URL`)
and `--release-base-url` overrides used by fake services and advanced
configurations; an alternate endpoint must be trusted by the user and never
bypasses compatibility or checksum checks. CLI self-update is stricter: no
alternate endpoint flags, official CLI repository only.

An explicit `mistral-review update --release-version X.Y.Z` preserves targeted
updates under the same compatibility policy and archive verification; a pin
never bypasses a minimum CLI requirement, malformed metadata, missing assets
or checksum verification.

An explicit pin may also name a strict semver prerelease `X.Y.Z-suffix` (for
example `0.3.0-rc.1`), subject to all of the following — prereleases are
exact pins only, never discovery candidates:

- the release metadata for the exact tag `vX.Y.Z-suffix` must exist, match
  the pin exactly, not be a draft, and be **marked prerelease**; a stable pin
  can never consume a prerelease-flagged release, and a prerelease pin is
  refused when the metadata is not marked prerelease;
- the contract assets must match the prerelease version verbatim
  (`mistral-review-workflow_X.Y.Z-suffix.tar.gz` plus `checksums.txt`);
- the release notes must carry **exactly one `minimum-cli-version` marker
  equal to the pinned prerelease version** (the lockstep rule below), and
  the running CLI must satisfy it under semver precedence — the CLI
  prerelease is released first or alongside the worker prerelease;
- `setup --release-version` accepts the same exact prerelease pins and
  performs the **same full metadata, channel, asset, marker and policy
  validation** through the shared pin validator inside the release step that
  downloads — after the key, target and config steps, only when that step
  actually runs (completed stages skip it), and before the download, GitHub
  App creation and deploy. Without the flag, setup resolves the recorded
  version (or `0.1.0` on a fresh install), so a plain rerun resumes the
  pinned installation; an explicit pin older than the recorded version is
  refused, and an interrupted setup prints a resume command that carries
  the explicit pin verbatim in both the terminal and web assistant paths.

### Baseline, reviewed versions and metadata marker

The CLI v0.2.0+ compatibility policy fails closed:

1. **Baseline:** worker `0.1.0` is the reviewed known-good baseline.
2. **Reviewed versions:** a later worker is supported when the running CLI
   build explicitly reviews it; do not infer that every `0.1.x` release is
   reviewed.
3. **Metadata marker:** any other version needs exactly one valid
   release-notes line `minimum-cli-version: X.Y.Z` (or a strict semver
   prerelease `X.Y.Z-suffix`) that the running CLI satisfies (a known
   semantic version greater than or equal to the minimum, compared under
   semver precedence). For an unreviewed version a missing marker means
   compatibility is unknown and the release is refused; malformed or
   duplicate markers are also refused. A `dev`/unknown CLI version cannot
   verify a declared minimum and cannot bypass it. A declared marker is
   enforced even for baseline or reviewed versions.

**Prerelease versions under this policy — the lockstep rule.** A prerelease
worker pin is authorized **only** by a single `minimum-cli-version` marker
**equal to the pinned version**: the marker is never read from the
compatibility policy's reviewed list (which stays stable-only) and never
used for stable selection. The running CLI must then satisfy that marker
under semver precedence, so worker `0.3.0-rc.2` requires a CLI at or above
`0.3.0-rc.2` — a CLI still on `0.3.0-rc.1` cannot use it, and the CLI
prerelease must be released first or alongside the worker prerelease. A
missing marker, a marker naming a different version, or an unmet CLI
requirement is refused fail-closed; no compatibility is guessed. The running
CLI may itself be a prerelease: it counts as a known version, and the
comparison uses semver precedence, so `0.3.0-rc.1` satisfies a minimum of
`0.2.0` but **not** a minimum of `0.3.0` (a prerelease precedes its own
stable release).

These rules apply to discovery and explicit pins alike. Discovery skips
incompatible candidates and explains why; if the newest published worker
requires a newer CLI, the outcome is an actionable CLI-upgrade-required
result, not a silent deploy or a misleading "latest compatible" claim. A
marker is a compatibility declaration, not evidence of a live deployment.

### Downgrades, interrupted updates and reported versions

- **Worker downgrades:** discovery never selects an older worker (an
  older-or-equal candidate is an already-up-to-date outcome). An explicit pin
  older than the recorded worker is refused unless `--allow-downgrade` is
  also present; that flag applies only to an explicit pin, shows the
  downgrade in the plan and never bypasses compatibility or integrity checks.
  Comparisons use semver precedence, so pinning `0.3.0-rc.1` over an
  installed `0.3.0` is a downgrade (a prerelease ranks below its own stable
  release) while pinning `0.3.0` over an installed `0.3.0-rc.1` is an
  upgrade.
- **CLI self-update:** a separate rule — latest resolution never downgrades,
  while an explicit older `--version` pin warns and proceeds.
- **Interrupted updates:** an interrupted worker update records its target
  separately from the last deployed version. Resume reuses that pending
  target and prints a pinned resume command; a different pin is refused and
  discovery cannot replace it. An ambiguous remote step without a recorded
  pending target stops for explicit Studio/state reconciliation. The recorded
  active version changes only after a successful deploy.
- **Reported versions:** `version` reports the local CLI binary;
  `version --worker` adds the locally recorded worker version and any pending
  target. Doctor identifies the local CLI, the recorded worker and the actual
  remote version as **unverified**: the documented Mistral deployment API does
  not expose the deployed worker version, so verify it in Mistral Studio >
  Deployments.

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
- Upgrade the CLI binary separately from the worker: on published v0.1.0 or
  older rerun the official installer (CLI v0.2.0+ flags do not exist there); a
  later release's `self-update` replaces only the CLI binary and migrates
  nothing. Use the same `--home` or `MISTRAL_REVIEW_HOME` when resuming; a
  different home starts a separate installation and cannot resume the old
  state.

The v0.1.0 web assistant also predates the current prompt-ID and Origin/referrer
fixes. After upgrading, start a fresh `mistral-review setup` process and use its
new pages, session token, prompt IDs and GitHub callback state. Do not reuse an
old browser tab or callback URL; local state and protected credentials are
reused by the new process, not the old browser session.

For the detailed migration and verification boundaries, see
[provisioning.md](provisioning.md), [deployment-identity.md](deployment-identity.md),
[workspace-secrets.md](workspace-secrets.md) and [limits.md](limits.md).

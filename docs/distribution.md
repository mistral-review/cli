# Distribution

Binary distribution for the `mistral-review` CLI: GoReleaser archives on
GitHub Releases, an OCI mirror on GitHub Packages (ghcr.io), and user-space
install scripts.

## Artifacts

Produced by [`.goreleaser.yaml`](../.goreleaser.yaml) from a tag `vX.Y.Z`
(stable) or `vX.Y.Z-suffix` (an exact strict semver prerelease such as
`v0.3.0-rc.1`) contained in `main` — the version, suffix included, is
embedded verbatim in every asset name and in the binary's reported version
(contract details in [release-contract.md](release-contract.md)):

| Platform | Asset | Format |
| --- | --- | --- |
| macOS amd64 | `mistral-review_X.Y.Z_darwin_amd64.tar.gz` | tar.gz |
| macOS arm64 | `mistral-review_X.Y.Z_darwin_arm64.tar.gz` | tar.gz |
| Linux amd64 | `mistral-review_X.Y.Z_linux_amd64.tar.gz` | tar.gz |
| Linux arm64 | `mistral-review_X.Y.Z_linux_arm64.tar.gz` | tar.gz |
| Windows amd64 | `mistral-review_X.Y.Z_windows_amd64.zip` | zip |
| Windows arm64 | `mistral-review_X.Y.Z_windows_arm64.zip` | zip |
| all | `checksums.txt` | SHA256, `sha256sum` format |

Each archive contains the binary at its root (`mistral-review` /
`mistral-review.exe`) plus `README.md`, `docs/`, `skill/SKILL.md`, the
Apache-2.0 `LICENSE` (an exact-name entry: the release fails if it is
missing) and `NOTICE*` when such a file exists (glob entry, ignored
otherwise — Apache-2.0 §4(d) attribution notices).
`checksums.txt` lists the SHA256 of every archive; installers refuse to
install anything whose hash does not match. For a prerelease tag the same
rules apply with the suffix verbatim, for example
`mistral-review_0.3.0-rc.1_darwin_arm64.tar.gz` whose binary reports
`mistral-review 0.3.0-rc.1`.

## One build, two targets — never a rebuild

The release workflow (`.github/workflows/release.yaml`) runs GoReleaser
**once**, in the read-only `build` job, with `--skip=publish` (the release
pipe is also disabled in `.goreleaser.yaml`, so GoReleaser cannot publish
even if run without the flag). The resulting seven files (six archives +
`checksums.txt`) cross to the read-only `verify` job and the isolated
`publish` job as a workflow artifact — the least common ancestor of the
uploaded paths is `dist/`, so exactly those seven files land at the artifact
root, no build directories and no `metadata.json`. The `build` job records
the SHA256 of `checksums.txt` itself as a job output; the `publish` job
re-verifies it before publishing, which detects any tampering with the
artifact transfer.

Before anything is published, the read-only **verify** job — a six-leg
matrix on standard GitHub-hosted runners only (`ubuntu-latest`,
`ubuntu-24.04-arm`, `windows-latest`, `windows-11-arm`, `macos-26-intel`,
`macos-15`; no paid larger runners) — downloads that same artifact, installs
each leg's native archive with the repository's real installer and runs the
process/browser/terminal journey suite against the installed binary (see
[e2e.md](e2e.md)). Every contracted artifact is executed on its own
OS/architecture; Windows arm64 runs the terminal and release journeys only,
because Playwright ships no browsers for Windows arm64. A dedicated
read-only **webui** job (Ubuntu) additionally runs
`tests/webui/browser-check.mjs` with its own separate npm dependencies
against the release SHA. The `publish` job only starts after all six verify
legs and the webui job have passed.

The `publish` job performs **no checkout and executes no repository code**:
it uploads the exact same bytes to the GitHub Release with
`gh release create --verify-tag` and pushes them byte-for-byte to the OCI
mirror with ORAS. No binary is ever rebuilt or re-packaged for a second
target, so the GitHub Release and the ghcr.io package cannot diverge.

## Release process (manual, gated)

Publication is **manual only**: the workflow triggers exclusively on
`workflow_dispatch` — never on push, never on pull_request — and requires
six independent gates:

1. **Dispatch from `main` only + double entry.** `workflow_dispatch` can be
   launched from *any* branch in the Actions UI, and the workflow file that
   runs is the one carried by the dispatched ref — it does **not** implicitly
   come from `main`. The `validate` job therefore refuses any dispatch ref
   other than `refs/heads/main`, loudly, before anything else runs. The
   maintainer must also enter `version` = `X.Y.Z` (stable) or an exact strict
   semver prerelease `X.Y.Z-suffix` such as `0.3.0-rc.1`, and `confirm` = the
   same version re-typed; a mismatch aborts. A prerelease line is published
   only through this explicit dispatch — never automatically.
   *Residual limit, stated honestly:* a dispatch from a side branch runs that
   branch's copy of the workflow file, which could omit the ref check. The
   check protects against accidental mis-dispatch; deliberate bypass requires
   write access and a modified workflow on a side branch, which code review
   and branch protection on `main` are meant to prevent.
2. **Automated validation job (read-only, `contents: read`).** It proves that
   `confirm == version`, that the version is a strict semver version — a
   stable `X.Y.Z` (no leading zeros) or an exact prerelease `X.Y.Z-suffix`
   (dot-separated non-empty `[0-9A-Za-z-]` identifiers, no leading zeros on
   purely numeric identifiers, no build metadata) — that the tag
   `v<version>` exists, resolves it to an **exact commit SHA** (annotated tag
   objects are peeled with `^{commit}`), and that this commit is **contained
   in `origin/main`** (a tag validated on main, not on a side branch).
3. **Build job (read-only, `contents: read`).** It checks out the exact SHA
   resolved above — never a tag or branch name, which could be ambiguous (a
   branch and a tag can share the name `vX.Y.Z`) — runs `go build`,
   `go vet` and `go test -race ./...`, then runs GoReleaser once
   (`release --clean --skip=publish`, no token passed). It then verifies the
   six expected asset names, the root `LICENSE` / `README.md` /
   `skill/SKILL.md` entries in every archive, and `sha256sum -c --strict`
   against `checksums.txt`, records the hash of `checksums.txt`, and uploads
   the seven files as the `mistral-review-dist` workflow artifact.
4. **Verify job (read-only, `contents: read`) — six legs on standard hosted
   runners.** Each leg (`linux_amd64` on `ubuntu-latest`, `linux_arm64` on
   `ubuntu-24.04-arm`, `windows_amd64` on `windows-latest`, `windows_arm64`
   on `windows-11-arm`, `darwin_amd64` on `macos-26-intel`, `darwin_arm64`
   on `macos-15` — standard GitHub-hosted labels only, no paid larger
   runners) downloads the **same uploaded artifact**, installs its native
   archive with the repository's real installer (`install.sh` / `install.ps1`,
   served loopback-only by the e2e harness) and runs the journey suite
   against that installed binary (`E2E_RELEASE_DIR=dist`). The harness
   selects the native asset for the leg's OS/architecture and refuses to
   substitute another binary; the release spec additionally requires all six
   contracted assets in `dist` on every leg. Windows arm64 runs the
   terminal and release journeys only (Playwright ships no browsers for
   Windows arm64); WebKit runs everywhere except Windows. Every one of the
   six artifacts is executed on its own OS/architecture before publication.
5. **Webui job (read-only, `contents: read`, Ubuntu).** It runs
   `tests/webui/browser-check.mjs` — the browser checks of the embedded
   loopback web assistant — with its own separate npm dependencies
   (`tests/webui/package.json` + `package-lock.json`) against the
   checked-out release SHA.
6. **Publish job (isolated).** It runs in the GitHub Environment `release`
   with `contents: write` + `packages: write`, but performs **no checkout**
   and executes **no repository code**. It re-validates tag → SHA through the
   GitHub API (lightweight *and* annotated tags), re-checks the commit's
   containment in `main` via the compare API, **refuses to replace an
   existing version** (aborts if the GitHub Release `v<version>` or the OCI
   tag `<version>` already exists), re-verifies the downloaded
   `checksums.txt` hash and every archive checksum, then publishes the exact
   same bytes via `gh release create --verify-tag` — marked `--prerelease`
   exactly when the version carries a prerelease suffix, so a prerelease
   line is never published as a stable release and no stable tag is created
   for it — and ORAS to `ghcr.io/mistral-review/mistral-review:<version>`
   (the exact version string, suffix included).

### About the `release` environment — honest status

The publish job declares `environment: release`. **As of writing, no
required reviewers are configured on that environment** (GitHub creates it
without protection rules on first use), so it is **not** an approval gate
today — the six gates above are the actual control, and nothing in the
workflow depends on an approval happening. If maintainers later add required
reviewers, note that GitHub's **Prevent self-review** protection rule can
block the person who dispatched the workflow from approving their own
deployment: a second maintainer must then approve. Do not design the process
around the dispatcher approving their own run.

### Maintainer runbook

```text
1. Merge the release commit to main.
2. Tag it:  git tag vX.Y.Z <merge-commit> && git push origin vX.Y.Z
   (an annotated tag `git tag -a` works too — both are supported).
   For an exact prerelease line, tag vX.Y.Z-suffix instead (for example
   v0.3.0-rc.1); no stable vX.Y.Z tag is created for it.
3. Actions -> "release" -> Run workflow, with the branch selector set to
   **main**:
     version: X.Y.Z            (or the exact prerelease X.Y.Z-suffix)
     confirm: X.Y.Z            (the same version re-typed)
4. If (and only if) required reviewers were configured on the "release"
   environment, a second maintainer approves the deployment when GitHub asks.
5. The workflow validates, builds once, executes all six artifacts on their
   native runners (plus the Ubuntu webui browser checks), and only then
   publishes the GitHub Release — marked as a prerelease exactly when the
   version carries a suffix — and the ghcr.io OCI mirror under the exact
   version tag. It aborts rather than replace an existing version.
```

### Repository setup

- **Environment:** the publish job references the environment `release`;
  GitHub auto-creates it on first run with no protection rules. Optionally
  add *Required reviewers* in *Settings → Environments → release* (keep the
  Prevent-self-review caveat above in mind). No setup is strictly required
  for the workflow to run.
- **Actions permissions:** the workflow declares per-job `permissions:`
  blocks (`contents: read` for validate/build/verify/webui; `contents: write` +
  `packages: write` for publish); these blocks are authoritative regardless
  of the repository's default token settings. The ghcr.io push authenticates
  with the workflow's own `GITHUB_TOKEN` (`packages: write`).

## GitHub Packages (ghcr.io) — OCI mirror

The same archives and `checksums.txt` are pushed as a single OCI artifact
under the exact version tag only — the publish job refuses alias names
(`latest`, `stable`, `edge`), so no `latest` container tag is ever created
or updated and a prerelease line is reachable exclusively by its exact
version:

```text
ghcr.io/mistral-review/mistral-review:X.Y.Z        (stable)
ghcr.io/mistral-review/mistral-review:X.Y.Z-suffix (exact prerelease, e.g. 0.3.0-rc.1)
artifact type: application/vnd.mistral-review.dist.v1
annotations:
  org.opencontainers.image.source   = https://github.com/mistral-review/cli
  org.opencontainers.image.version  = X.Y.Z (the exact version string, suffix included)
  org.opencontainers.image.revision = <tagged commit SHA>
  org.opencontainers.image.title    = mistral-review
```

The `org.opencontainers.image.source` annotation links the package back to
this repository (GitHub uses it for the package's "Repository" link).

### Activating public visibility (manual maintainer action)

A package is **private by default** when first pushed. Nothing in the
workflow changes visibility — making it public is a deliberate, separate
maintainer decision, done through the **web UI** (the documented path):
open the package page on GitHub (`github.com/orgs/mistral-review/packages` —
or your user packages page if `mistral-review` is a user account, not an
org) → *Package settings → Change visibility → Public*.

No REST API endpoint for changing package visibility is used or recommended
here: the official REST packages documentation
(`docs.github.com/en/rest/packages/packages`) only documents list / get /
delete / restore endpoints for packages and their versions — no visibility
mutation. Use the UI.

### Usage

```bash
# download the exact same file set as the GitHub Release
oras pull ghcr.io/mistral-review/mistral-review:1.2.3
# verify before use, exactly like the installers do
sha256sum -c checksums.txt        # Linux
shasum -a 256 -c checksums.txt    # macOS
```

`oras pull` downloads into the current directory; the artifact is a file
bundle, not a container image — `docker pull` does not apply.

## Installing

### macOS / Linux — `install.sh`

```bash
# latest stable release
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh

# pinned stable version
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | MISTRAL_REVIEW_VERSION=1.2.3 sh
# or, from a local copy of the repo:
sh install.sh --version 1.2.3

# pinned exact prerelease (exact pins only — never an automatic candidate)
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | MISTRAL_REVIEW_VERSION=0.3.0-rc.1 sh
```

### Windows — `install.ps1`

```powershell
# latest stable release
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex

# pinned stable version
$env:MISTRAL_REVIEW_VERSION = "1.2.3"
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
# or, from a local copy of the repo:
pwsh -NoProfile -File install.ps1 -Version 1.2.3

# pinned exact prerelease
$env:MISTRAL_REVIEW_VERSION = "0.3.0-rc.1"
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
```

### What the installers guarantee

- **No root / no admin.** `install.sh` installs into `~/.local/bin`;
  `install.ps1` into `%LOCALAPPDATA%\Programs\mistral-review`.
- **Stable or exact pin.** `stable` resolves the latest GitHub release
  through the API and refuses draft or prerelease responses (automatic
  resolution is stable-only). A pin is a stable `X.Y.Z` or an exact strict
  semver prerelease `X.Y.Z-suffix` (for example `0.3.0-rc.1`): dot-separated
  non-empty `[0-9A-Za-z-]` identifiers, no leading zeros on purely numeric
  identifiers, no build metadata. Prereleases are **exact pins only** —
  never automatic candidates.
- **Every pin is verified against the official release metadata before
  anything is downloaded**: the exact tag `v<version>` must exist and match,
  drafts are always refused, and the release's `prerelease` flag must be
  consistent with the requested suffix — a stable pin can never consume a
  prerelease release, and a prerelease pin requires metadata marked
  prerelease.
- **Architecture detected automatically** (amd64 / arm64); unsupported
  platforms are refused with a clear message.
- **SHA256 is mandatory and verified before extraction.** The installer
  downloads `checksums.txt` first, requires an entry for the exact asset,
  and compares the archive's hash. A missing file, a missing entry, or a
  mismatch aborts the install.
- **No replacement on failure.** The destination is only touched after every
  check passed: the new binary is staged next to the destination and moved
  into place with an atomic rename. Any earlier failure leaves an existing
  installation byte-for-byte untouched (tested).
- **PATH.** `install.sh` prints the exact line to add to your shell profile
  when the install dir is not on `PATH` (it does not modify your dotfiles).
  `install.ps1` appends the install dir to the **user** PATH (no admin)
  unless `-NoPathUpdate` is passed; restart the terminal afterwards.

### CLI self-update (CLI v0.2.0+)

Published v0.1.0 and older binaries do not have `self-update`; use the
installers above to bootstrap or upgrade them. In an CLI v0.2.0+:

```bash
mistral-review self-update                  # latest stable CLI
mistral-review self-update --version 1.2.3 # exact official stable release
mistral-review self-update --version 0.3.0-rc.1 # exact official prerelease (pin only)
mistral-review version                      # confirm the running binary
```

The example versions are illustrative, not evidence of publication. Latest
resolution and pinned downloads use only official `mistral-review/cli` GitHub
releases over HTTPS — no credentials, no alternate-source flag, no silent
elevation. Latest resolution is stable-only (drafts and prereleases are
refused); an exact pin — stable `X.Y.Z` or strict semver prerelease
`X.Y.Z-suffix` — is verified against the official release metadata first
(exact tag match, drafts refused, prerelease flag consistent with the
requested suffix) and then downloads that exact official tag. The command
reads no installation state and changes no remote deployment or GitHub App;
it verifies the exact platform archive against `checksums.txt` before
extraction and the staged binary's version before replacement, so failures
before replacement retain the working binary. Comparisons use semver
precedence: a prerelease ranks below its own stable release, so a running
`0.3.0-rc.1` is offered the stable `0.3.0` once published, latest resolution
never downgrades, and an explicit older pin warns and proceeds. On
Windows a reported `.mistral-review.old.*` file can remain after success —
remove it manually. Only the CLI executable is replaced, not the worker, state,
credentials or `PATH`. Full contract:
[release-contract.md](release-contract.md#cli-self-update-cli-v020).

### Upgrading an existing v0.1.0 installation

The installers upgrade the **CLI binary only**. This installer path is required
on published v0.1.0 because it predates self-update. The installers do not
upgrade the worker, migrate remote resources or prove that an old state file is
ready for `update`. Reuse the same `--home`/`MISTRAL_REVIEW_HOME`, start a fresh
setup process, and follow the guarded migration rules in
[release-contract.md](release-contract.md#version-compatibility). In particular,
old name-only targets, fixed-prefix secrets and missing deployment blocks may
require explicit reconciliation; do not use a different state directory or
reuse an old browser callback page.

### Manual alternative

```bash
curl -fsSLO https://github.com/mistral-review/cli/releases/download/v1.2.3/checksums.txt
curl -fsSLO https://github.com/mistral-review/cli/releases/download/v1.2.3/mistral-review_1.2.3_darwin_arm64.tar.gz
shasum -a 256 -c checksums.txt     # must say OK before extracting
tar xzf mistral-review_1.2.3_darwin_arm64.tar.gz
install -m 0755 mistral-review ~/.local/bin/mistral-review   # no sudo
```

## Workflow hardening

- **Pinned actions.** Every `uses:` is pinned to a full-length commit SHA
  (re-verified against the upstream repositories via `git ls-remote` when
  this file was last updated):

  | Action | Tag | Commit SHA |
  | --- | --- | --- |
  | `actions/checkout` | v4.4.0 | `11d5960a326750d5838078e36cf38b85af677262` |
  | `actions/setup-go` | v5.6.0 | `40f1582b2485089dde7abd97c1529aa768e1baff` |
  | `actions/setup-node` | v4.4.0 | `49933ea5288caeca8642d1e84afbd3f7d6820020` |
  | `actions/upload-artifact` | v4.6.2 | `ea165f8d65b6e75b540449e92b4886f43607fa02` |
  | `actions/download-artifact` | v4.3.0 | `d3f86a106a0bac45b974a628896c90dbdf5c8093` |
  | `goreleaser/goreleaser-action` | v6.4.0 | `e435ccd777264be153ace6237001ef4d979d3a7a` |
  | `oras-project/setup-oras` | v2.0.5 | `7aaaa39a92a58d993bf61fb110ec1fe52ce4b965` |

  Tool versions are pinned too: GoReleaser `2.20.7`, ORAS `1.5.0`.
- **Minimal privileges.** Top-level `permissions: {}` in the release
  workflow; the validate, build, verify and webui jobs get `contents: read`
  only, the publish job gets `contents: write` + `packages: write`. The CI
  workflow grants only `contents: read`.
- **No privileged code execution.** Tests, vet, the GoReleaser build and the
  six-platform artifact execution run exclusively in read-only jobs
  (`contents: read`). The publish job — the only job with
  write privileges — performs no checkout and runs no repository code; it
  only handles the seven already-built files, the `gh`/`oras` CLIs and the
  GitHub API.
- **No privileged PR execution.** CI triggers on `pull_request` (never
  `pull_request_target`), so PR code runs with a read-only token and no
  secrets. The release workflow never triggers on PRs at all.
- **Fail-closed publication.** The publish job aborts (before creating
  anything) if the tag moved, if the commit left `main`, if the release or
  OCI tag already exists, if the artifact set is not exactly seven files, or
  if any checksum — including the recorded hash of `checksums.txt` itself —
  does not match. The OCI tag preflight distinguishes a missing repository
  (first release — proceeds) from any other registry error (auth, network,
  rate limit — aborts). `gh release create --verify-tag` additionally refuses
  to create a release for a tag absent from the remote.
- **GoReleaser cannot publish.** `.goreleaser.yaml` sets `release.disable:
  true`, so even a local `goreleaser release` without `--skip=publish`
  skips the release pipe (verified locally).

## Verification status and limits

The CLI v0.2.0+ self-update section describes source behavior and fake-endpoint
test contracts, not live release validation; see [limits.md](limits.md) and
[e2e.md](e2e.md).

Verified locally (see [limits.md](limits.md) for the full list), on
macOS arm64 with Go 1.27.5, actionlint 1.7.12, GoReleaser 2.20.7 and ORAS
1.5.0 — in a **disposable temporary copy** of the repository with fictitious
tags (`v9.9.9` lightweight, `v9.9.8` annotated), no account, no network
publication, and without touching the real repository's refs:

- `actionlint` reports zero errors on both workflows (its shellcheck
  integration was confirmed active with a deliberate-error probe);
- `goreleaser check` validates the configuration and reports the release pipe
  as disabled;
- `go build ./...`, `go vet ./...` and `go test -race ./...` pass, and the
  git tree stays clean afterwards (GoReleaser's dirty-state check is safe);
- `goreleaser release --clean --skip=publish` **without any token** builds
  all six archives + `checksums.txt` from a detached HEAD at the tag's exact
  SHA, for **both** a lightweight and an annotated tag, with the version
  stamp injected (`mistral-review version` prints `9.9.9` / `9.9.8`);
- the workflow's verify step, extracted and run verbatim, passes: exact asset
  names, root `LICENSE` / `README.md` / `skill/SKILL.md` in every archive
  (`.exe` on Windows), `sha256sum -c --strict` green;
- tamper tests: a modified `checksums.txt` fails the publish job's recorded
  hash check, a modified archive fails `sha256sum -c`, a 6-file artifact set
  fails the exact-count check, and a malformed expected hash fails under
  `--strict`;
- the validate/dispatch scripts, extracted and run verbatim against a
  scratch git history: 13/13 scenarios behave as designed (dispatch ref
  enforcement, confirm mismatch, strict semver refusals — `1.2`,
  `1.2.3-rc1`, `01.2.3`, `1.2.3.4`, `v1.2.3` — missing tag, tag on a side
  branch not contained in main, lightweight and annotated tags on main
  resolving to the exact commit SHA);
- the publish job's tag → SHA revalidation script, extracted and run against
  a scripted fake `gh api` (logic verification, not the live API): 8/8
  scenarios behave as designed (lightweight tag, annotated tag peeled one
  level, moved tag refused, compare `diverged`/`behind` refused, tag pointing
  at a blob refused, SHA mismatch refused), and the release-existence check
  is fail-closed (existing release aborts; only an HTTP 404 proceeds; auth
  and network errors abort);
- `goreleaser release --clean` **without** `--skip=publish` still skips the
  release pipe (`release.disable: true`) — no publication possible from
  GoReleaser;
- every action pin in the table above was re-resolved against upstream
  (`git ls-remote`) on the day of this update.

Update — six-platform execution gate (verify matrix + webui job): the new
and changed jobs were validated **statically only** — `actionlint` 1.7.12
reports zero errors on both workflows (its shellcheck integration was
confirmed active with a deliberate-error probe) and the OCI tag guard
regression suite (`tests/release/test_oci_tag_guard.sh`, which extracts the
guard step from `release.yaml` at test time, never a copy) passes 16/16
against the edited workflow. No Playwright run, no GoReleaser run, no Go
test run and no hosted-runner execution was performed for this change; the
bullets above describe the unchanged validate/build-verify/publish machinery
verified earlier.

Update — exact-pin prerelease support: the prerelease changes were validated
locally against fakes and disposable copies only — `actionlint` reports zero
errors on the edited workflow; the validate job's version-check script,
extracted verbatim from `release.yaml`, passes 20/20 scenarios (stable and
prerelease acceptances; malformed shapes, leading-zero cores and numeric
identifiers, build metadata, empty identifiers and confirm-mismatch
refusals); the publish job's release-creation script, extracted verbatim,
passes 3/3 scenarios with a stub `gh` (a prerelease version is published
with `--prerelease`, a stable version without, asset globs and
`--verify-tag` preserved); the OCI tag guard suite still passes 16/16;
GoReleaser 2.20.7 built all six archives plus `checksums.txt` from a
disposable local clone tagged `v9.9.9-rc.1`, producing
`mistral-review_9.9.9-rc.1_<os>_<arch>` assets whose binary reports
`mistral-review 9.9.9-rc.1`; the installer suites (`tests/install/run.sh`
14/14 on macOS, fixture-server bind tests 7/7) cover exact prerelease pins,
pin metadata refusals (draft, prerelease-flag mismatch both directions, tag
mismatch, missing release) and the prerelease-latest refusal; the e2e
prepare harness installed a locally packaged release through the real
installer with loopback metadata. No real tag, dispatch, publication or
hosted-runner execution was performed for this change.

**Not verified (needs the live repository):** a real `workflow_dispatch`
run (stable or prerelease), the GitHub API revalidation leg of the publish
job (`gh api` tag → SHA peeling and compare status), a real
`gh release create --verify-tag` (including the `--prerelease` marking of a
prerelease version) and `oras push` with an exact prerelease OCI tag, the artifact upload/download leg (same-run transfer uses the
Actions runtime token rather than `GITHUB_TOKEN` scopes — see
`actions/upload-artifact` issue #197; the upload paths rely on the
documented least-common-ancestor layout, and any layout surprise fails
closed at the seven-file count check), the `release` environment behavior,
and the Windows runner leg of CI. The `stable` resolution path depends on
the GitHub API shape (`tag_name`), which is standard but was tested only
against fixtures. Additionally, the new verify legs have never executed on
their runners: the `ubuntu-24.04-arm`, `windows-11-arm`, `macos-15` and
`macos-26-intel` labels are standard GitHub-hosted labels per the runner
images documentation, but `actions/setup-go` / `actions/setup-node` on
`windows-11-arm`, the e2e harness on each arm64 leg, and the webui job in
CI and in the release gate are all unverified end-to-end. Hosted arm64
macOS capacity has been flaky in the past (see the `ci.yaml` runner
comment); an allocation failure on the `darwin_arm64` leg blocks publication
until the workflow is re-dispatched.

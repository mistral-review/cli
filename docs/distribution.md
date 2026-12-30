# Distribution

Binary distribution for the `mistral-review` CLI: GoReleaser archives on
GitHub Releases, an OCI mirror on GitHub Packages (ghcr.io), and user-space
install scripts.

## Artifacts

Produced by [`.goreleaser.yaml`](../.goreleaser.yaml) from a stable tag
`vX.Y.Z` (contract details in [release-contract.md](release-contract.md)):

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
install anything whose hash does not match.

## One build, two targets — never a rebuild

The release workflow (`.github/workflows/release.yaml`) runs GoReleaser
**once**, in the read-only `build` job, with `--skip=publish` (the release
pipe is also disabled in `.goreleaser.yaml`, so GoReleaser cannot publish
even if run without the flag). The resulting seven files (six archives +
`checksums.txt`) cross to the isolated `publish` job as a workflow
artifact — the least common ancestor of the uploaded paths is `dist/`, so
exactly those seven files land at the artifact root, no build directories
and no `metadata.json`. The `build` job records the SHA256 of
`checksums.txt` itself as a job output; the `publish` job re-verifies it
before publishing, which detects any tampering with the artifact transfer.

The `publish` job performs **no checkout and executes no repository code**:
it uploads the exact same bytes to the GitHub Release with
`gh release create --verify-tag` and pushes them byte-for-byte to the OCI
mirror with ORAS. No binary is ever rebuilt or re-packaged for a second
target, so the GitHub Release and the ghcr.io package cannot diverge.

## Release process (manual, gated)

Publication is **manual only**: the workflow triggers exclusively on
`workflow_dispatch` — never on push, never on pull_request — and requires
four independent gates:

1. **Dispatch from `main` only + double entry.** `workflow_dispatch` can be
   launched from *any* branch in the Actions UI, and the workflow file that
   runs is the one carried by the dispatched ref — it does **not** implicitly
   come from `main`. The `validate` job therefore refuses any dispatch ref
   other than `refs/heads/main`, loudly, before anything else runs. The
   maintainer must also enter `version` = `X.Y.Z` and `confirm` = the same
   version re-typed; a mismatch aborts.
   *Residual limit, stated honestly:* a dispatch from a side branch runs that
   branch's copy of the workflow file, which could omit the ref check. The
   check protects against accidental mis-dispatch; deliberate bypass requires
   write access and a modified workflow on a side branch, which code review
   and branch protection on `main` are meant to prevent.
2. **Automated validation job (read-only, `contents: read`).** It proves that
   `confirm == version`, that the version is a strict stable `X.Y.Z` (no
   leading zeros, no prerelease/build suffix), that the tag `vX.Y.Z` exists,
   resolves it to an **exact commit SHA** (annotated tag objects are peeled
   with `^{commit}`), and that this commit is **contained in `origin/main`**
   (a stable tag validated on main, not on a side branch).
3. **Build job (read-only, `contents: read`).** It checks out the exact SHA
   resolved above — never a tag or branch name, which could be ambiguous (a
   branch and a tag can share the name `vX.Y.Z`) — runs `go build`,
   `go vet` and `go test -race ./...`, then runs GoReleaser once
   (`release --clean --skip=publish`, no token passed). It then verifies the
   six expected asset names, the root `LICENSE` / `README.md` /
   `skill/SKILL.md` entries in every archive, and `sha256sum -c --strict`
   against `checksums.txt`, records the hash of `checksums.txt`, and hands
   the seven files to the publish job.
4. **Publish job (isolated).** It runs in the GitHub Environment `release`
   with `contents: write` + `packages: write`, but performs **no checkout**
   and executes **no repository code**. It re-validates tag → SHA through the
   GitHub API (lightweight *and* annotated tags), re-checks the commit's
   containment in `main` via the compare API, **refuses to replace an
   existing version** (aborts if the GitHub Release `vX.Y.Z` or the OCI tag
   `X.Y.Z` already exists), re-verifies the downloaded `checksums.txt` hash
   and every archive checksum, then publishes the exact same bytes via
   `gh release create --verify-tag` and ORAS to
   `ghcr.io/mistral-review/mistral-review:X.Y.Z`.

### About the `release` environment — honest status

The publish job declares `environment: release`. **As of writing, no
required reviewers are configured on that environment** (GitHub creates it
without protection rules on first use), so it is **not** an approval gate
today — the four gates above are the actual control, and nothing in the
workflow depends on an approval happening. If maintainers later add required
reviewers, note that GitHub's **Prevent self-review** protection rule can
block the person who dispatched the workflow from approving their own
deployment: a second maintainer must then approve. Do not design the process
around the dispatcher approving their own run.

### Maintainer runbook

```text
1. Merge the release commit to main.
2. Tag it:  git tag vX.Y.Z <merge-commit> && git push origin vX.Y.Z
   (an annotated tag `git tag -a` works too — both are supported)
3. Actions -> "release" -> Run workflow, with the branch selector set to
   **main**:
     version: X.Y.Z
     confirm: X.Y.Z
4. If (and only if) required reviewers were configured on the "release"
   environment, a second maintainer approves the deployment when GitHub asks.
5. The workflow validates, builds once, and publishes the GitHub Release and
   the ghcr.io OCI mirror. It aborts rather than replace an existing version.
```

### Repository setup

- **Environment:** the publish job references the environment `release`;
  GitHub auto-creates it on first run with no protection rules. Optionally
  add *Required reviewers* in *Settings → Environments → release* (keep the
  Prevent-self-review caveat above in mind). No setup is strictly required
  for the workflow to run.
- **Actions permissions:** the workflow declares per-job `permissions:`
  blocks (`contents: read` for validate/build; `contents: write` +
  `packages: write` for publish); these blocks are authoritative regardless
  of the repository's default token settings. The ghcr.io push authenticates
  with the workflow's own `GITHUB_TOKEN` (`packages: write`).

## GitHub Packages (ghcr.io) — OCI mirror

The same archives and `checksums.txt` are pushed as a single OCI artifact:

```text
ghcr.io/mistral-review/mistral-review:X.Y.Z
artifact type: application/vnd.mistral-review.dist.v1
annotations:
  org.opencontainers.image.source   = https://github.com/mistral-review/cli
  org.opencontainers.image.version  = X.Y.Z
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

# pinned version
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | MISTRAL_REVIEW_VERSION=1.2.3 sh
# or, from a local copy of the repo:
sh install.sh --version 1.2.3
```

### Windows — `install.ps1`

```powershell
# latest stable release
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex

# pinned version
$env:MISTRAL_REVIEW_VERSION = "1.2.3"
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
# or, from a local copy of the repo:
pwsh -NoProfile -File install.ps1 -Version 1.2.3
```

### What the installers guarantee

- **No root / no admin.** `install.sh` installs into `~/.local/bin`;
  `install.ps1` into `%LOCALAPPDATA%\Programs\mistral-review`.
- **Stable or pinned.** `stable` resolves the latest GitHub release through
  the API; a pinned `X.Y.Z` is validated strictly (prerelease suffixes are
  refused).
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

### Upgrading an existing v0.1.0 installation

The installers upgrade the **CLI binary only**. They do not upgrade the worker,
migrate remote resources or prove that an old state file is ready for
`update`. Reuse the same `--home`/`MISTRAL_REVIEW_HOME`, start a fresh setup
process, and follow the guarded migration rules in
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
  | `actions/upload-artifact` | v4.6.2 | `ea165f8d65b6e75b540449e92b4886f43607fa02` |
  | `actions/download-artifact` | v4.3.0 | `d3f86a106a0bac45b974a628896c90dbdf5c8093` |
  | `goreleaser/goreleaser-action` | v6.4.0 | `e435ccd777264be153ace6237001ef4d979d3a7a` |
  | `oras-project/setup-oras` | v2.0.5 | `7aaaa39a92a58d993bf61fb110ec1fe52ce4b965` |

  Tool versions are pinned too: GoReleaser `2.20.7`, ORAS `1.5.0`.
- **Minimal privileges.** Top-level `permissions: {}` in the release
  workflow; the validate and build jobs get `contents: read` only, the
  publish job gets `contents: write` + `packages: write`. The CI workflow
  grants only `contents: read`.
- **No privileged code execution.** Tests, vet and the GoReleaser build run
  exclusively in the read-only build job. The publish job — the only job with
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

**Not verified (needs the live repository):** a real `workflow_dispatch`
run, the GitHub API revalidation leg of the publish job (`gh api` tag → SHA
peeling and compare status), a real `gh release create --verify-tag` and
`oras push`, the artifact upload/download leg (same-run transfer uses the
Actions runtime token rather than `GITHUB_TOKEN` scopes — see
`actions/upload-artifact` issue #197; the upload paths rely on the
documented least-common-ancestor layout, and any layout surprise fails
closed at the seven-file count check), the `release` environment behavior,
and the Windows runner leg of CI. The `stable` resolution path depends on
the GitHub API shape (`tag_name`), which is standard but was tested only
against fixtures.

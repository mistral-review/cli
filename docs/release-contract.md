# Release contract

This document is the contract between the `mistral-review` CLI and the
artifacts it downloads. It exists so the worker repository, the CLI repository
and the landing page can evolve independently without breaking installs.

## Worker releases (`mistral-review/workflow`)

| Element | Contract |
| --- | --- |
| Repository | `github.com/mistral-review/workflow` |
| Git tag | `vX.Y.Z` (semver, e.g. `v0.1.0`) |
| Archive asset | `mistral-review-workflow_X.Y.Z.tar.gz` |
| Checksum asset | `checksums.txt` (SHA256, `sha256sum` format: `<hex>  <filename>`) |
| First version | `0.1.0` |

Download URLs:

```text
https://github.com/mistral-review/workflow/releases/download/vX.Y.Z/mistral-review-workflow_X.Y.Z.tar.gz
https://github.com/mistral-review/workflow/releases/download/vX.Y.Z/checksums.txt
```

### Archive content rules

1. `mistral.json` sits **directly at the archive root** (the Mistral CLI reads
   it there). The CLI refuses archives without it.
2. The archive contains the worker application sources needed to build and run
   the `worker` module declared in `mistral.json`.
3. The archive must **not** contain:
   - **any `deployment` key** in `mistral.json` — populated, empty or `null`;
     the key presence itself is always refused (the maintainer's target must
     never ship, and there is no opt-in);
   - credential material: `.env` files (`.env.example` with names only is
     allowed), `*.pem`, `*.key`, `*.p12`, `*.pfx`, `id_rsa*`, `credentials*`,
     `.setup/` directories — the CLI refuses such archives;
   - symlinks or other non-regular entries — the CLI refuses them;
   - paths escaping the extraction root — the CLI refuses them.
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

The recorded SHA256 is stored in the local state and re-verified by
`mistral-review doctor` to detect local corruption. After a successful
deploy, the real `deployment` block written by the deploy tool into the work
directory's `mistral.json` is persisted in the local state (outside the work
directory) and reinjected — exclusively — into the clean extraction of the
next `update`, so a redeploy targets the same deployment.

## CLI binary releases (`mistral-review/cli`)

Distribution (see `.goreleaser.yaml`, `.github/workflows/release.yaml`
and [distribution.md](distribution.md)):

| Element | Contract |
| --- | --- |
| Repository | `github.com/mistral-review/cli` |
| Git tag | `vX.Y.Z` (stable semver only; must be contained in `main`) |
| Assets | `mistral-review_X.Y.Z_<os>_<arch>.tar.gz` (darwin/linux) and `mistral-review_X.Y.Z_windows_<arch>.zip` (windows), binary at the archive root, plus `checksums.txt` (SHA256, `sha256sum` format). Archives also carry `README.md`, `docs/`, `skill/SKILL.md`, the Apache-2.0 `LICENSE` (release fails if absent) and `NOTICE*` when present |
| Platforms | darwin/amd64, darwin/arm64, linux/amd64, linux/arm64, windows/amd64, windows/arm64 |
| OCI mirror | `ghcr.io/mistral-review/mistral-review:X.Y.Z` — the **same** archive files and `checksums.txt` pushed with ORAS in the same workflow job (never a rebuild), artifact type `application/vnd.mistral-review.dist.v1`, annotated `org.opencontainers.image.source=https://github.com/mistral-review/cli` |
| Publication gate | manual `workflow_dispatch` from `main` (version + confirmation double entry) → validate job (tag exists, stable `X.Y.Z`, contained in `origin/main`) → read-only build job (tests + GoReleaser once, `--skip=publish`) → isolated publish job (no checkout, no repository code; GitHub Environment `release`, which applies whatever protection rules are configured — currently no required reviewers) → GitHub Release + ghcr.io OCI mirror, same bytes |

Download URLs (GitHub Releases):

```text
https://github.com/mistral-review/cli/releases/download/vX.Y.Z/mistral-review_X.Y.Z_<os>_<arch>.tar.gz
https://github.com/mistral-review/cli/releases/download/vX.Y.Z/mistral-review_X.Y.Z_windows_<arch>.zip
https://github.com/mistral-review/cli/releases/download/vX.Y.Z/checksums.txt
```

Install (user install, no sudo/admin, SHA256 verified against
`checksums.txt` before extraction, no replacement of an existing install on
failure):

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh
# Windows PowerShell
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
```

See [distribution.md](distribution.md) for pinned versions, the ghcr.io mirror
usage and public-visibility activation.

## Worker environment variables

The CLI only ever uses the worker's existing variable names (declared in the
worker's `.env.example` and defaulted in `packages/py/env/src/env/review.py`):

`TRIGGER_EVENTS`, `TRIGGER_ACTIONS`, `ALLOWED_REPOSITORIES`,
`ALLOWED_TRIGGER_AUTHORS`, `TRIGGER_KEYWORD`, `MISTRAL_MODEL`,
`MISTRAL_REASONING_EFFORT`, `REVIEW_MODE`, `POST_INLINE_COMMENTS`,
`POST_SUMMARY`, `REVIEW_PROMPT_PATH`, `SECURITY_PROMPT_PATH`,
`MAX_CHANGED_FILES`, `MAX_CONTEXT_FILES`, `MAX_FILE_CHARS`, `MAX_DIFF_CHARS`,
`MAX_FINDINGS`, `GITHUB_APP_ID`, `GITHUB_APP_PRIVATE_KEY`,
`GITHUB_APP_PRIVATE_KEY_PATH`, `GITHUB_APP_BOT_LOGIN`, `GITHUB_API_BASE`.

Every non-default override is delivered to the managed worker as a workspace
secret binding (`secret:workspace:mistral-review-<var-name>`) on the
deployment; the CLI computes the binding list from the validated answers. The
webhook signing secret is never bound to the worker.

**Fail-closed allowlists (worker 0.1.0+).** `ALLOWED_REPOSITORIES` and
`ALLOWED_TRIGGER_AUTHORS` refuse every event while empty or missing. The CLI
therefore **always** transmits both, as explicit comma-separated lists by
default, and as `*` only when the user explicitly chose global authorization
(repositories: installed repositories only). The worker matches `*` against
every value; typing `*` inside a list is rejected by the installer.
`TRIGGER_EVENTS`/`TRIGGER_ACTIONS` default to `issue_comment`/`created` in the
worker (mention-only); `pull_request` triggers are opt-in on both sides.

## Version compatibility

- The CLI validates versions against `X.Y.Z` and refuses anything else
  (no `latest` magic in URLs; `update` requires an explicit `--release-version`).
- Worker/CLI compatibility is currently **1 CLI major line against worker
  0.1.x**; the compatible range is asserted in `docs/limits.md` and must be
  revisited when the worker reaches 0.2.0.

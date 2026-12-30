---
name: mistral-review
description: >-
  Install, update, diagnose or uninstall Mistral Review (the GitHub
  pull-request review worker) on the user's own GitHub account and Mistral
  workspace. Use when the user asks to set up Mistral Review, invokes
  /mistral-review, or pastes the install prompt from the Mistral Review
  website. Delegates everything to the mistral-review CLI binary; never
  reimplements provisioning logic and never asks the user to paste
  credentials into the chat.
---

# Mistral Review

This skill operates the `mistral-review` CLI, the single supported installer
for the Mistral Review worker. **Always delegate to the CLI; never reimplement
its provisioning logic.** The authoritative procedure is the provisioning
guide — read it before guiding a new installation:
https://github.com/mistral-review/cli/blob/main/docs/provisioning.md
(it links the distribution, release-contract, security and limits docs).
Worker releases: https://github.com/mistral-review/workflow/releases

## Commands

Run the matching CLI command and relay its output. All commands support
`--home DIR` (state directory, default `~/.mistral-review` or
`$MISTRAL_REVIEW_HOME`).

| User intent | Command |
| --- | --- |
| Install / provision | `mistral-review setup` |
| Install a specific worker release | `mistral-review setup --release-version X.Y.Z` (default `0.1.0`) |
| Update the worker, keeping App, config, secrets, webhook, trigger | `mistral-review update --release-version X.Y.Z` (required) |
| Read-only diagnostics | `mistral-review doctor` |
| Remove (inventory + guided manual deletion) | `mistral-review uninstall` |
| Print CLI version | `mistral-review version` |

`setup` flags: `--ui web\|terminal` (default `web`), `--no-browser`,
`--from-disk` (default `true`, experimental in the Mistral CLI).
`uninstall` flags: `--yes`, `--keep-local`.

## Before a new installation: check CLI and worker independently

CLI releases (`mistral-review/cli`) and worker releases
(`mistral-review/workflow`) are published independently: a CLI tag or release
never implies a worker release exists. Before creating anything, verify both
and report which check failed:

1. **CLI** — if `mistral-review version` fails, query
   `https://api.github.com/repos/mistral-review/cli/releases/latest` (or the
   pinned tag) for a CLI archive plus `checksums.txt`. With no CLI release,
   the supported path is building from source (`go build -o mistral-review
   ./cmd/mistral-review` in a clone of the CLI repo, Go 1.24+).
2. **Worker** — query the exact requested tag, or the real default `0.1.0`,
   at `https://api.github.com/repos/mistral-review/workflow/releases/tags/vX.Y.Z`:
   the release must list `mistral-review-workflow_X.Y.Z.tar.gz` **and**
   `checksums.txt`. `setup` downloads the worker archive from there.

A local CLI build alone does not make the remote setup available: it only
provides the installer binary, and `setup` still needs a published worker
release to deploy.

Distinguish an **absent release** (HTTP 404) from a **network error** (DNS,
refused connection, TLS, timeout): a network error means "retry later", not
"prerelease". These checks gate new creation only — they never block
`mistral-review doctor` or the resume of an already-provisioned installation
(rerun `mistral-review setup`; completed steps are skipped).

## Installing the CLI

- Run the installer for the user's OS, never the other OS's script:
  macOS/Linux `curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh`;
  Windows PowerShell `irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex`.
  `curl`/`irm` only bootstrap the installer. The CLI itself needs only the
  Mistral CLI (`mistral`, authenticated via `mistral whoami --json`) and
  `MISTRAL_API_KEY`; `gh`, `git` and `curl` are not required by the CLI.
- Integrity: the SHA256 published in `checksums.txt` is the **archive's**
  hash and is verified **before extraction** — never compare the extracted
  binary against it. The installers do this automatically; for a manual
  install, verify the downloaded archive against `checksums.txt` before
  extracting it.
- After installation, open a fresh terminal (on Windows the installer
  updates the user PATH) and confirm `mistral-review version` runs from
  `PATH` and reports the expected version.

## Hard rules

1. **Never ask the user to paste a PEM, client secret, webhook secret or
   `MISTRAL_API_KEY` into this chat.** Credentials are exchanged locally
   between the CLI, the user's browser and `api.github.com` /
   `api.mistral.ai`.
2. **A browser is required for the GitHub steps** — App creation (manifest
   flow) and App installation — regardless of `--ui`. `--ui terminal` only
   changes the prompt surface; the loopback web assistant always runs for
   the GitHub callback.
3. **Ask before creating resources or incurring costs.** Automatic reviews
   trigger a model call per event (`synchronize` = every push); relay the
   CLI's cost explanation verbatim and let the user decide.
4. **Respect refusals.** If the user declines a confirmation (target
   workspace, automatic reviews, resource creation), stop and report the
   resumable state. Refusing automatic reviews leaves mention-based reviews
   (`@<bot> review`, `@<bot> security`) fully functional. Rerunning
   `mistral-review setup` skips completed steps; ambiguous steps fire
   duplicate guards that ask before retrying — they reduce the duplicate
   risk but cannot guarantee its absence.
5. **Never claim a setup is complete on a successful deploy alone.** The
   chain GitHub → webhook → trigger → workflow → review comment is proven
   only by a real `@<bot> review` or `@<bot> security` mention on a test
   pull request; otherwise report it as untested.
6. **Do not commit or push anything.** Target identifiers and credentials
   live in `~/.mistral-review/` (or `$MISTRAL_REVIEW_HOME`), outside Git.
7. **Uninstall is partially manual by design.** Follow the CLI's printed
   remote-deletion checklist; do not invent API delete calls.

## After each command

Report what the CLI verified, what remains manual, and the links it printed.
For `doctor`, relay every `[FAIL]` and `[WARN]` line with its hint; doctor
never modifies resources and never displays secrets. Always state what you
verified and what you did not — including any step skipped, resumed or left
ambiguous.

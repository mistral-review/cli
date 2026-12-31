---
name: mistral-review
description: >-
  Install, update, diagnose or uninstall Mistral Review (the GitHub
  pull-request review worker) on the user's own GitHub account and Mistral
  workspace. Use when the user asks to set up Mistral Review, invokes
  /mistral-review, or pastes the install prompt from the Mistral Review
  website. Delegates to the mistral-review CLI and its external Mistral CLI
  deploy step; never reimplements provisioning logic and never asks the user
  to paste credentials into chat.
---

# Mistral Review

This skill operates the `mistral-review` CLI. **Always delegate to the CLI;
never reimplement its provisioning logic.** The CLI currently retains the
external `mistral apps deploy` path. Do not replace it with a direct REST
flow or claim that flow is validated.

**Version gate — read this before guiding anyone.** The only published CLI
release at the time of writing is **v0.1.0**; this skill and the source docs
describe newer builds. Capabilities marked *(CLI > v0.1.0)* below — the hidden
local key prompt, automatic namespaced workspace secrets, stable
workspace/deployment IDs, resume identity recovery, and the secret inventory
in `doctor`/`uninstall` — are **not** in v0.1.0. When `mistral-review version`
reports v0.1.0 (or the binary is older than the docs), prefer
`mistral-review setup --ui terminal`, have the user provide `MISTRAL_API_KEY`
through safe shell input themselves (never in chat), and expect the manual
Studio secrets flow — v0.1.0 has no identity recovery. Never promise a
capability the installed version does not have.

**CLI v0.2.0** introduces:
`self-update`, worker discovery when `update` omits `--release-version`,
`--allow-downgrade` and `version --worker` must not be assumed merely because a
binary is newer than v0.1.0. On v0.1.0 or older, bootstrap/upgrade via the
official `install.sh` / `install.ps1` and keep using explicit
`mistral-review update --release-version X.Y.Z`; never invoke unavailable flags.

Read the authoritative user procedure before guiding a new installation:
<https://github.com/mistral-review/cli/blob/main/docs/provisioning.md>

Related guides are included in the CLI repository and release archive. Paths
below are relative to the repository root; the published documentation index
is <https://github.com/mistral-review/cli/tree/main/docs>:

- `docs/terminal.md` - terminal/web modes, SSH and key cleanup;
- `docs/workspace-secrets.md` - namespaced workspace secrets and legacy
  reconciliation;
- `docs/deployment-identity.md` - stable target/deployment identity and the
  direct REST evaluation;
- `docs/distribution.md` - installers and CLI v0.2.0+ CLI self-update contract;
- `docs/release-contract.md` - artifacts, compatibility and downgrade policy;
- `docs/limits.md` - tested scope and unverified live interfaces.

Worker releases: <https://github.com/mistral-review/workflow/releases>

## Commands

Run the matching CLI command and relay its output. `setup`, `update`,
`doctor` and `uninstall` support `--home DIR` (default `~/.mistral-review`
or `$MISTRAL_REVIEW_HOME`). Use the same home when resuming an existing
installation; a different home is a separate installation. `version --worker`
reads that home too; CLI v0.2.0+ `self-update` has no `--home` or credential
flow — it reads no installation state and replaces only the binary.

Rows marked *(CLI v0.2.0+)* exist only in a release that includes CLI v0.2.0+
(introduced in CLI v0.2.0).

| User intent | Command |
| --- | --- |
| Install / provision with the web wizard (default; on the released v0.1.0 prefer terminal, see the version gate above) | `mistral-review setup` |
| Install with terminal prompts | `mistral-review setup --ui terminal` |
| Install without automatic browser opening | `mistral-review setup --ui terminal --no-browser` |
| Install a specific worker release | `mistral-review setup --release-version X.Y.Z` (default `0.1.0`) |
| Upgrade the local CLI to latest stable *(CLI v0.2.0+)* | `mistral-review self-update` |
| Pin the local CLI to an exact release *(CLI v0.2.0+)* | `mistral-review self-update --version X.Y.Z` |
| Discover and update an eligible worker *(CLI v0.2.0+)* | `mistral-review update` (terminal UI by default) |
| Discover and confirm a worker update on the web assistant *(CLI v0.2.0+)* | `mistral-review update --ui web` |
| Update an eligible existing worker to an explicit release | `mistral-review update --release-version X.Y.Z` (required on v0.1.0) |
| Explicitly downgrade a pinned worker *(CLI v0.2.0+)* | `mistral-review update --release-version X.Y.Z --allow-downgrade` |
| Read-only diagnostics | `mistral-review doctor` |
| Inventory and guided removal | `mistral-review uninstall` |
| Print local CLI version | `mistral-review version` |
| Also print locally recorded worker/pending target *(CLI v0.2.0+)* | `mistral-review version --worker` |

`setup` flags include `--ui web|terminal`, `--no-browser`, `--verbose`, and
`--from-disk` (default `true`; experimental in the external Mistral CLI).
`update` also accepts `--ui` and `--from-disk`; in CLI v0.2.0+,
`--allow-downgrade` applies only to an explicit older `--release-version`, never
to discovery, and never bypasses compatibility or integrity checks.
`self-update` accepts only an optional `--version X.Y.Z` pin (bare version, no
leading `v`) — no `--ui`, `--home`, credentials or alternate download sources.
`uninstall` accepts `--yes` and `--keep-local`; `--yes` skips the typed
confirmation, not the inventory or the manual remote checklist.

## Before a new installation: check CLI and worker independently

CLI releases (`mistral-review/cli`) and worker releases
(`mistral-review/workflow`) are published independently. A CLI tag or release
never implies a worker release exists. Before creating anything, verify both
and report which check failed:

1. **CLI** - if `mistral-review version` fails, query
   `https://api.github.com/repos/mistral-review/cli/releases/latest` (or the
   pinned tag). Confirm the expected OS/architecture archive and
   `checksums.txt` are actually listed. With no usable CLI release, the
   supported alternative is building from source in a clone with Go 1.27.5+:
   `go build -o mistral-review ./cmd/mistral-review`.
2. **Worker** - query the exact requested tag, or the default `0.1.0`, at
   `https://api.github.com/repos/mistral-review/workflow/releases/tags/vX.Y.Z`.
   The release must list `mistral-review-workflow_X.Y.Z.tar.gz` and
   `checksums.txt`; `setup` downloads and verifies that archive at run time.

A local CLI build alone does not make remote setup available. Distinguish an
**absent release** (HTTP 404) from a **network error** (DNS, refused
connection, TLS, timeout, rate limiting): a network error means the check was
inconclusive, not that the release is absent. These checks gate new creation
only; they never block `doctor` or resumption of an existing installation.

## Updates: keep the CLI and worker independent

1. **Identify what the user wants to update.** `mistral-review version` reports
   the local CLI; worker releases are separate. On published v0.1.0/older, use
   the official installer, never a nonexistent self-update flag:

   ```bash
   # macOS / Linux
   curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh
   # Windows PowerShell
   irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
   ```

   Keep v0.1.0 worker updates explicit: `mistral-review update --release-version
   X.Y.Z`. The installer upgrades only the CLI, not the worker or remote state.

2. **CLI update in CLI v0.2.0+:** run only `mistral-review self-update`
   (latest stable) or `mistral-review self-update --version X.Y.Z` (exact pin).
   Provide no Mistral credentials and touch no installation state, GitHub App or
   deployment. Relay running/target/already-up-to-date output. The command uses
   official GitHub HTTPS assets only, verifies the archive SHA256 before
   extraction and the staged binary's version before replacement; failures
   before replacement retain the working binary. Latest resolution never
   downgrades; relay the warning of an explicit older pin. On Windows, relay any
   `.mistral-review.old.*` cleanup path and never elevate or delete arbitrary
   backups; follow the Windows crash-recovery guidance in `docs/security.md`.
   Fall back to the installer, never an alternate source.

3. **Worker update in CLI v0.2.0+:** choose terminal
   `mistral-review update` or web `mistral-review update --ui web` for
   discovery, or preserve an explicit `mistral-review update --release-version
   X.Y.Z` target. Discovery selects only the newest published stable compatible
   worker from the official repository and never downgrades or deploys
   unattended; compatibility is fail-closed (baseline `0.1.0`, reviewed
   versions, or a valid satisfied `minimum-cli-version: X.Y.Z` marker).
   Relay the recorded installed version, resolved target, recorded deployment
   target and billing warning, then let the user answer the CLI's explicit
   confirmation. Non-deploy outcomes (already-up-to-date, declined,
   no-compatible, CLI-upgrade-required) perform no deployment; if a newer CLI
   is required, explain the minimum and upgrade the CLI first.

4. **Preserve safety and report honestly.** Worker update verifies the archive
   before extraction, stages the active version until successful deploy,
   revalidates the recorded target and preserves the App, configuration,
   installation, webhook, trigger and secret bindings. Use `--allow-downgrade`
   only for a user-requested older explicit pin; it never bypasses policy.
   After interruption, reuse the same home and the printed pinned resume
   command. A clean pre-mutation refusal instead restores prior completed steps
   and clears the pin, allowing rediscovery or a different explicit pin.
   Ambiguous identity/outcomes require Studio reconciliation, not resource
   recreation or blind billable retries. `version` reports the local
   CLI binary; `version --worker` adds **locally recorded** worker/pending
   versions — neither verifies the actual remote version (the Mistral API does
   not expose it); direct the user to Studio > Deployments. Do not claim live
   validation from fake endpoints. Policy: `docs/release-contract.md`.

## Authentication, permissions and cost briefing

Before running setup, explain and obtain the user's decision on:

- **Mistral CLI login:** selects the organization/workspace and runs the
  external deploy command. Require `mistral` on `PATH` and an authenticated
  session (`mistral login`; the CLI checks `mistral whoami --json`).
- **Temporary provisioning key:** `MISTRAL_API_KEY` authorizes management
  calls, not runtime inference. Create a key for the same workspace at
  <https://console.mistral.ai/api-keys>. The URL was reachable and redirected
  to login when checked; do not claim that this proves key scopes or a live
  setup.
- **Permissions:** the documented workspace-secret write requires the
  Developer workspace role. The target also needs the applicable deployment,
  webhook, trigger, binding and feature permissions. Preflight cannot prove
  every live permission. GitHub App creation/installation can require owner
  approval in an organization.
- **Runtime credentials:** GitHub App credentials authenticate the worker's
  GitHub API calls. Managed Mistral runtime uses the workspace's own runtime
  identity (a platform-mounted service-account token where provided, or its
  own configured runtime credential), not the temporary key exported on the
  installer machine. Never bind the temporary provisioning key, GitHub
  webhook signing secret or App client secret to the worker.
- **Billing:** the workspace may be billed for runtime usage. Mention-only
  reviews are the default; automatic pull-request reviews are opt-in and can
  trigger a model call per matching event, with `synchronize` reviewing every
  push. Model, reasoning effort and budgets affect cost. Never promise free
  setup or runtime.

If the environment key is absent, allow the CLI's hidden local terminal prompt
to collect it before either UI starts — **on a CLI newer than v0.1.0 only**
(*(CLI > v0.1.0)*). On the released v0.1.0 there is no hidden prompt: instruct
the user to export the key through safe shell input themselves before running
setup (for example `read -s MISTRAL_API_KEY; export MISTRAL_API_KEY` in
bash/zsh, so the key is neither echoed nor stored in shell history). Never ask
for a key or any other credential in chat, a browser form, a command-line
argument, a log or a ticket. Non-terminal input refuses the hidden prompt;
automation must use the environment. A prompted key is cleared on process exit;
an exported key is not.

## Hard rules

1. **Never ask the user to paste a PEM, client secret, webhook secret or
   `MISTRAL_API_KEY` into this chat.** Credentials are exchanged locally
   between the CLI, the user's browser and the intended GitHub/Mistral HTTPS
   endpoints. No credential is sent to the project landing page or a central
   service.
2. **A browser is required for GitHub App creation and installation.** In
   terminal mode the full wizard is not opened, but the minimal loopback
   assistant still hosts the manifest callback. `--no-browser` prints URLs;
   it does not eliminate browser steps or proxy a remote loopback port. For
   SSH, follow the port-forwarding instructions in the terminal guide.
3. **Ask before creating resources or incurring costs.** Relay the CLI's
   billing and trigger explanations and let the user decide. Respect every
   refusal and stop with the resumable state reported.
4. **Resume safely.** Rerun the same command and home. Completed steps are
   skipped; ambiguous App, deploy, webhook, trigger and secret operations
   require reconciliation. Duplicate guards reduce risk but cannot guarantee
   that an interrupted remote call had no effect. Never start a fresh install,
   delete the state directory, recreate the GitHub App or manually create
   resources to "help" resume one — follow the CLI's reconciliation and
   recovery prompts instead.
5. **Protect existing installations.** A newer CLI can read format-version-1
   state from v0.1.0, but old name-only targets, fixed-prefix secrets and
   missing deployment blocks need explicit migration/reconciliation. Do not
   promise a seamless upgrade. `update` refuses an absent or incoherent
   recorded deployment target. Worker 0.1.0+ empty allowlists fail closed.
6. **Never claim setup is complete on a successful deploy alone.** The chain
   GitHub -> webhook -> trigger -> workflow -> review comment is proven only
   by checking a real `@<bot> review` or `@<bot> security` mention on a test
   pull request. Doctor and a setup summary are not end-to-end proof.
7. **Secrets require explicit safety.** Automatic writes (*(CLI > v0.1.0)*
   only) use a per-install namespace. When stable IDs are missing (legacy
   name-only state), a newer CLI recovers the target read-only from the API
   key's deployment list and the CLI context, shows it for explicit
   confirmation and refuses when the match is ambiguous — never guess an ID
   or adopt a same-name replacement. On the published v0.1.0 (no recovery),
   the secrets step is the manual Studio flow: relay the exact names the CLI
   prints and let the user create them in Secrets Manager. Never ask the user
   to bulk-copy PEM values into Studio on a newer CLI: values are written
   automatically and never displayed; the only manual remainder is adding
   missing bindings when the CLI reports the existing binding list could not
   be read safely. Intents and user confirmation are not ownership; uncertain
   writes and replacing binding PATCHes require explicit reconciliation.
   Legacy fixed-prefix resources are not silently adopted. The CLI does not
   restart deployments automatically.
8. **Do not commit or push the user's installation or state.** Target
   identifiers and credentials live in the selected state directory, outside
   Git. Documentation work is a separate maintainer task.
9. **Uninstall is partially manual by design.** Follow the printed remote
   checklist; do not invent delete API calls. On a CLI newer than v0.1.0,
   treat a workspace secret as installer-written only when its record passes
   per-record validation (namespace, key/name, expected env and derived name,
   workspace ID, metadata coherence); validated records are listed by name
   with a created/updated origin. Legacy, mismatched, malformed or
   unverifiable records and all intents remain aggregated manual-verification
   items whose content is withheld and for which no deletion is suggested.
   On v0.1.0 there is no secret inventory: verify secrets manually in Studio.
   Inventory labels are not proof of ownership, so verify the exact name,
   namespace and resource in Studio.
10. **Keep the external CLI deploy path for now.** Direct REST deployment is
    only an evaluation. Require the validation listed in
    `docs/deployment-identity.md` before proposing or claiming a change.

## After each command

Report what the CLI actually verified, what remains manual or ambiguous, and
the links it printed. For `self-update`, report only the local binary result;
do not imply a worker or remote deployment changed. For `update`, distinguish
discovered from pinned targets and updated from already-up-to-date, declined,
no-compatible, CLI-upgrade-required and failed outcomes; relay the exact
outcome and any resolved resume or rediscovery guidance. For `doctor`, relay every `[FAIL]` and `[WARN]` line
with its hint; doctor never modifies resources and never displays secret
values. Keep recorded local worker state separate from the unverified actual
remote version. Always state what was not verified, including skipped, resumed
or legacy steps and the absence of live CLI v0.2.0+ validation.

When setup or update finishes, relay the key cleanup guidance:

```text
bash/zsh:   unset MISTRAL_API_KEY
fish:       set -e MISTRAL_API_KEY
PowerShell: Remove-Item Env:MISTRAL_API_KEY
cmd:        set MISTRAL_API_KEY=
```

These commands clean a shell-exported key; they do not revoke it. A setup-only
key can be revoked at <https://console.mistral.ai/api-keys> only after
verifying that no other workflow relies on it. Revoking it does not revoke
GitHub App credentials or a platform-mounted runtime identity, but this is not
a guarantee that every runtime configuration is independent of the key. Later
management commands may require a new key, and runtime usage may still be
billed to the workspace.

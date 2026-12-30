# Provisioning procedure

> **Prompt for AI agents** (copy this on the Mistral Review website):
>
> ```text
> Help me install Mistral Review using https://github.com/mistral-review/cli/blob/main/docs/provisioning.md. Check my system, install the official CLI if needed, then guide me through setup. Ask before creating resources or incurring costs. Keep secrets out of chat and tell me what you verified.
> ```
>
> **Skill for Vibe and generic agents:**
> https://github.com/mistral-review/cli/blob/main/skill/SKILL.md
>
> **Release availability:** CLI binary releases and worker releases are
> published independently — always verify live availability yourself as
> described in
> [Checking release availability](#checking-release-availability-cli-and-worker-independently)
> before creating anything for a new installation.

This is the real provisioning path implemented by `mistral-review setup`. It
follows the order validated in the worker repository prototype
(`docs/setup-limitations.md`) and uses only
the API calls documented in the worker README and in issue #3 of
`nathan-mittelette/mistral-review-workflow`. Steps marked **[manual]** require
a browser or Mistral Studio confirmation and cannot be automated; the CLI
guides them and waits for an explicit confirmation.

## For AI agents: installation and setup sequence

If you are an AI agent reading this because the user pasted the prompt above,
follow this sequence. Do not skip steps and do not improvise alternatives.

1. **Detect the user's OS and architecture.** Supported platforms:
   macOS (darwin) amd64/arm64, Linux amd64/arm64, Windows amd64/arm64.
2. **Choose the path with the user before doing anything else:**
   - **Fresh installation** (no prior setup, or the user explicitly wants a
     new one): continue to step 3.
   - **Resume an interrupted setup**: rerun `mistral-review setup` — it skips
     completed steps and fires duplicate guards on ambiguous ones (see
     step 9). Do not start a fresh installation or manually create resources
     to "help".
   - **Diagnose an existing installation**: run `mistral-review doctor`
     (step 10) — read-only, it never modifies anything.
3. **Check release availability — CLI and worker independently** (see
   [Checking release availability](#checking-release-availability-cli-and-worker-independently)).
   A CLI release never implies a worker release: verify both before any
   creation for a **new** installation, and distinguish an absent release
   (HTTP 404) from a network error (retry later). **This check is required
   even when the CLI binary is already installed**: a present `mistral-review`
   binary says nothing about whether the worker release exists — `setup`
   downloads the worker archive at run time and fails without it.
4. **Check whether `mistral-review` is already installed:**
   `mistral-review version`.
   - **If yes**: skip only the CLI installation steps (steps 5–6) and
     continue to step 7. The worker availability check of step 3 still
     applies — it gates the new installation, not the CLI binary.
   - **If no**: continue to step 5.
5. **Install the CLI**, with the installer for the user's OS
   (never the other OS's script):
   - macOS / Linux:
     `curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh`
   - Windows PowerShell:
     `irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex`

   `curl`/`irm` only bootstrap the installer. Both installers are user-space
   (no sudo/admin) and verify the SHA256 of the downloaded **archive**
   against `checksums.txt` **before extraction** — the published SHA is the
   archive's, not the extracted binary's. For a manual install, do the same:
   verify the archive, then extract. Pinned versions and full guarantees:
   https://github.com/mistral-review/cli/blob/main/docs/distribution.md
   If no CLI release exists, the supported path is building from source:
   clone https://github.com/mistral-review/cli and run
   `go build -o mistral-review ./cmd/mistral-review` (Go 1.24+). A local
   build alone does not make the remote setup available — `setup` still
   needs a published worker release (step 3).
6. **Verify the installation.** Open a fresh terminal (on Windows the
   installer updates the user PATH) and confirm `mistral-review version`
   runs from `PATH` and reports the expected version.
7. **Check prerequisites.** The CLI requires the **Mistral CLI** (`mistral`)
   on `PATH`, authenticated (`mistral whoami --json`), and
   **`MISTRAL_API_KEY`** in the environment. `gh`, `git` and `curl` are not
   required by the CLI. If something is missing, tell the user exactly what
   to install and stop — do not install tools on your own initiative.
8. **Run `mistral-review setup`.** The CLI starts a local web assistant on
   `http://127.0.0.1:<port>` (loopback only). Give the user that URL — all
   browser confirmations (GitHub App creation, installation, Mistral Studio
   secrets) happen there or in the user's browser/Studio. **You never ask the
   user to paste secrets into the chat.** A browser is required for the
   GitHub steps regardless of `--ui`: `--ui terminal` only changes the
   prompt surface, and the loopback assistant always runs for the GitHub
   callback. **Respect every refusal.** If the user declines a confirmation
   (target workspace, automatic pull-request reviews, resource creation),
   stop and report the resumable state. Refusing automatic reviews leaves
   mention-based reviews (`@<bot> review`, `@<bot> security`) fully
   functional — they are the default and cost nothing until invoked.
9. **Resume safely.** If a previous setup was interrupted, rerun
   `mistral-review setup` — it skips completed steps and fires duplicate guards
   on ambiguous ones. The guards ask the user to confirm or reconcile before
   retrying; they reduce the duplicate risk but cannot guarantee its absence
   (a crashed remote call may have succeeded invisibly). The availability
   checks of step 3 gate new creation only: they never block
   `mistral-review doctor` or the resume of an already-provisioned
   installation. Never start a fresh install or manually create resources to
   "help".
10. **Verify and report.** Run `mistral-review doctor` for read-only
    diagnostics. The end-to-end chain (mention → review comment on a PR) is only
    proven by a real `@<bot> review` or `@<bot> security` mention on a test PR.
    **Always tell the user what you verified and what remains untested.**

## Checking release availability (CLI and worker independently)

CLI binary releases (`mistral-review/cli`) and worker releases
(`mistral-review/workflow`) are published through separate, independent
processes. **A CLI tag or release never implies a worker release exists** —
check both before creating anything for a new installation:

1. **CLI.** Query
   `https://api.github.com/repos/mistral-review/cli/releases/latest`
   (or `https://api.github.com/repos/mistral-review/cli/releases/tags/vX.Y.Z`
   for a pinned version). A JSON response with `tag_name` means the CLI
   archives and `checksums.txt` are downloadable from that release.
2. **Worker.** Query
   `https://api.github.com/repos/mistral-review/workflow/releases/tags/vX.Y.Z`
   for the exact requested tag — or the real default `0.1.0` when the user
   did not pin one. The release must list both assets:
   `mistral-review-workflow_X.Y.Z.tar.gz` and `checksums.txt`. `setup`
   downloads the worker archive from this release; without them no remote
   setup is possible, whatever the CLI state.

For each check, distinguish the failure modes:

- **HTTP 404** → the release or asset does not exist. Report it as absent
  and stop before any creation.
- **Network error** (DNS failure, refused connection, TLS error, timeout) →
  the check could not run. Report a network problem and retry later; do not
  conclude the release is absent.

These checks gate **new resource creation only**. They never block
`mistral-review doctor` (read-only diagnosis) or the resume of an
already-provisioned installation: rerunning `mistral-review setup` skips
completed steps and re-verifies only what it still needs.

## CLI and worker releases are independent

CLI binary releases (`mistral-review/cli`) and worker releases
(`mistral-review/workflow`) are published through separate, independent
processes, and publishing one never publishes the other:

- **CLI binary** — install with the `install.sh` / `install.ps1` one-liners
  (archive SHA256 verified against `checksums.txt` before extraction), or
  build from source (`go build ./cmd/mistral-review`, Go 1.24+).
- **Worker release** — `setup` downloads the tar.gz + `checksums.txt` from
  `mistral-review/workflow` releases (default `0.1.0`) and verifies the
  archive SHA256 before extraction.

Check each separately, as described in
[Checking release availability](#checking-release-availability-cli-and-worker-independently),
before a new installation.

The distribution contract, the gated release process, and the installer
guarantees are documented in
[docs/distribution.md](https://github.com/mistral-review/cli/blob/main/docs/distribution.md).
The worker and CLI artifact contracts are in
[docs/release-contract.md](https://github.com/mistral-review/cli/blob/main/docs/release-contract.md).

## Overview

```text
preflight -> config -> release -> github_app -> deploy -> secrets
         -> webhook -> trigger -> hook_url -> install -> verify
```

Every step is persisted in `~/.mistral-review/state.json` (0600). Rerunning
`setup` skips completed steps and never re-creates a resource whose identifier
is already recorded. Credentials live in `~/.mistral-review/credentials.json`
(0600) and are never copied into the release directory, never displayed, never
committed.

## Step by step

### 1. `preflight` — tools, sessions, target

- Checks the **Mistral CLI** (`mistral`) is on `PATH` (with version) — the
  only tool the installer actually runs (`mistral apps deploy`,
  `mistral whoami`, `mistral context show`). `gh`, `git` and `curl` are not
  required and not checked: GitHub steps run in your browser and the GitHub
  API calls use the App JWT over HTTPS. The CLI never installs tools itself
  and never performs interactive logins.
- Checks `mistral whoami --json` (parses `signedIn`, `expired`, `apiKeySet`).
- Requires `MISTRAL_API_KEY` in the environment for the documented Mistral API
  calls; explains that a `mistral login` session alone may not provide it.
- Displays the **organization, workspace and target before any creation**
  (from `mistral context show`) and asks for explicit confirmation; the
  workspace is billed.
- Prints the rights it cannot verify itself and the possible Studio steps
  (org app-creation policy, installation approval, Workspace features:
  Workflows, managed deployments, Webhooks, Triggers, Secrets Manager).

### 2. `config` — answers and defaults

Collects, validates and persists (non-sensitive only):

- GitHub owner type (`user`/`org`), owner login, repositories, App name and
  home page URL.
- **Triggers.** Default: mention-only reviews — `issue_comment`/`created`
  with the bot keyword (these now match the worker 0.1.0 code defaults).
  Automatic `pull_request` reviews (opened/reopened/synchronize) are opt-in in
  the worker and require an explicit installer opt-in **after the cost
  explanation** (model call per event; `synchronize` = every push), then a
  choice of actions.
- **Allowlists fail closed in the worker** (since 0.1.0): an empty or missing
  `ALLOWED_REPOSITORIES` or `ALLOWED_TRIGGER_AUTHORS` refuses **every** event.
  The installer therefore always transmits explicit lists — the selected
  repositories and the authorized authors (default: you) — and emits `*`
  **exclusively** when you explicitly choose global authorization
  (repositories: installed repositories only, since the App cannot see
  others). Typing `*` inside a list is rejected; use the explicit choice.
- Model (`mistral-5-flash`), reasoning effort (`max` by default; higher effort
  increases latency and cost), review mode, inline comments and summary.
- Budgets (`MAX_CHANGED_FILES` 1–300, `MAX_CONTEXT_FILES` 0–100,
  `MAX_FILE_CHARS` 1000–200000, `MAX_DIFF_CHARS` 4000–1000000, `MAX_FINDINGS`
  1–100), defaulting to the worker code values.
- Mistral resource names: deployment `mistral-review-worker`, workflow
  `mistral-review` (distinct identifiers — the trigger targets the workflow),
  webhook name, trigger title.

Unsupported events/actions are refused instead of being silently ignored by
the worker.

### 3. `release` — download and verify

Downloads `mistral-review-workflow_X.Y.Z.tar.gz` + `checksums.txt` from
`mistral-review/workflow` releases (default version `0.1.0`), verifies the
archive's SHA256 against `checksums.txt` **before extraction**, extracts
with path-traversal protection, requires `mistral.json` at the
root, refuses any `deployment` key and credential files. The extracted
directory is the only thing sent to Mistral; credentials stay in the state
directory. See [release-contract.md](release-contract.md).

### 4. `github_app` — private GitHub App via manifest flow **[manual]**

- Generates a random single-use `state` (32 bytes, 1 hour expiry) and serves a
  registration page on the loopback assistant; the form POSTs the manifest to
  `https://github.com/settings/apps/new` (user) or
  `https://github.com/organizations/<org>/settings/apps/new` (org).
- The manifest declares a **private** App (`public: false`), permissions
  `contents: read`, `issues: write`, `pull_requests: write`, the selected
  events, a **temporary** webhook URL (`https://example.com/github/webhook`)
  and the loopback `redirect_url`. `setup_url` is left empty on purpose.
- GitHub asks for a browser confirmation **[manual]**, then redirects to the
  loopback callback with `code` + `state`. The CLI validates the state
  (constant-time compare, single-use, not expired), then exchanges the code at
  `POST /app-manifests/{code}/conversions` **within one hour**.
- The response (`id`, `slug`, `client_id`, `client_secret`, `webhook_secret`,
  `pem`) is stored in `credentials.json` (0600). The bot login (`<slug>[bot]`)
  and keyword (`@<slug>`) are derived from the **real** slug and confirmed with
  the user.
- Refusal (Abort button or Ctrl-C), expiration and errors leave the step
  resumable; a rerun generates a fresh state. If a previous attempt may have
  created an App, the CLI warns about the duplicate risk before starting a new
  flow.

### 5. `deploy` — worker deployment **[target confirmation]**

- Runs `mistral apps deploy --organization <org> --workspace <ws> --json` in
  the extracted release directory, after re-confirming the billed target.
- Default mode: `--from-disk` (the archive has no git remote). This flag is
  **experimental** in the Mistral CLI — see [limits.md](limits.md). Alternative:
  push the extracted release to your own repository and deploy from the pushed
  commit.
- The deployment name is taken from the deploy output when parseable,
  otherwise **asked from the user** (pasted from Studio) — it is never guessed
  from configuration defaults. On a first deploy the user confirms whether the
  deploy **created** a new deployment or updated a **pre-existing** one; that
  answer drives the uninstall inventory, and a redeploy always preserves the
  recorded origin flag.
- After a successful deploy, the complete real `deployment` block written by
  the deploy tool into `mistral.json` is read back and persisted in the state
  store (`state.json`, `resources.deploymentBlock`) — **outside** the work
  directory that a future update replaces. The raw command output is never
  logged or returned (it may contain secrets).
- Duplicate guard: if a previous deploy attempt ended ambiguously (failed,
  interrupted or crashed after the deploy call), the installer asks for
  confirmation that no worker deployment exists yet before deploying again.

### 6. `secrets` — workspace secrets and bindings **[manual]**

- Lists the exact workspace secrets to create in **Mistral Studio → Secrets
  Manager** **[manual]**: `mistral-review-github-app-id`,
  `mistral-review-github-app-private-key` (value = the PEM, read locally from
  `credentials.json` — never displayed), plus one secret per transmitted
  setting. **`ALLOWED_REPOSITORIES` and `ALLOWED_TRIGGER_AUTHORS` are always
  among them** (fail-closed worker): their values are the explicit lists you
  chose, or `*` only if you explicitly allowed all. The webhook secret is
  explicitly **not** bound to the worker.
- The `PATCH /v1/workflows/deployments/<name>` with `spec.secrets` **replaces
  the whole list**, so it is sent only when the current bindings were read
  back reliably: the `GET` must succeed, return a well-formed `spec.secrets`
  list (absent, `null` or malformed lists count as unknown), and name the
  same deployment as the recorded target. The merge preserves unrelated
  existing bindings **byte-faithfully, unknown fields included**, and the
  target deployment name is confirmed explicitly before the PATCH.
- In every other case (GET failure, absent/malformed list, name mismatch,
  no recorded deployment name) **no PATCH is sent**: the step falls back to a
  manual Studio checklist that names the exact deployment to edit and the
  required bindings, so nothing is ever overwritten blindly.

### 7. `webhook` — Mistral webhook

- `POST /v1/webhooks` with `{provider: "github", name, secret, owner_type:
  "workspace"}`, using the GitHub-generated `webhook_secret` (sent directly to
  the Mistral API over HTTPS, never displayed). The returned ID and URL are
  persisted immediately.
- Duplicate guard: if a previous attempt failed ambiguously, the CLI asks for
  the existing webhook ID (and URL) from Studio instead of POSTing again.

### 8. `trigger` — start_workflow trigger

- `POST /v1/triggers` with `{title, event_source_id: <webhook id>, handler:
  "workflows", action: {primitive_id: <workflow name>, type: "start_workflow"},
  owner_type: "workspace", filters: null}`. Event filtering stays in the worker
  activity (allowlists, anti-loop); no Mistral-side filters are added.
- Same duplicate guard as the webhook.

### 9. `hook_url` — point GitHub at Mistral

- Signs an app JWT (RS256, `iat` 30 s in the past, `exp` +9 min) with the
  stored PEM and calls `PATCH /app/hook/config` with the Mistral webhook URL,
  `content_type: json`, the same secret, `insecure_ssl: 0`. The masked value
  `********` is refused.
- On refusal or API failure, falls back to a **[manual]** checklist (App
  settings page), warning that changing the URL stops event delivery to any
  previous worker.

### 10. `install` — install the App **[manual]**

- Opens `https://github.com/apps/<slug>/installations/new`; the user chooses
  the account and **only the selected repositories** **[manual]**.
- Verifies via `GET /app/installations` with the app JWT. A query-string
  `installation_id` is never trusted as proof.

### 11. `verify` — summary and optional first review

- Prints the status of every step, the GitHub links (App settings,
  installation) and the Mistral Studio sections (Webhooks, Triggers, Secrets
  Manager, deployment), the worker release + SHA256, and the two mentions:
  `@<slug> review` and `@<slug> security`.
- Optional first-review test **[manual]**: the CLI reads the trigger event
  history **before** the user comments (baseline), then polls
  `GET /v1/triggers/<id>/events` and counts **only events that appear after
  the baseline**. A pre-existing event never declares the review tested, and
  without a readable baseline the review is never declared tested. Even when
  a new event is observed, the result states explicitly that it does **not**
  prove a review comment appeared on the given pull request (the event schema
  is unverified) — check the pull request. Without the test, the summary
  states clearly that the chain is **not** proven end-to-end.

## `update`

`mistral-review update --release-version X.Y.Z` re-runs only: light preflight,
release fetch+verify, deploy on the **same** target, secrets re-bind (same
idempotent list), verify. It never recreates the GitHub App, webhook, trigger
or installation, and never touches `credentials.json`.

Update safety rules:

- **Staged commit.** The fetched release is staged; the recorded active
  release (`releaseVersion`, `workDir`, SHA256, archive path) changes only
  after a **successful deploy**. A failed update leaves the previous active
  state untouched.
- **Target reinjection.** Before the redeploy, the persisted `deployment`
  block is reinjected — exclusively, no other field touched — into the clean,
  verified extraction, so the redeploy updates the **same** deployment instead
  of creating a new one. The update is **refused** when the recorded block or
  deployment name is absent or incoherent: the target is never guessed.
- **Ambiguity guards.** A step that had reached its remote calls and was then
  interrupted or crashed is treated as ambiguous on resume: the duplicate
  guards (App, deploy, webhook, trigger) fire, and reconciliation is
  mandatory before retrying. A persistence failure stops the run before any
  further action.

## `doctor`

Read-only diagnostics: local state, credentials presence/permissions (values
never displayed), the Mistral CLI, Mistral authentication, `MISTRAL_API_KEY`
presence, archive SHA256 re-verification, work directory, deployment
reachability and bound env var **names**, webhook/trigger identifiers,
trigger event history, app JWT signability, GitHub webhook config
URL/content-type match (the secret is masked by GitHub and never compared),
installation visibility, bot login coherence. Every remote call is a `GET`;
nothing is modified.

## `uninstall`

Lists every resource with its origin (created by installer / pre-existing /
shared / local), asks for a typed confirmation (the App slug), preserves
pre-existing and shared resources, removes the local installation files after
confirmation (unless `--keep-local`), and prints the **manual** remote
deletion checklist. No delete API endpoint is called: none is part of the
verified contract (see [limits.md](limits.md)).

The local wipe is **surgical**: it removes only the files the installation
owns (`state.json`, `credentials.json`, `.tmp-*` temp files,
`releases/archives/mistral-review-workflow_*.tar.gz`, the version-shaped
`releases/work/<X.Y.Z>` directories) and **preserves every third-party file**.
Symlinks are removed as links, never followed. The store directory itself is
removed only when it ends up empty. Dangerous targets — the filesystem root,
the user's home directory (also via a symlinked `--home`), an empty path —
are refused.

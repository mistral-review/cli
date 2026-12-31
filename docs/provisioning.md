# Provisioning procedure

> **Prompt for AI agents** (copy this on the Mistral Review website):
>
> ```text
> Help me install Mistral Review using https://github.com/mistral-review/cli/blob/main/docs/provisioning.md. Check my system, install the official CLI if needed, then guide me through setup. Explain the Mistral login, temporary provisioning key, permissions and workspace billing before asking for confirmation. Let me choose web or terminal mode. Ask before creating resources or incurring costs. Keep secrets out of chat, use the same state directory when resuming, and tell me what you verified and what remains untested.
> ```
>
> **Skill for Vibe and generic agents:**
> <https://github.com/mistral-review/cli/blob/main/skill/SKILL.md>
>
> **Release availability:** CLI binary releases and worker releases are
> published independently. Verify both before creating anything for a new
> installation, as described below.
>
> **CLI v0.2.0:** `self-update`, worker
> discovery, `--allow-downgrade` and `version --worker` are not in published
> v0.1.0. On v0.1.0 or older, bootstrap/upgrade with the official installer and
> keep using explicit `update --release-version X.Y.Z`. Policy:
> [release-contract.md](release-contract.md#version-compatibility).

This is the procedure implemented by `mistral-review setup`. The deployment
step currently wraps the external Mistral CLI (`mistral apps deploy`); the
direct REST deployment flow is not adopted. Steps marked **[manual]** require
a browser or Mistral Studio action and wait for explicit confirmation.

## For AI agents: installation and setup sequence

If you are an AI agent reading this because the user pasted the prompt above,
follow this sequence. Do not improvise alternative provisioning logic or
create resources to work around a refusal.

1. **Detect the user's OS and architecture.** Supported CLI platforms are
   macOS (darwin) amd64/arm64, Linux amd64/arm64 and Windows amd64/arm64.
2. **Choose the path with the user before doing anything else:**
   - **Fresh installation:** continue to step 3.
   - **Resume an interrupted setup:** rerun the same `mistral-review setup`
     command with the same `--home`/`MISTRAL_REVIEW_HOME`. Completed steps are
     skipped and ambiguous steps require reconciliation. Do not start a fresh
     installation, delete the state directory, recreate the GitHub App or
     manually create resources to "help".
   - **Diagnose an existing installation:** run `mistral-review doctor`; it is
     read-only and never displays secret values.
   - **Upgrade the CLI:** on published v0.1.0 or older, use the official
     installer in step 5; in CLI v0.2.0+, `mistral-review self-update`
     (optionally `--version X.Y.Z`) replaces only the local binary and needs no
     Mistral credentials.
   - **Update the worker:** on v0.1.0, require
     `mistral-review update --release-version X.Y.Z`; in CLI v0.2.0+,
     omitting the pin discovers the newest compatible stable worker. Relay the
     installed/target versions, recorded target and billing warning, and obtain
     explicit confirmation; declining sends no deployment.
3. **Check release availability - CLI and worker independently.** A present
   CLI binary says nothing about whether the requested worker release exists.
   Distinguish HTTP 404 from an inconclusive network error. These checks gate
   new creation, not `doctor` or resume of an existing installation.
4. **Check whether the CLI is already installed:** `mistral-review version`.
   If it is present, skip only the CLI installation steps; still perform the
   worker availability check for a new installation.
5. **Install the CLI with the installer for the user's OS:**
   - macOS / Linux:
     `curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh`
   - Windows PowerShell:
     `irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex`

   Both installers are user-space and verify the downloaded **archive**
   against `checksums.txt` before extraction. They are the required bootstrap
   and upgrade path for published v0.1.0/older CLIs and the fallback when
   CLI v0.2.0+ self-update is unavailable or fails. `curl`/`irm` only bootstrap
   the installer. If no usable CLI release exists, build from source in a clone
   with Go 1.27.5+: `go build -o mistral-review ./cmd/mistral-review`. A local
   build still needs a published worker release for setup.
6. **Verify the installation.** Open a fresh terminal (the Windows installer
   updates the user `PATH`) and confirm `mistral-review version` runs from
   `PATH` and reports the expected version.
7. **Check prerequisites and explain cost before setup.** Require the Mistral
   CLI on `PATH`, an authenticated `mistral login` session, and a temporary
   `MISTRAL_API_KEY` for the same target workspace. Create a key at
   <https://console.mistral.ai/api-keys>. Explain the Developer workspace role
   required for documented secret writes, the other management/feature
   permissions that must be verified live, GitHub App creation/installation
   rights, and the fact that preflight cannot prove every permission.
   Explain workspace billing and automatic-review costs before asking for
   consent. `gh`, `git` and `curl` are not required by the CLI itself.

   **Version gate — hidden key prompt (CLI > v0.1.0):** on a CLI newer than
   the published v0.1.0, an absent key can be collected once through the
   hidden local terminal prompt before either UI starts. On the released
   **v0.1.0** there is no hidden prompt: instruct the user to provide the key
   through safe shell input themselves (for example
   `read -s MISTRAL_API_KEY; export MISTRAL_API_KEY` in bash/zsh, so the key
   is neither echoed nor stored in shell history) before running setup. Never
   ask for the key in chat, a browser form or a command-line argument.
8. **Choose the interaction mode and run setup:**
   - `mistral-review setup` - web wizard (default).
   - `mistral-review setup --ui terminal` - terminal prompts.
   - `mistral-review setup --ui terminal --no-browser` - copyable URLs without
     automatic browser opening, useful when appropriate over SSH.

   **Version note — prefer `--ui terminal` on the released v0.1.0:** the web
   wizard experience described in this guide (setup briefing, stage indicator,
   recovery and closing pages) matches CLI builds newer than the published
   **v0.1.0**. On v0.1.0, prefer `--ui terminal` and provide `MISTRAL_API_KEY`
   through safe shell input (see step 7); the terminal flow and the manual
   Studio steps are identical across versions.

   The loopback assistant always runs for the GitHub manifest callback. A
   browser is still required for GitHub App creation/installation and any
   manual Studio action. `--no-browser` does not proxy a remote loopback port;
   see [terminal.md](terminal.md#ssh-and-remote-terminals). Never ask the user
   to paste secrets into chat or a browser form.
9. **Resume safely.** Rerun the same command and home after interruption.
   Duplicate guards and per-operation intents reduce risk but cannot prove
   that a crashed remote call had no effect. Follow the reconciliation prompt
   instead of retrying a billable or destructive action automatically, and
   never delete the state directory or recreate the GitHub App/deployment to
   work around a refusal.

   **Transient DNS glitches** (`lookup api.mistral.ai: no such host`,
   `lookup api.github.com: no such host`) are retried automatically: a DNS
   failure happens before any byte is sent, so the installer retries it up to
   3 times with a short cancellable backoff — safe even for writes. Any
   other transport error (timeout, connection reset) is ambiguous and is
   NEVER replayed. If DNS keeps failing, the run stops with a concise
   network-specific error (never a credential blame or a manual-URL
   detour); fix the connection and rerun the same command — completed steps
   are skipped and the failed step retries safely.
10. **Verify and report.** Run `mistral-review doctor` for read-only
    diagnostics. The end-to-end chain is proven only by checking that a real
    `@<bot> review` or `@<bot> security` mention produced a review comment on
    a test pull request. Always state what was verified, what remained manual,
    and what was not tested.

## Checking release availability (CLI and worker independently)

CLI binary releases (`mistral-review/cli`) and worker releases
(`mistral-review/workflow`) use separate release processes. Publishing one
never publishes the other. These manual checks remain the bootstrap path for a
new setup and for published v0.1.0, whose `update` requires an explicit pin;
CLI v0.2.0+ can instead let `update` discover a compatible worker
itself — do not substitute an arbitrary "latest" tag when discovery refuses a
release or the network check is inconclusive.

1. **CLI.** Query
   `https://api.github.com/repos/mistral-review/cli/releases/latest`, or
   `https://api.github.com/repos/mistral-review/cli/releases/tags/vX.Y.Z` for
   a pinned version. Confirm that the release lists the expected
   `mistral-review_X.Y.Z_<os>_<arch>` archive (`.zip` on Windows) and
   `checksums.txt`; a `tag_name` alone is not proof that the needed assets are
   present.
2. **Worker.** For setup or an explicit pin, query
   `https://api.github.com/repos/mistral-review/workflow/releases/tags/vX.Y.Z`
   for the exact requested tag, or the setup default `0.1.0`. The release must
   list both `mistral-review-workflow_X.Y.Z.tar.gz` and `checksums.txt`.
   `setup` and `update` download the worker archive from this release and
   verify its SHA256 before extraction. In CLI v0.2.0+, an explicit pin
   also needs the compatibility policy under [`update`](#update); discovery
   checks the official release list and those rules for you.

For each check:

- **HTTP 404** means the release or asset was not found. Report it as absent
  and stop before creation.
- **A network error, rate limit, TLS failure or timeout** means the check was
  inconclusive. Report that distinction and retry later; do not call the
  release absent.

These checks never block `mistral-review doctor` or resumption of an
already-provisioned installation. The distribution and artifact contracts are
in [distribution.md](distribution.md) and
[release-contract.md](release-contract.md).

## Overview

```text
preflight -> config -> release -> github_app -> deploy -> secrets
         -> webhook -> trigger -> hook_url -> install -> verify
```

Every step is persisted in the selected state directory's `state.json`
(default `~/.mistral-review/state.json`, mode 0600). Rerunning `setup` skips
completed steps and does not intentionally recreate a resource whose
identifier is already recorded. Credentials live in the OS credential vault
(macOS Keychain, Windows Credential Manager, Linux Secret Service) scoped to
a random per-installation ID, or in `vault-credentials.json` in the same
protected directory when the explicit file backend is selected. They are
never copied into the release directory, displayed or committed.

## Web assistant experience

> **Version gate (CLI > v0.1.0):** this section describes the web assistant of
> CLI builds newer than the published **v0.1.0** (setup briefing, stage
> indicator, recovery and closing pages). The released v0.1.0 web assistant is
> simpler; on v0.1.0 prefer `--ui terminal` (see step 8) rather than expecting
> the experience documented here.

The web wizard is a guided interface over the same engine, not a second
installer:

- The welcome screen explains what will be created, the two Mistral
  authentication mechanisms, runtime credentials, required permissions and
  billing before the first confirmation.
- A persistent indicator groups the 11 engine steps into eight user-facing
  stages: Preflight, Configuration, GitHub App, Deployment, Secrets, Webhook &
  trigger, Installation and Verification. It shows completed/current/upcoming
  and error states and distinguishes presentation labels such as **You** and
  **Automatic**. A manual Studio fallback can still require user action; a
  label is not proof that a remote operation succeeded.
- Prompts use native HTML forms with explicit Confirm/Refuse or manual-action
  controls. Idle and waiting pages refresh same-origin status every 10 seconds
  without JavaScript; pending prompts and final pages do not auto-refresh.
  Long operations show elapsed time, and diagnostics are in a collapsible log
  rather than the primary interface.
- Embedded same-origin CSS, fonts and artwork keep the binary self-contained;
  there are no trackers, external font/CDN dependencies or JavaScript requirements.
  The layout includes responsive, keyboard-focus and reduced-motion styling.
  Real browser, mobile and screen-reader validation remains a separate check.
- The final page provides the setup result, first-review guidance, resume,
  doctor and uninstall commands, and credential-cleanup reminders. On an
  interactive web run it remains available for a bounded period or until the
  user closes it; terminal and automation runs close the assistant immediately.
  A final page is not end-to-end proof: check a real pull-request review.

For **CLI v0.2.0+** worker updates, `mistral-review update --ui web` uses this
same assistant: the page shows the recorded installed version, resolved target,
recorded deployment target and billing warning, then waits for explicit
confirmation; non-deploy outcomes deploy nothing, and the resume command
contains the **resolved** version so retrying cannot discover a different
target. `self-update` is terminal-only; published v0.1.0 has neither discovery
nor self-update.

The form token, Origin, Host and prompt-ID protections are described in
[security.md](security.md). The terminal alternative and SSH requirements are
in [terminal.md](terminal.md).

## Step by step

### 1. `preflight` - tools, sessions, target and rights

- Checks the **Mistral CLI** on `PATH`, its version, `mistral whoami --json`,
  and the deploy flags exposed by `mistral apps deploy --help`. Unreadable
  help is reported as unverified, not as proof that a flag is missing.
- Requires `MISTRAL_API_KEY` for management API calls. On a CLI newer than
  the published v0.1.0, the entrypoint can collect an absent key through a
  hidden local terminal prompt before either UI starts; non-terminal input
  refuses that prompt and gives environment guidance. On v0.1.0 the key must
  already be exported in the environment (safe shell input, see step 7).
- Resolves the CLI session target and the API key workspace when live sources
  provide stable IDs. The key belongs to one workspace; the CLI session and
  the key must identify the same workspace before resources are created.
  Verified mismatches stop with a concrete remedy. Unverifiable sources are
  reported as such, never replaced with a guessed ID.
- Displays the organization, workspace and billing warning before creation,
  then asks for explicit target confirmation. It revalidates the target before
  the GitHub App step and again before deployment.
- Prints rights that cannot be proven locally: GitHub App creation and
  installation approval, Workflows, managed deployments, Webhooks, Triggers,
  Secrets Manager, and the permissions required by each management call. The
  documented workspace-secret write requires the Developer workspace role;
  no single role is assumed to prove every other permission.

### 2. `config` - answers, allowlists and review cost

Collects, validates and persists non-sensitive answers:

- GitHub owner type (`user`/`org`), owner login, repositories, App name and
  home page URL.
- **Triggers.** The default is mention-only `issue_comment`/`created` reviews.
  Automatic `pull_request` reviews (`opened`, `reopened`, `synchronize`) are
  opt-in only after the cost explanation. `synchronize` can review every push;
  model choice, reasoning effort and budgets affect latency and cost.
- **Fail-closed allowlists.** Worker 0.1.0+ refuses every event while
  `ALLOWED_REPOSITORIES` or `ALLOWED_TRIGGER_AUTHORS` is empty. The installer
  transmits explicit selected repositories and authorized authors, or `*`
  only after an explicit global-authorization choice. Repository `*` covers
  installed repositories only. Typing `*` inside a list is rejected.
- Model (`mistral-5-flash`), reasoning effort (`max` by default), review mode,
  inline comments, summary and validated budget ranges.
- Mistral resource names: deployment `mistral-review-worker`, workflow
  `mistral-review` (distinct identifiers; the trigger targets the workflow),
  webhook name and trigger title.

Unsupported events/actions and invalid budgets are refused rather than
silently ignored.

### 3. `release` - download and verify

Downloads `mistral-review-workflow_X.Y.Z.tar.gz` and `checksums.txt` from
`mistral-review/workflow` releases (default `0.1.0`). It verifies the archive
SHA256 before extraction, protects against path traversal and unsafe entries,
requires root `mistral.json` with `kind: "app"`, refuses any `deployment` key
and credential-like files, and keeps credentials outside the extracted
directory. See [release-contract.md](release-contract.md).

### 4. `github_app` - private GitHub App via manifest flow **[manual]**

- Generates a random single-use callback `state` with a one-hour expiry and
  serves a registration page on the loopback assistant. The form posts the
  manifest to GitHub's user or organization App-creation URL.
- The manifest declares a **private** App, `contents: read`, `issues: write`,
  `pull_requests: write`, the selected events, a temporary webhook URL and the
  loopback redirect URL. `setup_url` is intentionally empty.
- GitHub asks for browser confirmation. The callback state is validated with
  a constant-time comparison, expiry check and single-use delivery before the
  temporary code is exchanged at `POST /app-manifests/{code}/conversions`
  within one hour.
- The returned App ID, slug, client ID/secret, webhook secret and PEM are
  stored only in the protected local credentials file. The bot login and
  mention keyword are derived from the real slug and confirmed with the user.
- **Optional branding (manual).** GitHub's manifest flow and REST API have no
  supported logo upload, so the CLI only prints a concise pointer after App
  creation: the App settings page for the actual slug and owner (user Apps
  under `/settings/apps/<slug>`, organization Apps under
  `/organizations/<org>/settings/apps/<slug>`) and the verified logo file
  `https://raw.githubusercontent.com/mistral-review/.github/main/profile/assets/logo.png`.
  Uploading the logo there is optional, manual, never auto-opened, and needs
  no extra permission.
- Abort, expiration and errors leave the step resumable. A rerun generates a
  fresh state. If a previous attempt may have created an App, the CLI warns
  about the duplicate risk before starting another flow.

### 5. `deploy` - worker deployment **[target confirmation]**

- Runs `mistral apps deploy --organization <org> --workspace <workspace>
  --json` in the extracted release directory after re-confirming the billed
  target. Stable IDs are passed when confirmed; display names are only a
  fallback.
- Default mode is `--from-disk`, which is **experimental** in the external
  Mistral CLI. If it fails, the documented alternative is to push the
  extracted release to your own repository and deploy from the pushed commit;
  the CLI does not perform that alternative automatically.
- Before deployment, the CLI lists visible deployments when the API is
  reachable. Same-name pre-existing deployments are shown as candidates and
  require explicit confirmation before an update. After deployment, it
  reconciles by exact stable ID first, then exact name, and derives created /
  updated / pre-existing origin from the before/after snapshots.
- Duplicate names, a vanished recorded ID, an unreadable API or a nameless
  result can leave identity ambiguous. The CLI shows verified candidates or
  retains an explicit fallback prompt; it never adopts a deployment solely
  because of a name or timestamp and never blindly retries a billable deploy.
- The complete valid `deployment` block written by the deploy tool into
  `mistral.json` is persisted outside the replaceable work directory for a
  later update. A missing or incoherent block is warned about and makes a
  future update refuse to guess the target.
- Stdout and stderr are captured separately. Structured errors expose only
  allowlisted, bounded fields (`error.code`, `error.exitCode`, `error.message`);
  raw subprocess output and error bodies are withheld because they may contain
  secrets. Exit code 7 alone is not treated as proof of a particular cause.

The external CLI remains in use. The direct REST alternative and its required
validation are documented in [deployment-identity.md](deployment-identity.md).

### 6. `secrets` - workspace secrets and bindings

> **Version gate — automatic secrets (CLI > v0.1.0):** the automatic
> namespaced flow and the resume identity recovery below require a CLI newer
> than the published **v0.1.0**. On the published v0.1.0 the secrets step is
> the manual Studio flow only: the CLI prints the exact secret names and you
> create them in Secrets Manager yourself.

The secrets step always resolves and verifies the target identity itself
before any write:

- **Confirmed stable workspace:** when `state.WorkspaceID` is present, the
  recorded deployment-workspace ID must agree; a conflict stops before any
  write. The fresh key-scoped deployments list and detail read re-verify the
  recorded deployment ID and exact name.
- **Missing stable IDs (legacy name-only state):** the step recovers the
  stable target with read-only calls — the API key's cursor-paginated
  deployment list (envelope `workspace_id`), a fresh managed deployment
  detail and, when available, the Mistral CLI context. Every saved workspace
  identifier is checked as evidence; a contradiction stops before any
  candidate is shown. A single unambiguous match is displayed for explicit
  confirmation and persisted only after consent — no redeploy and no GitHub
  App creation are performed. An adopted already-existing remote deployment
  is recorded as pre-existing, and both sides are re-read before any PUT or
  PATCH.
- **Refusal when ambiguous:** duplicate deployment names, a saved deployment
  ID absent from the fresh list, an ID without its recorded name,
  contradictory saved workspace IDs or a CLI-context/API-key workspace
  mismatch all stop the run with a remediation message. The CLI never guesses
  a workspace ID, silently switches workspaces or adopts a same-name
  replacement. If you already created resources manually in Studio, reconcile
  the exact names, bindings and state there first; exact-match namespaced
  bindings without an ownership record are refused for silent adoption.

The automatic flow:

1. Generates and persists a per-install 128-bit random namespace before any
   remote write. Names have the form
   `mistral-review-<32-lowercase-hex>-<lowercase-env-var-with-dashes>`.
   For example, namespace `0123456789abcdef0123456789abcdef` and `GITHUB_APP_ID`
   produce
   `mistral-review-0123456789abcdef0123456789abcdef-github-app-id`.
2. Builds required values from the validated configuration and local GitHub
   App credentials. This includes the App ID, multiline PEM, mandatory
   allowlists and non-default worker settings. The temporary provisioning key,
   GitHub webhook signing secret and App client secret are refused as desired
   worker values; the webhook secret is used only for GitHub/Mistral webhook
   authentication.
3. Asks for explicit confirmation of the exact names before creating secrets,
   and separately before creating new versions or replacing bindings. Writing
   an existing name creates a new version upstream; a running worker keeps the
   value it started with until restart. The CLI does not restart deployments
   automatically.
4. Writes values directly over HTTPS with
   `PUT /v1/secrets/workspaces/{workspace_id}/{name}` and JSON body
   `{"value":"..."}`. Multiline PEM values are JSON-encoded, never passed
   through shell arguments, URLs, logs, state or archives. The documented
   endpoint requires the Developer workspace role. Values are write-only; no
   undocumented list/read endpoint is invented.
5. Persists a non-sensitive intent before each PUT and records successful
   operations separately. Transport errors, interruptions, timeouts, 408, 429
   and 5xx outcomes are uncertain and require explicit per-secret
   reconciliation before one retry. A definite rejection is not ownership.
   Confirmation alone never marks a secret owned.
6. Reads the target deployment and uses read-merge-write for
   `PATCH /v1/workflows/deployments/<name>` only when the exact target name and
   a well-formed current `spec.secrets` list are available. Unrelated bindings
   and unknown fields are preserved. A replacing PATCH is not sent when the
   current list is unknown or a collision/legacy reference is detected.
7. Persists a binding intent before the PATCH and requires a complete
   post-PATCH read-back before recording the result as verified. An ambiguous
   PATCH requires a fresh read-back and explicit reconciliation; a matching
   read-back can be recorded without a duplicate PATCH only after confirmation.

If a value write succeeds but bindings cannot be read safely, only the binding
portion falls back to a manual Studio checklist; the CLI does not claim the
binding is verified. See [workspace-secrets.md](workspace-secrets.md) for the
ownership model, legacy migration and validation limits.

### 7. `webhook` - Mistral webhook

- After explicit confirmation, calls `POST /v1/webhooks` with
  `{provider: "github", name, secret, owner_type: "workspace"}`, using the
  GitHub-generated webhook secret directly over HTTPS. The returned ID and URL
  are persisted immediately; an absent URL requires a manual Studio lookup.
- An ambiguous previous attempt asks for the existing webhook ID and URL
  instead of blindly POSTing a duplicate.

### 8. `trigger` - start_workflow trigger

- After explicit confirmation, calls `POST /v1/triggers` with the webhook ID,
  `handler: "workflows"`, and a `start_workflow` action targeting the workflow
  name, not the deployment name. Event filtering remains in the worker
  (allowlists and anti-loop); no unverified Mistral-side filters are added.
- An ambiguous previous attempt asks for the existing trigger ID before any
  retry.

### 9. `hook_url` - point GitHub at Mistral

- Signs an App JWT (RS256, bounded lifetime) with the stored PEM and, after
  confirmation, calls `PATCH /app/hook/config` with the Mistral webhook URL,
  `content_type: json`, the same secret and `insecure_ssl: 0`. A masked secret
  value is refused.
- On refusal or API failure, provides a **[manual]** App-settings checklist.
  Changing the URL can stop delivery to a previous worker, so the warning must
  be read before confirmation.

### 10. `install` - install the App **[manual]**

- Opens `https://github.com/apps/<slug>/installations/new` in the browser
  BEFORE waiting for the user (once; `--no-browser` skips the open and the
  copyable link remains). At the terminal prompt, `o` + Enter re-opens the
  page without confirming; Enter confirms, `abort` stops, and unrelated text
  is rejected rather than silently confirmed.
- The user chooses the account and only the selected repositories.
- Verifies via `GET /app/installations` with the App JWT when possible. A
  query-string `installation_id` is never trusted as proof; if the API cannot
  verify it, the CLI provides a manual verification path.

### 11. `verify` - summary and optional first review

- Prints every step status, GitHub App/installation links, Mistral Studio
  sections, worker release and SHA256, and the mentions `@<slug> review` and
  `@<slug> security`.
- Optional first-review testing takes a baseline of trigger events before the
  user comments, then polls `GET /v1/triggers/<id>/events`. Only new events
  count. Without a readable baseline, or without a new event, the review is
  not declared tested. Even a new event does not prove that a review comment
  appeared on the supplied pull request; check the pull request itself.
- Without that real check, report the chain as unproven. A setup summary,
  successful deploy or doctor result is not end-to-end evidence.

## `update`

> **Release gate:** published v0.1.0 requires
> `mistral-review update --release-version X.Y.Z` and uses the official
> installer for CLI upgrades. Discovery, `--allow-downgrade`, `self-update` and
> `version --worker` exist only in a CLI release that includes CLI v0.2.0+ (none
> published yet).

Update requires an existing eligible installation. It defaults to the terminal
UI; `--ui web` uses the loopback assistant over the same engine and state. It
runs light preflight, release fetch/verification, deploy on the same target,
secrets re-application and verification. `--from-disk` remains the default and
is experimental in the external Mistral CLI; the manual pushed-commit fallback
in the deploy step is unchanged. Update does not recreate the GitHub App,
webhook, trigger or installation and does not intentionally touch the
credential vault entries or `vault-credentials.json`.

```bash
# CLI v0.2.0+: discover the newest compatible stable worker; terminal (default)
mistral-review update

# CLI v0.2.0+: the same discovery/plan/consent flow in the web assistant
mistral-review update --ui web

# explicit worker target (the only form on published v0.1.0)
mistral-review update --release-version 0.1.1
mistral-review update --ui web --release-version 0.1.1

# CLI v0.2.0+: explicit older worker; separate opt-in, not a policy bypass
mistral-review update --release-version 0.1.0 --allow-downgrade
```

The version numbers are syntax examples, not evidence that those releases exist
or are compatible. Worker update needs the usual Mistral login session and
provisioning key; CLI `self-update` is the separate credential-free local
operation (see
[release-contract.md](release-contract.md#cli-self-update-cli-v020)).

### Discovery versus an explicit worker pin

- **No `--release-version` (CLI v0.2.0+):** discovery considers only official
  `mistral-review/workflow` published stable releases with the versioned worker
  archive and `checksums.txt`; it selects the newest **compatible** release and
  never downgrades.
- **Explicit `--release-version X.Y.Z`:** the requested target and existing
  resume behavior are preserved under the same policy; pinning does not bypass
  it.
- **Compatibility (fail-closed):** worker `0.1.0` is the reviewed baseline;
  later versions need a reviewed entry in the running CLI or a valid satisfied
  `minimum-cli-version: X.Y.Z` marker. Missing, malformed or duplicate metadata
  is refused; a `dev`/unknown CLI cannot bypass a declared minimum. If a newer
  worker requires a newer CLI, upgrade the CLI first, then rerun `update`.
- **Downgrades:** an explicit older pin is refused unless `--allow-downgrade`
  is also present; the flag never applies to discovery or bypasses checks.

Full policy: [release-contract.md](release-contract.md#version-compatibility).

### Plan, consent and update safety

Before deployment, terminal and web modes show the recorded installed worker
version, the discovered or pinned target, the recorded deployment target and
the billing warning; the engine revalidates the target and asks for the normal
explicit billed-deploy confirmation. Declining sends no deployment, and
discovery alone never authorizes an unattended remote deploy. A clean refusal
before any remote write restores the prior completed steps and clears the
pending target, so a bare `update` can rediscover or a different explicit pin
can be chosen. Refusals on preserved ambiguous or post-write resumes keep their
target and reconciliation guards instead.

Update safety rules:

- **Staged commit.** The fetched release is staged; the recorded active
  release changes only after a successful deploy. A failed update leaves the
  previous active release recorded.
- **Target reinjection.** The persisted valid `deployment` block is reinjected
  exclusively into the clean extraction so the redeploy targets the same
  deployment. Update refuses an absent, invalid or incoherent block or name.
- **Secret safety.** Required bindings are re-applied through the same
  namespaced ownership, confirmation, intent and read-back checks. Existing
  App/config/webhook/trigger identities are preserved; a changed secret value
  still requires explicit confirmation and may require a manual restart.
- **Pending-target resume (CLI v0.2.0+).** An interrupted update with preserved
  remote or post-write evidence records its target separately from the active
  version. Reuse the same `--home`/`MISTRAL_REVIEW_HOME` and rerun the printed
  pinned command; omitting the pin resumes that recorded target rather than
  discovering a newer one, and a different pin is refused. A clean pre-mutation
  refusal is not such an interruption: its target is cleared and its prior
  completed steps are restored.
- **Ambiguity guards.** A step that reached remote calls and then failed or
  was interrupted is ambiguous on resume. Reconciliation is mandatory before
  retrying; a persistence failure stops the run before further action. If no
  pending target was recorded, do not guess one from a newer release.

### Outcome and recovery examples

| Reported outcome | What it means | Action |
| --- | --- | --- |
| Already up to date | No newer compatible stable worker was selected | No redeploy. Inspect `version --worker` (CLI v0.2.0+) or doctor; verify the actual remote version in Studio. |
| Declined confirmation | You refused the billed deploy | No new deployment was made. After a clean pre-mutation refusal, rerun bare `update` to rediscover or pass a different pin; preserved ambiguous/post-write targets require the printed resume and reconciliation guidance. |
| CLI upgrade required | The candidate declares an unsatisfied or unverifiable minimum CLI | Upgrade the CLI (`self-update` in CLI v0.2.0+, else the installer), then rerun `mistral-review update`; do not pin around the requirement. |
| No compatible release / malformed or missing metadata | Compatibility cannot be proven | Do not assume `0.1.x` compatibility; choose a baseline/reviewed/satisfied-marker release or upgrade the CLI. |
| Network or release-metadata error | Discovery was inconclusive, not proof of absence | Fix connectivity/rate limiting and rerun the same command; do not substitute an arbitrary tag. |
| Checksum/archive verification failure | Integrity or archive contract failed | Nothing is extracted; the previous active release remains recorded. Do not bypass SHA256 or safety scans. |
| Ambiguous target or remote outcome | A previous remote call may have applied | Stop. Reconcile Studio > Deployments/Secrets and local state, then use the printed pinned resume command on the same home; never recreate resources to work around the guard. |

For v0.1.0 and other legacy installations, an old state file can be readable
while still lacking the stable IDs or deployment block required for a safe
automatic update. Follow the guarded migration rules in
[release-contract.md](release-contract.md#reading-and-migrating-v010-installations)
rather than guessing a billable target. No live discovered-update journey is
claimed by these examples; see [limits.md](limits.md).

## `doctor`

`mistral-review version` prints only the local CLI binary version. In CLI v0.2.0+
releases, `mistral-review version --worker` also prints the worker version
**recorded in local state** and any interrupted target with its pinned resume
command. Neither output verifies the actual remote deployment version: the
documented Mistral deployment API does not expose it, so doctor marks the remote
version **unverified** and points to Mistral Studio > Deployments for manual
confirmation.

Read-only diagnostics cover local state and credential presence/permissions
(values never displayed), the Mistral CLI and authentication, API-key
presence, archive SHA256, work directory, deployment reachability and bound
environment-variable **names**, webhook/trigger identifiers and event history,
App JWT signability, GitHub webhook configuration, installation visibility,
bot login coherence, stable target/deployment identity, and workspace-secret
metadata.

For workspace-secret metadata, doctor claims ownership only for records that
pass per-record validation: the record namespace against the installation
namespace, the map key against the recorded name, the expected env var and its
derived name, the workspace ID against the confirmed workspace, and metadata
coherence. Validated records are counted with a created/updated distinction
and the full (non-secret) namespace is displayed; legacy, mismatched,
malformed or unverifiable records are reported as ambiguous **without echoing
their content**, and uncertain, in-progress or rejected intents are reported
by status only. Doctor reports name-only/legacy recordings, cross-workspace
mismatches, corrupt metadata, uncertain or rejected write intents, and
unverified binding records as warnings or failures with hints. Every remote
call is a `GET`; nothing is modified. It does not display secret values or
prove end-to-end review delivery.

> **Version gate (CLI > v0.1.0):** the workspace-secret metadata checks and
> stable target/deployment identity checks require a CLI newer than the
> published **v0.1.0**. On v0.1.0, doctor covers the local and GitHub-side
> checks only; verify secrets and identities manually in Studio.

## `uninstall`

Lists resources with their origin (created by installer / pre-existing /
shared / ambiguous / local), asks for typed confirmation (the App slug), and
preserves pre-existing and shared resources. `--yes` skips the typed
confirmation; `--keep-local` retains local state.

For namespaced automatic secrets, the ownership model claims a secret only
when its record passes the same per-record validation doctor uses (namespace,
key/name, expected env and derived name, workspace ID, metadata coherence).
Validated records are listed by name with a **created** or **updated** origin
(an update is a new version of an installer-owned name, never mislabeled as a
creation). Write/binding intents and legacy, mismatched, malformed or
unverifiable records are aggregated as ambiguous manual-verification items
**without their content**, and no deletion is suggested for them; they are
never automatically adopted or deleted. Inventory labels are not proof of
ownership: verify the exact name, namespace and resource in Studio. Remote
deletion remains a **manual** GitHub/Studio checklist; no delete API endpoint
is called.

> **Version gate (CLI > v0.1.0):** the namespaced secret inventory requires a
> CLI newer than the published **v0.1.0**. On v0.1.0, uninstall lists the
> other resources and the local wipe only; verify secrets manually in Studio.

Local wiping is surgical: it removes only installer-named state, credentials,
temporary files, downloaded worker archives and version-shaped work
directories. Third-party files and symlink targets are preserved, and dangerous
store paths (empty path, filesystem root, home directory or symlinked home)
are refused. The store directory itself is removed only when empty.

## Key cleanup and SSH

The entrypoint prints cleanup commands after setup/update. For a key exported
in your shell:

```text
bash/zsh:   unset MISTRAL_API_KEY
fish:       set -e MISTRAL_API_KEY
PowerShell: Remove-Item Env:MISTRAL_API_KEY
cmd:        set MISTRAL_API_KEY=
```

These commands do not revoke the key. Revoke a setup-only key at
<https://console.mistral.ai/api-keys> only after verifying that no other
workflow relies on it. Revoking it does not revoke GitHub App credentials or a
platform-mounted runtime identity, but every runtime configuration must still
be checked for independence. Later management commands may require a new key,
and runtime usage may still be billed. See [terminal.md](terminal.md) for hidden
prompt behavior, supported shells and SSH port-forwarding requirements.

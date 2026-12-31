# mistral-review CLI

Local installer for the **Mistral Review** worker: a GitHub App and a Mistral
Workflows app that reviews pull requests on your own GitHub account and in
your own Mistral workspace. The CLI runs on your machine during installation;
the worker runs on Mistral afterwards.

> **Release availability:** published **v0.1.0** predates the CLI v0.2.0+
> behaviors marked below — `self-update`, worker discovery when `update` omits
> `--release-version`, `--allow-downgrade`, `version --worker`. They are
> introduced in CLI v0.2.0. On v0.1.0 or
> older, bootstrap/upgrade with the official installer and keep passing an
> explicit `update --release-version X.Y.Z`. Policy:
> [docs/release-contract.md](docs/release-contract.md#version-compatibility).

```text
mistral-review setup      guided provisioning (web by default, terminal available)
mistral-review self-update  upgrade the local CLI binary (CLI v0.2.0+ only)
mistral-review update     discover a compatible worker or redeploy an explicit release
mistral-review doctor     read-only diagnostics; never displays secrets or modifies resources
mistral-review uninstall  inventory, confirmation, local cleanup and a manual remote checklist
mistral-review version [--worker]  print the CLI and optionally recorded worker version
```

The deployment step currently uses the external **Mistral CLI** (
`mistral apps deploy`). The direct Mistral REST deployment flow is evaluated
as a possible future simplification, but is not implemented or validated here.
See [docs/deployment-identity.md](docs/deployment-identity.md).

## Install the CLI

Prebuilt CLI binaries are published on GitHub Releases for macOS, Linux and
Windows (amd64 / arm64). The installers are user-space: no sudo or
administrator rights are required. They verify the downloaded archive's
SHA256 against the release's `checksums.txt` before extraction and do not
replace an existing installation when verification or installation fails.

### macOS / Linux

```bash
# latest stable CLI release
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh

# pinned CLI release
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | MISTRAL_REVIEW_VERSION=1.2.3 sh
```

The installer uses `~/.local/bin` by default and prints the exact `PATH` line
to add when that directory is not already on `PATH`; it does not modify your
dotfiles.

### Windows (PowerShell)

```powershell
# latest stable CLI release
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex

# pinned CLI release
$env:MISTRAL_REVIEW_VERSION = "1.2.3"
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
```

The installer uses `%LOCALAPPDATA%\Programs\mistral-review` and appends it to
the **user** `PATH` unless `-NoPathUpdate` is passed. Restart the terminal
afterwards.

Published v0.1.0 predates `self-update`: rerun the appropriate installer above
to bootstrap or upgrade that binary. The installer remains the fallback for
older CLIs, development builds and unsupported platforms; `self-update` (CLI v0.2.0+ only) replaces just the running CLI binary, never the worker.

CLI and worker releases are independent. Installing or upgrading the CLI does
not publish or upgrade the worker. Before a new installation, verify both the
CLI release you intend to use and the requested worker release (setup still
defaults to worker `0.1.0`). See [docs/distribution.md](docs/distribution.md),
[docs/release-contract.md](docs/release-contract.md), and
[docs/provisioning.md](docs/provisioning.md#checking-release-availability-cli-and-worker-independently).
To build the CLI from source instead, use Go 1.27.5 or newer:

```bash
go build -o mistral-review ./cmd/mistral-review
```

## Before setup: authentication, permissions and cost

Setup needs two different Mistral credentials, plus separate runtime
credentials:

1. **Mistral CLI login session.** Install `mistral` on `PATH` and authenticate
   with `mistral login`. The session selects the organization/workspace and
   runs `mistral apps deploy`. The CLI checks the required deploy flags when
   the installed CLI's help output exposes them.
2. **Temporary provisioning API key.** `MISTRAL_API_KEY` authorizes the
   installer's Mistral management calls, including deployment reads/bindings,
   webhooks, triggers and workspace-secret writes. Create a key for the same
   workspace at <https://console.mistral.ai/api-keys>. That URL was reachable
   and redirected to Mistral login when checked; this does not prove that a
   particular key has every required scope.
3. **Runtime credentials.** GitHub App credentials authenticate the worker's
   GitHub API calls. Managed Mistral runtime uses the workspace's own runtime
   identity (a platform-mounted service-account token where provided, or its
   own configured runtime credential), not the temporary key exported on the
   installer machine. The CLI does not intentionally write that provisioning
   key to the worker environment or workspace-secret bindings.

The key needs the permissions required by each management operation. The
documented workspace-secret write endpoint requires the **Developer workspace
role**; do not assume that this role alone proves access to every webhook,
trigger, deployment or feature. The target workspace must also provide the
features used by the installer: Workflows, managed deployments, Webhooks,
Triggers and Secrets Manager. Preflight can report concrete authentication or
permission failures when an API returns them, but it cannot prove every live
permission or feature in advance.

GitHub steps require permission to create a private GitHub App and install it
on the selected repositories. For an organization, an owner may need to allow
App creation or approve the installation. `gh`, `git` and `curl` are not
required by the CLI itself; `curl` or `irm` is only used to bootstrap the
installer, and the Mistral CLI has its own installation requirements.

**Billing and review costs are shown before setup and again before relevant
confirmations.** The target workspace may be billed for Mistral runtime usage.
Mention-only reviews are the default and incur model calls when an authorized
author explicitly invokes the bot; automatic pull-request reviews are opt-in.
Automatic `opened`, `reopened` and especially `synchronize` triggers can cause
one model call per matching event, with `synchronize` reviewing every push.
Model choice, reasoning effort and context budgets also affect latency and
cost. No setup or runtime cost is guaranteed to be free.

If `MISTRAL_API_KEY` is absent, `setup` and `update` offer a hidden prompt on
the local terminal before either interaction UI starts. Never paste a key into
chat, a browser form, a command-line argument, a log or a ticket. Non-terminal
input refuses the hidden prompt; automation must provide the key through the
environment. A prompted key is cleared from the process environment on exit;
a key you exported yourself is not cleared for you. Cleanup commands for
supported shells are in [docs/terminal.md](docs/terminal.md#provisioning-key).

> **Version gate — hidden key prompt:** the hidden local prompt requires a CLI
> newer than the published **v0.1.0** (the only released version at the time of
> writing; build from `main` or wait for the next release). On v0.1.0, provide
> the key through **safe shell input** before running setup — for example
> `read -s MISTRAL_API_KEY; export MISTRAL_API_KEY` in bash/zsh, so the key is
> neither echoed nor stored in your shell history — then run the command.

## Choose web or terminal mode

```bash
# web wizard (the setup default)
mistral-review setup

# terminal prompts; browser only for GitHub/Studio actions
mistral-review setup --ui terminal

# useful over SSH or when automatic browser opening is unwanted
mistral-review setup --ui terminal --no-browser
```

Both modes use the same provisioning engine and the same resumable state. The
loopback assistant always listens on `127.0.0.1` for the GitHub manifest
callback, including in terminal mode. `--no-browser` stops automatic opening
and prints copyable URLs; it does not remove the browser-only GitHub steps or
make a remote loopback port reachable from another machine. For SSH port
forwarding and the exact limitations, see
[docs/terminal.md](docs/terminal.md#ssh-and-remote-terminals).

`update` defaults to `--ui terminal`; `setup` defaults to `--ui web`.
The web wizard's stage indicator, no-JavaScript status updates, diagnostics and
final/resume guidance are described in
[docs/provisioning.md](docs/provisioning.md#web-assistant-experience).

> **Version note — prefer `--ui terminal` on the released v0.1.0:** the
> web-wizard experience described in these docs (setup briefing, stage
> indicator, recovery and closing pages) matches CLI builds newer than the
> published **v0.1.0**. If you run v0.1.0, prefer
> `mistral-review setup --ui terminal` and provide `MISTRAL_API_KEY` through
> safe shell input (see the version gate above); the terminal flow and the
> manual Studio steps are the same across versions, so nothing in these docs
> promises a v0.1.0 web experience it does not have.

## What setup does

The setup order is:

```text
preflight -> config -> release -> github_app -> deploy -> secrets
         -> webhook -> trigger -> hook_url -> install -> verify
```

Setup downloads and verifies the requested worker archive, creates a private
GitHub App through the browser manifest flow, deploys the worker to the
confirmed target, configures secrets and bindings, creates the webhook and
trigger, points GitHub at the webhook, installs the App, and prints a summary.
Browser or Studio confirmations remain manual where the API cannot perform
them safely.

The integrated secrets path writes this installation's namespaced workspace
secrets directly over HTTPS after explicit confirmation. Names use a
per-install random namespace, not a shared global prefix. The secrets step
verifies the key/workspace/deployment identity itself: when
`state.WorkspaceID` is missing (legacy name-only state), it recovers the
stable target read-only from the API key's deployment list and the CLI
context, shows it for explicit confirmation, and refuses when the match is
ambiguous — it never guesses an ID, silently switches workspaces or adopts a
same-name replacement. Legacy fixed-prefix secrets and bindings are never
silently adopted or overwritten. See
[docs/workspace-secrets.md](docs/workspace-secrets.md).

> **Version gate — automatic secrets and stable IDs:** namespaced automatic
> secret writes, stable workspace/deployment ID recording and the resume
> identity recovery above require a CLI newer than the published **v0.1.0**
> (build from `main` or wait for the next release). On the published v0.1.0
> the secrets step is the manual Studio flow only: the CLI prints the exact
> secret names and you create them in Secrets Manager yourself, and no stable
> IDs are recorded or recovered.

The deployment step records stable workspace/deployment identities when the
live APIs provide them, revalidates the target on resume, and asks for an
explicit decision when identity is ambiguous. It never guesses a deployment
or silently switches billed workspaces. See
[docs/deployment-identity.md](docs/deployment-identity.md).

The complete step-by-step procedure, including manual confirmations and the
AI-agent prompt, is [docs/provisioning.md](docs/provisioning.md).

## Resume, upgrade and existing installations

Rerun the **same command with the same state directory** after an interruption:

```bash
mistral-review setup
# or, if you originally selected terminal mode:
mistral-review setup --ui terminal
```

Completed steps are skipped. Steps whose remote outcome is ambiguous fire
duplicate/reconciliation guards before retrying; these guards reduce risk but
cannot prove that a crashed remote call had no effect. Do not start a second
installation with a different `--home` or `MISTRAL_REVIEW_HOME` when you mean
to resume the first one. Do not delete the state directory or recreate the
GitHub App or deployment to work around a resume refusal; follow the
reconciliation prompt instead. Do not reuse an old browser page, session
token or GitHub callback state after restarting the CLI; start a fresh setup
process.

### Upgrading from CLI v0.1.0

The on-disk state format is still format version 1, so a newer CLI can read a
v0.1.0 state file. That does **not** make every old installation fully
automatic or guarantee a seamless update:

- v0.1.0 state may contain display names but no stable workspace/deployment
  IDs. On resume with the same `--home`, a newer CLI recovers the stable
  target in the secrets step from the API key's deployment list and the CLI
  context, shows it for explicit confirmation and persists it only after
  consent; completed steps are preserved and no resource is recreated. An
  ambiguous or contradictory match stops for explicit reconciliation.
- v0.1.0 installations commonly used manual, fixed-prefix `mistral-review-*`
  secrets. Namespaced automatic provisioning does not silently adopt those
  resources. Reconcile the exact legacy names, bindings and state explicitly
  in Studio before choosing the automatic path.
- `update` requires a recorded deployment name and a valid recorded
  `deployment` block. If an old installation lacks either, the CLI refuses to
  guess and asks you to rerun setup or reconcile the deployment manually.
- Worker `0.1.0+` allowlists fail closed: empty `ALLOWED_REPOSITORIES` or
  `ALLOWED_TRIGGER_AUTHORS` refuses every event. Older configurations with
  empty bindings must be rebound with explicit lists or an explicit global
  choice before reviews can work.
- Upgrade the CLI binary independently of the worker release: on published
  v0.1.0/older rerun the official installer; `self-update` exists only in
  CLI v0.2.0+ and migrates nothing. Verify the requested worker release
  separately, then use `setup` to resume/migrate or `update --release-version
  X.Y.Z` when the recorded target is complete (CLI v0.2.0+ may omit the
  pin for compatible discovery).

See [docs/release-contract.md](docs/release-contract.md#version-compatibility)
and [docs/limits.md](docs/limits.md) for the exact limits.

## Update, diagnose and uninstall

### CLI self-update (CLI v0.2.0+)

```bash
mistral-review version
mistral-review self-update                 # latest stable CLI
mistral-review self-update --version 1.2.3 # exact official release; no leading v
mistral-review version
```

Example versions are syntax illustrations, not publication claims. Self-update
is local apart from unauthenticated HTTPS downloads from the official
`mistral-review/cli` releases: it reads no credentials or installation state,
changes no remote deployment, verifies the archive SHA256 before extraction and
the staged binary's version before replacement, and never elevates. Latest
resolution never downgrades; an explicit older pin warns and proceeds. Windows
can leave a reported `.mistral-review.old.*` file after success — remove it
manually. Full contract:
[docs/release-contract.md](docs/release-contract.md#cli-self-update-cli-v020).

### Worker update: discovery or an explicit pin

Published v0.1.0 supports only the explicit form. In an CLI v0.2.0+:

```bash
# discover the newest compatible stable worker; terminal UI (default)
mistral-review update

# the same discovery and confirmation flow in the loopback web assistant
mistral-review update --ui web

# explicit worker target, terminal or web (the only form on v0.1.0)
mistral-review update --release-version 0.1.1
mistral-review update --ui web --release-version 0.1.1

# explicit older worker: separate opt-in, compatibility still checked
mistral-review update --release-version 0.1.0 --allow-downgrade
```

These versions are syntax examples. Discovery considers only published stable
releases on the official `mistral-review/workflow` with the required archive
and `checksums.txt`, selects the newest **compatible** one and never downgrades;
compatibility is fail-closed (baseline `0.1.0`, reviewed versions or a valid
satisfied `minimum-cli-version: X.Y.Z` marker). An older explicit pin requires
`--allow-downgrade`, which never applies to discovery or bypasses checks.

Both forms show the recorded and target versions, the recorded deployment
target and the billing warning before explicit consent; declining or an
already-up-to-date result deploys nothing. Update stages and verifies the
archive and changes the recorded active release only after a successful deploy,
preserving the GitHub App, configuration, webhook, trigger, installation and
secret bindings; an absent or incoherent target stops the update. A clean
refusal before any remote write restores the prior completed steps and leaves
no pending pin, so a bare `update` can rediscover or a different explicit pin
can be chosen. An interrupted update with a preserved pending target resumes
that target on the same state directory — discovery cannot replace it;
ambiguous outcomes require Studio reconciliation, never resource recreation or
a blind billable retry. Unlike self-update, worker
update uses the usual Mistral login and provisioning key.

Policy: [docs/release-contract.md](docs/release-contract.md#version-compatibility);
procedure: [docs/provisioning.md](docs/provisioning.md#update).

### Recorded versions, doctor and uninstall

`mistral-review version` reports the **local CLI binary**; in CLI v0.2.0+
releases `version --worker` adds the **locally recorded** worker version and
any interrupted target. Neither verifies the actual remote version — the
Mistral deployment API does not expose it — so doctor marks the remote version
**unverified**; confirm it in Studio > Deployments.

Doctor otherwise uses read-only checks and remote `GET` requests. It reports
stable identity mismatches, legacy/name-only recordings, namespaced secret
ownership, and uncertain or rejected secret intents without displaying values.
A successful doctor result is not proof of the remote worker version or that a
review was delivered.

Uninstall makes no remote delete calls. The ownership model claims a workspace
secret only when its record passes per-record validation: the record namespace
against the installation namespace, the map key against the recorded name, the
expected env var and its derived name, the workspace ID against the confirmed
workspace, and metadata coherence. Validated records are listed by name with a
created/updated origin; ambiguous intents and legacy, mismatched, malformed or
unverifiable records are aggregated without their content, and no deletion is
suggested for them. Inventory labels are not proof of ownership: verify the
exact name, namespace and resource in Studio. Pre-existing/shared resources are
preserved, and the manual GitHub/Studio deletion checklist is printed. Local
removal is limited to installer-owned files and refuses dangerous store paths;
`--keep-local` retains the state directory.

> **Version gate — secret inventory in doctor/uninstall:** the namespaced
> workspace-secret inventory and its per-record ownership validation require a
> CLI newer than the published **v0.1.0**. On v0.1.0, doctor and uninstall do
> not read workspace-secret metadata; verify secrets manually in Studio.

## Status and limits

Code, tests and docs cover local and simulated scope. **The documented
verification scope does not include a real GitHub or Mistral account driven
end-to-end**, and no live deploy, direct REST deployment, secret write,
billing result or review delivery is guaranteed. Browser/process harnesses use
fake upstreams; real account, permission, API-schema, packaging and end-to-end
review validation remain explicit release checks.

CLI v0.2.0+ behaviors are described from source and fake-endpoint tests, not
live validation. See [docs/limits.md](docs/limits.md) and
[docs/e2e.md](docs/e2e.md).

## Documentation

- [docs/provisioning.md](docs/provisioning.md) - the complete setup, resume,
  update, doctor and uninstall procedure.
- [docs/terminal.md](docs/terminal.md) - web/terminal modes, SSH, hidden key
  prompting and shell cleanup.
- [docs/workspace-secrets.md](docs/workspace-secrets.md) - namespaced automatic
  secrets, legacy fallback, ownership and ambiguous-write reconciliation.
- [docs/deployment-identity.md](docs/deployment-identity.md) - stable target and
  deployment identity, plus the direct REST evaluation.
- [docs/release-contract.md](docs/release-contract.md) - worker/CLI artifacts
  and version compatibility.
- [docs/distribution.md](docs/distribution.md) - binary distribution,
  installers and the gated release process.
- [docs/security.md](docs/security.md) - loopback, browser-form and credential
  security model.
- [docs/limits.md](docs/limits.md) - tested scope, unverified interfaces and
  known limits.

## Vibe skill

`skill/SKILL.md` is a user-invocable Vibe skill that delegates installation,
update, diagnosis and removal to this CLI rather than reimplementing
provisioning logic. Install it with:

```bash
mkdir -p ~/.vibe/skills/mistral-review
cp skill/SKILL.md ~/.vibe/skills/mistral-review/SKILL.md
```

Then invoke `/mistral-review` or ask the agent to install, update, diagnose or
remove Mistral Review. The skill never asks for credentials in chat and must
relay the CLI's verification limits and cleanup instructions.

## Development

```bash
go build ./...
go vet ./...
go test ./...
go test -race -count=1 ./...
sh tests/install/run.sh
pwsh -NoProfile -File tests/install/run.ps1
```

Tests use fake GitHub/Mistral/release HTTP services, scripted UIs and fake
runners; no real account is required or permitted in fixtures. The release
gate is `go test -race ./...`. Browser and process journey documentation is in
[docs/e2e.md](docs/e2e.md); running those journeys still does not constitute a
live account validation.

## Layout

```text
cmd/mistral-review/        entry point
internal/cli/              command wiring and provisioning-key briefing/prompt
internal/provision/        resumable engine, deployment identity and secret safety
internal/webui/            embedded loopback web assistant
internal/terminalui/       terminal prompts, stages and accessible/plain modes
internal/release/          worker discovery, release download and verification
internal/selfupdate/       local CLI download, verification and replacement
internal/github/           manifest flow, App JWT, hook config and installations
internal/mistralapi/       documented Mistral API calls and workspace-secret writes
internal/state/            local state and protected credentials store
internal/config/           answers, validation and worker environment mapping
internal/preflight/        read-only tool, authentication and target checks
internal/doctor/           read-only diagnostics
internal/uninstall/        inventory, confirmation and manual deletion guide
skill/                     Vibe skill delegating to this CLI
install.sh                 user installer, macOS/Linux
install.ps1                user installer, Windows
tests/                     fixture, installer, browser and process tests
docs/                      user guides, contracts, security and verification limits
```

## License

**Apache-2.0** - see [LICENSE](LICENSE). By contributing, you agree that your
contributions are distributed under the same license.

- [CONTRIBUTING.md](CONTRIBUTING.md) - contribution workflow and checks.
- [SECURITY.md](SECURITY.md) - private vulnerability reporting; never use
  public issues for secrets or vulnerability details.
- [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) - community rules.

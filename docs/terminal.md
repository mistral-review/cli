# Web and terminal modes

`mistral-review setup` offers two interaction surfaces over the same
provisioning engine and the same resumable state:

| Command | Experience |
| --- | --- |
| `mistral-review setup` | Web wizard on the loopback assistant; this is the setup default. |
| `mistral-review setup --ui terminal` | Prompts in the terminal; the full web wizard is not opened. |
| `mistral-review setup --ui terminal --no-browser` | Terminal prompts and copyable URLs without automatic browser opening. |
| `mistral-review self-update [--version X.Y.Z]` | Local CLI binary update (CLI v0.2.0+ only); terminal only, no web assistant. |
| `mistral-review update` | Discover a compatible worker (CLI v0.2.0+ only); terminal UI by default. |
| `mistral-review update --release-version X.Y.Z` | Explicit worker update, terminal UI by default; required on published v0.1.0. |
| `mistral-review update --ui web [--release-version X.Y.Z]` | Worker plan and confirmation in the loopback web assistant; omitting the pin is CLI v0.2.0+ discovery. |
| `mistral-review version --worker` | Local CLI plus locally recorded worker/pending target (CLI v0.2.0+ only); remote version remains unverified. |

**Release gate:** published v0.1.0 has no `self-update`, discovery,
`--allow-downgrade` or `version --worker`; bootstrap or upgrade it with the
official installer and keep passing `update --release-version X.Y.Z`. The
CLI v0.2.0+ commands in this document apply only to a release that includes them
(introduced in CLI v0.2.0).

The embedded assistant always listens on `127.0.0.1` during setup, including
in terminal mode, because the GitHub App manifest flow needs its callback.
Terminal mode does not replace that callback or the browser-only GitHub App
creation/installation steps. Manual Mistral Studio actions also remain
browser-based. `--no-browser` only disables automatic URL opening.

See [security.md](security.md) for the loopback, Host, token, Origin and
prompt-replay protections, and [provisioning.md](provisioning.md) for the
complete setup sequence.

## CLI and worker updates

### Bootstrap or upgrade an older CLI with the installer

Published v0.1.0 predates self-update; the installer is also the fallback when
self-update is unavailable or fails:

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/mistral-review/cli/main/install.sh | sh

# Windows PowerShell
irm https://raw.githubusercontent.com/mistral-review/cli/main/install.ps1 | iex
```

It verifies the archive SHA256 before extraction, never replaces an existing
installation on failure, and upgrades only the CLI — not the worker or remote
resources.

### CLI self-update (CLI v0.2.0+)

```bash
mistral-review self-update                  # latest stable CLI
mistral-review self-update --version 1.2.3 # exact pin; no leading v
```

Local apart from unauthenticated official `mistral-review/cli` HTTPS downloads:
no credentials, no installation state, no remote changes; the archive SHA256 is
verified before extraction and the staged binary's version before replacement.
Latest resolution never downgrades; an explicit older pin warns and proceeds.
Windows can leave a reported `.mistral-review.old.*` file after success —
remove it manually, never elevate. Contract:
[release-contract.md](release-contract.md#cli-self-update-cli-v020).

### Worker update in terminal or web mode

```bash
# discover the newest compatible stable worker; terminal UI (default)
mistral-review update

# discovery and confirmation in the loopback web assistant
mistral-review update --ui web

# explicit worker target in either UI (also the published v0.1.0 form)
mistral-review update --release-version 0.1.1
mistral-review update --ui web --release-version 0.1.1

# explicit older worker; CLI v0.2.0+ only, with a visible downgrade plan
mistral-review update --release-version 0.1.0 --allow-downgrade

# local recorded versions and read-only diagnostics
mistral-review version --worker
mistral-review doctor
```

Versions are syntax examples. Discovery selects the newest compatible stable
release from the official worker repository and never downgrades; compatibility
is fail-closed (baseline `0.1.0`, reviewed versions or a valid satisfied
`minimum-cli-version: X.Y.Z` marker). An older explicit pin needs
`--allow-downgrade`, which never applies to discovery or bypasses checks. Both
forms show the recorded and target versions, the recorded deployment target and
billing before explicit confirmation; non-deploy outcomes deploy nothing.
Procedure and recovery table: [provisioning.md](provisioning.md#update);
policy: [release-contract.md](release-contract.md#version-compatibility).

`version` reports the local CLI binary; `version --worker` adds the locally
recorded worker/pending target. Neither verifies the actual remote version —
the Mistral API does not expose it — so check Studio > Deployments.

## Terminal display modes

The terminal UI selects its display mode automatically:

| Mode | When | Behavior |
| --- | --- | --- |
| `plain` | stdin or stdout is not a TTY, or `TERM=dumb` | Line-based prompts and output with no ANSI color sequences. |
| `accessible` | TTY and `MISTRAL_REVIEW_ACCESSIBLE` is set | Line-based, screen-reader-friendly prompts on the TTY. |
| `interactive` | Otherwise on a TTY | Short Charm Huh forms, masked secret input and warm Lip Gloss styling; width is clamped to 20-120 columns. |

`NO_COLOR` or `CLICOLOR=0` disables color. Enter accepts the displayed default.
Routine happy-path confirmations (keep previous answers, confirm derived
values, create the webhook/trigger, point the hook URL) display **Yes** as
the default so Enter confirms them; safety gates — destructive, billable,
scope-expansion, ownership or reconciliation decisions — keep **No** as the
displayed default, and permissive or cost-incurring choices are never
implicit. Finite choices use selectors where the active UI supports them,
with validated fallback prompts otherwise. Ctrl-C or Escape cancels the
current prompt through the setup context; rerun the same command to resume.

### Color theme

`--theme auto|light|dark` (default `auto`) selects the accent palette.
Primary text is never painted: it always renders in the terminal's native
foreground, so it stays readable on any background. Only accents carry
color, with a darkened variant ramp for light terminals. `auto` probes the
terminal background once with a bounded query (at most ~400 ms, skipped for
screen/tmux/dumb terminals and background process groups), then falls back
to the `COLORFGBG` convention and finally to a dark default — an
unsupported terminal can never hang the CLI. `NO_COLOR`/`CLICOLOR=0` win
over `--theme`.

The default transcript is intentionally compact. It shows the original pixel
Mistral Review mark (warm amber/orange in interactive color mode, ASCII in
plain/accessible/NO_COLOR modes) as four lines whose rows are padded to one
visible width, so the product title and the command subtitle start in the same
column. The subtitle states the interaction mode once, with its consequence
(for example `Setup - terminal (browser only for GitHub/Studio)`); the briefing
does not repeat it as a field. The key step then prints one short line naming
the key source and its memory-only lifetime, and one billing line warns that
workspace usage is billed with mention-only reviews by default and automatic
pull-request reviews opt-in. Authentication and key-lifetime detail is
verbose-only. Only known routine engine narration is omitted rather than
repeated: messages are never suppressed because of their length or line count,
so multi-line guidance and copyable registration URLs always remain visible.
Explicit warnings, safety instructions, mandatory confirmations and recovery
text remain visible; repeated rights/authentication/allowlist paragraphs
collapse to one short reminder per topic.

`--verbose` restores the full narration and key/authentication help and
forwards additional engine diagnostics to stderr. Use it only when the extra
operational detail is appropriate; known credential values are redacted, but
verbose output is not a place to paste or inspect secrets. Ordinary prose wraps
to the detected width. Copyable URLs, flags and commands are kept intact even
when an unusually narrow terminal cannot fit the whole token on one line.

Manual steps use a small `Manual` heading and compact lists, not a large framed
wall. Blank separator instructions and duplicate lines/links are removed;
every non-empty instruction, including PEM and safety notes, remains available.
The confirmation label and abort path are always shown. The line-based
confirmation contract in every mode: **Enter** confirms done, **abort** stops,
**o** + Enter re-opens the step's link (when it carries one) without marking
the step done, and any other text is rejected with a hint and re-prompted —
never silently treated as a confirmation. Terminal mode does not
print the internal loopback listener unless `--verbose` is requested; browser
mode still prints its loopback URL.

## Stages and recovery

Setup has 11 stages, in this order:

```text
Preflight, Configuration, Release, GitHub App, Deployment, Secrets,
Webhook, Trigger, Hook URL, Install, Verify
```

Update uses the subset `Preflight`, `Release`, `Deployment`, `Secrets`,
`Verify`. In CLI v0.2.0+, discovery and the plan (installed version,
resolved target, recorded deployment target and billing) happen before these
stages; a non-deploy outcome never enters them. Terminal stage markers are
`OK`, `ERROR` and `STOP` (interrupted),
with elapsed time when available. Completed stages are buffered and rendered
as one aggregate resume summary — for example `Resuming at Secrets: 5 steps
complete`, or `All 11 steps already complete` when nothing remains — before
the next active stage or at run end. The default summary names no completed
stage individually; `--verbose` appends the completed stage names. The default
transcript does not print one `SKIP` line per stage. Interactive
mode uses warm amber current-stage headers and quiet green/red status markers;
plain and accessible modes retain ASCII markers.

These transcripts are synthetic examples, not promises about live output or
timing:

```text
||##      Mistral Review
||#####   Setup - terminal (browser only for GitHub/Studio)
||######
||
Billing: workspace usage is billed; mention-only default, auto PR reviews opt-in
Key:     MISTRAL_API_KEY is set; value never displayed; memory only

> [1/11] Preflight
  Confirm the deployment target: organization "Example Org", workspace "Example Workspace". [y/N]
  OK   Preflight (2.1s)
```

```text
> [5/11] Deployment
  ERROR: deploy failed; raw output withheld because it may contain secrets.
  ERROR Deployment (1.2s)
Setup stopped
Rerun `mistral-review setup` to resume; completed stages skip, ambiguous steps ask first.
```

```text
Key:     MISTRAL_API_KEY is set; value never displayed; memory only
Resuming at Secrets: 5 steps complete

> [6/11] Secrets
  Confirm the exact workspace secret names before any write. [y/N]
```

An interruption before a remote call is normally safe to retry. An interruption
after a remote-call marker is ambiguous: the CLI asks for reconciliation
instead of assuming that the remote operation did or did not happen. Duplicate
guards reduce risk but cannot guarantee that a crashed call had no effect.
Always reuse the same `--home` or `MISTRAL_REVIEW_HOME` when resuming.

## SSH and remote terminals

For an interactive remote shell, a common starting point is:

```bash
mistral-review setup --ui terminal --no-browser
```

However, **`--no-browser` does not make a remote loopback URL reachable from
your laptop**. The printed registration and callback URLs contain the remote
machine's `127.0.0.1` address and random port. Choose one of these arrangements:

1. **Run the browser in the same machine/network namespace as the CLI.** Copy
   the printed URLs directly.
2. **Forward the displayed port unchanged from your local machine.** For
   example, if the remote CLI prints `http://127.0.0.1:52396`, create a tunnel
   such as:

   ```bash
   ssh -L 52396:127.0.0.1:52396 user@remote-host
   ```

   Replace the example port, user and host with the displayed values. The
   local port must be available. Open the printed URL unchanged; the assistant
   validates the `Host` header against its listener, so using a different
   local port or hostname is not a supported workaround. The same forwarding
   requirement applies to `--ui web` over SSH.

Do not disable Host, token, Origin or callback validation to work around a
tunnel problem. If you cannot forward the port, stop and choose a browser
location or tunnel that preserves the printed loopback address. Real SSH and
packaged-TTY journeys remain separate validation items; see
[limits.md](limits.md).

For automation or a non-TTY SSH session, the hidden key prompt is refused.
Provide `MISTRAL_API_KEY` through a secure environment/secret-injection
mechanism instead of putting it in a command-line argument, chat or log.

## Provisioning key

### Why two Mistral sign-ins are involved

- The **Mistral CLI login session** identifies the selected organization and
  workspace and runs `mistral apps deploy`.
- The **temporary provisioning API key** (`MISTRAL_API_KEY`) authorizes the
  installer's management calls as a Bearer token: deployment reads/bindings,
  webhooks, triggers and workspace-secret writes. A login session alone may
  not provide this key.
- **Runtime credentials are separate.** GitHub App credentials authenticate
  the worker's GitHub API calls. Managed Mistral runtime uses the workspace's
  own runtime identity (a platform-mounted service-account token where
  provided, or its own configured runtime credential), not the temporary key
  exported on the installer machine. The CLI does not intentionally add that
  provisioning key to the deployed environment or worker secret bindings.

Create a key for the same target workspace at
<https://console.mistral.ai/api-keys>. The URL was reachable and redirected to
Mistral login when checked; this verifies reachability only, not your key's
scopes or a live setup. The documented workspace-secret write requires the
**Developer workspace role**. Other deployment, webhook, trigger and feature
permissions must be verified for your workspace; preflight cannot prove them
all in advance.

The CLI explains workspace billing and review-trigger costs before setup.
Mention-only reviews are the default; automatic pull-request reviews are
opt-in. Automatic `opened`, `reopened` and `synchronize` events can each cause
a model call, and `synchronize` reviews every push. Runtime usage may be
billed even when the provisioning key is temporary.

### Hidden local prompt and lifetime

If `MISTRAL_API_KEY` is absent, `setup` and `update` ask once on the local
terminal with hidden input **before** the web or terminal UI starts. The key is
never collected by a browser form or chat.

The hidden prompt needs a **terminal on stdin**, and works in every display
mode: interactive mode uses a masked form input; accessible mode, `TERM=dumb`
and redirected stdout read the terminal directly with echo disabled. When
stdout is redirected to a file or pipe, the prompt is printed on stderr instead
so it stays visible. On non-terminal stdin (pipes, files, CI, non-TTY SSH), the
prompt is refused with actionable environment guidance — a secret is never
read from a pipe.

Echo is disabled only for the duration of the read and is restored on every
exit path, including Ctrl-C: cancelling the prompt re-enables echo immediately
and leaves no reader attached to the terminal, so the next prompt receives
input normally.

A prompted key is placed only in the CLI process environment and cleared when
the command exits. An environment-provided key is left unchanged. The CLI does
not intentionally write the key to `state.json`, the credential vault
(`vault-credentials.json` or OS keychain entries), logs or
the deployed environment. Later management commands may require a new key.

### Cleanup in supported shells

If you exported the key in your shell, clean up the current shell session
with the matching command:

| Shell | Command |
| --- | --- |
| bash / zsh | `unset MISTRAL_API_KEY` |
| fish | `set -e MISTRAL_API_KEY` |
| PowerShell / pwsh | `Remove-Item Env:MISTRAL_API_KEY` |
| cmd.exe | `set MISTRAL_API_KEY=` |

These commands clear the current shell environment; they do not revoke the
key or remove it from a profile, CI secret store or another already-running
process. A setup-only key can be revoked at
<https://console.mistral.ai/api-keys> after verifying that no other workflow
relies on it. Revoking it does not revoke GitHub App credentials or a
platform-mounted runtime identity, but this is not a guarantee that every
runtime configuration is independent of the key. Runtime usage can still be
billed to the workspace.

## Verification scope

Unit and simulated tests cover plain/accessible prompting, hidden-input
refusal on non-TTY input, cancellation, stage rendering, redaction and resume
behavior. Terminal regressions also cover five-stage resume coalescing,
trailing flushes, 80/120-column wrapping, copyable URL/flag preservation,
manual blank/duplicate removal, warning and confirmation visibility, aligned
brand title/subtitle columns in plain and colored rendering, visibility of
multi-line and overlong actionable guidance, warm pixel-mark colors, and
wrapped-error deduplication. The hidden-input path is additionally exercised
against real
pseudo-terminals (PTYs) on macOS and Linux: echo state during and after the
read, echo restoration on cancellation, absence of a stale reader afterwards,
the `TERM=dumb` and redirected-stdout prompt paths, and a masked interactive
form round trip. Windows builds are cross-compiled and vetted in CI, but the
Windows console read path has not been executed on a live Windows console.
Browser/process harnesses use fake upstreams. They do not prove a
real packaged TTY, SSH tunnel, Mistral permission set, deployment or review
delivery. See [limits.md](limits.md) and [e2e.md](e2e.md) before relying on a
live installation.

The CLI v0.2.0+ update examples describe source behavior and fake-endpoint test
contracts, not live validation; see [limits.md](limits.md).

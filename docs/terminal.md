# Web and terminal modes

`mistral-review setup` offers two interaction surfaces over the same
provisioning engine and the same resumable state:

| Command | Experience |
| --- | --- |
| `mistral-review setup` | Web wizard on the loopback assistant; this is the setup default. |
| `mistral-review setup --ui terminal` | Prompts in the terminal; the full web wizard is not opened. |
| `mistral-review setup --ui terminal --no-browser` | Terminal prompts and copyable URLs without automatic browser opening. |
| `mistral-review update --release-version X.Y.Z` | Update using the terminal UI by default; `--ui web` is also accepted. |

The embedded assistant always listens on `127.0.0.1` during setup, including
in terminal mode, because the GitHub App manifest flow needs its callback.
Terminal mode does not replace that callback or the browser-only GitHub App
creation/installation steps. Manual Mistral Studio actions also remain
browser-based. `--no-browser` only disables automatic URL opening.

See [security.md](security.md) for the loopback, Host, token, Origin and
prompt-replay protections, and [provisioning.md](provisioning.md) for the
complete setup sequence.

## Terminal display modes

The terminal UI selects its display mode automatically:

| Mode | When | Behavior |
| --- | --- | --- |
| `plain` | stdin or stdout is not a TTY, or `TERM=dumb` | Line-based prompts and output with no ANSI color sequences. |
| `accessible` | TTY and `MISTRAL_REVIEW_ACCESSIBLE` is set | Line-based, screen-reader-friendly prompts on the TTY. |
| `interactive` | Otherwise on a TTY | Short Charm Huh forms, masked secret input and Lip Gloss styling; width is clamped to 40-100 columns. |

`NO_COLOR` or `CLICOLOR=0` disables color. Enter accepts the displayed default;
confirmation defaults to **No**, and permissive or cost-incurring choices are
never implicit. Finite choices use selectors where the active UI supports
them, with validated fallback prompts otherwise. Ctrl-C or Escape cancels the
current prompt through the setup context; rerun the same command to resume.

`--verbose` forwards additional engine diagnostics to stderr. Use it only when
the extra operational detail is appropriate; known credential values are
redacted, but verbose output is not a place to paste or inspect secrets.

## Stages and recovery

Setup has 11 stages, in this order:

```text
Preflight, Configuration, Release, GitHub App, Deployment, Secrets,
Webhook, Trigger, Hook URL, Install, Verify
```

Update uses the subset `Preflight`, `Release`, `Deployment`, `Secrets`,
`Verify`. Terminal stage markers are `OK`, `ERROR`, `STOP` (interrupted) and
`SKIP` (already completed), with elapsed time when available.

These transcripts are synthetic examples, not promises about live output or
timing:

```text
Mistral Review - Setup
======================
Interaction mode: terminal (--ui terminal).
Billing: the target workspace may be billed for Mistral runtime usage.
Automatic pull-request reviews are opt-in and can increase cost.

[1/11] Preflight
  Checking required tools and authenticated sessions (read-only).
  Mistral target before any creation - Organization: Example Org | Workspace: Example Workspace.
Confirm the deployment target: organization "Example Org", workspace "Example Workspace". [y/N] y
  OK   Preflight (2.1s)

[3/11] Release
  Downloading worker release v0.1.0 and verifying its SHA256.
  OK   Release (1.2s)
```

```text
[5/11] Deployment
  Running: mistral apps deploy --organization <org> --workspace <workspace> --from-disk ...
ERROR: deploy failed; raw output withheld because it may contain secrets.
Setup stopped. Rerun `mistral-review setup` to resume; ambiguous steps require reconciliation.
```

```text
[1/11] Preflight
  Step "preflight" already completed - skipping.
  SKIP  Preflight (already completed)
[2/11] Configuration
  Step "config" already completed - skipping.
  SKIP  Configuration (already completed)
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
not intentionally write the key to `state.json`, `credentials.json`, logs or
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
behavior. The hidden-input path is additionally exercised against real
pseudo-terminals (PTYs) on macOS and Linux: echo state during and after the
read, echo restoration on cancellation, absence of a stale reader afterwards,
the `TERM=dumb` and redirected-stdout prompt paths, and a masked interactive
form round trip. Windows builds are cross-compiled and vetted in CI, but the
Windows console read path has not been executed on a live Windows console.
Browser/process harnesses use fake upstreams. They do not prove a
real packaged TTY, SSH tunnel, Mistral permission set, deployment or review
delivery. See [limits.md](limits.md) and [e2e.md](e2e.md) before relying on a
live installation.

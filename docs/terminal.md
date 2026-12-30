# Terminal mode

`mistral-review setup --ui terminal` runs the same provisioning engine as the
web wizard, with prompts on the terminal. The embedded loopback web assistant
still runs in both modes: it hosts the GitHub App manifest callback, which the
terminal mode does not replace (issue #9). This document describes the
terminal experience, the provisioning-key handling (issue #8), and the
optional widget API the engine can adopt incrementally.

## Modes at a glance

| Flag / env | Effect |
| --- | --- |
| `--ui web` (default) | Guided wizard in the browser on the loopback assistant (`127.0.0.1` only). |
| `--ui terminal` | Prompts on the terminal; the browser is used only for GitHub App registration/installation and Mistral Studio steps, which print copyable URLs. |
| `--no-browser` | Never auto-open URLs; every browser-only step prints a copyable link. |
| `--verbose` | Also forward the raw engine diagnostics (retry counters, subprocess commands) to stderr. By default they are rendered as concise stage markers or suppressed. |
| `MISTRAL_API_KEY` | Temporary provisioning key (see [Provisioning key](#provisioning-key)). If absent, setup/update ask once on the local terminal with hidden input — before either UI starts, never in a browser form. |
| `NO_COLOR` / `CLICOLOR=0` | Disable colored output. |
| `MISTRAL_REVIEW_ACCESSIBLE=1` | Line-based, screen-reader-friendly prompts on a TTY. |
| `TERM=dumb` | Force plain line-based output. |

Non-terminal stdin/stdout (pipes, CI, files) always gets plain output with no
ANSI sequences. Over SSH, prefer `--ui terminal --no-browser` (copyable URLs),
or forward the loopback port for `--ui web`.

## Interaction modes

The terminal UI picks one of three modes automatically (`internal/terminalui`):

| Mode | When | Behavior |
| --- | --- | --- |
| `plain` | stdin or stdout is not a TTY, or `TERM=dumb` | Line-based prompts, zero ANSI. Prompt lines are terminated by the UI itself so pipe/CI captures stay readable. |
| `accessible` | TTY + `MISTRAL_REVIEW_ACCESSIBLE` set | Line-based prompts on the TTY (numbered choices, `y/N` confirms), friendly to screen readers. |
| `interactive` | TTY otherwise | Charm Huh forms (arrow keys, masked secret input) and Lip Gloss styling; width clamped to 40–100 columns; `NO_COLOR` strips all color. |

Enter always accepts the displayed, safe default (confirms default to **No**;
selects default to the fail-closed option). Ctrl-C / esc cancels the current
prompt: the entrypoint wires the abort to the setup context, so the engine
takes its *interrupted* (resumable) path instead of marking the step failed.
Rerun the same command to resume.

## Stages

Setup runs 11 stages in a fixed order (`provision.SetupSteps`): Preflight,
Configuration, Release, GitHub App, Deployment, Secrets, Webhook, Trigger,
Hook URL, Install, Verify. `update` runs a 5-stage subset (Preflight, Release,
Deployment, Secrets, Verify). Each stage renders a numbered header, its
content indented underneath, and a concise marker with elapsed time:

```text
[3/11] Release
  Downloading worker release v0.1.0 ...
  OK   Release (1.2s)
```

Markers: `OK` (done), `ERROR` (failed — the error line itself is printed by
the engine's `Fail`), `STOP` (interrupted; rerun to resume), `SKIP` (already
completed on a resumed run).

Today the stage transitions are derived from the engine's progress log
(`provision.Deps.Log`) by `terminalui.UI.LogWriter` — a temporary bridge that
requires no engine change. If the log format ever changes, stages degrade to
plain output; nothing breaks. The preferred long-term integration is the
engine calling `ReportStage` directly (see [Engine integration](#engine-integration)).

## Transcripts

Synthetic examples (plain mode; on a TTY the interactive mode renders Huh
widgets instead, with the same information).

### Normal flow (after)

```text
Mistral Review · Setup
======================

Interaction mode: terminal (--ui terminal). Prompts happen here; the browser is used
only for GitHub App registration/installation and Mistral Studio steps, which print
copyable URLs. The alternative is --ui web (guided wizard in the browser).

Two authentications are involved, plus separate runtime credentials:
  1. Mistral CLI session (`mistral login`) — identifies your organization and workspace
     and runs the deployment (`mistral apps deploy`).
  2. Temporary provisioning API key (MISTRAL_API_KEY) — authorizes only the installer's
     management calls (webhook, trigger, secret bindings) as a Bearer token; a login
     session alone may not provide it. Create one at https://console.mistral.ai/api-keys
     ...
Billing: the target workspace is billed for Mistral runtime usage. Reviews are opt-in:
mention-only (the default) spends model calls only when an authorized author explicitly
asks; automatic pull-request reviews ... can substantially increase cost.
...
MISTRAL_API_KEY is set (value never displayed; held in memory only for the provisioning calls).
Local web assistant listening on http://127.0.0.1:52396 (loopback only).

[1/11] Preflight
  Checking required tools and authenticated sessions (read-only).
  tool mistral: OK (mistral 1.0.0)
  Mistral authentication: OK (signed in)
  Mistral target before any creation — Organization: Example Org | Workspace: Example Workspace (this workspace will be billed).
Confirm the deployment target: organization "Example Org", workspace "Example Workspace". [y/N] y
  OK   Preflight (2.1s)

[2/11] Configuration
GitHub owner type (user or org) [user] 
GitHub owner login (user or organization name) octocat
...
  OK   Configuration (12.4s)

[3/11] Release
  Downloading worker release v0.1.0 from mistral-review/workflow and verifying its SHA256 against checksums.txt...
  Release v0.1.0 verified (SHA256 1a2b3c4d5e6f...). Extracted to ...
  OK   Release (1.2s)
...
[11/11] Verify
  Setup summary
  =============
  - preflight: done
  ...
  OK   Verify (0.4s)

Key lifetime: the provisioning key lived only in this process's memory. If you exported
MISTRAL_API_KEY in your shell, clean it up when done:
  bash/zsh:   unset MISTRAL_API_KEY
  ...
```

### Before (previous plain output)

The same flow used to print unnumbered, unindented lines with no stage
markers, no elapsed time, and a bare `MISTRAL_API_KEY is required` failure
when the key was absent:

```text
Checking required tools and authenticated sessions (read-only).
tool mistral: OK (mistral 1.0.0)
...
Confirm the deployment target: organization "Example Org", workspace "Example Workspace". [y/N] 
ERROR: MISTRAL_API_KEY is required for the Mistral API calls
```

### Error flow

```text
[5/11] Deployment
  Running: mistral apps deploy --organization Example Org --workspace Example Workspace --from-disk (this can take up to 15 minutes)...
ERROR: deploy: mistral apps deploy failed: ... (raw output withheld: it may contain secrets; rerun the command manually in <dir> to inspect it)
  ERROR Deployment (3.2s)

Setup stopped: step deploy: deploy: ...
Rerun `mistral-review setup` to resume: completed steps are skipped; ambiguous steps fire duplicate guards that ask before retrying.
```

### Resumption flow

```text
[1/11] Preflight
  Step "preflight" already completed — skipping.
  SKIP  Preflight (already completed)
[2/11] Configuration
  Step "config" already completed — skipping.
  SKIP  Configuration (already completed)
[3/11] Release
  ...resumes at the first incomplete step...
```

### Cancellation flow (Ctrl-C at a prompt)

```text
[2/11] Configuration
GitHub owner login (user or organization name) ^C
  STOP  Configuration (4.0s) — interrupted; rerun the command to resume

Setup stopped: step config interrupted: context canceled
Rerun `mistral-review setup` to resume: ...
```

### Non-interactive flow (no TTY, no env key)

```text
MISTRAL_API_KEY is not set. The provisioning API calls (webhook, trigger, secret
bindings) need a temporary key. Create one at https://console.mistral.ai/api-keys ...
error: cannot prompt for a secret on a non-terminal stdin: set MISTRAL_API_KEY in the environment instead ...
Set MISTRAL_API_KEY in the environment and rerun, e.g.:
  export MISTRAL_API_KEY='...'    # bash/zsh
  $env:MISTRAL_API_KEY='...'      # PowerShell
Automation: provide the key through the environment; it is never echoed, logged or persisted.
```

The golden transcript test (`TestTranscriptNormalFlow` in
`internal/terminalui`) pins the exact plain-mode formatting.

## Provisioning key

Issue #8 requirements, as implemented in the entrypoint (`internal/cli`):

- **Explained up front.** Before any prompt, setup prints the two
  authentication mechanisms (CLI login session vs. temporary provisioning
  key), the separate runtime credentials (GitHub App secrets bound in Studio;
  the worker runs in *your* Mistral workspace), the workspace billing and
  review-trigger costs, and the key lifetime.
- **Hidden local prompt.** When `MISTRAL_API_KEY` is absent, the key is asked
  once on the local terminal with hidden input — before the web or terminal
  UI starts, and never through a browser form, chat, command-line argument,
  log or state file. On a non-terminal stdin the prompt is refused with
  actionable guidance (export the variable; automation path).
- **Safe lifetime.** A prompted key is held only in the process environment
  (memory) and cleared when the command exits; an env-provided key is never
  modified. The key is never written to `state.json`, `credentials.json`,
  logs or the deployed environment, and the engine redacts it everywhere
  (the Mistral client is constructed after the key is set, so
  `Engine.redact` covers it — proven by `TestSetupEndToEnd`, which runs the
  whole flow with a prompted key and asserts it appears nowhere).
- **Cleanup.** The end-of-run footnote prints shell-specific unset commands
  (bash/zsh, fish, PowerShell, cmd) and the revocation guidance: a setup-only
  key can be revoked in Console after verifying the workspace does not rely
  on it; runtime authentication uses the GitHub App secrets, not this key.
  Later management commands (`update`) may require a new key. Runtime usage
  may still be billed to the workspace — never assume runtime is free.
- **Verified link.** Key creation: <https://console.mistral.ai/api-keys>
  (checked reachable; routes to the Console login).

## Engine integration

`provision.UI` is unchanged. Beyond it, `terminalui.UI` implements optional
typed widgets with **primitive-only signatures**, so the engine can
type-assert them without importing `internal/terminalui` (which would create
an import cycle) and without sharing any types:

```go
// Optional interfaces the engine may type-assert on deps.UI.
// terminalui.UI implements all of them; the web assistant may adopt them later.
type selector interface {
	Select(ctx context.Context, title string, options []string, defaultValue string) (string, error)
}
type multiSelector interface {
	MultiSelect(ctx context.Context, title string, options []string, defaults []string) ([]string, error)
}
type hiddenPrompter interface {
	Hidden(ctx context.Context, prompt string) (string, error) // no echo; refuses non-TTY
}
type noter interface {
	Note(ctx context.Context, kind, message string) // kind: info|success|warning|error
}
type stageReporter interface {
	ReportStage(ctx context.Context, id, status, detail string) // status: started|done|failed|interrupted|skipped
}
```

Precise integration points for the engine owner:

1. **`runStep` (provision.go)** — call `ReportStage` directly instead of
   relying on the log bridge:

   ```go
   if sr, ok := e.deps.UI.(interface {
       ReportStage(context.Context, string, string, string)
   }); ok {
       sr.ReportStage(ctx, id, "started", "")   // before fn(ctx)
       // ... after fn returns:
       sr.ReportStage(ctx, id, "done", "")      // or "failed"/"interrupted"/"skipped"
   }
   ```

   The stage order, names, numbering and elapsed time live in
   `internal/terminalui` (default: `provision.SetupSteps`); `update` already
   passes its own subset via `UI.SetSteps`. Once the engine calls
   `ReportStage`, the `LogWriter` bridge in `internal/cli` can be removed.

2. **`stepConfig` (provision.go)** — replace free-text `Ask` calls with
   typed choices where the answer space is finite, falling back to `Ask`
   when the UI does not implement the widget (the web assistant today):

   | Current prompt | Widget | Options | Default |
   | --- | --- | --- | --- |
   | GitHub owner type | `Select` | `user`, `org` | `user` |
   | pull_request actions | `MultiSelect` | `opened`, `reopened`, `synchronize` | `opened` |
   | Reasoning effort | `Select` | `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max` | current default |
   | Mistral model | `Select` (or keep `Ask`) | known models | current default |
   | Trigger events | `MultiSelect` | `issue_comment`, `pull_request` | `issue_comment` |

   Keep `Confirm` for the allow-all gates (`ALLOWED_REPOSITORIES='*'`,
   `ALLOWED_TRIGGER_AUTHORS='*'`, automatic reviews): they must stay
   explicit, fail-closed choices, never implicit defaults.

3. **Key-presence checks (provision.go `stepPreflight` / `stepPreflightLight`,
   and the new target/key verification)** — today they read
   `preflight.MistralAPIKeyPresent()` (env only). The entrypoint sets the
   process env after a hidden prompt, so they pass; the cleaner check is
   `e.deps.Mistral.APIKey != ""`, which also covers a key injected directly
   into the client by a future caller.

4. **Semantic messages** — `Show` calls that carry a severity can move to
   `Note(ctx, kind, msg)` for distinct INFO/OK/WARN/ERROR rendering.

5. **Web assistant (`internal/webui`, web owner)** — can implement the same
   optional interfaces natively (HTML forms) so the engine's typed choices
   render in both surfaces; until then the engine's `Ask`/`Confirm` fallback
   keeps the web flow working.

## Tests

- `internal/terminalui`: mode detection, plain prompts, safe defaults,
  invalid-input reprompts, ctx cancellation of a blocked prompt, hidden-input
  refusal on non-TTY, no-echo guarantee, Select/MultiSelect line-based
  behavior, manual-step confirm/abort, stage rendering with a fake clock,
  log-bridge parsing (including partial writes and verbose forwarding), the
  update step subset, and the golden plain-mode transcript with a no-ANSI
  assertion.
- `internal/cli`: key present / absent-non-TTY / prompted / cancelled /
  empty paths (no echo, in-memory only, cleanup clears only what we set),
  fail-fast without a key before the assistant starts, briefing + stage
  wiring, EOF mid-prompt (SSH disconnect) and real SIGINT (Ctrl-C) both
  stopping cleanly with a resumable state, update key refusal, help text
  discoverability, and the full e2e setup driven with a **prompted** key
  asserting no leak into output or state.

Run everything with `go test -race ./...` (the release gate).

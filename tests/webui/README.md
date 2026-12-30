# WebUI browser checks

Browser-level checks for the embedded loopback web assistant
(`internal/webui`), covering issues #6 (native form submissions rejected
under `Referrer-Policy: no-referrer`), #10 (prompt-ID safety: stale,
repeated and out-of-order form submissions) and #7 (the redesigned
wizard: states, same-origin assets, automatic status refresh, malformed
answer and abort identifier rules, and the real-binary lifecycle: final
completion/error pages with a bounded, user-closeable shutdown).

## What is checked

In real Chromium and WebKit, with JavaScript disabled (native HTML forms
only):

- **Issue #6**: native form POSTs (confirm, ask, manual) carry a matching
  `Origin` header under the `same-origin` referrer policy and are accepted.
- **Issue #10**: every form carries the pending prompt's `prompt_id`;
  submissions with a stale, repeated, missing or out-of-order identifier are
  rejected with a recovery page (HTTP 409) without consuming the pending
  prompt; the abort endpoint validates the identifier too, including a
  browser-driven stale form that lands on the recovery page.
- **Issue #7**:
  - the welcome, waiting, prompt and completion states render on the
    embedded stylesheet (`/assets/setup.css`, fonts and pixel art served
    same-origin with correct content types, under the strict CSP);
  - idle pages auto-refresh the status same-origin (`meta refresh`) while
    pages with a pending prompt or a finished setup never do;
  - a malformed answer (for example a confirm answered with something
    other than yes/no) is refused with HTTP 400 BEFORE the prompt is
    consumed;
  - an abort with a stale nonempty identifier is refused with HTTP 409
    even when no prompt is pending, while an intentional abort while idle
    (empty identifier) is still honored.
- **Issue #7 lifecycle** (the real binary keeps the loopback assistant
  alive in a bounded way after the engine returns, so the browser user
  sees the outcome instead of a dead connection):
  - a finished run renders the final completion page with its close form;
    the close form is a native, keyboard-operable POST (focus + Enter)
    that is token- and origin-checked like every state-changing endpoint,
    answers with a confirmation page that never leaks the token, and ends
    the bounded shutdown immediately;
  - a failed run renders the error page with the engine's message, the
    failed stage marked in the indicator, the resume command
    (`mistral-review setup`) and the close form;
  - a failed UPDATE run renders the update copy instead: the error page
    names the update, its resume command
    (`mistral-review update --release-version 0.1.1`) and the update stages
    only — never setup instructions;
  - neither final page auto-refreshes nor offers the abort form;
  - the shutdown is bounded (grace after the final page was served, hard
    cap from the run's end) and never entered at all by terminal mode or
    automation — covered by the Go tests in `internal/webui` and
    `internal/cli`.
- **CSRF still enforced**: foreign `Origin` and wrong token are rejected
  (HTTP 403); exact `Host` header is enforced.
- **No leakage**: recovery pages never echo the session token or submitted
  values.
- **Responsive**: key states are captured at a 390px mobile viewport.

## Layout

- `harness/main.go` — Go program that starts a `webui.Server` with synthetic
  prompts (no credentials, no real upstream services) and prints the loopback
  URL. Scenarios: `confirm`, `ask`, `manual`, `idle` (waiting state),
  `welcome`, `success` (completion state derived from the stage list),
  `finished` (completion state recorded via `Finish`, with the close form),
  `failed` (error state recorded via `Finish`, with the resume instructions),
  `update-failed` (an update run's error state: update copy, update resume
  command and update stages only),
  `stale` (two sequential prompts, for the browser-driven stale-form check),
  `recovery` (alias of `confirm`).
- `browser-check.mjs` — Playwright script that starts the harness as a
  subprocess, drives both browsers, and reports pass/fail per check.

## Running

```sh
# One-time setup
npm install
npx playwright install chromium webkit

# Run all checks
node browser-check.mjs

# Run with screenshot capture (for design review); files are named
# {browser}-{scenario}[-mobile]-{tag}.png
node browser-check.mjs --screenshots /tmp/webui-after-screenshots --tag after

# Run headed (visible browser) for debugging
node browser-check.mjs --headed
```

The Go unit tests in `internal/webui/webui_test.go` cover the same properties
at the HTTP handler level; this directory adds real-browser verification.

# WebUI browser checks

Browser-level checks for the embedded loopback web assistant
(`internal/webui`), covering issues #6 (native form submissions rejected
under `Referrer-Policy: no-referrer`), #10 (prompt-ID safety: stale,
repeated and out-of-order form submissions) and #7 (the redesigned
wizard: states, same-origin assets, automatic status refresh, malformed
answer and abort identifier rules).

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
- **CSRF still enforced**: foreign `Origin` and wrong token are rejected
  (HTTP 403); exact `Host` header is enforced.
- **No leakage**: recovery pages never echo the session token or submitted
  values.
- **Responsive**: key states are captured at a 390px mobile viewport.

## Layout

- `harness/main.go` — Go program that starts a `webui.Server` with synthetic
  prompts (no credentials, no real upstream services) and prints the loopback
  URL. Scenarios: `confirm`, `ask`, `manual`, `idle` (waiting state),
  `welcome`, `success` (completion state), `stale` (two sequential prompts,
  for the browser-driven stale-form check), `recovery` (alias of `confirm`).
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

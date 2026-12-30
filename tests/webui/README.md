# WebUI browser checks

Browser-level checks for the embedded loopback web assistant
(`internal/webui`), covering issues #6 (native form submissions rejected
under `Referrer-Policy: no-referrer`) and #10 (prompt-ID safety: stale,
repeated and out-of-order form submissions).

## What is checked

In real Chromium and WebKit, with JavaScript disabled (native HTML forms
only):

- **Issue #6**: native form POSTs (confirm, ask, manual) carry a matching
  `Origin` header under the `same-origin` referrer policy and are accepted.
- **Issue #10**: every form carries the pending prompt's `prompt_id`;
  submissions with a stale, repeated, missing or out-of-order identifier are
  rejected with a recovery page (HTTP 409) without consuming the pending
  prompt; the abort endpoint validates the identifier too.
- **CSRF still enforced**: foreign `Origin` and wrong token are rejected
  (HTTP 403); exact `Host` header is enforced.
- **No leakage**: recovery pages never echo the session token or submitted
  values.

## Layout

- `harness/main.go` — Go program that starts a `webui.Server` with synthetic
  prompts (no credentials, no real upstream services) and prints the loopback
  URL. Scenarios: `confirm`, `ask`, `manual`, `idle`.
- `browser-check.mjs` — Playwright script that starts the harness as a
  subprocess, drives both browsers, and reports pass/fail per check.

## Running

```sh
# One-time setup
npm install
npx playwright install chromium webkit

# Run all checks
node browser-check.mjs

# Run with screenshot capture (for design review)
node browser-check.mjs --screenshots /tmp/webui-screenshots

# Run headed (visible browser) for debugging
node browser-check.mjs --headed
```

The Go unit tests in `internal/webui/webui_test.go` cover the same properties
at the HTTP handler level; this directory adds real-browser verification.

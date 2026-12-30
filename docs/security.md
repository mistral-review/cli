# Security model of the local web assistant

`mistral-review setup` starts an embedded HTTP server — the local web
assistant — that drives the installation from the browser.

## Loopback only

- The listener binds `127.0.0.1` on a random free port. It is never reachable
  from the network.
- Every request's `Host` header must equal the listener address exactly;
  anything else gets `403`. This blocks DNS-rebinding attacks where a malicious
  website resolves to `127.0.0.1`.

## Action origin validation (CSRF)

- Every state-changing endpoint (`POST /api/respond`, `POST /api/abort`)
  requires the per-session token: 32 random bytes (256 bits), generated at
  server start, embedded in the served pages and never written to disk or
  logs. Comparison is constant-time.
- When an `Origin` header is present it must match the server origin
  (`http://127.0.0.1:<port>`).
- A malicious website open in the same browser cannot read the token
  (same-origin policy) and cannot forge the requests.

## GitHub callback state

- The manifest flow `state` is 32 random bytes, stored server-side with a
  1-hour expiry, compared in constant time, and **single-use**: it is deleted
  on first valid use, so a replayed callback is rejected.
- The callback only records the temporary `code` locally; the code is exchanged
  server-side with `api.github.com` within the hour. Neither the code nor any
  credential is ever rendered into a page.
- Refusal (Abort button / Ctrl-C), expiration and errors are handled: the step
  stays resumable and a fresh state is generated on rerun.

## Credential handling

- Credentials (App PEM, client secret, webhook secret) live only in
  `~/.mistral-review/credentials.json` (0600, directory 0700). The Mistral API
  key is read from `MISTRAL_API_KEY` at call time and never persisted.
- The CLI talks directly to `api.github.com` and `api.mistral.ai` over HTTPS.
  **No credential is ever transmitted to the project site, the landing page,
  or any third party.** The web assistant only ever talks to its own loopback
  server.
- All persisted step details, log lines and returned errors are redacted
  against known credential values before being written or displayed (tested:
  `TestSecretsNeverLeak`, `TestDoctorRedactsSecrets`, `TestUninstallHappyPath`).
- The release archive is scanned for credential files before use, and the
  directory sent to Mistral never contains the state directory.

## Response headers

Every response carries:

```text
Content-Security-Policy: default-src 'none'; style-src 'unsafe-inline';
  form-action 'self' https://github.com; base-uri 'none'; frame-ancestors 'none'
X-Content-Type-Options: nosniff
Referrer-Policy: no-referrer
X-Frame-Options: DENY
```

No JavaScript is served at all (`default-src 'none'`), no external resource is
loaded, and the only allowed form targets are the assistant itself and
`https://github.com` (the App creation form).

## Keyboard accessibility

The pages are plain HTML forms: semantic landmarks, a skip link, real
`<label for>` associations, native `<button>`/`<input>`/`<textarea>` controls,
visible `:focus-visible` outlines, and no mouse-only interaction. Every action
is reachable and operable from the keyboard alone; no script is required.

## What is deliberately out of scope

- Payload encryption on the Mistral side is not enabled by the worker; do not
  send repositories or credentials that require it without reviewing Mistral's
  payload-encryption guidance (worker README, "Security and operational
  limits").
- The assistant does not implement TLS: it is loopback-only, so plain HTTP is
  acceptable; all credential-bearing calls go to HTTPS API endpoints directly.

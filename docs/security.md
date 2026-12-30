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
  (`http://127.0.0.1:<port>`). Native form submissions from the assistant
  page carry this header because the pages are served with
  `Referrer-Policy: same-origin` (see *Response headers*): under
  `no-referrer`, native Chromium and WebKit both send `Origin: null` on
  form POSTs, which this check rejects — locking out legitimate Confirm
  and Refuse clicks (reproduced on v0.1.0 in both browsers, with
  JavaScript on and off).
- A malicious website open in the same browser cannot read the token
  (same-origin policy) and cannot forge the requests.

## Prompt replay protection

- Every rendered prompt carries a unique random identifier (16 random
  bytes, hex-encoded), embedded as a hidden `prompt_id` field in the
  respond and abort forms.
- A submission is accepted only when it presents the identifier of the
  currently pending prompt (constant-time comparison). Stale, repeated,
  missing or out-of-order identifiers — double clicks, multiple tabs,
  reload/back — are refused with a recovery page (HTTP 409) **without
  consuming the pending prompt**, so the legitimate form still works.
- The abort endpoint validates the identifier the same way whenever a
  prompt is pending.
- Recovery pages never echo the session token, submitted values or
  sensitive headers: only a fixed reason code and a link back to the
  current step.
- Before this protection (v0.1.0), forms carried no identifier: any
  request with a valid token consumed whatever prompt was pending,
  regardless of which page it came from, so a stale tab or a replayed
  form could answer a newer prompt. Verified with an identical request
  bearing a wrong `prompt_id`: accepted on v0.1.0 (HTTP 303, the engine
  received the answer) and refused with HTTP 409 on the fixed version,
  which left the prompt pending and then accepted the legitimate
  submission; a replay after consumption is refused with HTTP 409.

## GitHub callback state

- The manifest flow `state` is 32 random bytes, stored server-side with a
  1-hour expiry, compared in constant time, and **single-use**: the first
  valid callback delivers the code exactly once — whether it lands before or
  after the installer starts waiting — and any duplicate, replayed, expired
  or code-less callback is rejected. The state is removed when the code is
  consumed or the wait is abandoned.
- The callback only records the temporary `code` locally; the code is exchanged
  server-side with `api.github.com` within the hour. Neither the code nor any
  credential is ever rendered into a page.
- Refusal (Abort button / Ctrl-C), expiration and errors are handled: the step
  stays resumable and a fresh state is generated on rerun.

## Credential handling

- Credentials (App PEM, client secret, webhook secret) live only in
  `~/.mistral-review/credentials.json` (0600, directory 0700). The Mistral API
  key is read from `MISTRAL_API_KEY` at call time and never persisted.
- The store directory is created `0700` on first use. A pre-existing directory
  is only used when it is already user-only: the filesystem root, the home
  directory, a symlink and shared (non-user-only) folders — including a
  custom `--home` — are refused with an explicit error before any
  modification, so the CLI never replaces the permissions or ACLs of a
  third-party directory.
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
Referrer-Policy: same-origin
X-Frame-Options: DENY
```

No JavaScript is served at all (`default-src 'none'`), no external resource is
loaded, and the only allowed form targets are the assistant itself and
`https://github.com` (the App creation form).

`Referrer-Policy` is `same-origin`, not `no-referrer`: a native form POST
from the assistant page to itself must carry a matching `Origin` header
for the CSRF check above. Under `no-referrer`, native Chromium and WebKit
send `Origin: null` on form submissions, which the check rightly rejects —
locking out legitimate users. `same-origin` still sends no referrer to any
third-party site.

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

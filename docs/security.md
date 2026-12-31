# Security model of the local web assistant

`mistral-review setup` starts an embedded HTTP server on the local machine.
In web mode it drives the installation from the browser; in terminal mode the
same minimal server remains available for the GitHub App manifest callback.
The server is not a central service and is not intended to be exposed to the
network.

## Loopback and Host validation

- The listener binds `127.0.0.1` on a random free port. It does not bind a
  public interface.
- Every request's `Host` header must equal the listener address exactly,
  including the port. Other hosts receive `403`. This is a DNS-rebinding
  defense; do not disable it to make a tunnel or proxy work.
- The assistant uses plain HTTP on loopback. Credential-bearing product API
  calls go directly to HTTPS endpoints from the CLI.

For SSH, forward the displayed port unchanged and open the printed URL; see
[terminal.md](terminal.md#ssh-and-remote-terminals). `--no-browser` does not
change these requirements.

## Action tokens and Origin validation

Every state-changing endpoint (`POST /api/respond`, `POST /api/abort`, and the
final-page `POST /api/close`) requires the per-session token: 32 random bytes
(256 bits), generated at server start, embedded in the served forms and never
intentionally written to disk or logs. Comparison is constant-time. The token can be supplied in the form or
the `X-Mistral-Review-Token` header.

When an `Origin` header is present, it must exactly match the server origin
(`http://127.0.0.1:<port>`). A foreign origin is rejected. The implementation
checks Origin when supplied; it does not claim that every possible non-browser
client must send one, so the token, Host and prompt-ID checks remain separate
layers.

Responses use `Referrer-Policy: same-origin`, not `no-referrer`. This allows
native same-origin form submissions to carry a usable Origin while still
preventing referrer leakage to third-party sites. The strict checks are not
relaxed to allow arbitrary origins.

## Prompt replay and malformed submission protection

- Every rendered prompt carries a unique random identifier (16 random bytes,
  hex-encoded) in a hidden `prompt_id` field.
- A response is accepted only when that identifier matches the currently
  pending prompt and the answer shape matches the prompt kind. Stale,
  repeated, out-of-order, missing or malformed submissions are refused before
  consuming the pending prompt.
- Double clicks, multiple tabs, reload/back and old forms therefore cannot
  answer a newer confirmation. The legitimate current form can still be used
  after a rejected stale submission.
- Abort validates the same identifier when a prompt is pending. A nonempty
  identifier submitted while idle is treated as stale; an intentional idle
  abort with no identifier is handled separately.
- The final-page close endpoint requires the same token and Origin checks, is
  accepted only after a final outcome exists, and never consumes or advances a
  prompt. It does not use a prompt identifier.
- Recovery pages use fixed reason codes and a link back to the assistant.
  They never echo the session token, submitted values, credentials or
  sensitive headers. Depending on the reason, the response is 400, 403 or 409.

These are application-level protections against stale and hostile forms; they
are not a substitute for keeping the assistant loopback-only.

## GitHub callback state

- The manifest flow `state` is 32 random bytes, stored server-side with a
  one-hour expiry, compared in constant time and delivered at most once.
  Duplicate, replayed, expired, unknown or code-less callbacks are rejected.
- A callback that arrives before the installer starts waiting is retained until
  the wait consumes it or the wait is abandoned; it is still delivered only
  once.
- The callback records the temporary `code` locally. The CLI exchanges it
  server-side with `api.github.com` within the hour. Neither the code nor any
  credential is rendered into a page.
- Abort, expiration and errors leave the setup step resumable. A rerun creates
  a fresh state; old browser pages and callback URLs must not be reused after
  restarting the CLI.

## Final-page lifecycle

On a web run where a browser actually loaded the assistant home page, the
assistant keeps serving the final success or error page for a bounded period
after the engine returns, so the browser does not immediately lose the
result. It then closes itself, or closes earlier when the user chooses
**Close the assistant**. The window is gated on an observed browser visit
(the home page being served), not on stdin being a terminal: a piped stdin
with a connected browser still gets the final page, and a run no browser ever
connected to — automation, CI, or a terminal stdin with `--no-browser` —
exits immediately and never waits out the window. Terminal mode never enters
the window at all. The final page is a status report, not proof of live review
delivery; use the resume and doctor commands printed there.

Both `setup` and `update` web runs use this lifecycle, and the final pages
name the command that actually ran: an update run renders its own outcome,
its own resume command (`mistral-review update --release-version X.Y.Z`) and
only the stages an update re-runs — never setup instructions. For CLI v0.2.0+
discovery, `X.Y.Z` must be the **resolved** candidate (or the explicit pin),
never a freshly rediscovered target on retry; non-deploy outcomes must not
render a successful deployment. `self-update` is terminal-only and starts no
assistant.

### Close endpoint security

- `POST /api/close` requires the same per-session token and Origin validation
  as every state-changing endpoint; a wrong token or foreign origin is
  refused with `403` and leaves the server running.
- It is accepted only after a final outcome was recorded (the run finished or
  stopped); before that it is refused with `409`, because no legitimate page
  renders the close form earlier.
- Closing never consumes, answers or advances a prompt, and involves no
  prompt identifier: it only ends the bounded shutdown window.
- The confirmation page is rendered into a buffer, written with an explicit
  `Content-Length` and flushed BEFORE the shutdown is signaled, so the
  browser receives the complete response even though the process exits
  immediately after.
- The shutdown remains bounded regardless: grace period after the final page
  was served once, then a hard cap from the run's end. A user who walks away
  never leaves the process hanging.

## Credential handling

- GitHub App credentials (PEM, client secret and webhook secret) are stored
  through an injectable credential-store interface (`internal/vault`), scoped
  to a random nonsecret installation identifier (crypto/rand, 16 hex
  characters) generated once and persisted in `state.json`, bound to the
  canonical state directory. Vault entries use the key format
  `mistral-review/<installation-id>/<field>`, so two installations never
  overwrite each other's entries.
- **Secret values** (PEM, client secret, webhook secret) live exclusively in
  the configured vault backend. **Non-secret metadata** (backend name,
  installation ID, migration timestamp, GitHub App ID, App slug, client ID)
  lives in `state.json`.
- **Backends**:
  - **Native OS vault** (`KeyringStore` via zalando/go-keyring v0.2.9):
    macOS Keychain, Windows Credential Manager/DPAPI, Linux Secret Service
    (D-Bus; GNOME Keyring/KWallet compatible). The `auto` selection probes
    the native vault with a real canary Set/Get/Delete cycle using a unique
    random key. When usable, the native vault is selected. When NOT usable,
    `auto` **fails with actionable guidance** — it never silently selects
    plaintext.
  - `file`: the explicit restricted-file fallback — `vault-credentials.json`
    in the state directory with user-only permissions (0600 file, 0700
    directory on Unix; protected user-only DACL on Windows via
    `internal/securefs`). Selected explicitly via `--credentials-backend
    file` or `MISTRAL_REVIEW_CREDENTIALS_BACKEND=file` for headless/CI
    environments. Every write validates the directory BEFORE any secret
    bytes touch disk.
  - `mock`: in-memory, for tests only. Never used in production.
- **Size limits**: Windows Credential Manager limits passwords to 2560
  bytes; macOS Keychain limits service+username+password to ~3000 bytes
  combined. A 2048-bit RSA PEM (~1675 bytes) fits all backends. Larger
  values fail safely with explicit guidance — they are never truncated or
  split across entries.
- **Native OS vault round-trip validation has NOT been executed** in this
  build's verification environment. The backends are implemented against the
  go-keyring API contract and tested with mock/file backends. Real
  macOS/Windows/Linux vault validation remains a release check; see
  [limits.md](limits.md).
- **Platform access models and limitations**:
  - **macOS**: go-keyring invokes `/usr/bin/security` as a subprocess,
    passing the secret via stdin (never as a command-line argument, so it
    does not appear in process listings). The first access may trigger a
    macOS keychain authorization prompt; subsequent accesses depend on the
    keychain's ACL for the creating application. Over SSH without a window
    server session, `security` may fail with "User interaction is required"
    (classified as locked) — use the explicit file backend in that case.
  - **Windows**: go-keyring uses the Credential Manager API (CredWrite/
    CredRead/CredDelete) with DPAPI protection at the OS level. Generic
    credentials are limited to 2560 bytes per value.
  - **Linux**: go-keyring uses the Secret Service D-Bus API. On headless
    machines or over SSH without a D-Bus session bus, the call fails with
    "Cannot autolaunch D-Bus" (classified as unavailable). When a keyring
    daemon is running but locked, an unlock prompt may appear on the
    session's display — over SSH this prompt is not visible and the call
    may block until dismissed or timed out by the desktop environment.
    For SSH/headless/CI, explicitly select `--credentials-backend file`.
- **No silent plaintext fallback**: when the configured backend fails
  (locked, unavailable, permission denied, corrupted), the error is returned
  to the caller. The CLI never transparently writes credentials.json as a
  fallback. A backend recorded in `state.json` from a previous run always
  wins over the flag — there is no hidden downgrade after a previously
  successful vault write.
- **Legacy migration**: on upgrade, an existing `credentials.json` is
  migrated safely: (1) the legacy file is parsed and validated (required
  fields present, App identity consistent with `state.json`); (2) every
  secret is written to the vault; (3) every secret is read back and verified
  byte-for-byte; (4) non-secret metadata is persisted in `state.json`;
  (5) ONLY THEN is the legacy file removed. Any failure before step 5
  preserves the legacy file, making the migration resumable. The migration
  refuses to overwrite existing vault entries that differ from the legacy
  values. Ordinary deletion cannot guarantee erasure of old filesystem
  backups or snapshots — after migration, old backups may still contain the
  plaintext credentials and should be rotated or destroyed per your backup
  policy.
- `MISTRAL_API_KEY` is read from the environment at call time. If the CLI
  prompts for it, the value is held only in the process environment and cleared
  on exit; an exported key is not cleared by the CLI. It is not intentionally
  persisted in state, credentials, vault, logs or the deployed environment.
- The store directory is created user-only on first use. A pre-existing custom
  `--home` directory is used only if it is already user-only; the CLI refuses
  to replace permissions or ACLs on a shared/third-party directory. Empty
  paths, filesystem root, home directory and symlinked store paths are
  refused before modification.
- The CLI talks directly to the intended `api.github.com` and `api.mistral.ai`
  HTTPS endpoints. No credential is intentionally transmitted to the project
  site, landing page or an unrelated third party. Automatic workspace-secret
  writes send only the required values to the confirmed Mistral workspace;
  the provisioning key, webhook signing secret and App client secret are not
  bound to the worker. GitHub App credentials authenticate GitHub calls;
  managed Mistral runtime uses its own workspace runtime identity (a
  platform-mounted service-account token where provided, or its own configured
  runtime credential), not the installer machine's temporary key by default.
- Persisted step details, log lines and returned errors are redacted against
  known credential values. HTTP error bodies and raw deploy output are
  withheld because they may echo secrets.
- Release archives are scanned for credential-like files before use, and the
  directory sent to Mistral is isolated from the state directory.
- CLI v0.2.0+ `self-update` is deliberately independent of this credential
  system: it reads no state directory or Mistral credentials, makes only
  unauthenticated official GitHub HTTPS requests, and mutates no remote
  deployment or GitHub App; its staged `version` subprocess receives a filtered
  environment with credential-like variables removed. Only the running
  executable is replaced; see
  [release-contract.md](release-contract.md#cli-self-update-cli-v020).
- Worker commands expose `--github-api-url` (or
  `MISTRAL_REVIEW_GITHUB_API_URL`) for GitHub/worker release **metadata** and
  `--release-base-url` (or `MISTRAL_REVIEW_RELEASE_BASE_URL`) for worker
  archive downloads. These overrides are intended for explicit fake services
  and advanced trusted configurations. The GitHub endpoint can receive
  credential-bearing App requests, so use a trusted HTTPS host (loopback HTTP
  only for isolated tests); never point it at an untrusted service. Overrides
  do not bypass target verification, compatibility policy, or checksum checks.
  CLI `self-update` deliberately ignores them and uses only its hardcoded
  official HTTPS endpoints.

### Windows self-update interruption recovery

Windows replacement uses two renames because a running executable is locked:
the current binary is moved to a specific `.mistral-review.old.<random>` backup,
then the staged binary is renamed into place. A crash between those renames can
leave the normal executable path absent and the backup beside it. Close all
`mistral-review` processes, identify the exact backup named by the error or by
its path and timestamp, verify that it is the intended previous binary, and
restore only that specific file with the official installer or a careful manual
rename. If both paths exist or ownership is unclear, stop and ask a maintainer
rather than overwriting either one.

Never delete or overwrite arbitrary `.mistral-review.old.*` or
`.mistral-review.new.*` files: they may be the only recoverable binary or another
process's in-flight update. The updater removes only the exact backup it created
after a successful replacement, best-effort; a leftover backup is reported for
manual cleanup after the process exits. A failed rollback names the exact
backup to preserve for recovery.

## Response headers and embedded assets

Every response carries the following policy (formatted here for readability):

```text
Content-Security-Policy: default-src 'none'; style-src 'self'; font-src 'self'; img-src 'self'; form-action 'self' https://github.com; base-uri 'none'; frame-ancestors 'none'
X-Content-Type-Options: nosniff
Referrer-Policy: same-origin
X-Frame-Options: DENY
```

The assistant serves its stylesheet, fonts and artwork from embedded,
same-origin assets. It serves no JavaScript and loads no external font, CDN,
tracker or analytics resource. The only allowed external form target is
`https://github.com` for the App manifest. Idle/waiting pages can use a
same-origin meta refresh as a no-JavaScript status fallback; pages with a
pending prompt or finished setup do not auto-refresh.

## Keyboard and accessible use

The templates use semantic landmarks, a skip link, labels, native controls,
visible focus styling and native forms, so the documented flows do not require
JavaScript or a mouse. Terminal mode also provides plain and accessible
line-based prompting. These design provisions do not prove every browser,
screen reader, mobile device or SSH client; real accessibility and packaged
journey coverage remains a validation item in [limits.md](limits.md).

## Verification boundary and deliberate limits

- Browser/process tests use fake GitHub, Mistral and release upstreams. They
  can exercise real executable and form behavior without real accounts, but
  they do not prove live GitHub/Mistral API schemas, permissions or review
  delivery. See [e2e.md](e2e.md) and [limits.md](limits.md).
- CLI v0.2.0+ self-update and discovery are documented from source and
  fake-endpoint contracts only, not live validation.
- Payload encryption on the Mistral side is not enabled by the worker; review
  Mistral's payload-encryption guidance before sending repositories or
  credentials that require it.
- The assistant does not implement TLS. Loopback-only HTTP is intentional;
  do not expose it through an untrusted proxy or network interface.
- Setup completion, a successful deploy and a doctor report are not proof of
  an end-to-end review. Verify a real mention and the resulting pull-request
  comment before claiming the chain works.

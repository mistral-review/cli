# Limits and interfaces to verify

Honest status of this implementation. Everything below is either simulated in
tests or explicitly unverified; nothing here has been run against real
accounts.

## What is tested (local and simulated only)

All tests run with fake services (`httptest` servers, scripted UIs, fake
runners) — no real GitHub/Mistral account, no real credentials, no deployment:

- release download, SHA256 verification, extraction safety, contract refusals
  (any `deployment` key in the distributed archive — populated, empty or
  `null` — credential files, path traversal, symlinks);
- deployment block helpers: read-back of the complete raw block (unknown
  fields preserved), validation refusals, reinjection into a clean extraction
  (exclusive, idempotent, refusal on a different existing block);
- update safety: block reinjected before the redeploy, staged commit (a
  failed deploy leaves the active release untouched), refusal on an absent or
  incoherent target, same-version idempotent redeploy, pre-existing deployment
  flag preserved across redeploys, deployment name never guessed;
- **real artifact test**: `TestFetchAgainstRealDistArtifacts` serves the actual
  `../workflow/dist/{checksums.txt,mistral-review-workflow_0.1.0.tar.gz}` over
  httptest and runs the Fetcher against them (SHA256, root `mistral.json`, no
  personal target, fail-closed worker checks present in the extracted
  `filters.py`); it skips cleanly when the neighboring repository is absent
  (CI). `TestFetchAgainstRealDistArtifactsDetectsTampering` proves a modified
  `checksums.txt` is rejected against the real archive;
- fail-closed allowlist alignment: `WorkerEnv` never emits an empty
  `ALLOWED_REPOSITORIES`/`ALLOWED_TRIGGER_AUTHORS`, `*` appears only via the
  explicit global-authorization choice, `*` inside a typed list is rejected,
  and the engine tests assert the exact values handed to the user for the
  Studio secrets and the bindings transmitted in the PATCH;
- full `setup` happy path against fake GitHub/Mistral/release services,
  asserting exact request payloads;
- resume after interruption (context cancel) without duplicate resources;
- ambiguity model: interruption before any remote call leaves the step
  pending; interruption after the remote-call marker, a crash while
  in_progress with the marker set, and save errors all stop the run and make
  the duplicate guards fire on resume (reconciliation mandatory);
- resume after ambiguous failures (webhook/trigger/App) using the duplicate
  guards;
- refusal paths (target, cleanup) creating nothing;
- `update` preserving App, credentials, webhook, trigger and target;
- `spec.secrets` PATCH safety: no PATCH when the GET fails, when the list is
  absent/malformed, on a target-name mismatch, or without a recorded
  deployment name — manual Studio fallback instead; unknown fields on
  preserved bindings survive the merge;
- first-review verdict: pre-existing events never declare the review tested,
  only post-baseline events count, no baseline means never tested, and the
  result disclaims PR linkage;
- secret redaction in state file, logs, UI messages, returned errors, doctor
  and uninstall outputs; HTTP error bodies and the raw deploy output are
  never surfaced (they may contain secrets);
- web assistant security: loopback bind, Host validation, token + Origin
  checks, single-use/expiring callback state, no code/credential rendering,
  security headers, abort endpoint;
- web status page vs engine concurrency under `-race` (the status page reads
  the atomically-written persisted state, never the engine's memory);
- `doctor` read-only behavior (asserts every remote call is a `GET`) and
  mismatch/corruption detection;
- `uninstall` confirmation flow, preservation of pre-existing resources, zero
  remote calls, surgical local wipe (third-party files and symlink targets
  preserved, dangerous directories refused).

## Distribution — what is verified locally

The binary distribution (`.goreleaser.yaml`, `.github/workflows/`,
`install.sh`, `install.ps1`, `tests/install/`) is verified locally on the
development machine (macOS arm64, Go 1.27.5) — against local fixtures and a
disposable copy of the repository, not against live services:

- `goreleaser check` validates the configuration; a full
  `goreleaser release --snapshot` in a disposable copy of the repo built all
  six targets (darwin/linux/windows × amd64/arm64), produced the four
  `.tar.gz` + two `.zip` archives with the binary at the archive root
  (`.exe` on Windows, PE32+ verified), a `checksums.txt` that passes
  `sha256sum -c`, and the version stamp injected via ldflags
  (`mistral-review version` prints the snapshot version);
- cross-compilation of all six targets with `GOOS`/`GOARCH` builds;
- `actionlint` reports zero errors on both workflows; every action is pinned
  to a commit SHA verified against the upstream repository (HTTP 200 on the
  commit page) at the time of writing;
- `shellcheck` and `sh -n` are clean on `install.sh` and
  `tests/install/run.sh`;
- `tests/install/run.sh`: 10/10 tests pass (pinned install with native
  platform detection, stable resolution, checksum mismatch refusing and
  keeping the existing install, missing checksum entry, missing
  checksums.txt, invalid versions, unsupported arch/OS, Windows refused);
- `tests/install/run.ps1`: 8/8 tests pass under pwsh 7.7 on macOS through the
  documented `MISTRAL_REVIEW_OS=windows` test hook (the user-PATH test is
  skipped off Windows and runs on the Windows CI runner);
- pipe-mode installation — the documented `curl | sh` and `irm | iex`
  one-liner shapes, with the installer script itself served by the local
  fixture server: pinned and stable installs, PATH messaging (install dir on
  `PATH` / not on `PATH`), SHA256 mismatch refusing and keeping the existing
  install, missing `checksums.txt`, uppercase and CRLF `checksums.txt`
  accepted, and the full script consumed in pipe mode (no stdin stealing);
  for `install.ps1` additionally: the interactive session survives `iex`
  (the installer only exits when run as a script file), the caller's
  `$ErrorActionPreference` is restored, and a missing `LOCALAPPDATA` fails
  with a clear message;
- the installer test suites run against a local fixture HTTP server
  (`tests/install/fixture_server.py`) — no network, no real releases.

**Not verified (needs the live repository):** a real `workflow_dispatch`
release run, the GitHub Environment `release` approval flow (the environment
with required reviewers does not exist yet), a real ghcr.io push and its
public-visibility activation, the Windows/macOS/Linux runner legs of
`.github/workflows/ci.yaml` (in particular `go test -race` on
windows-latest, which needs the runner's C toolchain), and the `stable`
resolution against the real GitHub API (tested only against fixtures).

## What is NOT verified yet (needs a real test account)

Per the issue's own verification section, these remain to be done on a blank
machine with a test account — deliberately not done here:

1. Real `gh` / `mistral` authentication flows and the exact shape of
   `mistral context show` on a fresh machine.
2. The GitHub manifest flow end-to-end in a real browser (creation,
   redirect, code exchange within the hour, real slug derivation).
3. `mistral apps deploy --from-disk` on a real workspace: **experimental
   flag**, unvalidated for first deploy, redeploy and restart-after-stop
   (issue #3). The pushed-commit alternative is documented but not automated.
4. The Mistral API payloads against a real workspace (webhook, trigger,
   `spec.secrets` PATCH) and the real response field names.
5. A real end-to-end review (mention, `security` mention, refused author,
   redelivery without duplicate) and the first-review polling.
6. Real uninstall deletions in GitHub and Studio.

## Interfaces to verify before relying on them

These are used defensively (best-effort, with manual fallbacks) but their
exact contract is not confirmed in the consulted documentation:

| Interface | Status in this CLI | To verify |
| --- | --- | --- |
| `GET /v1/workflows/deployments/<name>` (read existing bindings) | used only when the response carries a well-formed `spec.secrets` list and the same deployment name; otherwise the secrets step falls back to a manual Studio checklist and never PATCHes | existence, auth scope, response schema |
| `PATCH /v1/workflows/deployments/<name>` semantics | assumed to replace `spec.secrets` only (merge-patch on `spec`); unknown fields of preserved bindings are re-sent raw | whether the PATCH merges or replaces the whole `spec` — if it replaces, the manual Studio path is the only safe one |
| Deployment block written by `mistral apps deploy` | assumed to appear as a `deployment` key in the work directory's `mistral.json` after a deploy; read back raw and persisted in `state.json` for reinjection on update | that the deploy tool actually writes this block, and its exact field semantics (`workflow` vs deployment name) |
| `POST /v1/webhooks` response fields (`id`, `url`) | parsed defensively (`id`/`webhook_id`, `url`/`webhook_url`); manual URL prompt if absent | exact field names |
| `POST /v1/triggers` response fields (`id`) | parsed defensively; duplicate guard asks for the ID | exact field names |
| `GET /v1/triggers/<id>/events` item fields | parsed defensively (`status`/`state`, `created_at`/...) | exact item schema |
| `mistral apps deploy --json` output shape | deployment name parsed defensively across common shapes; falls back to the configured default | exact JSON schema |
| `DELETE /v1/webhooks/<id>`, `DELETE /v1/triggers/<id>` | **not called anywhere** — uninstall documents manual Studio deletion only | whether these endpoints exist and their semantics (some doc summaries mention them; unverified here) |
| `PATCH /app/hook/config` with app JWT | implemented per GitHub docs referenced by issue #3 (RS256, `exp` < 10 min); manual UI fallback on failure | real behavior on a test App |
| `GET /app/hook/config`, `GET /app/installations` with app JWT | implemented per GitHub docs referenced by the prototype | real behavior on a test App |
| Worker release archive layout | contract defined in [release-contract.md](release-contract.md); the Fetcher is tested against the real `0.1.0` dist archive served over `httptest` (above), but no published worker release has been driven end-to-end | test `setup` against each published worker release |

## Known limits

- **Deployment block assumption (cross-review fix).** The update path relies
  on the deploy tool writing a `deployment` block into the work directory's
  `mistral.json`; this is simulated in tests but unverified against the real
  CLI. If a real deploy writes no block, `update` refuses (target absent) by
  design — the deployment name and target must then be handled manually.
- **Preflight trimmed to actual usage.** Only the Mistral CLI and
  `MISTRAL_API_KEY` are required; `gh`/`git`/`curl` are not checked because
  the installer never runs them (GitHub steps run in the browser, API calls
  use the App JWT). If a future feature needs one of them, re-add the check.
- **Surgical wipe granularity.** `uninstall` removes only installer-named
  files; a third-party file that happens to share an installer name inside
  the store directory (e.g. a `state.json` the user placed there) is removed
  with it. Dangerous directories (root, home, symlinked home) are refused.
- **Worker allowlist semantics changed (cross-review).** Since worker 0.1.0 the
  allowlists fail closed (empty = refuse every event) and trigger defaults are
  mention-only. The CLI is aligned (always transmits explicit lists, `*` only
  on explicit choice); installations configured with the previous CLI revision
  may have empty allowlist bindings and must re-run `setup`/`update` to bind
  them.

- **No delete automation.** `uninstall` cleans local state and prints a manual
  checklist; remote resources stay until the user deletes them in GitHub /
  Studio. This is intentional (no invented API).
- **Secrets creation is manual.** The Mistral Secrets Manager creation API is
  not part of the documented contract consulted; the CLI lists the exact
  secrets to create in Studio and binds them afterwards.
- **GitHub App creation and installation are manual** (browser confirmations);
  a PAT cannot perform them silently.
- **`--from-disk` is experimental** in the Mistral CLI; if it fails, the
  documented fallback is pushing the extracted release to the user's own
  repository and deploying from the pushed commit.
- **Single user per state directory.** The state format has no multi-profile
  support; use `MISTRAL_REVIEW_HOME`/`--home` to separate installations.
- **No `latest` resolution.** `update` requires an explicit
  `--release-version X.Y.Z` (asset names embed the version).
- **Loopback HTTP without TLS** for the assistant (acceptable on loopback);
  all credential-bearing calls go to HTTPS endpoints directly.
- **English-only UI and docs** for this iteration.
- The Vibe skill (`skill/SKILL.md`) delegates to the CLI binary; it is not
  installed by the CLI itself — copy it to `~/.vibe/skills/mistral-review/`
  (see README).

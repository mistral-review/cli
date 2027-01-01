# Limits and interfaces to verify

This document separates local/simulated evidence from live validation. The
implementation contains defensive fallbacks for several externally controlled
interfaces; a fallback is not proof that the live service behaves as expected.

**The documented verification scope does not include a real GitHub or Mistral
account, credential, paid deployment, direct REST deployment or end-to-end
review.** Do not read a successful unit test, fake-upstream journey, setup
summary or doctor report as a live guarantee.

## What is covered locally and with fakes

The repository's tests use `httptest` servers, scripted UIs, fake runners and
fake credentials. Coverage includes:

- release download, SHA256 verification, safe extraction, archive contract
  refusals, credential-file scans, deployment-block read-back/reinjection and
  update staging/refusal behavior;
- CLI v0.2.0+ source tests with fake release endpoints for CLI latest/pinned
  resolution, checksum/archive/staged-version refusals and binary preservation,
  plus simulated worker discovery, compatibility metadata, pins/downgrades,
  pending-target resume and declined/deploy-guard outcomes. These are
  local/fake contracts, not live official-release or Mistral validation;
- exact-pin prerelease support (strict semver `X.Y.Z-suffix` versions such as
  `0.3.0-rc.1`) tested against loopback fakes only: prerelease pin acceptance
  through the installer, CLI self-update, worker update and setup paths; pin
  release-metadata refusals (draft, prerelease-flag mismatch in both
  directions, tag mismatch, missing release); stable-only automatic
  latest/discovery; semver precedence comparisons and downgrade policy;
  the setup downgrade guard below the recorded version; wipe of prerelease
  extraction directories; a GoReleaser build from
  a disposable clone tagged `v9.9.9-rc.1` (exact asset names and version
  stamp); and the release workflow's validate/publish scripts extracted
  verbatim and scenario-tested with stub `git`/`gh`. No real tag, release,
  dispatch or publication was performed;
- resumable state transitions, remote-call markers, interruption and crash
  ambiguity, duplicate guards, refusal paths and preservation of completed
  steps;
- stable target resolution and revalidation, including renamed workspaces,
  changed IDs, name-only legacy state, key/target mismatch and post-deploy
  workspace checks;
- external deploy argument construction, separated stdout/stderr, defensive
  JSON/modules parsing, structured error allowlists and redaction;
- deployment before/after identity reconciliation, exact-ID/name matching,
  duplicate/ambiguous candidates and reuse instead of blind redeploy;
- workspace-secret naming, multiline values, permission/error classification,
  per-install namespaces, operation versus intent metadata, explicit
  uncertain-write reconciliation, read-merge-write preservation and post-PATCH
  verification helpers;
- web assistant loopback/Host/token/Origin checks, prompt IDs, recovery pages,
  callback state, security headers and credential redaction;
- terminal plain/accessible/interactive prompting, safe defaults, hidden-input
  refusal on non-TTY input, cancellation, stage rendering and resume behavior;
- doctor read-only behavior and uninstall inventory/local-wipe safety,
  including namespaced secret ownership with per-record validation
  (namespace, key/name, expected env, workspace ID and metadata coherence),
  short-namespace and cross-workspace refusals, and ambiguous/legacy records
  reported without content;
- credential vault store: installation-scoped save/load/delete round trips,
  exact multiline PEM preservation, large payload handling, distinct
  installation namespaces, migration success/failure/interruption/retry,
  locked/unavailable/missing/corrupted backend handling, no silent plaintext
  fallback, backend and installation ID mismatch refusal, scoped uninstall
  (one installation's deletion never affects another), and metadata redaction
  (no secret values in state.json);
- installer fixtures and release-equivalent artifact checks described in
  [distribution.md](distribution.md) and [e2e.md](e2e.md).

The committed wiring tests also exercise the real `stepSecrets` entrypoint:
automatic routing with a confirmed workspace ID, read-only identity recovery
with explicit confirmation when the ID is empty, refusal on a
deployment-workspace mismatch and on ambiguous recovery, and a rerun without
duplicate PUTs or PATCHes. These are fake-upstream integration tests, not
packaged end-to-end or live-workspace evidence.

These are simulated or local checks. In particular, a test of
`provisionWorkspaceSecrets` or a secret helper does not by itself prove that
every packaged setup journey exercised the integrated path. Check the actual
release/e2e result before claiming that a specific wired journey passed.

Public reference reachability was checked without credentials for this guide:
`https://console.mistral.ai/api-keys` returned HTTP 200
after redirecting to Mistral login, and the Mistral secrets, deploy-paths and
deployments documentation URLs returned HTTP 200. This establishes only that
the pages were reachable then; it does not validate key creation, scopes,
API schemas, permissions or a live installation.

## What is not verified yet

The following require an authorized test account/disposable workspace or a
real release environment, and remain explicit release checks:

1. Real GitHub App manifest creation, code exchange, installation and App JWT
   behavior in a fresh browser and account.
2. Real `mistral login`, `mistral whoami --json`, `mistral context show --json`
   and the exact structured context schema on a fresh machine.
3. Real `mistral apps deploy --from-disk` first deploy, redeploy, restart and
   failure behavior. `--from-disk` is experimental in the external CLI; exit
   codes alone do not identify the cause.
4. Live Mistral webhook, trigger, deployment GET/PATCH and event-history
   payloads, response fields, permissions and error semantics.
5. Live automatic workspace-secret PUTs, Developer/other role requirements,
   name/version behavior, collision handling, multiline PEM delivery, binding
   read-back and restart/reload behavior.
6. Ambiguous real writes (timeout, disconnect, 5xx, crash after remote call),
   including whether reconciliation prevents duplicate or unintended changes.
7. Direct REST archive upload/create/PATCH deployment. It is not implemented
   or adopted; see [deployment-identity.md](deployment-identity.md) for the
   exact packing, upload, rollout, identity, security and migration validation
   required before considering it.
8. A real `@<bot> review` or `@<bot> security` mention producing a review
   comment, including allowlist refusals, redelivery behavior and first-review
   evidence.
9. Real billing/cost outcomes for setup, mention-only reviews and automatic
   `opened`/`reopened`/`synchronize` triggers. No free-runtime promise is made.
10. Real uninstall deletion in GitHub and Studio. The CLI intentionally prints
    a manual checklist and makes no remote delete calls.
11. A real manual `workflow_dispatch` release, GitHub Environment behavior,
    ghcr.io publication/visibility and all hosted CI runner legs. Local
    release-equivalent checks are not a live publication.
12. Real packaged TTY and SSH journeys, including port forwarding, browser
    location, screen readers and mobile/accessibility behavior. Fake browser
    and non-TTY process coverage does not prove these environments.
13. CLI v0.2.0+ live update journeys: official GitHub CLI latest/pinned downloads
    and local replacement on each supported OS/architecture (including locked
    Windows cleanup and rollback), live worker discovery, and an authorized
    disposable real Mistral deployment covering consent, decline, integrity,
    resource preservation, reconciliation and billing. Fake endpoints do not
    satisfy these checks, and no such live validation is claimed here.
14. **Real OS credential vault round-trips** on macOS (Keychain), Windows
    (Credential Manager/DPAPI) and Linux (Secret Service / GNOME Keyring /
    KWallet). Native vault backends ARE implemented (`KeyringStore` via
    zalando/go-keyring v0.2.9) with canary probing, error classification and
    size-limit handling. Mock-backed and file-backed tests cover all
    lifecycle scenarios. However, **no real Keychain/Credential Manager/
    Secret Service entries were created** during verification — real vault
    round-trip validation remains a release check pending the maintainer's
    own validation.
15. **Live customized-prompt redeploys** (cli issue #26): `prompts
    apply`/`reset` and update carry-forward are verified only with fake
    archives, fake credentials and fake deploy targets. No real billed
    redeploy with an overlay was performed; `prompts apply`/`reset` also use
    the recorded confirmed deployment block without the full engine's live
    pre-deploy target revalidation (their post-deploy write-back IS verified
    against the recorded target — see
    [custom-prompts.md](custom-prompts.md#limitations)).

## Interfaces used defensively

| Interface | Current use | What still needs live verification |
| --- | --- | --- |
| `mistral context show --json` | Preferred structured target source; multiple shapes parsed defensively, IDs only when explicitly present; human-readable fallback | Exact schema, stable ID semantics, renamed/deleted/inaccessible targets and fresh-machine behavior |
| `GET /v1/workflows/deployments` | Key workspace resolution and before/after deployment snapshots; cursor pagination is bounded | Required `workspace_id`, item ID/name/time fields, pagination, auth scopes and wrong-workspace behavior |
| `GET /v1/workflows/deployments/<name>` | Best-effort read of `spec.secrets`; absent/malformed lists count as unknown | Existence, auth scope, exact name and response schema |
| `PATCH /v1/workflows/deployments/<name>` | Replacing `spec.secrets` only after read-merge-write and confirmation; complete read-back required for verified record | Whether PATCH merges or replaces all of `spec`, concurrency behavior and preservation of unknown fields |
| `PUT /v1/secrets/workspaces/{workspace_id}/{name}` | Automatic value writes with JSON `{"value":"..."}` and per-install names | Live auth/Developer role, name normalization/limits, versions, response behavior and collision semantics |
| Secret list/read metadata | Not implemented because no documented endpoint was identified | Whether a supported safe list/metadata operation exists; do not invent one |
| `POST /v1/webhooks` | Creates the Mistral webhook; ID/URL parsed defensively | Exact response fields and permission requirements |
| `POST /v1/triggers` | Creates a start_workflow trigger; ID parsed defensively | Exact response fields and permission requirements |
| `GET /v1/triggers/<id>/events` | Baseline and first-review polling; item fields parsed defensively | Exact item schema, ordering, statuses and whether an event can be tied to a PR |
| `mistral apps deploy --json` | External deploy mechanism; separated output and defensive name/error parsing | Actual v-current CLI output, modules shape, deployment block writing and experimental `--from-disk` behavior |
| Direct REST archive/deploy endpoints | Evaluation only; not called by this installer | Every item in the direct REST validation checklist in [deployment-identity.md](deployment-identity.md) |
| `DELETE /v1/webhooks/<id>`, `DELETE /v1/triggers/<id>` | Not called; uninstall is manual | Whether endpoints exist and their semantics; no delete automation is assumed |
| GitHub App JWT/hook/installation APIs | Implemented from the documented GitHub flows with manual fallbacks | Real App permissions, manifest conversion, hook configuration and installation visibility |

## Known limits and compatibility notes

- **Pre-existing startup probe on silent terminals (third-party).** Importing
  the Huh forms pulls in bubbletea v1.3.6, whose package `init()` calls
  `lipgloss.HasDarkBackground()`; on a terminal that answers neither the OSC 11
  background query nor the cursor-position probe (bare PTYs such as
  `script(1)`, dead serial lines — not real emulators, which answer the
  cursor probe instantly), termenv's built-in 5s timeout elapses once at
  startup before `main` runs. Measured: ~5.1s on a silent PTY. This predates
  the `--theme` flag; the theme's own auto-detection probe is separately
  bounded (~400ms, skipped for screen/tmux/dumb/background process groups).
  Removing the init stall requires pinning Lip Gloss's background before
  bubbletea's init — only possible by vendoring/patching a third-party module
  (e.g. a `replace` shim), a supply-chain decision left to maintainers.
- **External CLI required for deploy.** The direct REST path is not a drop-in
  replacement yet. The external `--from-disk` flag is experimental; the
  pushed-commit alternative is documented but not automated.
- **Preflight is not a permission oracle.** It can detect concrete API
  401/403 responses and advertised CLI flags, but cannot prove every live
  workspace feature, GitHub approval or management scope before creation.
- **Legacy secrets are not silently migrated.** Fixed-prefix v0.1.0 secrets,
  bindings and metadata require explicit Studio/state reconciliation.
  Namespaced automatic writes do not adopt them automatically.
- **Readable old state is not a universal update guarantee.** Format version 1
  remains readable, but stable IDs and a valid deployment block may be absent.
  `update` refuses an absent/incoherent target rather than guessing. See
  [release-contract.md](release-contract.md#version-compatibility).
- **Allowlists fail closed.** Worker 0.1.0+ refuses every event while
  `ALLOWED_REPOSITORIES` or `ALLOWED_TRIGGER_AUTHORS` is empty. Older empty
  bindings must be rebound explicitly.
- **No automatic restart.** Secret versions can change while a running worker
  keeps its started value. Restart only the intended deployment in Studio when
  authorized, then verify actual behavior.
- **No delete automation.** Remote resources remain until the user follows the
  manual GitHub/Studio checklist. Uninstall's local wipe is surgical and
  refuses dangerous store paths, but no remote deletion is implied.
- **Doctor/uninstall ownership labels are validated per record, not proof of
  live state.** Since the #8/#12 integration fix, both integrations share one
  classifier (`internal/doctor/ownership.go`): a record is claimed as owned
  only after per-record validation of its namespace against the installation
  namespace, the map key against the recorded name, the expected env var and
  its derived name, the workspace ID against the confirmed workspace, and
  metadata coherence. Legacy, cross-namespace, cross-workspace, malformed and
  unverifiable records are reported as ambiguous with their content withheld
  and no deletion suggested; created and updated records are labeled
  distinctly. Tests cover short namespaces, cross-workspace records, legacy
  records and malformed metadata. The residual limit: labels describe the
  **persisted records**, not the live remote state — never use an OK/origin
  label alone to delete or adopt a secret; verify the exact name, namespace
  and ownership in Studio.
- **These docs describe builds newer than the released v0.1.0.** The only
  published CLI release at the time of writing is v0.1.0. The hidden local key
  prompt, automatic namespaced workspace secrets, stable workspace/deployment
  ID recording, resume identity recovery, and the workspace-secret inventory
  in `doctor`/`uninstall` require a newer CLI (build from `main` or wait for
  the next release). CLI v0.2.0+ `self-update`, worker discovery,
  `--allow-downgrade` and `version --worker` are introduced in CLI v0.2.0.
  On published v0.1.0/older,
  bootstrap or upgrade with the official installer, keep
  `update --release-version X.Y.Z` explicit, prefer `--ui terminal`, provide
  `MISTRAL_API_KEY` through safe shell input (for example
  `read -s MISTRAL_API_KEY; export MISTRAL_API_KEY`), and expect the manual
  Studio secrets flow. See the version gates in
  [provisioning.md](provisioning.md) and the README.
- **Ambiguity cannot be eliminated.** Duplicate guards, intents and
  read-backs reduce risk; a crashed remote call can still have an unknown
  outcome. Follow reconciliation prompts and never retry billable/destructive
  actions blindly.
- **Single installation per state directory.** There is no multi-profile
  support. Use `--home` or `MISTRAL_REVIEW_HOME` to separate independent
  installations, and reuse the same home to resume one.
- **Published v0.1.0 has no latest-worker discovery or self-update.** It
  requires explicit `update --release-version X.Y.Z`; bootstrap/upgrade the CLI
  with the official installer. CLI v0.2.0+ behaviors exist only in a release that
  includes them (introduced in CLI v0.2.0).
- **Discovery is fail-closed, not a blanket compatibility guarantee.** Worker
  `0.1.0` is the baseline; later versions need a reviewed entry or a valid
  satisfied `minimum-cli-version: X.Y.Z` marker. Missing/malformed/duplicate
  required metadata and unverifiable dev CLI versions do not bypass the policy.
  Discovery never downgrades; an older explicit worker pin needs
  `--allow-downgrade`, and an older explicit CLI `self-update --version` pin
  warns and proceeds. Policy:
  [release-contract.md](release-contract.md#version-compatibility).
- **Prereleases are exact pins only, and unproven live.** Strict semver
  prerelease versions (`X.Y.Z-suffix`, for example `0.3.0-rc.1`) are accepted
  solely through explicit pins (installer `VERSION`/`-Version`, CLI
  `self-update --version`, worker `setup`/`update --release-version`);
  automatic latest resolution and worker discovery remain stable-only and
  refuse drafts and prereleases. Every pin is checked against the official
  release metadata (exact tag, no drafts, prerelease flag consistent with the
  suffix, contract assets). A prerelease worker pin additionally requires
  exactly one `minimum-cli-version` marker **equal to the pinned version**
  (the lockstep rule — never read from the stable-only reviewed list), which
  the running CLI must satisfy under semver precedence, so the CLI
  prerelease is released first or alongside; a prerelease running CLI
  satisfies a stable minimum only under semver precedence (`0.3.0-rc.1` does
  not satisfy `0.3.0`). An explicit setup pin older than the recorded worker
  version is refused; a plain setup rerun resumes the recorded version, and
  an interrupted setup prints a resume command carrying the explicit pin.
  No live prerelease
  tag, release, dispatch or installation has been validated — the behavior
  above is verified against fakes only, and a real prerelease publication
  (honest `--prerelease` marking, exact OCI tag) remains to be exercised.
- **Self-update is local and exact, with a Windows file-lock caveat.** It uses
  official CLI assets only, needs no credentials/state/remote mutation, checks
  SHA256 before extraction and verifies the staged version before replacement.
  Windows can retain a reported `.mistral-review.old.*` image after success;
  follow the printed cleanup/rollback path and never elevate.
- **Recorded worker version is not remote verification.** `version` reports the
  local CLI binary; CLI v0.2.0+ `version --worker` adds local worker/pending
  recordings. The available Mistral API does not expose the deployed worker
  version, so reachability does not prove what is running; verify in
  Studio > Deployments.
- **Loopback HTTP without TLS.** This is intentional for the local assistant;
  do not expose it through an untrusted proxy. Product credential calls use
  HTTPS directly.
- **Web/terminal completion is not end-to-end proof.** The UI can report step
  status while a manual action or live review remains unverified. Check the
  actual pull request and doctor warnings.
- **English-only UI and docs** for this iteration.
- **The Vibe skill is not installed by the CLI.** Copy `skill/SKILL.md` to
  `~/.vibe/skills/mistral-review/` as shown in the README; the skill delegates
  to the binary and does not provide a second provisioning implementation.

## Release evidence required before relying on a live installation

Use an authorized disposable workspace and test account to validate the exact
CLI/worker artifacts, permissions, deploy path, automatic secret writes,
resume/ambiguity behavior, doctor/uninstall ownership and a real review
mention. Observe billing and cleanup rather than assuming them. For direct
REST, additionally complete every packing, signed-upload, rollout, hardened
runtime, identity and migration check listed in
[deployment-identity.md](deployment-identity.md#direct-rest-deploy-evaluation-only-external-cli-retained).
For CLI v0.2.0+, also exercise official latest/pinned self-update on each native
OS/architecture (including Windows lock/rollback), live compatible discovery,
and a disposable real worker update with decline, resume/reconciliation,
resource-preservation and billing observations. For a prerelease line,
additionally publish one exact `X.Y.Z-suffix` tag through the manual workflow
and verify the honest prerelease marking, the exact versioned asset/OCI names,
and an exact-pin install/self-update/worker-update on each native platform.
Until then, describe the
installation and CLI v0.2.0+ update journeys as simulated or unverified, not as
live-proven setup or fully validated updates.

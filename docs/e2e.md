# End-to-end setup journeys

`tests/e2e` exercises the **compiled and installed CLI**, not in-process
handlers. It covers the process, native-browser, terminal, resumption,
credential-containment and installed-artifact requirements of issues #6–#13,
with #10 as the release-gate umbrella. Browser-level checks of the embedded
web assistant itself (prompt presentation, representative screenshots) live
in `tests/webui/browser-check.mjs` with their own separate npm dependencies;
this suite covers the process/browser journeys of the installed CLI and does
not duplicate those files. The dedicated `mock-contract` project is the one
exception to the compiled-CLI rule: its specs call the loopback fake Mistral
API directly over HTTP and assert the wire format against the public OpenAPI
schema, without building or installing the CLI (see below).

## Run locally

Prerequisites: Go 1.27.5+, Node.js 22.17+, pnpm 11.25.0, and a C toolchain for
the repository's normal race tests. All product upstreams used by the tests
are loopback fakes. Installing Playwright itself may download browser binaries;
that is test tooling setup, not a GitHub/Mistral product call.

```bash
pnpm --dir tests/e2e install --frozen-lockfile
# macOS / Linux:
pnpm --dir tests/e2e exec playwright install chromium webkit
# Windows (Playwright WebKit is not supported there):
pnpm --dir tests/e2e exec playwright install chromium

pnpm --dir tests/e2e test                         # all projects available on this OS
pnpm --dir tests/e2e exec playwright test --project=chromium
pnpm --dir tests/e2e exec playwright test --project=webkit
pnpm --dir tests/e2e exec playwright test --project=terminal
pnpm --dir tests/e2e exec playwright test --project=release
pnpm --dir tests/e2e exec playwright test --project=mock-contract
```

On Linux CI, use `playwright install --with-deps chromium webkit` to install
the host libraries as well. Generated binaries, installers' temporary state,
Playwright reports and traces live under ignored `tests/e2e/.e2e`,
`test-results` and `playwright-report` paths.

## What is executed

### Installed binary preparation

Before the tests, `scripts/prepare.mjs`:

1. Builds the test-only native `mistral` stub from `tests/e2e/stubcmd`.
2. Builds `cmd/mistral-review`, or selects the native asset from
   `E2E_RELEASE_DIR` when running against GoReleaser output.
3. For a local build, creates a release-equivalent archive containing the
   binary, `LICENSE`, `README.md`, `docs/` and `skill/SKILL.md`, plus
   `checksums.txt`. The fictitious local version is `9.9.9`; no tag or ref is
   created.
4. Serves those files on `127.0.0.1` only and invokes the repository's real
   `install.sh` or `install.ps1` with an allowlisted environment and an
   isolated install directory.
5. Refuses a missing asset, checksum mismatch, installer failure or installed
   `mistral-review version` mismatch. Tests execute the installed binary, not
   `go run` and not an in-process substitute.

To run the same suite against release output:

```bash
E2E_RELEASE_DIR=dist pnpm --dir tests/e2e test
```

The path is resolved relative to the repository root when it is not absolute.
The native asset is installed and executed; the release spec also requires all
six contracted OS/architecture assets and `checksums.txt` in `dist`.

For a no-tag, no-publication rehearsal of all six compile targets and the
complete dist-mode gate, build actual release-equivalent binaries and run:

```bash
pnpm --dir tests/e2e build:dist
E2E_RELEASE_DIR=tests/e2e/dist pnpm --dir tests/e2e test
```

The generated `tests/e2e/dist` directory is ignored. This is a local
release-equivalent rehearsal, not a claim that GoReleaser or a live release
dispatch ran.

### Mock contract project

The `mock-contract` project runs `specs/mock-contract.spec.mjs`: 14 specs
that validate the fake Mistral API's wire format against the public OpenAPI
schema at https://docs.mistral.ai/openapi.yaml, not against the Go
implementation. Each spec builds a `FakeStack` with only the Mistral HTTP
server listening on `127.0.0.1` — no browser, no compiled CLI, no installer
and no prepared runtime. Every spec gets its own `mkdtemp` directory under
the OS temp dir and removes it in a `finally` block, so the project shares
no state with the installed-CLI journeys and cannot collide with them. It
runs exactly once on every OS — including Windows, where the browser
projects are limited — as part of the default `pnpm --dir tests/e2e test`
run locally and in CI. All requests are loopback HTTP with explicit fake
credentials; no real product endpoint or credential is involved.

### Fake boundary and credentials

- GitHub, Mistral and worker-release HTTP services bind random ports on
  `127.0.0.1`. The native stub Mistral CLI is placed first on the child's
  `PATH` and records commands in the isolated run directory.
- The child environment is allowlisted. Real developer tokens, cloud
  credentials and `MISTRAL_API_KEY` are not inherited. The provisioning key and
  GitHub secrets are explicit fake values; the RSA private key is generated in
  memory for each run. No live account, quota, cloud resource or paid deploy is
  used.
- Browser contexts disable page JavaScript. Requests are limited to loopback,
  except the intercepted native GitHub manifest POST. That POST is answered
  locally and is never sent to GitHub. Other external requests are aborted and
  recorded as failures.
- Playwright WebKit rejects synthetic HTTP 302 fulfillment. The fake GitHub
  response therefore uses a zero-delay HTML meta refresh and a normal link to
  return to the real loopback callback. This is upstream simulation only; the
  callback listener, state validation, code conversion and subsequent CLI calls
  are real. No JavaScript is used.
- Failure output is redacted. Tests scan CLI output, browser HTML, non-secret
  `state.json`, downloaded/extracted worker files and deployment bindings for
  the generated values (including JSON-escaped forms). `vault-credentials.json`
  is checked separately for exact fake values, exact installation-scoped key
  set, and user-only permissions. The legacy `credentials.json` must be absent.
  Authorization headers are retained
  only in memory to prove the provisioning key is sent only to fake Mistral.

There are **no production build tags, test endpoints, credential bypasses or
other production backdoors** in this harness.

## Scenario coverage

| Area | Executable coverage |
| --- | --- |
| Native web forms (#6, #10) | Clean Chromium and WebKit journeys using real form clicks/submissions with JavaScript disabled; target and cost consent; text inputs; manual confirmations; manifest callback; Abort. |
| Stale and hostile submissions (#6, #10) | Two tabs holding the same `prompt_id`, a repeated/out-of-order submission, bad token, foreign origin, non-sensitive recovery and proof that the current prompt does not advance. |
| Wizard journey and reporting (#7, #10) | Prompt transitions through all setup stages, automatic deployment identity, exact resource-creation counts, final review/doctor guidance and browser-content leak scans. |
| Final-page lifecycle (#7) | A web run whose assistant home page was actually visited keeps serving its final outcome for a bounded window; the shared browser driver captures that page and dismisses it through the native Close form. Web automation with no visit exits without waiting; terminal mode never enters the window. |
| Authentication and billing (#8) | Setup briefing, missing key, synthetic 403 invalid/insufficient key, rejected target, opt-out of automatic reviews, no provisioning-key persistence or worker binding. |
| Terminal mode (#9) | Actual executable in plain non-TTY mode: clean setup, invalid input, refusal, manifest callback, interruption, verified resume, update, final status and read-only doctor. Unknown confirmations fail closed rather than receiving a guessed answer. |
| Stable target and identity (#11, #13) | Display-name rename with the same workspace ID, changed workspace ID stopped before App/deploy/mutations, stable-ID deploy arguments, automatic created identity, same deployment ID on update, and interrupted-deploy reuse without a second App or deploy. |
| Mutation freshness and active worker (#11–#13) | Request-log ordering proof that the secret PUT queue and the replacing binding PATCH are each preceded by a fresh deployment read (stable ID + confirmed workspace + active worker) that postdates the App creation; an inactive worker (`is_active=false` served coherently by list and detail) refuses all secret writes before any PUT/PATCH. |
| Workspace secrets (#12) | Success journeys REQUIRE real fake `PUT /v1/secrets/workspaces/{confirmed-workspace-id}/{name}` writes (zero PUTs is a failure, not a skip): the exact per-install name set derived independently from the persisted namespace (`mistral-review-<32-hex>-<env-slug>`), byte-exact multiline PEM, exact derived values, and no duplicated write. The replacing deployment PATCH must preserve the unrelated binding and its unknown fields byte-faithfully and bind every required `secret:workspace:<name>` reference. Resume and update must send zero new secret PUTs/PATCHes. Failures and recovery: 403 rejection (no ownership recorded, recovery on rerun), 500 uncertain PUT (explicit reconciliation gate; refusal sends no retry), refused confirmation (no PUT/PATCH), 500 uncertain binding PATCH (reconciliation plus read-back re-verification), legacy fixed-prefix binding collision (fails closed before any write). Credential containment: the client secret is never sent, the webhook secret travels only in webhook creation and the GitHub hook-config PATCH, the PEM only in its own PUT, and the provisioning key only as a Mistral Bearer token. |
| Resume and doctor (#10–#13) | Completed setup rerun performs no new requests; interrupted deploy resumes through the verified existing-deployment path; update preserves resource identities; doctor makes only GET requests and leaves state/credentials byte-identical. |
| Release gate (#10) | Local release-equivalent archive installation, or native GoReleaser asset installation with `E2E_RELEASE_DIR=dist`; all six release assets are required in dist mode. In the release workflow, each of the six artifacts is additionally installed and executed on its own OS/architecture by the verify matrix (see below). |
| Fake Mistral API wire format | The `mock-contract` project's 14 specs assert the public OpenAPI shapes over loopback HTTP: `workspace_id` only on the DeploymentListResponse envelope, DeploymentResponse/Detail activity fields (`is_active`, `worker_count`, `active_worker_count`, `managed.*`) with no undocumented aliases, ManagedDeploymentResponse on POST/PATCH 202, TriggerEventList `{ data: [...] }`, Webhook/Trigger create required fields, UserIdentity/WhoamiResponse/ListWorkspacesResponse, the exact secret PUT `{ "value": "..." }` body, lost-identity 404s and recreated-deployment stable-ID coherence. |

## CLI v0.2.0+ verification boundary

The CLI v0.2.0+ source includes fake-release tests for CLI latest/pinned
resolution, checksum/archive/staged-version refusals and binary preservation,
plus simulated worker-update tests for compatible discovery, pins/downgrades,
minimum-CLI metadata and pending-target reconciliation. These do not by
themselves prove command-dispatch integration, a packaged installed-CLI
journey, native replacement on every supported OS, or a live remote deployment.

Before CLI v0.2.0+ is advertised as validated, add installed-binary/release-matrix
journeys for latest and pinned self-update on each OS/architecture (including
Windows locked-file handling), assert that self-update makes no
Mistral/remote-deployment calls, and exercise discovery without resource
recreation or target changes on retry. An authorized disposable real Mistral
deployment remains required for the live worker update, billing and
reconciliation journey; all product upstreams in this harness remain loopback
fakes with fake credentials.

## CI and release enforcement

`.github/workflows/ci.yaml` runs the suite on Ubuntu, macOS and Windows.
Chromium runs on all three; WebKit runs on Ubuntu and macOS; the
browser-less `mock-contract` project runs on all three. The same
workflow runs `tests/webui/browser-check.mjs` — the browser checks of the
embedded web assistant, with its own separate npm dependencies
(`tests/webui/package.json` + `package-lock.json`) — in a dedicated Ubuntu
job. Every action is pinned to a full commit SHA. The additional pin used by
this suite is:

| Action | Tag | Commit |
| --- | --- | --- |
| `actions/setup-node` | v4.4.0 | `49933ea5288caeca8642d1e84afbd3f7d6820020` |

Node is selected from `tests/e2e/package.json`; pnpm is pinned to 11.25.0 and
Playwright to 1.66.1 with `pnpm-lock.yaml`.

The manual release workflow keeps publication disabled until all of these
finish:

```text
read-only build job (Ubuntu):
  build/vet/race tests
    -> GoReleaser once with --skip=publish
    -> asset names, entries and checksums
    -> artifact upload (the seven dist files)
read-only verify job — six legs on standard hosted runners
  (linux amd64/arm64, windows amd64/arm64, macos amd64/arm64):
    -> download the SAME uploaded artifact
    -> install its native archive with the real installer
    -> E2E_RELEASE_DIR=dist pnpm --dir tests/e2e test
       (terminal + release journeys only on Windows arm64, where
       Playwright ships no browsers)
read-only webui job (Ubuntu):
    -> tests/webui/browser-check.mjs with its own npm dependencies
isolated publish job (no checkout, no repository code)
```

Every one of the six contracted artifacts is therefore installed and
executed on its own OS/architecture before publication — not only the Ubuntu
native one. A browser, terminal, process, installation or leak-check failure
on any leg blocks publication. The publish job still performs no checkout
and executes no repository code.

## Integration contracts and current limits

The harness intentionally fails with an actionable error if these contracts
change without updating the tests:

- Every response form carries a unique hidden `prompt_id`; stale/repeated IDs
  are rejected atomically without consuming the current prompt. Abort carries
  the current ID when one is pending. Recovery never echoes tokens, submitted
  values or credentials.
- The registration URL is discoverable in stdout or assistant HTML, and the
  manifest redirect returns to the loopback `/github/manifest/callback`.
- Deployment-list fakes provide top-level `workspace_id` and `next_cursor`, and
  summaries carry exact `id`/`name`. The list and the deployment detail endpoint
  serve the SAME coherent stable identity — `id`, `workspace_id`,
  `organization_id`, `created_at`/`updated_at` and worker activity
  (`is_active`/`active`/`status`) — and the detail endpoint answers by exact
  name OR by stable ID, so a fresh read before any PUT/PATCH verifies exactly
  the identity the deploy recorded. Worker activity is mutable
  (`stack.deploymentActive`) for the inactive-worker refusal journey. Automatic
  secret writes use the documented workspace-secret path and JSON
  `{ "value": "..." }` shape.
- The actionable summary is rendered before the first-review confirmation,
  and the shared driver captures every prompt before answering it. After the
  engine returns, only a web run with an observed home-page visit enters the
  bounded final-page window; the driver captures that outcome and uses the
  native Close form rather than relying on a post-exit reload. Web automation
  without a visit closes immediately, and terminal mode never enters the
  window.

Limits are explicit rather than silently skipped:

- Local runs execute the native binary for the current OS/architecture only;
  non-native archives are checksum/asset-checked but not executed locally.
  The release workflow's verify matrix executes all six artifacts on
  standard hosted runners for their own OS/architecture (`ubuntu-latest`,
  `ubuntu-24.04-arm`, `windows-latest`, `windows-11-arm`, `macos-26-intel`,
  `macos-15`). WebKit is not available on Windows, and Playwright ships no
  browsers at all for Windows arm64, so that leg runs the terminal and
  release journeys only. Hosted arm64 macOS capacity has been flaky in the
  past (see the `ci.yaml` runner comment): an allocation failure on the
  darwin_arm64 leg blocks publication until the workflow is re-dispatched.
- The interrupted-deploy journey delivers SIGINT to the CLI process; Windows
  has no POSIX signal delivery to spawned processes, so that single journey is
  skipped on Windows runners (the resume/reuse contract it proves still runs
  there through the other journeys).
- Terminal coverage uses real processes with plain non-TTY stdin/stdout. The
  interactive Huh TTY presentation and real SSH/terminal behavior need separate
  coverage; the Go unit/widget tests do not prove an actual packaged TTY
  journey.
- No real GitHub/Mistral account, disposable cloud workspace, paid deployment,
  live release dispatch or publication is used. Live API schema and billing
  validation remain separate authorized release checks.
- Success journeys fail loudly rather than silently taking a manual path:
  `assertAutomaticSecretProvisioning` requires successful fake
  `PUT /v1/secrets/workspaces/...` writes and the exact expected per-install
  name set, so a missing engine integration is a test failure rather than a
  skipped check.
- Representative screenshots are produced by `tests/webui/browser-check.mjs`,
  not by this process suite.

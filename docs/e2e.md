# End-to-end setup journeys

`tests/e2e` exercises the **compiled and installed CLI**, not in-process
handlers. It covers the process, native-browser, terminal, resumption,
credential-containment and installed-artifact requirements of issues #6–#13,
with #10 as the release-gate umbrella. The web agent owns `internal/webui`,
`tests/webui`, prompt presentation and representative screenshots; this suite
owns process/browser journeys and does not duplicate those files.

## Run locally

Prerequisites: Go 1.24+, Node.js 22.17+, pnpm 11.25.0, and a C toolchain for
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
  the generated values. `credentials.json` is checked separately for exact
  fake values and user-only permissions. Authorization headers are retained
  only in memory to prove the provisioning key is sent only to fake Mistral.

There are **no production build tags, test endpoints, credential bypasses or
other production backdoors** in this harness.

## Scenario coverage

| Area | Executable coverage |
| --- | --- |
| Native web forms (#6, #10) | Clean Chromium and WebKit journeys using real form clicks/submissions with JavaScript disabled; target and cost consent; text inputs; manual confirmations; manifest callback; Abort. |
| Stale and hostile submissions (#6, #10) | Two tabs holding the same `prompt_id`, a repeated/out-of-order submission, bad token, foreign origin, non-sensitive recovery and proof that the current prompt does not advance. |
| Wizard journey and reporting (#7, #10) | Prompt transitions through all setup stages, automatic deployment identity, exact resource-creation counts, final review/doctor guidance and browser-content leak scans. Presentation screenshots remain with the web agent. |
| Authentication and billing (#8) | Setup briefing, missing key, synthetic 403 invalid/insufficient key, rejected target, opt-out of automatic reviews, no provisioning-key persistence or worker binding. |
| Terminal mode (#9) | Actual executable in plain non-TTY mode: clean setup, invalid input, refusal, manifest callback, interruption, verified resume, update, final status and read-only doctor. Unknown confirmations fail closed rather than receiving a guessed answer. |
| Stable target and identity (#11, #13) | Display-name rename with the same workspace ID, changed workspace ID stopped before App/deploy/mutations, stable-ID deploy arguments, automatic created identity, same deployment ID on update, and interrupted-deploy reuse without a second App or deploy. |
| Mutation freshness and active worker (#11–#13) | Request-log ordering proof that the secret PUT queue and the replacing binding PATCH are each preceded by a fresh deployment read (stable ID + confirmed workspace + active worker) that postdates the App creation; an inactive worker (`is_active=false` served coherently by list and detail) refuses all secret writes before any PUT/PATCH. |
| Workspace secrets (#12) | Success journeys REQUIRE real fake `PUT /v1/secrets/workspaces/{confirmed-workspace-id}/{name}` writes (zero PUTs is a failure, not a skip): the exact per-install name set derived independently from the persisted namespace (`mistral-review-<32-hex>-<env-slug>`), byte-exact multiline PEM, exact derived values, and no duplicated write. The replacing deployment PATCH must preserve the unrelated binding and its unknown fields byte-faithfully and bind every required `secret:workspace:<name>` reference. Resume and update must send zero new secret PUTs/PATCHes. Failures and recovery: 403 rejection (no ownership recorded, recovery on rerun), 500 uncertain PUT (explicit reconciliation gate; refusal sends no retry), refused confirmation (no PUT/PATCH), 500 uncertain binding PATCH (reconciliation plus read-back re-verification), legacy fixed-prefix binding collision (fails closed before any write). Credential containment: the client secret is never sent, the webhook secret travels only in webhook creation and the GitHub hook-config PATCH, the PEM only in its own PUT, and the provisioning key only as a Mistral Bearer token. |
| Resume and doctor (#10–#13) | Completed setup rerun performs no new requests; interrupted deploy resumes through the verified existing-deployment path; update preserves resource identities; doctor makes only GET requests and leaves state/credentials byte-identical. |
| Release gate (#10) | Local release-equivalent archive installation, or native GoReleaser asset installation with `E2E_RELEASE_DIR=dist`; all six release assets are required in dist mode. |

## CI and release enforcement

`.github/workflows/ci.yaml` runs the suite on Ubuntu, macOS and Windows.
Chromium runs on all three; WebKit runs on Ubuntu and macOS. Every action is
pinned to a full commit SHA. The additional pin used by this suite is:

| Action | Tag | Commit |
| --- | --- | --- |
| `actions/setup-node` | v4.4.0 | `49933ea5288caeca8642d1e84afbd3f7d6820020` |

Node is selected from `tests/e2e/package.json`; pnpm is pinned to 11.25.0 and
Playwright to 1.66.1 with `pnpm-lock.yaml`.

The manual release workflow keeps publication disabled until all of these
finish in its **read-only build job**:

```text
build/vet/race tests
  -> GoReleaser once with --skip=publish
  -> asset names, entries and checksums
  -> E2E_RELEASE_DIR=dist pnpm --dir tests/e2e test
  -> artifact upload
  -> isolated publish job
```

A browser, terminal, process, installation or leak-check failure therefore
blocks artifact upload and publication. The publish job still performs no
checkout and executes no repository code.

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
- The actionable summary is rendered before the first-review confirmation.
  This matters because the current CLI closes its listener immediately after
  setup exits; a post-exit reload cannot be relied upon.

Limits are explicit rather than silently skipped:

- Native execution covers the current runner OS/architecture. Non-native
  release binaries are checksum/asset-checked but not executed; arm64 execution
  requires an arm64 runner. WebKit is not available on Windows.
- The interrupted-deploy journey delivers SIGINT to the CLI process; Windows
  has no POSIX signal delivery to spawned processes, so that single journey is
  skipped on Windows runners (the resume/reuse contract it proves still runs
  there through the other journeys).
- Terminal coverage uses real processes with plain non-TTY stdin/stdout. The
  interactive Huh TTY presentation and real SSH/terminal behavior need separate
  coverage; unit/widget tests owned by the terminal workstream do not prove an
	actual packaged TTY journey.
- No real GitHub/Mistral account, disposable cloud workspace, paid deployment,
  live release dispatch or publication is used. Live API schema and billing
  validation remain separate authorized release checks.
- Success journeys fail loudly while the shared engine still uses the manual
  Studio secret fallback: `assertAutomaticSecretProvisioning` requires
  successful fake `PUT /v1/secrets/workspaces/...` writes and the exact
  expected per-install name set, so a missing engine integration is a test
  failure rather than a skipped check. The integration report accompanying
  each review records the true status; it must not claim the automatic path
  was tested while the fallback is still in use.
- Representative screenshots are owned by the web agent's `tests/webui` work,
  not by this process suite.

# Deployment and workspace identity

How `mistral-review` identifies the billed Mistral target and the worker
deployment with **stable IDs instead of display names** (issues #11, #13),
and how the confirmed workspace ID is handed to the automatic secrets
provisioning (issue #12).

## The problem

Display names are mutable. A workspace renamed after `mistral login` leaves
the CLI session holding a stale name, and `mistral apps deploy --workspace
"Default Workspace"` then fails with exit 7:

```json
{"ok":false,"modules":[{"name":"worker","outcome":"skipped"}],"error":{"code":"invalid","exitCode":7,"message":"No workspace matching \"Default Workspace\". You can use: <renamed workspace>."}}
```

The same fragility applied to the deployment identity: the installer used to
ask the user to paste the deployment name from Studio and to state whether
the deploy had created it or updated a pre-existing one.

## Two identity spaces that must agree

| Side | What it selects | Credential | Stable ID source |
|---|---|---|---|
| CLI session | where `mistral apps deploy` deploys the worker | `mistral login` session (used even when `MISTRAL_API_KEY` is set — official docs, "Deploy with an API key") | `mistral context show --json` (defensive parse), then the deploy tool's `mistral.json` deployment block |
| API key | where every REST call acts (webhooks, triggers, secrets, deployment PATCH) | `MISTRAL_API_KEY` — a key belongs to exactly **one** workspace | `GET /v1/workflows/deployments` → top-level `workspace_id` (documented required field, Bearer-only auth) |

A coherent installation needs both sides to be the **same workspace**.
The installer therefore:

1. **Preflight (before any resource is created, GitHub App included):**
   resolves both sides, verifies the required `mistral apps deploy` flags
   from the CLI's own `--help`, and stops with a concrete remediation when
   the two sides verifiably disagree or the key is rejected (401/403).
2. **Records confirmed IDs** in `state.json` (`organizationId`,
   `workspaceId`) — only when a live source verified them. Display names
   alone never populate these fields.
3. **Revalidates on resume** before the GitHub App step and again before
   the billed deploy: match by stable ID when available (a rename with the
   same ID passes silently and updates the recorded display name); any
   detected change **stops the run**, resets the preflight step, and
   requires an explicit re-confirmation — never a silent substitution.
4. **Deploys by stable ID** when both IDs are confirmed (`--organization
   <id> --workspace <id>`; the official CLI accepts "id or name"), so a
   rename cannot stale the target.
5. **After the deploy**, reads the deployment block the deploy tool wrote
   into `mistral.json` (`organizationId`, `workspaceId`) and confirms it
   against the API key workspace. A verified mismatch stops the run before
   any webhook/trigger/secret is created in the wrong workspace.

### Verification levels

| Level | Meaning | Behavior |
|---|---|---|
| `id` | stable IDs resolved live and matched | silent pass; renames detected by ID |
| `name` | only display names available | names must match the recording; any mismatch stops the run |
| `none` | live sources unreachable | continue on the previously confirmed target **with an explicit note**; never a guessed ID, never a silent switch |

## Deployment identity (issue #13)

The routine "paste the deployment name" and "created or pre-existing?"
prompts are replaced by automatic reconciliation whenever the deployments
API is reachable:

- **Before the deploy**, the deployments visible in the confirmed workspace
  are listed (`GET /v1/workflows/deployments`, cursor-paginated). A
  same-name pre-existing deployment is surfaced as a **verified candidate**
  (name + stable ID + creation time) and requires an explicit confirmation
  before the deploy updates it — it is never overwritten blindly.
- **After the deploy**, the list is taken again and the deployment is
  matched by exact stable ID first, then by exact name. The origin is
  derived from the before/after diff: absent before + present after =
  `created`; present before = `updated`/`pre-existing`. Duplicate names, a
  vanished recorded ID, or a nameless deploy produce **verified candidates
  the user picks from** — never an automatic adoption based on a name or a
  timestamp.
- **Ambiguous previous attempt** (failed/interrupted/crashed after the
  remote call): the resume reconciles against the live list and offers to
  **reuse** the verified deployment instead of blindly retrying a billable
  deploy. When the API is unreachable, the historical explicit duplicate
  guard is kept.
- Recorded persistently: `resources.deploymentName`, `deploymentId`,
  `deploymentWorkspaceId`, `deploymentPreexisting`, plus the complete
  `deploymentBlock` from `mistral.json` (reinjected on update so a redeploy
  targets the same deployment).

When the API is unreachable the identity is genuinely ambiguous and the
explicit fallback prompts are kept — the installer never guesses.

## Structured deploy errors and stream separation

`mistral apps deploy` output is captured with **stdout and stderr
separated** (previously `CombinedOutput` mixed progress lines into the JSON
document). Failures surface a structured `DeployError` built from an
**allowlist** of safe JSON fields only — `error.code`, `error.exitCode`,
`error.message` (bounded to 300 chars) — plus a concrete `Recovery()`
action. Raw subprocess output is never logged, persisted, or returned (it
may contain secrets); the error tells the user how to inspect it locally.
All persisted details and displayed errors are redacted against known
credential values as before.

## Contract for the secrets provisioning (issue #12)

`state.State.WorkspaceID` (json `workspaceId`) is the **confirmed common
workspace**: set only when the API key workspace is verified *and* matches
the CLI session target ID or the post-deploy block's `workspaceId`. The
automatic secrets step addresses `PUT /v1/secrets/workspaces/{workspace_id}/{name}`
with it. When empty (legacy or degraded installs), consumers must treat the
workspace as **unverified** and fall back safely — the installer never
guesses it. `resources.deploymentWorkspaceId` records where the worker
actually runs (from the deploy block); `doctor` flags any divergence.

## Name-only migration

State written by v0.1.0 carries display names only. On the next run the
installer resolves live IDs and, when they match the recorded names (and
the key workspace), persists them **without touching completed steps**.
When IDs cannot be resolved, the names keep working with an explicit
verification-level note; a name *mismatch* stops the run for explicit
re-confirmation. `doctor` reports name-only recordings as WARN with the
migration hint.

## Direct REST deploy: evaluated, not adopted

The official docs document a CLI-free deploy path
([deploy-paths](https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths)):

1. `POST /v1/workflows/deployments/archives` with `{"size": <bytes>}`
   (max 256 MiB) → `{upload_url, upload_headers, archive_id}`;
2. `PUT <upload_url>` with **only the returned `upload_headers`** (the
   Bearer token must not be forwarded to the signed-URL host);
3. `POST /v1/workflows/deployments` with `{"name": ..., "spec": {"archive_id": ...}}`;
4. updates via `PATCH /v1/workflows/deployments/{name}` with the new
   `archive_id`.

**Decision: the CLI path is retained.** The direct flow is documented, but
it has not been validated against a real disposable workspace from this
installer (no real API calls are made during development), and switching
would require re-validating archive packing parity with the CLI
(git-ignored files, `.env` exclusion), build/rollout polling, `hardened`
handling, and migration for existing CLI-made installations. The identity
work above (stable IDs, reconciliation, structured errors) is
mechanism-independent and benefits either path. Adopting direct REST
requires: an authorized disposable-workspace validation, a packing-parity
check against `mistral apps deploy --from-disk`, and a migration path —
tracked as follow-up work, not smuggled into this change.

## Sources and verification status

Verified against the published documentation and the local Mistral CLI
v0.26.1 `--help` (no real credentials used):

- `GET /v1/workflows/deployments` — Bearer-only; response carries required
  top-level `workspace_id`; query params `workspace_id`, `search`, `limit`,
  `cursor`, … —
  https://docs.mistral.ai/api/endpoint/workflows/deployments
- "A key belongs to one workspace… When you're signed in, the CLI uses your
  session even if MISTRAL_API_KEY is set" —
  https://docs.mistral.ai/studio/apps/deploy
- `mistral apps deploy --organization <id|name> --workspace <id|name>
  --json --from-disk`; `mistral context show --json`; `mistral context set
  --organization <id|name> --workspace <id|name>` — local `mistral --help`
  (v0.26.1)
- Deploy-from-archive flow and `PUT /v1/secrets/workspaces/{workspace_id}/{name}` —
  https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths

Deliberately **not** used: the beta identity endpoints `GET /v1/users/me`,
`GET /v1/whoami`, `GET /v1/users/me/workspaces` require a
`DashboardUserContextAuth` session header that this installer does not hold;
they are not callable with a bare `MISTRAL_API_KEY` and are therefore not
implemented (no fictional API). The exact JSON schema of
`mistral context show --json` could not be exercised without real
credentials; it is parsed defensively (multiple shapes, IDs only when
explicitly present) and treated as unverified when unparseable.

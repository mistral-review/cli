# Deployment and workspace identity

The installer must answer two different questions before it creates or changes
resources:

1. Where will the external Mistral CLI deploy the worker?
2. Where will the provisioning API key act for deployment reads, webhooks,
   triggers, secrets and binding PATCHes?

A coherent installation needs both answers to identify the **same workspace**.
Display names are mutable; stable IDs are preferred whenever live sources
provide them. The CLI never guesses an ID or silently substitutes another
billed workspace.

## Two identity spaces

| Side | What it selects | Credential | Identity source used by the CLI |
| --- | --- | --- | --- |
| CLI session | The organization/workspace passed to `mistral apps deploy` | `mistral login` session; the CLI can use the session even when `MISTRAL_API_KEY` is set | Defensive `mistral context show --json` parsing, with human-readable fallback, then the deploy tool's `mistral.json` deployment block |
| API key | The workspace affected by REST calls | `MISTRAL_API_KEY`; a key belongs to one workspace | `GET /v1/workflows/deployments` and its top-level `workspace_id` — the field exists ONLY on the list envelope: neither a list item nor a deployment detail response carries a `workspace_id` |

The exact JSON schema of `mistral context show --json` is not treated as a
verified live contract. The parser accepts several shapes and extracts an ID
only when it is explicitly present as a string. Unparseable or absent IDs mean
**unverified**, not permission to invent one.

## Target confirmation and revalidation

Preflight performs read-only checks before creating a GitHub App or other
resource:

- verifies the Mistral CLI, authentication and required deploy flags when the
  CLI help exposes them;
- resolves the CLI target and API key workspace where possible;
- stops on a concrete 401/403 key failure or a verified cross-workspace
  mismatch, with a remediation message;
- displays the target and billing warning and requires explicit confirmation;
- records `organizationId` and `workspaceId` only when live sources verify
  them. Display names alone never populate these fields.

The target is revalidated before the GitHub App step and again before the
billed deploy. A rename with the same stable ID passes and updates the display
name. A changed ID, a name mismatch when IDs are unavailable, or an
incoherent post-deploy workspace stops the run and requires explicit
re-confirmation. If the CLI target itself cannot be read, the run stops rather
than deploying blind. If only the API key workspace cannot be verified, the
CLI reports the reduced verification level and continues only on the previously
confirmed target; it does not silently switch targets.

CLI v0.2.0+ worker discovery selects a **release version only**; it never selects
or changes the deployment target. Plans show the recorded target and billing
before the engine revalidates that same target and asks for explicit consent;
non-deploy outcomes deploy nothing. An interrupted update resumes its recorded
pending version on the same verified target; ambiguous identity or remote
outcomes stop for Studio reconciliation, never a new target or recreated
resources.

`prompts apply`/`reset` (cli issue #26) redeploy on the recorded confirmed
target and verify the deployment block the deploy tool writes back: a
returned `organizationId`/`workspaceId` that differs from the recorded
confirmed target is refused — nothing is recorded, the attempt stays
ambiguous, and later apply/reset/update commands keep using the recorded
target. A differing deployment name only warns; the recorded name is kept.
These commands do not re-run the engine's live pre-deploy target
revalidation (see [custom-prompts.md](custom-prompts.md#limitations)).

| Verification level | Meaning | Behavior |
| --- | --- | --- |
| `id` | Stable IDs resolved live and matched | Match by ID; a rename with the same ID is accepted. |
| `name` | Only display names are available | Names must match the recording; any mismatch stops. |
| `none` / degraded | A live source is unavailable or incomplete | Report the limitation; never guess an ID or silently change workspace. A CLI-target read failure stops; an API-key verification failure may continue only on the previously confirmed target with an explicit note. |

## Deployment identity and ownership

The deployment step uses the external Mistral CLI and reconciles identity
around the deploy call:

1. **Before deploy:** when the deployments API is reachable, list visible
   deployments in the confirmed workspace with bounded cursor pagination.
   Same-name pre-existing deployments are displayed as verified candidates
   (name, stable ID and creation time when available) and require explicit
   confirmation before the deploy updates them.
2. **After deploy:** take another snapshot. Match by exact stable ID first,
   then exact name. The before/after difference determines `created`,
   `updated` or `pre-existing` origin when the evidence is sufficient.
3. **Ambiguous result:** duplicate names, a vanished recorded ID, multiple new
   candidates or a nameless result produce verified candidates for an explicit
   choice, or a recoverable error. The CLI never adopts a deployment solely
   because of a name, newest timestamp or successful deploy exit.
4. **Ambiguous previous attempt:** resume reconciles against the live list and
   offers to reuse a verified deployment instead of blindly repeating a
   billable deploy. If the API is unavailable, the explicit duplicate guard is
   retained.
5. **Persistent record:** the CLI stores `resources.deploymentName`,
   `deploymentId`, `deploymentWorkspaceId`, `deploymentPreexisting` and the
   complete valid `deploymentBlock` from `mistral.json`. The block is kept
   outside the replaceable release work directory and reinjected exclusively
   on update so a redeploy targets the same deployment.

Routine copy-the-deployment-name and created/pre-existing questions are thus
avoided when the API provides enough evidence. They remain as explicit
fallbacks when identity is genuinely ambiguous; the CLI does not claim that
automatic discovery works against every live CLI/API response.

## Structured deploy errors

`mistral apps deploy` stdout and stderr are captured separately so progress
lines are not mixed into a JSON document. Failures expose only an allowlist of
safe structured fields:

- `error.code`;
- `error.exitCode`;
- `error.message`, bounded to 300 characters;
- a concrete recovery suggestion and safe output-length metadata when useful.

Raw subprocess output and API error bodies are not logged, persisted or
returned because they may contain credentials. Known credential values are
redacted from persisted details and displayed errors. An exit code such as 7
is not, by itself, proof of a stale workspace, build failure or any other
specific cause; use the structured message and local logs to diagnose it.

## Name-only and v0.1.0 state

State written by CLI v0.1.0 uses the same format version 1 but may carry only
display names and lack `WorkspaceID`, `DeploymentID`,
`DeploymentWorkspaceID` and namespaced secret metadata.

On a newer setup run, live IDs are persisted only when they match the recorded
names and the API key workspace. Completed steps are preserved where possible.
If IDs cannot be resolved, matching names can continue with an explicit
verification-level note; a name mismatch stops for re-confirmation. Doctor
reports name-only recordings as warnings with a migration hint.

When stable IDs are missing, the secrets step additionally performs a
read-only recovery: it lists the API key's deployments (envelope
`workspace_id`), reads a fresh managed detail and checks the CLI context,
then shows a single unambiguous recovered target for explicit confirmation
before persisting it. Duplicate names, contradictory saved IDs or a vanished
saved ID stop the run with a remediation message; the CLI never guesses an ID
or adopts a same-name replacement. An adopted already-existing deployment is
recorded as pre-existing. The published v0.1.0 binary has no such recovery.

This is a guarded migration, not a promise of seamless upgrading. In
particular, `update` refuses an absent or incoherent recorded deployment
name/block, and automatic namespaced secrets do not silently adopt legacy
fixed-prefix resources. See
[release-contract.md](release-contract.md#version-compatibility) and
[workspace-secrets.md](workspace-secrets.md).

## Direct REST deploy: evaluation only, external CLI retained

The official documentation describes a CLI-free deployment flow:

1. `POST /v1/workflows/deployments/archives` with `{"size": <bytes>}` (the
   documented maximum is 256 MiB), returning an upload URL, upload headers and
   archive ID;
2. `PUT` the archive to the returned signed URL with **only** the returned
   upload headers, without forwarding the Bearer token to the signed-URL host;
3. `POST /v1/workflows/deployments` with a name and `spec.archive_id`;
4. update through `PATCH /v1/workflows/deployments/{name}` with the new
   archive ID.

**Decision for the issue #13 evaluation: retain `mistral apps deploy`.** The
direct flow is not implemented by this installer and has not been validated against an
authorized disposable workspace. Documentation of an endpoint is not evidence
that its schema, permissions, rollout behavior or migration behavior works for
this release.

Before adopting direct REST, all of the following need explicit validation:

- **Authorization and target:** use an authorized disposable workspace; verify
  the key's current workspace, roles and feature access before creating
  anything, and prove wrong-workspace requests fail safely.
- **Archive parity:** compare the exact file set and bytes with
  `mistral apps deploy --from-disk`, including root `mistral.json`, git-ignored
  files, `.env` and credential exclusion, symlinks, size limits and checksum
  behavior.
- **Upload safety:** validate signed-URL expiry/redirect behavior, required
  headers, archive-ID binding and proof that the Bearer token is never sent to
  the signed-URL host.
- **Create/update contract:** validate request/response schemas, deterministic
  unique naming, `archive_id` and any Dockerfile path, idempotency, duplicate
  names, and PATCH behavior for an existing deployment.
- **Rollout and security:** poll actual build, rollout and worker status rather
  than assuming success from HTTP acceptance; test timeouts, retries and
  ambiguous outcomes. Validate `hardened` handling where supported/required,
  service-account/runtime permissions and preservation of unrelated bindings.
- **Identity and recovery:** verify stable workspace/deployment IDs, ownership,
  created-versus-pre-existing origin, wrong-workspace refusal, interrupted
  deploy reuse and no duplicate GitHub App or deployment on resume.
- **Migration:** provide and test a path for existing CLI-made installations,
  state files, deployment blocks, updates, doctor and uninstall. Do not strand
  v0.1.0 users or silently adopt their resources.
- **End-to-end evidence:** perform an authorized real mention/review test and
  observe billing/cost and cleanup. No such live validation is claimed here.

The stable-identity and reconciliation mechanisms described above are useful
for either deployment mechanism, but they do not remove these validation
requirements.

### Offline contract increment: implemented against fakes, not adopted

`internal/directdeploy` is a hypothetical, deliberately **unwired** contract
client for the documented flow above; no command imports it. All deployment
paths still wrap the external Mistral CLI — the only mechanism — and
`mistral login` is retained. **No live validation or adoption has occurred**;
"implemented" below means proven only against loopback `httptest` fakes with
fake, non-secret values.

**Implemented against fakes:** one `Transport.RoundTrip` per request, never
`http.Client.Do` (Client-level redirects, cookie jar, userinfo Basic auth and
`Client.Timeout` bypassed by construction; 3xx never followed; guarantee
scoped to the standard transport, not malicious custom `RoundTripper`s). The
request context and its timeout are owned by each call site, so the deadline
covers request construction, the RoundTrip AND the response-body read/close
(delayed and large valid bodies succeed). Local validation refusals and an
already-ended context (returned directly as a definite not-sent error) stay
definite; any 2xx succeeds; 4xx except 408 is a definite `*StatusError`;
transport/body-read failures, 3xx, 408, 5xx and every parse/echo failure
after 2xx match `ErrOutcomeUnknown` via `errors.Is`, preserving context
cancellation/deadline — transport failures may be unknown even when no bytes
were sent, since a transport error cannot prove the request never arrived.
Non-2xx bodies are closed without draining. No automatic retries. Initiation:
exact POST path and `{"size":N}` body, 256 MiB documented max plus
caller-stricter limits refused before any request, strict
`upload_url`/`upload_headers`/`archive_id` parsing (present/null/absent/
malformed; RFC 7230 name tokens; case-insensitive collisions, null/non-string
values, credential-like and transport-reserved names, and URL userinfo all
refused). Signed upload: only the returned headers (canonicalized; the package
adds none and suppresses `User-Agent`; the transport still writes
`Host`/`Content-Length` and may add `Accept-Encoding: gzip` — signature
coverage of transport-written headers is a live unknown, no byte-identical set
claimed); userinfo refused; plain HTTP loopback-only; https otherwise;
ambiguity → `ErrOutcomeUnknown` + re-initiate. Create: `name`, explicit
`hardened` (always serialized; the schema default contradicts the
Studio-default doc), `spec.archive_id`,
`dockerfile_path=deploy/docker/Dockerfile.worker`, `build_directory` unset,
`requested_roles` omitted; the response parser requires the published `spec`
object and validates `name`/`is_hardened`/`spec.archive_id` echoes against the
request; `rollout_status` opaque (no enumeration, no polling); no deployment
ID invented (create schema has `service_id`, no top-level `id`). Deployment
block: construction validated against the existing `release`
read/validate/reinject contract (idempotent; different block refused; missing
block never guessed). Error hygiene: fixed messages only — no response bodies,
URLs (signed URLs carry signatures), `Location` headers, raw status/header
text or response values in errors.

**Reused, not reimplemented:** secret bindings (`internal/mistralapi`),
snapshot identity reconciliation (`internal/provision/deployidentity.go`),
archive refusals (`internal/release`), exact overlay staging
(`internal/prompts`).

**Documented but not implemented here and not live-validated** (public
OpenAPI, <https://docs.mistral.ai/openapi.yaml>, accessed 2027-01-01):
`PATCH /v1/workflows/deployments/{name}` with `spec.archive_id`
(`WorkflowsWorkerSpecUpdate`, 202 response).

**Still UNKNOWN** — each requires an authorized live disposable target:
bare-key permissions and `requested_roles` grantability; duplicate-name/
idempotency; signed-URL expiry/host/signature guarantees (including
transport-added headers); `archive_id` lifetime/retry binding; rollout phases
and bounded polling; timeout reconciliation beyond the ambiguous
classification; stable deployment ID on create; the `hardened` default
contradiction; whether live creates always echo `spec.archive_id` (the parser
refuses unconfirmed echoes fail-closed); live packer parity (gitignore/`.env`/
`.dockerignore`/checksum equivalence **not** claimed; no packer implemented).

## Verified deployment response schema

The deployment reads and binding writes were checked against the published
OpenAPI document (<https://docs.mistral.ai/openapi.yaml>, schemas
`DeploymentListResponse`, `DeploymentResponse`, `DeploymentDetailResponse`,
`ManagedDeploymentResponse`, `UpdateDeploymentRequest`). The confirmed
contract, which the parsers now implement exactly:

- `GET /v1/workflows/deployments` returns
  `{"deployments": [...], "next_cursor": string|null, "workspace_id": string}`
  — all three required. `workspace_id` scopes the whole page and appears
  nowhere else.
- A list item (`DeploymentResponse`) and a detail response
  (`DeploymentDetailResponse`) carry the managed service state under a
  single `managed` key (`ManagedDeploymentResponse`, or `null` for
  self-hosted deployments / unavailable managed services). There is **no
  top-level `spec` and no top-level `status`** on these responses.
- Inside `managed`: `managed.spec` holds the worker spec (its `secrets`
  list is what a GET reads back), `managed.status` is the observed-state
  object (`DeploymentObservedState`) and is **required** —
  `ManagedDeploymentResponse.required` includes `status`. Its `phase`
  field is optional and nullable, so `{}` and `{"phase": null}` are valid
  observed states, while an absent, null or non-object `managed.status`
  violates the published schema. `managed.stopped` is the explicit stopped
  flag — a **sibling** of `managed.status`, not a field inside it
  (documented default `false`).
- `PATCH /v1/workflows/deployments/{name}` takes an
  `UpdateDeploymentRequest` body whose `spec` is a
  `WorkflowsWorkerSpecUpdate`: the written bindings therefore go to the
  request body's top-level `spec.secrets`, with complete-set semantics
  (send the full list to rebind, an empty list to unbind all, omit the
  field to leave bindings unchanged). The GET read path
  (`managed.spec.secrets`) and the PATCH write path (`spec.secrets` in the
  request body) are deliberately different shapes.
- Each binding is a `DeploymentSecretBinding`: `env_var_name` and
  `reference` (both required), the reference formatted
  `secret:workspace:<NAME>`.
- `GET /v1/triggers/{id}/events` returns `TriggerEventList`
  (`{"data": [...]}`); each `TriggerEvent` carries `event_id`, `status`
  (e.g. `SUBMITTED`, `TRIGGERED`), `received_at`, and the nullable
  `submitted_at` / `triggered_at` — there is no `created_at`.
- `PUT /v1/secrets/workspaces/{workspace_id}/{name}` with body
  `{"value": "<secret>"}` is documented at
  <https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths>
  ("Store the registry credentials") even though the published OpenAPI
  document omits it; the path and body shape were verified against that
  page's curl example.

Legacy or speculative wire shapes — a top-level `spec`/`status`, an
item-level `workspace_id`, alias or camelCase keys, a string status — are
not parsed: on every mutation path they fail closed instead of being
mistaken for the documented contract. Identity checks combine a fresh
list (envelope `workspace_id`, exact item ID/name) with the detail read
(exact ID/name); any contradiction between the two stops the run.

The automatic secret-mutation path additionally requires a present,
non-null `managed.status` object on **both** the fresh list item and the
detail read: an absent or malformed status — including a bare
`managed: {}` — stops the run before any PUT or PATCH, even for a valid
zero-worker initial provisioning, while an empty status object `{}` or a
null `phase` is accepted. See
[workspace-secrets.md](workspace-secrets.md#mutation-and-resume-safety)
for the complete mutation gates and the recovery path when the bindings
list itself is null or unreadable.

## Sources and verification status

Official references used for the intended contract:

- Published OpenAPI document (deployment, trigger and secret-binding
  schemas verified against it): <https://docs.mistral.ai/openapi.yaml>
- Deployments API, including `GET /v1/workflows/deployments` and
  `workspace_id`:
  <https://docs.mistral.ai/api/endpoint/workflows/deployments>
- Mistral CLI deployment and the distinction between a login session and an
  API key: <https://docs.mistral.ai/studio/apps/deploy>
- Deploy-from-archive/direct REST flow and workspace-secret writes:
  <https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths>
- Workflow troubleshooting:
  <https://docs.mistral.ai/resources/troubleshoot/studio-workflows>

The beta identity endpoints `GET /v1/users/me`, `GET /v1/whoami` and
`GET /v1/users/me/workspaces` are deliberately not used: the consulted
contract requires a dashboard-user session context that this installer does
not hold, so a bare `MISTRAL_API_KEY` must not be assumed to authorize them.

All product behavior described here is implemented against local fakes and
defensive parsers unless explicitly stated otherwise. No real credentials,
live workspace, direct REST deployment or end-to-end review was used for this
documentation. See [limits.md](limits.md) for the complete verification
boundary.

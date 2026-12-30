# Workspace secrets — automatic provisioning (issue #12)

This document describes the automatic workspace-secret provisioning implemented
in `internal/mistralapi/secrets.go` and `internal/provision/secrets.go`, the
verified API contract it relies on, its safety model, and the exact integration
changes required in files owned by other workstreams (`provision.go`,
`state.go`, web UI, README).

## Verified official contract

Checked against the official Mistral documentation (fetched from
docs.mistral.ai while implementing this):

| Interface | Status | Source |
| --- | --- | --- |
| `PUT /v1/secrets/workspaces/{workspace_id}/{name}`, Bearer auth, JSON body `{"value": "<secret>"}` | **Documented and implemented** (`Client.PutWorkspaceSecret`) | "Store the registry credentials", https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths (exact `curl -X PUT "https://api.mistral.ai/v1/secrets/workspaces/$WORKSPACE_ID/my-registry"` example) |
| Secret limits: names ≤ 256 chars (letters, digits, `-`, `_`; normalized to lowercase upstream; unique per workspace), values ≤ 64 KiB, descriptions ≤ 512 bytes | **Documented; enforced fail-closed** (`ValidateWorkspaceSecretName`, value checks) | https://docs.mistral.ai/studio/secrets ("Before you begin", "Create a secret") |
| Writing requires the **Developer** workspace role (included in Workspace Contributor/Admin) | **Documented**; a 403 surfaces an explicit remedy naming the role | https://docs.mistral.ai/studio/secrets |
| Values are **write-only**: masked after write, not readable back through the console; only authorized workloads read them via the API, audited | **Documented**; the CLI never attempts to read values back | https://docs.mistral.ai/studio/secrets ("Secret values are write-only") |
| Setting a new value creates a **new version**; `secret:workspace:<name>` resolves the **latest** version; a running workload keeps the value it started with until restarted | **Documented**; drives the resume model and the restart notice | https://docs.mistral.ai/studio/secrets ("Manage secrets", "Reference secrets from deployments", "Rotate a secret") |
| Workspace identity: `GET /v1/users/me`, `GET /v1/users/me/workspaces`, `GET /v1/whoami` | **Documented**; used by the caller to resolve the stable `workspaceID` (issue #11), not by this code | https://docs.mistral.ai/api/endpoint/beta/users |
| `POST /v1/workflows/deployments/{name}/restart` | **Documented** on the deploy-paths page, but its semantics for archive/`--from-disk` deployments are unverified → **deliberately not called automatically** | https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths |
| Any REST endpoint to **list** workspace secrets or read a secret **value/metadata** back | **NOT documented anywhere** (checked the API reference navigation, the secrets guide, the deploy-paths page, and web search) → **not implemented, not invented** | — |

Consequence of the missing list/read endpoint: the CLI **cannot verify remotely
whether a secret name already exists** or what value it holds. Collision safety
therefore rests entirely on the local per-operation metadata, the installation
namespace, and explicit confirmation gates — never on invented reads.

## What gets provisioned

`Engine.provisionWorkspaceSecrets(ctx, workspaceID)` writes one workspace
secret per entry of `Answers.RequiredBindings(botLogin, keyword)` — the two
GitHub App credentials (`GITHUB_APP_ID`, `GITHUB_APP_PRIVATE_KEY`, the latter
byte-faithful multiline PEM via JSON encoding) plus one secret per non-default
worker setting from `Answers.WorkerEnv` (always including the fail-closed
`ALLOWED_REPOSITORIES` / `ALLOWED_TRIGGER_AUTHORS`). It then applies the
`spec.secrets` bindings on the recorded deployment with a read-merge-write
`PATCH` that preserves unrelated existing bindings (unknown fields included)
and verifies the result by read-back whenever the best-effort GET allows it.

Never written as workspace secrets (guarded in `desiredWorkspaceSecrets`,
tested end-to-end): the temporary **Mistral provisioning key**
(`MISTRAL_API_KEY`), the GitHub App **webhook signing secret** (used only by
GitHub and the Mistral webhook) and the App **client secret**.

## Safety model

- **Namespace.** Every provisioned name carries the `mistral-review-` prefix
  (`config.SecretName`); names outside the namespace, outside the documented
  charset/length, or duplicated across env vars are refused before any remote
  call. Names must already be lowercase (upstream normalizes silently, which
  would make the written name differ from the referenced one).
- **Typed per-operation metadata.** Each successful write is recorded
  individually and immediately (`WorkspaceSecretOperation`: env var, secret
  name, kind `created`/`updated`, workspace ID, one-way SHA-256 fingerprint of
  the value, timestamp, attempt, note) — never the value itself. Binding
  applications are recorded separately (`WorkspaceSecretBindingRecord` with a
  fingerprint of the canonical required-binding list and a `Verified` flag).
- **Resume / restart / ambiguity.**
  - Recorded name + matching value fingerprint + same workspace → **skipped,
    zero remote calls** (a fully provisioned, unchanged rerun performs no
    remote call at all).
  - Recorded name + different desired value → the installer owns the name;
    the update still requires an **explicit confirmation** (never a silent
    credential rotation) and is recorded as `updated`.
  - Unrecorded name → remote existence is unknowable; the write happens only
    behind an **explicit informed confirmation** that names every secret and
    explains the new-version/overwrite semantics. Refusal stops the run with a
    concrete remedy (Studio > Secrets Manager) and writes nothing.
  - A previous attempt that ended ambiguously (failed/interrupted after the
    persisted remote-call marker) shows an ambiguity notice on resume; the
    per-name rules above then apply uniformly. A write that succeeded but
    whose metadata could not be persisted stops the run immediately with an
    "outcome ambiguous — reconcile" error.
  - Corrupted metadata fails **closed** (treated as an error, never as
    "no record"), so gates cannot be bypassed by a damaged state file.
- **Target safety.** The recorded deployment is read (read-only GET) before
  any write; a name mismatch stops everything ("incoherent target"). If the
  GET fails or returns no well-formed `spec.secrets` list, values are still
  provisioned (they are workspace-scoped) but **no replacing PATCH is sent** —
  the binding alone falls back to the manual Studio checklist.
- **Redaction.** Values travel only inside HTTPS JSON request bodies. They
  never appear in URLs, error messages (error response bodies are withheld by
  `mistralapi.do`), logs, UI messages, or persisted metadata (fingerprints
  only). Tested with an upstream that echoes values in error bodies.
- **No automatic restart.** After a value change the user is told to restart
  the deployment in Studio (documented rotation semantics); the installer
  never restarts deployments itself.
- **Fail-fast.** Every local problem (bad workspace ID, missing API key,
  missing credentials, missing deployment name, invalid answers, forbidden
  value, corrupted metadata) is refused before any remote call or prompt.

## State wiring

`state.go` is owned by another workstream, so the metadata persists through
the existing non-sensitive `State.Config` map — **no edit to `state.go` is
required for this to work**:

- `Config["workspaceSecretOperations"]` → `map[string]WorkspaceSecretOperation`
  (keyed by secret name)
- `Config["workspaceSecretBinding"]` → `WorkspaceSecretBindingRecord`

Both round-trip through `state.json` like any other Config entry and are
decoded defensively (fail-closed on corruption). All persisted content is
non-sensitive: names, env vars, kinds, timestamps, workspaces and one-way
SHA-256 fingerprints. Low-entropy values (the GitHub App ID) are already
persisted in plaintext in `Resources.GitHubAppID` by design; fingerprinting
them adds no exposure, and high-entropy values (the PEM) are one-way digests.

Optional promotion (state.go owner): move `WorkspaceSecretOperation` /
`WorkspaceSecretBindingRecord` into the `state` package (e.g. a new
`internal/state/secrets.go`) and add typed fields such as
`State.SecretOperations map[string]state.WorkspaceSecretOperation` and
`State.SecretBinding *state.WorkspaceSecretBindingRecord`, then switch the
four load/save helpers in `internal/provision/secrets.go` to the typed fields.
The Config seam can then be removed. Until then the seam is the supported
persistence.

## Exact integration changes required (files NOT edited here)

1. **`internal/provision/provision.go` — `stepSecrets`** (owner: provision
   workstream). Replace the manual Studio-instructions flow with:

   ```go
   func (e *Engine) stepSecrets(ctx context.Context) error {
       workspaceID := <stable confirmed workspace ID> // see 2
       return e.provisionWorkspaceSecrets(ctx, workspaceID)
   }
   ```

   Call it inside the existing `runStep(ctx, StepSecrets, ...)` wiring so the
   remote-call marker and ambiguity guards apply (the method marks
   `StepSecrets` itself before the first remote write). Keep
   `e.manualSecrets` — the method reuses it for the blocked-binding fallback.

2. **Workspace ID resolution** (issue #11 workstream). `provisionWorkspaceSecrets`
   takes the stable confirmed `workspaceID` as a parameter and never guesses
   it. Resolve it from the documented identity endpoints
   (`GET /v1/users/me/workspaces`, `GET /v1/whoami`) or the persisted
   deployment block (`workspaceId`), revalidate it at preflight/resume, and
   persist it (e.g. a new `Resources.WorkspaceID` field in `state.go`). Do not
   derive it from the local CLI context display name alone.

3. **`internal/state/state.go`** (owner: state workstream). No change required
   (Config seam above). Optional: typed metadata fields and
   `Resources.WorkspaceID` as described above.

4. **Web UI / terminal surfaces, README, `docs/provisioning.md` step 6,
   `docs/limits.md`** (owners: web workstream / maintainer PR per AGENTS.md
   governance). Update the secrets step copy: values are now written
   automatically behind confirmation gates; the manual Studio checklist remains
   only as the fallback for a blocked binding or a refused gate. In
   `docs/limits.md`, move `PUT /v1/secrets/workspaces/{id}/{name}` from "not
   part of the documented contract" to "implemented per the deploy-paths
   documentation; still unverified against a real workspace", and record that
   no list/read secrets endpoint exists.

5. **Uninstall** (owner: uninstall workstream). Remote deletion stays manual
   (no documented delete endpoint). The manual checklist may list only secrets
   with a `WorkspaceSecretOperation` record, and must tell the user to verify
   each name in Studio first: remote existence was confirmed by the user, not
   verified via API.

6. **Restart** (optional, explicit authorization only). If an authorized
   restart is ever automated, use the documented
   `POST /v1/workflows/deployments/{name}/restart` only after validating its
   semantics for archive deployments on a disposable workspace; today the
   method only surfaces the restart notice.

## Tests (fake upstream only — httptest, no real API/cloud/credentials/env)

`internal/mistralapi/secrets_test.go`:
- exact PUT path/auth/body, multiline PEM byte-faithful round-trip;
- fail-closed validation (12 invalid input shapes) with zero HTTP requests;
- error redaction: status surfaces, echoed value and response body never do;
- missing API key; name/ID validator units.

`internal/provision/secrets_test.go`:
- happy path: 6 deterministic PUTs with exact values, both confirmation gates,
  one preserving PATCH (unrelated bindings + unknown fields intact), read-back
  verification, persisted typed metadata, restart notice, no leaks;
- resume: step-level skip and method-level no-op (zero remote calls);
- collision refusal: nothing written, remedy shown, only the read-only GET;
- update gate: refusal writes nothing; acceptance writes only the changed
  secret as `updated`, no PATCH (bindings unchanged), restart notice;
- ambiguous resume after a mid-write crash: recorded names skipped, notice
  shown, only unrecorded names written, binding completed;
- permission failure (403 + echoed value): stops, records nothing, leaks
  nothing, names the Developer-role remedy;
- GET failure: values provisioned, no PATCH, manual fallback for the binding
  only, no binding record;
- incoherent target name: zero mutations;
- post-PATCH verification failure: hard error, nothing recorded as applied;
- fail-fast table (7 local problems): zero remote calls, zero prompts;
- missing API key.

## Known limits

- Read-merge-write has the usual TOCTOU window between the read GET and the
  PATCH; the confirmation gate names the target and the merged env vars, and
  the post-PATCH read-back verification catches lost or altered bindings when
  the GET contract allows it.
- The post-PATCH verification GET relies on the same best-effort, not fully
  verified deployment GET contract as the rest of the CLI; when it is
  unavailable the binding is recorded with `Verified: false` and a note.
- Remote secret existence is never API-verified (no documented endpoint); the
  confirmation gates and local metadata are the safety mechanism, and the
  uninstall checklist must say so.
- Everything is tested against fake upstreams only; validation against an
  authorized disposable workspace is still required before release (issue #12
  acceptance criteria).

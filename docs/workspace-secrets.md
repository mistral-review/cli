# Workspace secrets and bindings

Mistral Review stores the worker's configuration and GitHub App credentials as
workspace secrets and references them from the managed deployment's secret
bindings. Following the published OpenAPI schemas, a GET reads the current
bindings back at `managed.spec.secrets` (inside the deployment's `managed`
object), while a replacing PATCH writes the complete list to the request
body's top-level `spec.secrets` (`UpdateDeploymentRequest` /
`WorkflowsWorkerSpecUpdate`, complete-set semantics). This guide describes the
automatic path, resume identity recovery, and the checks required before
trusting either against a live workspace.

**Verification status:** the implementation and its safety tests use fake
upstreams. The documented verification scope does not include a live workspace,
real credential, paid deployment or direct REST deployment. The official API
links below describe the intended contract; they are not a live guarantee.

## When automatic provisioning runs

The integrated `stepSecrets` path resolves and verifies the target identity
before any mutation, then calls `provisionWorkspaceSecrets` with the verified
workspace ID:

- **Confirmed stable IDs.** When `state.WorkspaceID` is present, it was
  recorded only after the provisioning API key's workspace was verified
  against the CLI session target or the post-deploy `mistral.json` deployment
  block. A recorded deployment-workspace ID must agree; a cross-workspace
  mismatch stops the run.
- **Missing stable IDs (legacy name-only state).** The step recovers the
  stable target with read-only calls: the API key's cursor-paginated
  deployment list (its envelope `workspace_id`), a fresh managed deployment
  detail and — when a CLI runner is present — the Mistral CLI context. Every
  saved workspace identifier is treated as evidence, not a hint: a
  contradiction with the API key workspace stops before any candidate is
  shown. A single unambiguous match is displayed for explicit confirmation
  and persisted only after consent; an adopted already-existing deployment is
  recorded as pre-existing. No redeploy or GitHub App creation is performed,
  and both sides are re-read after persistence before any PUT or PATCH.
- **Refusal when ambiguous.** Duplicate deployment names, a saved deployment
  ID absent from the fresh list, an ID without its recorded name, or a
  CLI-context/API-key workspace mismatch stop the run with a remediation
  message. The CLI never guesses a workspace ID, never adopts a same-name
  replacement and never silently switches workspaces.

The manual Studio flow is retained only for the binding portion when the
existing bindings list cannot be read safely (see
[Null or unreadable bindings list](#null-or-unreadable-bindings-list-refusal-and-recovery));
secret values are still written automatically in that case. It is never a
bulk copy of secret values: the CLI never displays, prints or prompts for
credential values or PEM material. Manual confirmation is not proof of the
remote state. After the confirmation callback, fresh read-only list and detail
calls must verify the stable target, every required reference and an active,
registered worker before setup can continue.

## Per-install names and ownership

A new automatic installation generates 128 bits from `crypto/rand`, encoded as
32 lowercase hexadecimal characters, and persists the namespace before any
remote write. Secret names and binding references derive from that namespace:

```text
mistral-review-<32-lowercase-hex>-<lowercase-env-var-with-dashes>
```

For example, namespace `0123456789abcdef0123456789abcdef` and environment
variable `GITHUB_APP_ID` produce:

```text
mistral-review-0123456789abcdef0123456789abcdef-github-app-id
```

Two independent state directories therefore receive different names even in
the same workspace. The older `config.SecretName` form,
`mistral-review-<env-var-with-dashes>`, is recognized only for legacy
reconciliation; it is not used to derive new automatic writes.

The non-sensitive local metadata distinguishes:

- **Successful operations:** the ownership records for completed secret PUTs.
- **Write intents:** attempts persisted before a PUT. `in_progress` and
  `uncertain` intents are not ownership; `rejected` intents are definite
  refusals, also not ownership.
- **Verified automatic binding record:** saved only after a complete read-back
  verifies the intended deployment and merged binding list.
- **Manual-origin verification record:** marked `manual: true` and saved only
  after a fresh read-back verifies the exact required references following a
  manual Studio confirmation. It records verification, not ownership, and never
  authorizes a replacing PATCH. It can persist while registration is pending so
  resume remains idempotent; it does not mark the secrets step or setup done.
- **Binding intent:** persisted before a replacing PATCH; it is not proof that
  the PATCH applied or that the result is verified.

Metadata contains names, workspace/deployment identifiers, timestamps and
value/list fingerprints, never secret values. A namespace by itself does not
prove remote ownership, and neither a user confirmation nor a manual-origin
verification record turns an intent or manually created binding into an
ownership record.

## Values written and values excluded

The automatic flow derives required bindings from the validated answers and
local GitHub App credentials. Depending on the selected configuration, these
include:

- `GITHUB_APP_ID` and the multiline `GITHUB_APP_PRIVATE_KEY` PEM;
- `ALLOWED_REPOSITORIES` and `ALLOWED_TRIGGER_AUTHORS`, always present for the
  fail-closed worker;
- non-default trigger, model, reasoning, review and budget settings;
- the derived GitHub App bot login when it differs from the worker default.

The following are never intentionally written as worker values:

- the temporary `MISTRAL_API_KEY` provisioning key;
- the GitHub webhook signing secret (used only for GitHub/Mistral webhook
  authentication);
- the GitHub App client secret.

Values travel only in HTTPS JSON request bodies. Multiline PEM content is
preserved by JSON encoding. Values do not appear in URLs, shell arguments,
logs, UI messages, returned error bodies, state metadata or release archives.
PUT response bodies are withheld because they may echo credentials.

## Documented API contract and permissions

| Interface | Use and limit | Source |
| --- | --- | --- |
| `PUT /v1/secrets/workspaces/{workspace_id}/{name}` | Bearer auth; JSON body `{"value":"<secret>"}`. Used for automatic value writes. The published OpenAPI document omits this endpoint; the path and body shape are verified against the deploy-paths curl example. | <https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths#store-the-registry-credentials> |
| Secret names and values | Names up to 256 characters using letters, digits, `-` and `_`; values up to 64 KiB. The CLI requires already-lowercase names rather than relying on upstream normalization. | <https://docs.mistral.ai/studio/secrets> |
| Write permission | The documented secrets guide requires the **Developer workspace role**. A definite 403 produces a role/remediation message. Other management permissions are checked separately and are not assumed from this role. | <https://docs.mistral.ai/studio/secrets> |
| Values | Write-only; the CLI does not read a value back. | <https://docs.mistral.ai/studio/secrets> |
| New versions | Setting an existing name creates a new version. A running workload keeps its started value until restart. | <https://docs.mistral.ai/studio/secrets> |
| Workspace identity | The caller supplies the confirmed common `state.WorkspaceID`; the deployments API's top-level `workspace_id` (list envelope only — items and detail responses carry none) is one supported identity source. | <https://docs.mistral.ai/openapi.yaml> (`DeploymentListResponse`) |
| Deployment GET | Reads identity, activity and the current bindings at `managed.spec.secrets`. The target must be a readable **managed** deployment: an absent, null or malformed `managed` object, a `managed` object without its schema-required `managed.status` object (absent, null or malformed — `{}` and a null `phase` are accepted), a missing/unreadable bindings list, or an explicit stop (`managed.stopped`, a sibling of `managed.status`) fails closed. Legacy top-level `spec`/`status` shapes are not read. | <https://docs.mistral.ai/openapi.yaml> (`DeploymentDetailResponse`, `ManagedDeploymentResponse`) |
| Deployment PATCH | Writes the complete merged binding list to the request body's top-level `spec.secrets` (`WorkflowsWorkerSpecUpdate` complete-set semantics: full list to rebind, empty list to unbind all, omitted field leaves bindings unchanged). Failure or an unreadable read-back blocks a replacing PATCH. | <https://docs.mistral.ai/openapi.yaml> (`UpdateDeploymentRequest`) |
| Secret list/read metadata | No documented endpoint was identified; none is invented. | None |
| Automatic restart/delete | Not implemented. Restart and remote deletion remain manual Studio actions. | None |

Because secret names cannot be listed or read through the documented API, a
random namespace reduces cross-install collisions by construction but cannot
prove that a name is absent. Confirmation gates, persisted ownership and
Studio reconciliation remain necessary.

## Mutation and resume safety

1. **Validate locally and fail closed.** Malformed metadata, cross-namespace
   records, inconsistent intents, missing target data, invalid answers and
   forbidden values stop before remote mutation.
2. **Persist the namespace first.** A newly generated namespace is saved
   successfully before any PUT or PATCH. A later refusal can leave the
   namespace persisted so retries use stable names; that alone claims no
   remote resource.
3. **Check identity and target.** The confirmed workspace and recorded
   deployment workspace must agree, and the fresh deployments list must be
   scoped to that workspace via its envelope `workspace_id`. The recorded
   stable deployment ID and exact name must match exactly one list item, and
   the detail read must return the same ID and name — any contradiction
   between the fresh list and the detail stops the run. The target must be a
   readable managed deployment (`managed` present, not null, not malformed)
   carrying its schema-required `managed.status` as a present, non-null
   observed-state object in **both** the fresh list item and the detail
   read: an absent or malformed status — including a bare `managed: {}` —
   stops the run before any PUT or PATCH, while an empty status object `{}`
   and a null `phase` are accepted (`phase` is optional and nullable in
   `DeploymentObservedState`). The target must not be explicitly stopped
   (`managed.stopped`); a valid zero-worker managed deployment awaiting its
   first registration is eligible for initial values and bindings only, not for
   setup continuation. The
   deployment GET response must name the exact recorded deployment; an empty
   or different name is unverified and stops mutation. Duplicate env vars,
   conflicting references, legacy fixed-prefix bindings and unrecorded
   exact-match bindings are refused.
4. **Authorize each mutation.** New secret names, new versions and replacing
   binding PATCHes have explicit confirmation gates. Refusal sends nothing.
5. **Persist intent before every PUT.** Success records the operation and
   clears the intent in one atomic state save. A persistence failure leaves
   the intent blocking silent retry.
6. **Classify failures conservatively.** Explicit 4xx rejections other than
   408/429 are definite rejections. Transport errors, interruptions, timeouts,
   408, 429 and 5xx responses are uncertain. An uncertain write requires
   explicit per-secret reconciliation before one retry; confirmation never
   marks it owned.
7. **Preserve bindings.** The target list is merged with required namespaced
   bindings, preserving unrelated raw objects and unknown fields. The complete
   merged list is fingerprinted and a binding intent is saved before the
   replacing PATCH.
8. **Verify the complete result.** A post-PATCH GET must return the exact
   target name, a well-formed list, every required reference, every unrelated
   pre-existing binding unchanged, and the complete expected fingerprint.
   Only then is a verified record saved. Failure leaves an uncertain intent
   and makes no verified claim.
9. **Require active registration before continuation.** After a replacing
   PATCH, a read-back no-op or manual binding confirmation, fresh list and
   detail GETs must reconfirm identity, required bindings and an active,
   registered worker on both responses. Pending zero-worker, stopped, inactive,
   contradictory or unreadable states return an actionable, resumable error;
   setup does not create the webhook or trigger. An active heartbeat is accepted
   as registration evidence, while explicit zero or incoherent counts fail.
   Verified bindings are persisted before a pending-registration error so the
   next resume is read-only and does not duplicate PUTs or PATCHes. The CLI
   never restarts the deployment.
10. **Reconcile ambiguous operations explicitly.** On resume, uncertain writes
    and binding PATCHes require a fresh read-back and an explicit gate. A
    matching binding read-back can be recorded as verified without another
    PATCH only after confirmation; a different read-back requires a fresh
    confirmed read-merge-write. Refusal sends and records nothing.

The step-level remote-call marker is a second line of defense; it does not
replace these per-operation records. Before webhook/trigger creation, the
setup boundary also revalidates a completed secrets step for any real target,
so state written by an older run cannot bypass the continuation gate merely
because `runStep` would normally skip a done step.

## Null or unreadable bindings list: refusal and recovery

The replacing PATCH has complete-set semantics, so the CLI never sends one
when the current `managed.spec.secrets` list is null, absent or unreadable —
the existing bindings are unknown and a blind replace could erase unrelated
entries. This refusal is deliberate and applies on first install as much as
on update.

Recovery on a first install, where no binding has ever been written and the
list is therefore null:

1. The workspace-secret **values** can still be written: each PUT is
   workspace-scoped, independently confirmed and recorded, and does not
   depend on the bindings list.
2. The CLI then falls back to the manual Studio step and prints only the exact
   required binding references. Add only the missing bindings in
   Studio > Deployments > `<deployment>`, keeping every existing binding
   untouched. Do not paste values or PEM material into the assistant; confirm
   only after verifying the target deployment name and bindings in Studio.
3. The confirmation triggers fresh read-only identity, binding and activity
   calls. If the list is still unreadable or any required reference is missing
   or different, setup stops with an actionable error and makes no verified
   claim. If the references are verified but the worker is still pending, the
   manual-origin verification record can be persisted and setup still stops
   before webhook/trigger creation with a resumable pending-registration error.
4. Once a fresh read-back contains every exact required reference and shows an
   active, registered worker, setup can continue. The manual-origin record
   preserves the fact that a user created the bindings and claims no ownership.
   A later resume re-reads the target and references without repeating value
   PUTs, a replacing PATCH or the manual prompt. Exact-match bindings outside
   this explicitly verified manual flow remain refused as possible silent
   adoption.

On an update, the same refusal and fresh-verification gates apply; recovery is
the explicit reconciliation flow (fresh read-back plus confirmation), never a
blind replacing PATCH.

## Legacy and v0.1.0 installations

Automatic migration is deliberately not silent:

- Legacy operation/binding metadata without a per-install namespace is
  refused before automatic remote calls.
- Legacy records encountered after a namespace exists are still refused; they
  are not adopted into the new namespace.
- A target binding that references the old fixed `config.SecretName(env)` name
  is a collision and stops before value writes or PATCHes.
- An exact-match namespaced binding with no ownership or verification record
  is also refused as possible adoption. The exception is the explicit manual
  flow above: its fresh read-back creates a `manual: true` verification record,
  which remains non-owned and never authorizes a replacing PATCH.
- With no confirmed `state.WorkspaceID`, a newer CLI recovers the target as
  described above — explicit confirmation required, refusal when ambiguous —
  rather than inventing an ID or falling back to bulk manual value copying.
  The published v0.1.0 binary has no recovery: on v0.1.0 the manual Studio
  flow remains the only path.

Reconcile the exact fixed-prefix secrets, bindings and local state explicitly
in Mistral Studio before choosing automatic provisioning. Do not delete or
rotate a legacy credential merely because its name looks similar. Completed
non-secret steps are preserved where the resume logic can verify them, but a
readable format-version-1 state file does not guarantee that an old installation
can update automatically. `update` still refuses a missing or incoherent
recorded deployment name/block.

## Doctor and uninstall

`doctor` reads the same metadata without modifying it. It reports legacy or
missing automatic metadata, corrupt records, uncertain/rejected intents and
unverified binding records with hints. It never displays values and uses only
remote `GET` requests.

`uninstall` presents recorded successful operations individually for manual
verification. The ownership model treats only successful matching-namespace
operations as installer-written; intents, corrupt metadata and legacy records
stay in an ambiguous/manual-verification bucket. Pre-existing and shared
resources are preserved. Inventory labels are not proof of ownership: no remote
delete endpoint is called, and the printed Studio checklist requires the user
to verify the exact name, namespace and ownership before deleting anything.
The current namespace-validation boundary for doctor and uninstall reporting
is documented in [limits.md](limits.md#known-limits-and-compatibility-notes);
do not treat their status or origin labels as proof.

## Restart and further live validation

The CLI never restarts a deployment automatically. A zero-worker deployment can
receive its initial values and bindings, but setup then stops with a pending
registration error rather than reporting success or creating webhook/trigger
resources. After an authorized start or restart in Studio, wait until the
worker is active and registered, then rerun `mistral-review setup`; fresh
read-backs allow continuation without repeating the recorded writes. After any
other value change, likewise use Studio to restart only when authorized, then
verify that the worker resolves the new version and that the actual review path
works.

Before release or reliance on the automatic path, validate on an authorized
disposable workspace:

- the exact PUT/GET/PATCH schemas, authentication and Developer/other required
  roles, including definite 403 behavior;
- multiline PEM delivery, name/version semantics, collision handling and the
  absence of provisioning/webhook/client-secret bindings;
- preservation of unrelated bindings and unknown fields during read-merge-write;
- timeout, interruption, 5xx and post-PATCH read-back failure reconciliation;
- restart behavior, actual worker resolution of new versions, and the
  pending-to-active registration gate;
- manual binding read-back verification and pending resume without duplicate
  writes or manual-origin ownership claims;
- resume, doctor and uninstall ownership decisions against real resources; and
- a real GitHub mention producing a review comment, with billing/cost observed
  rather than assumed.

Until those checks are performed, report the automatic path as simulated and
the live installation as unverified.

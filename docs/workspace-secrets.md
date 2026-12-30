# Workspace secrets — automatic provisioning (issue #12)

This document describes the implementation in `internal/mistralapi/secrets*.go`
and `internal/provision/secrets*.go`, its safety model, and the integration
work still owned by other workstreams (`provision.go`, `state.go`, doctor,
uninstall, web UI and documentation).

## Documented API contract and verification limits

Issue #12 and the original implementation recorded the following official
Mistral documentation. This review did not call a live workspace or revalidate
these endpoints against cloud infrastructure.

| Interface | Contract used here | Source |
| --- | --- | --- |
| `PUT /v1/secrets/workspaces/{workspace_id}/{name}` | Bearer auth, JSON body `{"value":"<secret>"}`; implemented by `Client.PutWorkspaceSecret` | https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths#store-the-registry-credentials |
| Secret limits | Names up to 256 characters using letters, digits, `-` and `_`; values up to 64 KiB; names are normalized upstream, so this CLI requires already-lowercase names | https://docs.mistral.ai/studio/secrets |
| Write permission | Developer workspace role; a definite 403 returns an explicit role remedy | https://docs.mistral.ai/studio/secrets |
| Values | Write-only; the CLI never reads a value back | https://docs.mistral.ai/studio/secrets |
| New versions | Setting an existing name creates a new version; a running workload keeps its started value until restart | https://docs.mistral.ai/studio/secrets |
| Workspace identity | The caller passes the confirmed common `state.State.WorkspaceID`; the identity workstream resolves it from the deployments API's top-level `workspace_id` and matching deploy/CLI target, never from a display name | https://docs.mistral.ai/api/endpoint/workflows/deployments |
| Deployment GET/PATCH | Used best-effort for read-merge-write and read-back; failure or an unreadable shape blocks replacing PATCHes | Existing CLI contract; not revalidated live in this review |
| Secret list/read metadata endpoints | No documented endpoint was identified; none is invented | — |
| Automatic restart/delete | Not implemented | — |

Because secret names cannot be listed or read through the documented API, a
random namespace prevents cross-install collisions by construction but cannot
prove that a name is absent. Confirmation gates and persisted ownership remain
necessary.

## Per-install namespace

Every new installation generates 128 bits from `crypto/rand`, encoded as 32
lowercase hex characters. The token is persisted as:

```text
State.Config["workspaceSecretNamespace"]
```

The save must succeed before any secret PUT or deployment PATCH. A later
refusal can leave the namespace persisted; the namespace alone is not ownership
and no remote resource is claimed by generating it.

Names and bindings derive from the token and worker env var:

```text
mistral-review-<32-lowercase-hex>-<lowercase-env-var-with-dashes>
```

For example, namespace `0123456789abcdef0123456789abcdef` and env var
`GITHUB_APP_ID` produce:

```text
mistral-review-0123456789abcdef0123456789abcdef-github-app-id
```

`config.SecretName` still returns the legacy global `mistral-review-...` name.
It is used only to recognize legacy resources during reconciliation, never to
derive a new write or binding. Two independent state stores therefore receive
different names even in the same workspace.

Exported naming helpers for integrations:

- `mistralapi.NewWorkspaceSecretNamespace`
- `mistralapi.WorkspaceSecretNamespaceFromConfig`
- `mistralapi.WorkspaceSecretNamePrefix`
- `mistralapi.WorkspaceSecretName`

## Persisted metadata and exported read helper

All metadata uses the existing non-sensitive `State.Config` seam; no
`state.go` edit is required.

| Key | Meaning |
| --- | --- |
| `workspaceSecretNamespace` | Validated per-install random token |
| `workspaceSecretOperations` | Successful PUTs only, keyed by secret name; these are the ownership records |
| `workspaceSecretWriteIntents` | Pre-PUT intents and their `in_progress`, `rejected` or `uncertain` status; never ownership |
| `workspaceSecretBinding` | A completely read-back-verified binding application; unverified outcomes are not saved here |
| `workspaceSecretBindingIntent` | Pre-PATCH intent with required-list and complete-merged-list fingerprints; never proof of verification |

Successful operations and binding records carry the namespace, workspace,
operation fingerprints, timestamps and attempt numbers, but never secret
values. Intent records likewise contain fingerprints, not values.

`provision.ReadWorkspaceSecretMetadata(st.Config)` exports the complete
read-only view for doctor, uninstall and integration code. It returns legacy
records for reconciliation instead of silently dropping them. Callers must
observe these rules:

- Only `Operations` are successful secret-write ownership records.
- `WriteIntents` and `BindingIntent` are ambiguous or rejected attempts, not
  owned resources and not verified bindings.
- Records with an empty `Namespace` are legacy and must not be adopted.
- Doctor remains read-only and never displays values.
- Uninstall must not delete an intent or legacy record automatically; remote
  deletion remains a manual Studio checklist after the user verifies the exact
  name and ownership.

## Mutation and resume safety model

1. **Fail closed on local state.** Malformed JSON, cross-namespace records,
   inconsistent create/update intents, missing target data, invalid answers and
   forbidden values stop before remote mutation or confirmation.
2. **Validate, then persist the namespace.** A candidate namespace is used to
   validate every derived name and value locally. It is persisted before any
   remote mutation.
3. **Classify successful operations separately from intents.** A matching
   successful fingerprint is skipped. A changed value on a recorded name is an
   update behind an explicit gate. An active intent is never treated as a
   successful write.
4. **Check the deployment target.** The GET response name must exactly equal
   the recorded deployment; an empty or different name refuses all mutations.
   Duplicate env vars, conflicting references, legacy fixed-prefix bindings,
   and exact-match bindings with no ownership record also refuse mutation.
   Every required reference must be present; drift behind an old verified
   record triggers a confirmed repair instead of a no-op. Completed steps skip
   normally, but an explicit secrets rerun performs this read-only target check
   even when all values are unchanged.
5. **Handle GET failure conservatively.** Without an ambiguous operation,
   workspace-scoped values may be written, but no replacing PATCH is sent and
   only the binding falls back to the manual Studio checklist. If a write or
   binding intent is already ambiguous, a failed/unreadable target GET blocks
   every retry until reconciliation.
6. **Persist intent before every PUT.** The intent is saved immediately before
   the request. Success saves the operation and clears the intent in one atomic
   state save. A persistence failure leaves the intent blocking retry.
7. **Classify failure without leaking values.** Explicit 4xx rejections other
   than 408/429 are recorded as `rejected` and may be retried behind the normal
   gate after the cause is fixed. Transport errors, interruptions, timeouts,
   408, 429 and 5xx responses are `uncertain` and require explicit,
   per-secret reconciliation before one retry. Confirmation never marks the
   secret owned; only a subsequent successful response and persisted operation
   do that.
8. **Preserve bindings and persist PATCH intent.** The target list is merged
   with required namespaced bindings, preserving unrelated raw objects and
   unknown fields. The complete merged list is fingerprinted and the intent is
   saved before the replacing PATCH.
9. **Verify the complete result before recording it.** Post-PATCH GET must
   return the exact target name, a well-formed list, every required reference,
   every unrelated pre-existing binding unchanged, and a complete semantic
   fingerprint equal to the merged intent. Only then is a `Verified: true`
   record saved and the intent cleared atomically. Any failure leaves an
   uncertain intent, returns an error and makes no verified claim.
10. **Reconcile ambiguous PATCHes explicitly.** On resume, a fresh target GET
    and an explicit gate are required. If the complete read-back matches the
    persisted intent, confirmation can record that read-back as verified without
    another PATCH. If it differs, only a fresh read-merge-write behind the normal
    target confirmation may proceed. Refusal sends nothing and records nothing.

The step-level remote-call marker remains a second line of defense. It does not
replace the per-operation intents above.

## Legacy installations

Automatic migration is deliberately not attempted:

- Legacy operation/binding metadata without a per-install namespace is refused
  before remote calls.
- Legacy records encountered after a namespace exists are still refused; they
  are not silently adopted into the new namespace.
- A target binding that references `config.SecretName(env)` is a collision and
  stops before value writes or PATCHes.
- Exact-match namespaced bindings with no ownership record are also refused as
  possible adoption.

The user must reconcile the fixed-prefix secrets and bindings in Studio and the
state must be migrated explicitly. The integration workstream must provide the
final user-facing migration flow; this review does not silently rewrite legacy
ownership.

## Values that are never provisioned

The temporary Mistral provisioning key, GitHub webhook signing secret and
GitHub App client secret are refused if they appear as a desired value. The
GitHub App PEM is written only as `GITHUB_APP_PRIVATE_KEY`, byte-faithfully via
JSON encoding. Values never appear in URLs, logs, UI messages, returned error
bodies or persisted metadata. PUT response bodies are withheld because they may
echo credentials.

Deployments are never restarted automatically. After a value change, the UI
surfaces the documented Studio restart requirement.

## Exact integration changes required (files not edited here)

1. **`internal/provision/provision.go` — `stepSecrets`:** require a non-empty
   `e.st.WorkspaceID`, then call
   `provisionWorkspaceSecrets(ctx, e.st.WorkspaceID)` inside the existing
   `runStep` wiring. Remove the global-fixed-name manual flow from the normal
   path. Keep manual Studio fallback only for the blocked binding or explicit
   reconciliation path.
2. **Target identity (issues #11/#13):** the identity workstream owns live
   revalidation before this call. `state.State.WorkspaceID` is the confirmed
   common API-key/worker workspace; empty means unverified and must not be
   guessed. Revalidate `resources.deploymentWorkspaceId` and the stable
   `resources.deploymentId` against the recorded deployment before mutation.
   This file independently requires an exact deployment-name read-back, but
   does not duplicate the identity workstream's stable-ID reconciliation.
3. **Other binding callers:** derive new names with
   `mistralapi.WorkspaceSecretName(namespace, env)` or the namespaced bindings
   returned by this flow. Do not use `config.SecretName` for new resources.
4. **Doctor:** use `provision.ReadWorkspaceSecretMetadata` and the exported
   namespace helpers for read-only diagnostics. Surface legacy and uncertain
   intents as warnings; never modify state or display values.
5. **Uninstall:** inventory only matching-namespace successful `Operations` as
   installer-written secrets. Keep intents and legacy records in an
   ambiguous/manual-verification bucket; never automatically delete them.
6. **Web/terminal UI, README and provisioning docs:** describe per-install
   names, explicit uncertain-write reconciliation, and the fact that failed or
   unreadable verification is not claimed as verified.
7. **`internal/state/state.go`:** no change required. A future owner may promote
   these types to typed state fields and remove the Config seam.

## Tests (fake upstreams only)

The scoped suites cover:

- exact PUT path/auth/body, multiline PEM, validation and error redaction;
- random namespace shape/uniqueness and two installs sharing one fake workspace;
- namespace and intent persistence inside the fake PUT handler before request;
- successful create/update, unchanged resume and definite-rejection retry;
- 5xx and timeout-after-write requiring explicit reconciliation, with refusal
  sending no retry and creating no ownership;
- legacy metadata, legacy/conflicting/duplicate bindings and unrecorded
  exact-match adoption;
- initial GET failure, incoherent targets, preserved unrelated bindings and
  unknown fields;
- PATCH timeout and post-PATCH GET/verification failure leaving uncertain
  intent, no verified record and no success claim;
- explicit binding reconciliation from a matching read-back without a duplicate
  PATCH;
- state/log/UI/error redaction, including upstream bodies that echo values.

No test uses a real account, live cloud, real credential or secret inspection.
Validation against an authorized disposable workspace remains required before
release.

## Known limits

- Remote secret existence and values cannot be API-verified with the documented
  endpoints. Random names and local ownership reduce risk; they do not replace
  Studio reconciliation for ambiguous writes.
- Read-merge-write has a TOCTOU window. Complete post-PATCH fingerprinting
  detects changes when GET is readable; otherwise the operation remains
  uncertain rather than being claimed as verified.
- Explicit reconciliation relies on the user checking Studio because secret
  values are write-only. A confirmation alone never creates secret ownership.
- Everything here is tested against fake upstreams only; no live validation is
  claimed.

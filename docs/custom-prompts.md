# Customized worker review prompts (CLI issue #26)

`mistral-review prompts` manages deployment-local overrides of the worker's
built-in general and security review templates. The feature implements the
contract approved in [mistral-review/workflow#12](https://github.com/mistral-review/workflow/issues/12)
(worker PR #13, merge `06a735bbd226d0b3b9aab539b088c456c75f6549`,
`docs/custom-prompts.md` in that repository). The two modes are fully
independent: a general override never changes security reviews and vice
versa.

## Principles

- **Verified archive only.** Defaults and `prompts/manifest.json` are read
  exclusively from the SHA256-verified, extracted worker release archive
  recorded in the local state (the archive is re-verified against its
  recorded SHA256 before every read). Never from a mutable work directory,
  a PR branch, or the GitHub contents API.
- **Exact override paths only.** Overlays are written only to
  `prompts/custom/review.md` (general) and `prompts/custom/security.md`
  (security) inside a fresh verified extraction, immediately before a
  deploy. Release archives containing `prompts/custom/` are refused.
- **Shared validation contract.** The CLI mirrors the worker's
  `apps/worker/src/worker/prompts.py` rules exactly (strict manifest schema,
  regular non-symlink UTF-8 non-whitespace files, CRLF/CR normalization to
  LF, the manifest size limit counted in characters, tabs allowed and other
  control characters rejected with line/column, exact `{{REVIEW_MODE}}` and
  `{{BOT_NAME}}` placeholders, credential-pattern rejection without printing
  matched material). The workflow's synthetic
  `template-contract-cases.json` and its pinned SHA256 digest are consumed
  verbatim in the CLI test suite for parity.
- **Explicit informed consent.** Every `apply` and `reset` is a billed
  redeploy and requires an explicit confirmation whose default is No.
- **No secrets in logs.** Logs and status output carry only the selection
  origin and the first 16 hex characters of the normalized template SHA256,
  consistent with the worker. Template contents appear only in explicit
  `show`/`diff` output the user asked for.

## Files and state

| What | Where |
|---|---|
| Drafts (user-editable) | `<home>/prompts/general.md`, `<home>/prompts/security.md` |
| Last confirmed active overlay copies | `<home>/prompts/active/general.md`, `<home>/prompts/active/security.md` |
| Metadata (base version, base/default SHA256, content SHA256) | `state.json` → `Config["promptOverrides"]` |

The `Config["promptOverrides"]` metadata is authoritative: store files
without a matching record are ignored, so a wiped or fresh state never
resurrects orphaned overlays. Each draft and active override records the
upstream base version and the base default SHA256, so upstream drift can be
compared without losing edits.

## Commands

```bash
# Inspect the exact built-in template from the verified archive (byte-identical).
mistral-review prompts show general --default > general-default.md
mistral-review prompts show security --default > security-default.md

# Show the deployed template (active override, else the built-in default).
mistral-review prompts show general --active

# Create an editable draft; refuses to overwrite an existing draft and
# prints its exact path.
mistral-review prompts init general

# Validate the draft against the shared contract (line/column errors).
mistral-review prompts validate general

# Compare default, active and draft content; never modifies anything.
mistral-review prompts diff general

# Compare the draft against the newest compatible upstream default,
# using the recorded base metadata to report upstream drift.
mistral-review prompts diff general --upstream

# Deploy the draft as the mode's override: explicit consent, billed redeploy.
mistral-review prompts apply general

# Remove only the mode's deployed overlay: explicit consent, billed redeploy.
# The draft and the other mode's entire state remain intact.
mistral-review prompts reset general
```

## Updates, preservation, and recovery

- A worker update (`mistral-review update`) carries **active overlays**
  forward into the new verified extraction, revalidating each against the
  new release's own manifest **before** the deploy consent. Drafts are never
  carried.
- Every update — including a same-version redeploy — deploys from a **fresh
  verified extraction**: the recorded archive is re-verified against its
  recorded SHA256 and extracted again, so overlay files left behind by a
  failed apply can never leak into an update. When the recorded archive is
  missing or corrupt, the update re-fetches it (this also heals the recorded
  paths after a state-directory move); the recovery advice printed by the
  prompts commands names this update and discloses that it is a billed
  redeploy with explicit consent.
- Each stored active overlay copy is checked against the SHA256 recorded at
  its last confirmed apply. An altered copy, or unreadable/malformed
  `promptOverrides` metadata in `state.json`, is refused by `show`, `diff`,
  `apply`, `reset` and update carry-forward — never silently deployed,
  reported, or treated as empty.
- If revalidation fails, the update stops **before any remote call**; the
  last confirmed active set and all drafts are preserved, and the update
  remains an interrupted target on the previous active release.
- After a successful update deploy, the active overlays' recorded base
  version/default SHA256 are refreshed to the new release (a bookkeeping
  failure shows a warning; the overlays remain active).
- `prompts apply`/`reset` refuse to run while a worker update is pending and
  a previous attempt may already have reached the remote deploy: resume and
  reconcile that update first (`mistral-review update --release-version
  <pending>`), so a prompts redeploy can never silently downgrade the worker.
- Declined, failed, or interrupted `apply`/`reset` operations preserve the
  last confirmed active set and every draft. An attempt that may have
  reached the remote deploy is marked ambiguous; the next `apply`/`reset` of
  the same mode — either operation — requires an explicit **reconciliation**
  confirmation (verify the outcome in Mistral Studio > Deployments first)
  before any retry. After a failed first apply, `prompts reset <mode>` is not
  a no-op: after reconciliation and explicit billed-deploy consent it
  redeploys the built-in default so a draft that reached the remote does not
  stay live. A successful apply or reset resolves the sibling operation's
  ambiguous record. Recovery never silently installs a different set.

## Limitations

- All validation in this repository is **simulated**: tests use fake
  archives, fake credentials and fake deploy targets. No real account, paid
  inference, tag, release, or deployment was performed. Live billed
  redeploys remain maintainer-instructed validation.
- `prompts apply`/`reset` redeploy on the **recorded confirmed target**
  (the deployment block read back from the last successful deploy, reinjected
  into the fresh extraction) and show it in the consent prompt. After the
  deploy they verify the block the deploy tool wrote back: a different
  organization or workspace is refused (nothing is recorded, the attempt
  stays ambiguous, and later commands keep using the recorded target), and a
  differing deployment name only warns. They still do not re-run the full
  engine's live pre-deploy target revalidation; verify the outcome in
  Mistral Studio after applying or resetting.
- `prompts diff --upstream` needs network access to discover and fetch the
  newest compatible release; other subcommands work offline from the
  recorded verified archive.
- Real OS vault round trips are unrelated to this feature and remain
  maintainer post-merge work (see [limits.md](limits.md)).

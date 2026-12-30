import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { FAKE } from './stack.mjs';
import { redact } from './process.mjs';

// Constructs a synthetic persisted state matching the v0.1.0 on-disk shape
// (inspected from the v0.1.0 tag: internal/state/state.go at that ref).
//
// The v0.1.0 State struct had NO top-level organizationId/workspaceId and its
// Resources struct had NO deploymentId/deploymentWorkspaceId — those stable
// identity fields were introduced later (issues #11/#13). A v0.1.0 install
// that stopped at the manual Studio secrets flow therefore persists:
//
//   - steps preflight/config/release/github_app/deploy = "done"
//   - step secrets = "waiting_manual" (the legacy UI.Manual Studio flow)
//   - config.answers with display-name-only Mistral target (organization and
//     workspace NAMES, no stable IDs anywhere at the state level)
//   - resources with the GitHub App identity, deployment name and the
//     deployment block read back from the deploy tool's mistral.json
//   - credentials.json with the GitHub App credentials from the manifest flow
//
// The resume-provisioning fix must migrate such a state to verified stable
// identities (from the API key's deployments list envelope workspace_id and
// the deployment detail read) and complete the secrets step through verified
// automatic PUTs + a read-merge-write PATCH — never through the manual Studio
// instruction flow, never by re-running completed steps.

export const LEGACY_DEPLOYMENT_ID = 'dep-e2e-legacy-v010';

// buildLegacyAnswers returns the config.Answers JSON shape as v0.1.0
// persisted it inside state.json config.answers. All values are fake and
// non-sensitive; the Mistral target carries display names only.
export function buildLegacyAnswers(overrides = {}) {
  return {
    ownerType: 'user',
    ownerLogin: FAKE.owner,
    repositories: [FAKE.repository],
    appName: 'mistral-review',
    appUrl: `https://github.com/${FAKE.owner}`,
    triggerEvents: ['issue_comment'],
    triggerActions: ['created'],
    allowedRepositories: [FAKE.repository],
    allowAllRepositories: false,
    allowedTriggerAuthors: [FAKE.owner],
    allowAllAuthors: false,
    pullRequestAutoReviewAck: false,
    model: 'mistral-5-flash',
    reasoningEffort: 'max',
    reviewMode: 'general',
    postInlineComments: true,
    postSummary: true,
    maxChangedFiles: 300,
    maxContextFiles: 100,
    maxFileChars: 200000,
    maxDiffChars: 1000000,
    maxFindings: 100,
    organization: FAKE.organization,
    workspace: FAKE.workspace,
    deploymentName: FAKE.deploymentName,
    workflowName: 'mistral-review',
    webhookName: 'mistral-review',
    triggerTitle: 'Mistral Review',
    ...overrides
  };
}

// buildLegacyState returns the state.json object in the exact v0.1.0 shape:
// no top-level organizationId/workspaceId, no resources.deploymentId or
// resources.deploymentWorkspaceId. The deployment block carries the target
// identifiers the deploy tool wrote into mistral.json (the only place stable
// IDs existed in v0.1.0).
export function buildLegacyState(home, overrides = {}) {
  const now = '2026-01-01T00:00:00Z';
  const done = (detail = '') => ({ status: 'done', detail, attempts: 1, updatedAt: now });
  const workDir = path.join(home, 'releases', 'work', '0.1.0');
  return {
    formatVersion: 1,
    createdAt: now,
    updatedAt: now,
    steps: {
      preflight: done(),
      config: done(),
      release: done(),
      github_app: done(),
      deploy: done(),
      secrets: { status: 'waiting_manual', detail: 'Waiting for manual Studio secret creation', attempts: 1, updatedAt: now },
      webhook: { status: 'pending', attempts: 0, updatedAt: now },
      trigger: { status: 'pending', attempts: 0, updatedAt: now },
      hook_url: { status: 'pending', attempts: 0, updatedAt: now },
      install: { status: 'pending', attempts: 0, updatedAt: now },
      verify: { status: 'pending', attempts: 0, updatedAt: now }
    },
    config: {
      answers: buildLegacyAnswers(overrides.answers)
    },
    resources: {
      releaseVersion: '0.1.0',
      releaseSha256: 'a'.repeat(64),
      archivePath: path.join(home, 'releases', 'archives', 'mistral-review-workflow_0.1.0.tar.gz'),
      workDir,
      githubAppId: 42,
      githubAppSlug: 'my-app',
      githubAppPreexisting: false,
      botLogin: 'my-app[bot]',
      triggerKeyword: '@my-app',
      deploymentName: FAKE.deploymentName,
      deploymentPreexisting: false,
      deploymentBlock: {
        organizationId: FAKE.organizationId,
        workspaceId: FAKE.workspaceId,
        workflow: FAKE.deploymentName
      },
      ...overrides.resources
    },
    ...overrides.topLevel
  };
}

// buildLegacyCredentials returns the credentials.json object as v0.1.0
// persisted it after the manifest code conversion.
export function buildLegacyCredentials(stack, overrides = {}) {
  return {
    githubAppId: 42,
    githubAppSlug: 'my-app',
    clientId: FAKE.clientId,
    clientSecret: FAKE.clientSecret,
    webhookSecret: FAKE.webhookSecret,
    pem: stack.pem,
    ...overrides
  };
}

// writeLegacyState writes a complete v0.1.0-shaped state directory (state.json
// + credentials.json + the release work directory with its mistral.json) into
// home, with user-only permissions matching what the real installer persists.
// Returns the home path.
//
// home, state.json and credentials.json are materialized by the test-only Go
// helper (tests/e2e/legacystate, built by scripts/prepare.mjs) through the
// production state store: the helper refuses any pre-existing home, creates
// the directory and both files with the installer's exact secured permissions
// (Save + SaveCredentials — on Windows a protected user-only DACL, which
// Node's mode/chmod cannot express), then replaces the file contents IN PLACE
// with the exact v0.1.0-shaped texts below (a truncate-write that preserves
// the secured files, never recreating them) and asserts the protected
// permissions. The payload travels over stdin — never via process arguments
// or logs — so no fake credential value can leak into a process listing.
export function writeLegacyState(stack, home, options = {}) {
  const state = buildLegacyState(home, options.state);
  const credentials = buildLegacyCredentials(stack, options.credentials);

  const helper = stack.runtime.legacyStateHelper;
  if (!helper) {
    throw new Error('e2e runtime has no legacyStateHelper; rerun the Playwright global setup to build tests/e2e/legacystate');
  }
  const result = spawnSync(helper, [home], {
    input: JSON.stringify({
      state: `${JSON.stringify(state, null, 2)}\n`,
      credentials: `${JSON.stringify(credentials, null, 2)}\n`
    }),
    encoding: 'utf8',
    timeout: 60_000,
    maxBuffer: 16 * 1024 * 1024
  });
  if (result.error || result.status !== 0) {
    const detail = redact(`${result.stdout ?? ''}${result.stderr ?? ''}`, stack);
    throw new Error(`legacy-state fixture helper failed (${result.error?.message ?? `exit ${result.status}`}):\n${detail}`);
  }

  // The release work directory with the mistral.json the deploy tool left
  // behind (carrying the deployment block). The resume path may read it.
  const workDir = state.resources.workDir;
  fs.mkdirSync(workDir, { recursive: true, mode: 0o700 });
  const manifest = {
    schemaVersion: 4,
    kind: 'app',
    name: 'mistral-review',
    modules: [{ type: 'app', name: 'worker', path: 'apps/worker' }],
    deployment: state.resources.deploymentBlock
  };
  fs.writeFileSync(path.join(workDir, 'mistral.json'), `${JSON.stringify(manifest, null, 2)}\n`, { mode: 0o600 });
  fs.mkdirSync(path.join(workDir, 'apps', 'worker'), { recursive: true, mode: 0o700 });
  fs.writeFileSync(path.join(workDir, 'apps', 'worker', 'main.py'), '# synthetic legacy worker\n', { mode: 0o600 });

  return home;
}

// seedLegacyDeployment installs a synthetic Mistral deployment into the fake
// API, simulating the worker deployment that the v0.1.0 `mistral apps deploy`
// created in the user's workspace. The deployment is visible to the API key
// through the deployments list and detail endpoints. It carries one unrelated
// pre-existing binding that the replacing PATCH must preserve byte-faithfully.
export function seedLegacyDeployment(stack, options = {}) {
  const name = options.name ?? FAKE.deploymentName;
  const id = options.id ?? LEGACY_DEPLOYMENT_ID;
  stack.deployments.set(name, {
    id,
    name,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    bindings: [
      ...(options.seedBindings ?? []).map((binding) => JSON.parse(JSON.stringify(binding))),
      JSON.parse(JSON.stringify(stack.unrelatedBinding))
    ]
  });
  return { id, name };
}

// writeNameOnlyContext configures the stub Mistral CLI to answer
// `mistral context show --json` with display names only — no stable IDs —
// matching an older CLI whose structured output predates identity fields.
// The API key side (deployments list envelope workspace_id) remains the only
// live source of stable IDs, which is exactly the migration path the
// resume-provisioning fix must take.
export function writeNameOnlyContext(stack) {
  stack.writeControl({
    contextJson: JSON.stringify({
      organization: FAKE.organization,
      workspace: FAKE.workspace
    })
  });
}

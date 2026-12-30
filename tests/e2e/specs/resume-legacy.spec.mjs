import { test, expect } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';
import { createStack, FAKE } from '../helpers/stack.mjs';
import {
  LEGACY_DEPLOYMENT_ID,
  seedLegacyDeployment,
  writeLegacyState,
  writeNameOnlyContext
} from '../helpers/legacy-state.mjs';
import {
  assertAutomaticSecretProvisioning,
  assertCleanState,
  assertLocalSecurity,
  assertNoRemoteMutations,
  assertNoSecretMutationsSince,
  readState,
  secretMutationMark
} from '../helpers/assertions.mjs';
import { assertNoSensitiveText } from '../helpers/process.mjs';
import { runTerminalResume } from '../helpers/terminal.mjs';

// Resume-provisioning regression (issue #12 follow-up): a v0.1.0 install that
// stopped at the manual Studio secrets flow (steps preflight..deploy done,
// secrets waiting_manual, NO stable workspace/deployment IDs persisted,
// name-only CLI context) must resume on the fixed engine through VERIFIED
// AUTOMATIC secret provisioning — real fake PUT /v1/secrets/workspaces/...
// writes with the exact per-install namespace names, byte-exact multiline
// PEM, and a read-merge-write PATCH that preserves unrelated bindings — never
// through the manual Studio instruction flow, never by re-running completed
// steps (no repeated deploy, no repeated GitHub App creation), and with a
// concise resume that does not repeat per-step skip notices.
//
// These tests are RED on de0979c (the engine still falls back to the manual
// Studio flow when state.WorkspaceID is empty) and GREEN once the
// resume-provisioning fix lands. No Go changes are made here.

function setupLegacyResumeStack(stack, options = {}) {
  writeLegacyState(stack, stack.home, options.state);
  seedLegacyDeployment(stack, options.deployment);
  writeNameOnlyContext(stack);
}

// The manual Studio fallback instructions that the legacy flow renders. The
// fixed resume must NEVER produce these: automatic provisioning replaces
// them entirely.
const MANUAL_FLOW_MARKERS = [
  'Open Mistral Studio > Secrets Manager',
  'Read it locally from',
  'Create the workspace secrets in Mistral Studio',
  'Bind the workspace secrets manually in Mistral Studio',
  'I created all the secrets listed above in Secrets Manager',
  'Paste each value directly into Studio'
];

function assertNoManualStudioFlow(output, label) {
  for (const marker of MANUAL_FLOW_MARKERS) {
    if (output.includes(marker)) {
      throw new Error(`${label}: manual Studio fallback marker ${JSON.stringify(marker)} found in output — the resume must use verified automatic provisioning, not the legacy manual flow`);
    }
  }
}

// A concise resume does not repeat a per-step "already completed — skipping"
// notice for every completed step. The fixed engine collapses these into at
// most a single summary line.
function assertConciseResume(output, label) {
  const skipNotices = output.split('\n').filter((line) => line.includes('already completed'));
  if (skipNotices.length > 1) {
    throw new Error(`${label}: resume repeated ${skipNotices.length} per-step skip notices (${skipNotices.map((line) => line.trim()).join(' | ')}); expected a concise resume with at most one summary line`);
  }
}

test('resume from v0.1.0 legacy state completes secrets through verified automatic provisioning', async () => {
  const stack = await createStack();
  let resume;
  try {
    setupLegacyResumeStack(stack);

    // Sanity: the seeded state is genuinely v0.1.0-shaped — no stable IDs.
    const seeded = readState(stack.home);
    expect(seeded.workspaceId).toBeUndefined();
    expect(seeded.organizationId).toBeUndefined();
    expect(seeded.resources.deploymentId).toBeUndefined();
    expect(seeded.resources.deploymentWorkspaceId).toBeUndefined();
    expect(seeded.steps.secrets.status).toBe('waiting_manual');
    expect(seeded.steps.deploy.status).toBe('done');

    resume = await runTerminalResume(stack, { timeout: 90_000 });
    expect(resume.exit.code, resume.session.safeOutput()).toBe(0);

    // --- No manual Studio flow, no PEM copy instructions -------------------
    assertNoManualStudioFlow(resume.output, 'resume output');
    assertNoSensitiveText(resume.output, stack, 'resume output');

    // --- Concise resume: no repeated per-step skip notices -----------------
    assertConciseResume(resume.output, 'resume output');

    // --- No repeated deploy or GitHub App creation -------------------------
    expect(stack.deployCalls(), 'resume must not re-run the deploy step').toHaveLength(0);
    expect(stack.count('github', 'POST', /^\/app-manifests\//), 'resume must not recreate the GitHub App').toBe(0);

    // --- Verified automatic secret PUTs ------------------------------------
    // This is the core RED→GREEN assertion: on de0979c the engine falls back
    // to the manual Studio flow and ZERO puts succeed, so
    // assertAutomaticSecretProvisioning throws.
    const provisioning = assertAutomaticSecretProvisioning(stack, stack.home);

    // The multiline PEM must be preserved byte-exactly in its own PUT.
    const pemPut = stack.successfulSecretPuts().find((put) => put.name.endsWith('-github-app-private-key'));
    expect(pemPut, 'a workspace-secret PUT for the GitHub App private key must exist').toBeDefined();
    const pemPayload = JSON.parse(pemPut.body);
    expect(pemPayload.value).toBe(stack.pem);
    expect(pemPayload.value.includes('\n'), 'the PEM must remain multiline').toBe(true);

    // --- PATCH preserves the unrelated binding byte-faithfully -------------
    const patches = stack.successfulBindingPatches();
    expect(patches.length).toBeGreaterThanOrEqual(1);
    for (const patch of patches) {
      const body = JSON.parse(patch.body);
      const unrelated = body.spec.secrets.find((b) => b?.env_var_name === stack.unrelatedBinding.env_var_name);
      expect(unrelated, 'the unrelated pre-existing binding must survive the replacing PATCH').toBeDefined();
      expect(JSON.stringify(unrelated)).toBe(JSON.stringify(stack.unrelatedBinding));
    }

    // --- Stable IDs were migrated into the persisted state -----------------
    const migrated = readState(stack.home);
    expect(migrated.workspaceId, 'the confirmed stable workspace ID must be persisted').toBe(FAKE.workspaceId);
    expect(migrated.resources.deploymentId, 'the stable deployment ID must be persisted').toBe(LEGACY_DEPLOYMENT_ID);
    expect(migrated.resources.deploymentWorkspaceId).toBe(FAKE.workspaceId);

    // --- The full journey completes cleanly --------------------------------
    assertCleanState(stack, stack.home);
    assertLocalSecurity(stack, stack.home, resume.output);

    // --- A second resume is a no-op: zero new secret mutations -------------
    const mark = secretMutationMark(stack);
    const second = await runTerminalResume(stack, { timeout: 60_000 });
    expect(second.exit.code, second.session.safeOutput()).toBe(0);
    assertNoSecretMutationsSince(stack, mark);
    expect(stack.deployCalls()).toHaveLength(0);
    expect(stack.count('github', 'POST', /^\/app-manifests\//)).toBe(0);
    assertConciseResume(second.output, 'second resume output');
    await second.session.stop();
  } finally {
    if (resume?.session) await resume.session.stop();
    await stack.close();
  }
});

test('resume from v0.1.0 legacy state with mismatched identity refuses before any write', async () => {
  const stack = await createStack();
  let resume;
  try {
    // The deployment block persisted in the legacy state records workspace
    // 'ws-different-from-key', but the fake API's deployments list envelope
    // reports the API key's actual workspace (FAKE.workspaceId = 'ws-e2e',
    // hardcoded in stack.mjs handleMistral). The fixed engine must detect
    // this contradiction and stop before any PUT, PATCH, deploy or App
    // creation. Note: stack.writeControl only configures the stub `mistral`
    // CLI double, never the fake API server — the API envelope workspace_id
    // is not controllable per-test, which is exactly what makes this
    // contradiction representative of a real key/workspace mismatch.
    writeLegacyState(stack, stack.home, {
      state: {
        resources: {
          deploymentBlock: {
            organizationId: FAKE.organizationId,
            workspaceId: 'ws-different-from-key',
            workflow: FAKE.deploymentName
          }
        }
      }
    });
    seedLegacyDeployment(stack);
    writeNameOnlyContext(stack);

    resume = await runTerminalResume(stack, { timeout: 60_000 });
    expect(resume.exit.code).not.toBe(0);
    // Verify the ACTUAL refusal cause, not just any nonzero exit: the engine
    // must have detected the saved-workspace vs API-key-workspace
    // contradiction and refused to switch workspaces silently. The terminal
    // wraps long lines, so the pattern tolerates arbitrary whitespace.
    expect(resume.output).toMatch(/does\s+not\s+match\s+the\s+API\s+key\s+workspace\s+id|refusing\s+to\s+switch\s+workspaces\s+silently/i);

    // Zero writes of any kind: no secret PUTs, no binding PATCHes, no
    // deploy, no App creation, no webhook/trigger creation.
    expect(stack.secretPutLog).toHaveLength(0);
    expect(stack.bindingPatchLog).toHaveLength(0);
    expect(stack.deployCalls()).toHaveLength(0);
    expect(stack.count('github', 'POST', /^\/app-manifests\//)).toBe(0);
    expect(stack.count('mistral', 'POST', '/v1/webhooks')).toBe(0);
    expect(stack.count('mistral', 'POST', '/v1/triggers')).toBe(0);
    assertNoRemoteMutations(stack);
    assertNoSensitiveText(resume.output, stack, 'mismatched identity output');
    assertNoManualStudioFlow(resume.output, 'mismatched identity output');

    // The secrets step must NOT be marked done.
    const state = readState(stack.home);
    expect(state.steps.secrets.status).not.toBe('done');
  } finally {
    if (resume?.session) await resume.session.stop();
    await stack.close();
  }
});

test('resume from v0.1.0 legacy state where the deployment is absent from the API refuses secret writes', async () => {
  const stack = await createStack();
  let resume;
  try {
    // The state records a deployment name, but the API key's workspace has
    // NO matching deployment. The engine must not guess an identity and must
    // not write secrets against an unverified target.
    writeLegacyState(stack, stack.home);
    writeNameOnlyContext(stack);
    // Deliberately do NOT seed a deployment into the fake API.

    resume = await runTerminalResume(stack, { timeout: 60_000 });
    expect(resume.exit.code).not.toBe(0);
    // Verify the ACTUAL refusal cause, not just any nonzero exit: the engine
    // must have found no deployment matching the recorded name in the API
    // key's workspace and refused to guess or redeploy. The terminal wraps
    // long lines, so the pattern tolerates arbitrary whitespace.
    expect(resume.output).toMatch(/no\s+deployment\s+matching|refusing\s+to\s+guess\s+or\s+redeploy/i);
    expect(stack.secretPutLog).toHaveLength(0);
    expect(stack.bindingPatchLog).toHaveLength(0);
    expect(stack.deployCalls()).toHaveLength(0);
    assertNoSensitiveText(resume.output, stack, 'absent deployment output');
    assertNoManualStudioFlow(resume.output, 'absent deployment output');

    const state = readState(stack.home);
    expect(state.steps.secrets.status).not.toBe('done');
  } finally {
    if (resume?.session) await resume.session.stop();
    await stack.close();
  }
});

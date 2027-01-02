import { test, expect } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';
import { createStack, FAKE } from '../helpers/stack.mjs';
import {
  finishTerminalSetup, runTerminalDoctor, runTerminalResume, runTerminalSetup,
  runTerminalUpdate, startTerminalSetup
} from '../helpers/terminal.mjs';
import {
  assertAutomaticSecretProvisioning, assertCleanState, assertFinalReport, assertFreshDeploymentReadsBeforeMutations,
  assertLocalSecurity, assertNoRemoteMutations, assertNoSecretMutationsSince, assertResourceCounts, assertSecretNamesInPrompt,
  readState, secretMutationMark
} from '../helpers/assertions.mjs';
import { assertNoSensitiveText } from '../helpers/process.mjs';

async function waitUntil(predicate, timeout = 20_000) {
  const deadline = Date.now() + timeout;
  while (Date.now() < deadline) {
    if (predicate()) return;
    await new Promise((resolve) => setTimeout(resolve, 25));
  }
  throw new Error('condition was not met before timeout');
}

test('terminal clean setup, resume, update and read-only doctor preserve resources and secrets', async () => {
  const stack = await createStack();
  let setup;
  let resume;
  let update;
  let doctor;
  try {
    setup = await runTerminalSetup(stack);
    expect(setup.exit.code, setup.session.safeOutput()).toBe(0);
    assertCleanState(stack, stack.home);
    assertResourceCounts(stack);
    const promptNames = setup.answers.map((answer) => answer.name);
    expect(promptNames).not.toContain('created-deployment-legacy');
    expect(promptNames).not.toContain('fallback-deployment-name');
    // The automatic workspace-secret flow was explicitly confirmed and then
    // executed with REAL fake PUTs: exact per-install names derived from the
    // persisted namespace and a byte-exact multiline PEM.
    const automatic = setup.answers.find((answer) => answer.name === 'automatic-secret-writes');
    expect(automatic?.answer).toBe('y');
    expect(setup.answers.find((answer) => answer.name === 'bind-secrets')?.answer).toBe('y');
    const provisioning = assertAutomaticSecretProvisioning(stack, stack.home);
    assertSecretNamesInPrompt(automatic.text, provisioning);
    const deploymentID = readState(stack.home).resources.deploymentId;
    assertFinalReport(setup.output, '', stack);
    assertLocalSecurity(stack, stack.home, setup.output);

    const requestMark = secretMutationMark(stack);
    resume = await runTerminalResume(stack);
    expect(resume.exit.code).toBe(0);
    expect(stack.requests.length).toBe(requestMark);
    expect(stack.deployCalls()).toHaveLength(1);
    assertNoSecretMutationsSince(stack, requestMark);

    const updateMark = secretMutationMark(stack);
    update = await runTerminalUpdate(stack);
    expect(update.exit.code, update.session.safeOutput()).toBe(0);
    assertCleanState(stack, stack.home, '0.1.1');
    assertResourceCounts(stack, 2);
    expect(readState(stack.home).resources.deploymentId).toBe(deploymentID);
    // Update re-runs the secrets step but must not duplicate any write:
    // values are unchanged and the verified binding is still current.
    assertNoSecretMutationsSince(stack, updateMark);
    assertAutomaticSecretProvisioning(stack, stack.home);

    const stateBefore = fs.readFileSync(path.join(stack.home, 'state.json'));
    const credentialsBefore = fs.readFileSync(path.join(stack.home, 'vault-credentials.json'));
    const doctorMark = stack.requests.length;
    doctor = await runTerminalDoctor(stack);
    expect(doctor.exit.code).toBe(0);
    assertNoRemoteMutations(stack, doctorMark);
    expect(fs.readFileSync(path.join(stack.home, 'state.json'))).toEqual(stateBefore);
    expect(fs.readFileSync(path.join(stack.home, 'vault-credentials.json'))).toEqual(credentialsBefore);
    assertLocalSecurity(stack, stack.home, setup.output + resume.output + update.output + doctor.output);
  } finally {
    for (const session of [setup?.session, resume?.session, update?.session, doctor?.session]) if (session) await session.stop();
    await stack.close();
  }
});

test('missing or invalid key, rejected target and invalid terminal input stop before mutations', async () => {
  for (const scenario of ['missing-key', 'invalid-key', 'rejected-target', 'invalid-input']) {
    const stack = await createStack();
    let result;
    try {
      if (scenario === 'missing-key') {
        result = await runTerminalSetup(stack, { apiKey: null, answers: [], manifest: false, timeout: 15_000 });
        expect(result.exit.code).not.toBe(0);
        expect(result.output).toContain('MISTRAL_API_KEY');
        expect(stack.requests).toHaveLength(0);
        expect(fs.existsSync(path.join(stack.home, 'vault-credentials.json'))).toBe(false);
      } else if (scenario === 'invalid-key') {
        stack.mistralFailureStatus = 403;
        result = await runTerminalSetup(stack, { answers: [], manifest: false, timeout: 15_000 });
        expect(result.exit.code).not.toBe(0);
        expect(result.output).toMatch(/rejected|permission|role/i);
        assertNoRemoteMutations(stack);
        expect(fs.existsSync(path.join(stack.home, 'vault-credentials.json'))).toBe(false);
      } else if (scenario === 'rejected-target') {
        result = await runTerminalSetup(stack, { answers: ['n'], manifest: false, timeout: 15_000 });
        expect(result.exit.code).not.toBe(0);
        expect(result.output).toContain('target refused');
        assertNoRemoteMutations(stack);
        expect(stack.requests.filter((request) => request.service === 'release' || request.service === 'github')).toHaveLength(0);
        expect(readState(stack.home).steps.preflight.status).toBe('failed');
      } else {
        result = await runTerminalSetup(stack, { answers: ['not-a-choice', 'n'], manifest: false, timeout: 15_000 });
        expect(result.exit.code).not.toBe(0);
        expect(result.output).toContain('Please answer y or n');
        assertNoRemoteMutations(stack);
        expect(stack.requests.filter((request) => request.service === 'release' || request.service === 'github')).toHaveLength(0);
      }
    } finally {
      if (result?.session) await result.session.stop();
      await stack.close();
    }
  }
});

test('interrupted deploy cannot be blindly retried or duplicate the GitHub App', async () => {
  // POSIX signal delivery (SIGINT) does not exist on Windows: a spawned
  // process there cannot catch it, so the interrupt/resume contract this
  // journey proves is only exercisable on macOS and Linux runners.
  test.skip(process.platform === 'win32', 'Windows has no POSIX SIGINT delivery to spawned processes; covered on macOS and Linux');
  const stack = await createStack();
  let interrupted;
  let resumed;
  try {
    stack.writeControl({ deployDelayMs: 60_000, writeBeforeDelay: true });
    interrupted = startTerminalSetup(stack, null, { timeout: 30_000 });
    await waitUntil(() => stack.deployCalls().length === 1);
    // The deploy call is recorded in calls.jsonl before the stub writes the
    // deployment block into mistral.json, so wait until the fake API can see
    // the deployment resume must reuse; a missing or half-written block is
    // not ready (the existing 20 s timeout applies).
    await waitUntil(() => {
      stack.ensureDeploymentFromStub();
      return stack.findDeployment(FAKE.deploymentName) !== null;
    });
    await interrupted.stop('SIGINT');
    const interruptedExit = await interrupted.waitForExit(15_000);
    expect(interruptedExit.code).not.toBe(0);
    expect(stack.deployCalls()).toHaveLength(1);
    expect(stack.count('github', 'POST', /^\/app-manifests\//)).toBe(1);
    expect(readState(stack.home).steps.deploy.status).toBe('failed');

    if (interrupted.promptTask) await interrupted.promptTask.catch(() => {});
    stack.writeControl({ deployDelayMs: 0, writeBeforeDelay: false, workspace: 'Renamed Workspace' });
    resumed = await runTerminalResume(stack, { reuseExisting: true, timeout: 45_000 });
    expect(resumed.exit.code, resumed.session.safeOutput()).toBe(0);
    expect(resumed.output).toMatch(/Workspace renamed|stable target IDs/i);
    expect(resumed.answers.map((answer) => answer.name)).toContain('reuse-existing-deployment');
    expect(stack.deployCalls()).toHaveLength(1);
    expect(stack.count('github', 'POST', /^\/app-manifests\//)).toBe(1);
    assertCleanState(stack, stack.home);
    assertResourceCounts(stack);
    assertLocalSecurity(stack, stack.home, interrupted.output() + resumed.output);
  } finally {
    if (interrupted) await interrupted.stop();
    if (resumed?.session) await resumed.session.stop();
    await stack.close();
  }
});

test('a rejected workspace-secret PUT (403) records no ownership and recovers on rerun', async () => {
  const stack = await createStack();
  let first;
  let resumed;
  try {
    stack.secretPutFailure = { status: 403 };
    first = await runTerminalSetup(stack, { timeout: 45_000 });
    expect(first.exit.code).not.toBe(0);
    expect(first.output).toMatch(/rejected|Developer workspace role/i);
    // The write queue stops at the first definite rejection: exactly one
    // attempt, no ownership record, no replacing PATCH.
    expect(stack.secretPutLog).toHaveLength(1);
    expect(stack.secretPutLog[0].status).toBe(403);
    expect(stack.bindingPatchLog).toHaveLength(0);
    const state = readState(stack.home);
    expect(state.steps.secrets.status).toBe('failed');
    const intents = state.config?.workspaceSecretWriteIntents ?? {};
    expect(Object.keys(intents)).toHaveLength(1);
    expect(Object.values(intents)[0].status).toBe('rejected');
    expect(state.config?.workspaceSecretOperations ?? {}).toEqual({});
    assertNoSensitiveText(first.output, stack, 'rejected PUT output');

    // A definite rejection needs no reconciliation: fixing the cause and
    // rerunning goes through the normal confirmation gate and completes.
    stack.secretPutFailure = null;
    resumed = await runTerminalResume(stack, { timeout: 60_000 });
    expect(resumed.exit.code, resumed.session.safeOutput()).toBe(0);
    assertAutomaticSecretProvisioning(stack, stack.home);
    assertCleanState(stack, stack.home);
    assertLocalSecurity(stack, stack.home, first.output + resumed.output);
  } finally {
    if (first?.session) await first.session.stop();
    if (resumed?.session) await resumed.session.stop();
    await stack.close();
  }
});

test('an uncertain workspace-secret PUT (500) fails closed and requires explicit reconciliation', async () => {
  const stack = await createStack();
  let first;
  let refused;
  let recovered;
  try {
    stack.secretPutFailure = { status: 500, times: 1 };
    first = await runTerminalSetup(stack, { timeout: 45_000 });
    expect(first.exit.code).not.toBe(0);
    expect(first.output).toMatch(/ambiguous|uncertain|reconciliation/i);
    expect(stack.secretPutLog).toHaveLength(1);
    expect(stack.secretPutLog[0].status).toBe(500);
    const state = readState(stack.home);
    const intents = state.config?.workspaceSecretWriteIntents ?? {};
    expect(Object.values(intents).map((intent) => intent.status)).toEqual(['uncertain']);
    expect(state.config?.workspaceSecretOperations ?? {}).toEqual({});

    // Without explicit reconciliation consent the retry is refused and no
    // new PUT is sent.
    stack.secretPutFailure = null;
    refused = await runTerminalResume(stack, { allowSecretReconciliation: false, timeout: 45_000 });
    expect(refused.exit.code).not.toBe(0);
    expect(refused.output).toMatch(/reconciliation refused/i);
    expect(stack.secretPutLog).toHaveLength(1);

    // With consent, exactly one reconciled retry is authorized and the
    // journey completes with the exact expected write set.
    recovered = await runTerminalResume(stack, { allowSecretReconciliation: true, timeout: 60_000 });
    expect(recovered.exit.code, recovered.session.safeOutput()).toBe(0);
    expect(stack.successfulSecretPuts()).toHaveLength(6);
    assertAutomaticSecretProvisioning(stack, stack.home);
    assertCleanState(stack, stack.home);
    assertLocalSecurity(stack, stack.home, first.output + refused.output + recovered.output);
  } finally {
    if (first?.session) await first.session.stop();
    if (refused?.session) await refused.session.stop();
    if (recovered?.session) await recovered.session.stop();
    await stack.close();
  }
});

test('refusing the automatic workspace-secret confirmation sends no PUT and no PATCH', async () => {
  const stack = await createStack();
  let result;
  try {
    result = await runTerminalSetup(stack, { allowSecretWrites: false, timeout: 45_000 });
    expect(result.exit.code).not.toBe(0);
    expect(result.output).toMatch(/provisioning refused|No value was written/i);
    expect(stack.secretPutLog).toHaveLength(0);
    expect(stack.bindingPatchLog).toHaveLength(0);
    const state = readState(stack.home);
    expect(state.steps.secrets.status).toBe('failed');
    expect(state.config?.workspaceSecretOperations ?? {}).toEqual({});
    expect(state.config?.workspaceSecretWriteIntents ?? {}).toEqual({});
    assertNoSensitiveText(result.output, stack, 'refusal output');
  } finally {
    if (result?.session) await result.session.stop();
    await stack.close();
  }
});

test('an uncertain binding PATCH (500) requires reconciliation and re-verifies the read-back', async () => {
  const stack = await createStack();
  let first;
  let recovered;
  try {
    stack.bindingPatchFailure = { status: 500, times: 1 };
    first = await runTerminalSetup(stack, { timeout: 60_000 });
    expect(first.exit.code).not.toBe(0);
    expect(first.output).toMatch(/ambiguous|unverified|reconciliation/i);
    // All six secret values were written; the replacing PATCH failed once
    // and no verified binding record was persisted.
    expect(stack.successfulSecretPuts()).toHaveLength(6);
    expect(stack.bindingPatchLog).toHaveLength(1);
    expect(stack.bindingPatchLog[0].status).toBe(500);
    const state = readState(stack.home);
    expect(state.config?.workspaceSecretBindingIntent?.status).toBe('uncertain');
    expect(state.config?.workspaceSecretBinding).toBeUndefined();

    stack.bindingPatchFailure = null;
    recovered = await runTerminalResume(stack, { allowBindingReconciliation: true, timeout: 60_000 });
    expect(recovered.exit.code, recovered.session.safeOutput()).toBe(0);
    // One failed attempt plus one successful read-merge-write; no secret
    // value was rewritten (fingerprints unchanged).
    expect(stack.bindingPatchLog).toHaveLength(2);
    expect(stack.successfulBindingPatches()).toHaveLength(1);
    expect(stack.successfulSecretPuts()).toHaveLength(6);
    assertAutomaticSecretProvisioning(stack, stack.home);
    assertCleanState(stack, stack.home);
    assertLocalSecurity(stack, stack.home, first.output + recovered.output);
  } finally {
    if (first?.session) await first.session.stop();
    if (recovered?.session) await recovered.session.stop();
    await stack.close();
  }
});

test('a legacy fixed-prefix binding collision fails closed before any secret write', async () => {
  const stack = await createStack();
  let result;
  try {
    stack.deploymentSeedBindings = [
      { env_var_name: 'GITHUB_APP_ID', reference: 'secret:workspace:mistral-review-github-app-id' }
    ];
    result = await runTerminalSetup(stack, { timeout: 45_000 });
    expect(result.exit.code).not.toBe(0);
    expect(result.output).toMatch(/legacy|reconcile/i);
    // Target validation happens before any mutation: no PUT, no PATCH.
    expect(stack.secretPutLog).toHaveLength(0);
    expect(stack.bindingPatchLog).toHaveLength(0);
    assertNoSensitiveText(result.output, stack, 'collision output');
  } finally {
    if (result?.session) await result.session.stop();
    await stack.close();
  }
});

test('secret PUT and binding PATCH are each preceded by a fresh verified deployment read', async () => {
  const stack = await createStack();
  let setup;
  try {
    setup = await runTerminalSetup(stack, { timeout: 60_000 });
    expect(setup.exit.code, setup.session.safeOutput()).toBe(0);
    // The engine must re-read the deployment (stable ID, confirmed
    // workspace, active worker) immediately before the PUT queue and again
    // immediately before the replacing PATCH.
    assertFreshDeploymentReadsBeforeMutations(stack);
  } finally {
    if (setup?.session) await setup.session.stop();
    await stack.close();
  }
});

test('an inactive worker deployment refuses secret writes before any PUT or PATCH', async () => {
  const stack = await createStack();
  let setup;
  try {
    // The fake serves is_active=false / status=inactive coherently from both
    // the deployments list and the detail endpoint.
    stack.deploymentActive = false;
    setup = await runTerminalSetup(stack, { timeout: 60_000 });
    // An actual active worker is required before any secret mutation: the
    // journey must stop at the secrets step with zero PUTs and zero PATCHes.
    expect(setup.exit.code).not.toBe(0);
    expect(stack.secretPutLog).toHaveLength(0);
    expect(stack.bindingPatchLog).toHaveLength(0);
    expect(readState(stack.home).steps.secrets.status).not.toBe('done');
    assertNoSensitiveText(setup.output, stack, 'inactive worker output');
  } finally {
    if (setup?.session) await setup.session.stop();
    await stack.close();
  }
});

async function runTargetChange(patch) {
  const stack = await createStack();
  let changed = false;
  const session = startTerminalSetup(stack, null, {
    timeout: 45_000,
    onPrompt: ({ name }) => {
      if (name === 'owner-login' && !changed) {
        // Preflight and its target consent are complete; configuration has
        // not finished and no release/App/deploy resource has been created.
        stack.writeControl(patch);
        changed = true;
      }
    }
  });
  try {
    const result = await finishTerminalSetup(stack, session, {});
    if (!changed) throw new Error('target change point was not reached');
    return { stack, session, result };
  } catch (error) {
    await session.stop();
    await stack.close();
    throw error;
  }
}

test('workspace display-name rename follows the confirmed stable ID', async () => {
  const run = await runTargetChange({ workspace: 'Renamed Workspace' });
  try {
    expect(run.result.exit.code, run.session.safeOutput()).toBe(0);
    expect(run.result.output).toMatch(/Workspace renamed|stable target IDs/i);
    const deploy = run.stack.deployCalls()[0];
    expect(deploy.args).toContain(FAKE.workspaceId);
    expect(deploy.args).not.toContain(FAKE.workspace);
    assertCleanState(run.stack, run.stack.home);
    assertResourceCounts(run.stack);
    assertAutomaticSecretProvisioning(run.stack, run.stack.home);
  } finally {
    await run.session.stop();
    await run.stack.close();
  }
});

test('changed workspace identity stops before App creation, deploy or mutation', async () => {
  const run = await runTargetChange({ workspace: 'Other Workspace', workspaceId: 'ws-other' });
  try {
    expect(run.result.exit.code).not.toBe(0);
    expect(run.result.output).toMatch(/target mismatch|target changed|different workspace/i);
    expect(run.stack.count('github', 'POST', /^\/app-manifests\//)).toBe(0);
    expect(run.stack.deployCalls()).toHaveLength(0);
    assertNoRemoteMutations(run.stack);
  } finally {
    await run.session.stop();
    await run.stack.close();
  }
});

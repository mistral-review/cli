import { test, expect } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';
import { createStack, FAKE } from '../helpers/stack.mjs';
import {
  finishTerminalSetup, runTerminalDoctor, runTerminalResume, runTerminalSetup,
  runTerminalUpdate, startTerminalSetup
} from '../helpers/terminal.mjs';
import {
  assertCleanState, assertFinalReport, assertLocalSecurity,
  assertNoRemoteMutations, assertResourceCounts, readState
} from '../helpers/assertions.mjs';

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
    const deploymentID = readState(stack.home).resources.deploymentId;
    assertFinalReport(setup.output, '', stack);
    assertLocalSecurity(stack, stack.home, setup.output);

    const requestMark = stack.requests.length;
    resume = await runTerminalResume(stack);
    expect(resume.exit.code).toBe(0);
    expect(stack.requests.length).toBe(requestMark);
    expect(stack.deployCalls()).toHaveLength(1);

    update = await runTerminalUpdate(stack);
    expect(update.exit.code, update.session.safeOutput()).toBe(0);
    assertCleanState(stack, stack.home, '0.1.1');
    assertResourceCounts(stack, 2);
    expect(readState(stack.home).resources.deploymentId).toBe(deploymentID);

    const stateBefore = fs.readFileSync(path.join(stack.home, 'state.json'));
    const credentialsBefore = fs.readFileSync(path.join(stack.home, 'credentials.json'));
    const doctorMark = stack.requests.length;
    doctor = await runTerminalDoctor(stack);
    expect(doctor.exit.code).toBe(0);
    assertNoRemoteMutations(stack, doctorMark);
    expect(fs.readFileSync(path.join(stack.home, 'state.json'))).toEqual(stateBefore);
    expect(fs.readFileSync(path.join(stack.home, 'credentials.json'))).toEqual(credentialsBefore);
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
        expect(fs.existsSync(path.join(stack.home, 'credentials.json'))).toBe(false);
      } else if (scenario === 'invalid-key') {
        stack.mistralFailureStatus = 403;
        result = await runTerminalSetup(stack, { answers: [], manifest: false, timeout: 15_000 });
        expect(result.exit.code).not.toBe(0);
        expect(result.output).toMatch(/rejected|permission|role/i);
        assertNoRemoteMutations(stack);
        expect(fs.existsSync(path.join(stack.home, 'credentials.json'))).toBe(false);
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
  const stack = await createStack();
  let interrupted;
  let resumed;
  try {
    stack.writeControl({ deployDelayMs: 60_000, writeBeforeDelay: true });
    interrupted = startTerminalSetup(stack, null, { timeout: 30_000 });
    await waitUntil(() => stack.deployCalls().length === 1);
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

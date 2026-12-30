import { test, expect } from '@playwright/test';
import { createStack, FAKE } from '../helpers/stack.mjs';
import { CliProcess, assertNoSensitiveText } from '../helpers/process.mjs';
import {
  newBrowserContext, openAssistant, readPrompt, submitNativeForm,
  responseForm, waitForResponseForm, driveWebSetup, capturePage,
  dismissViaClose, waitForFinalPage
} from '../helpers/browser.mjs';
import {
  assertAutomaticSecretProvisioning, assertCleanState, assertFinalReport, assertLocalSecurity,
  assertResourceCounts, assertSecretNamesInPrompt, readState
} from '../helpers/assertions.mjs';

async function startWeb(stack) {
  const session = new CliProcess(stack, ['setup', ...stack.commandArgs(), '--ui', 'web', '--no-browser']);
  session.endInput();
  await session.waitFor((output) => output.includes('Local web assistant listening'));
  return session;
}

test('clean installation journey uses native forms and contains credentials', async ({ browser }) => {
  const stack = await createStack();
  let session;
  let context;
  try {
    session = await startWeb(stack);
    const created = await newBrowserContext(browser, stack);
    context = created.context;
    const page = await context.newPage();
    const result = await driveWebSetup(page, stack, session);
    expect(result.exit.code, session.safeOutput()).toBe(0);
    expect(result.prompts.length).toBeGreaterThan(10);
    expect(result.state.manifestRequests).toHaveLength(1);
    expect(result.state.externalAttempts.filter((attempt) => {
      const url = new URL(attempt.url);
      return !(attempt.method === 'POST' && url.hostname === 'github.com' && url.pathname.endsWith('/settings/apps/new'));
    })).toEqual([]);
    expect(result.state.html.every((html) => !/<script\b/i.test(html))).toBe(true);
    const target = result.prompts.find((prompt) => prompt.text.includes(FAKE.organization) && prompt.text.includes(FAKE.workspace));
    expect(target).toBeDefined();
    const automatic = result.prompts.find((prompt) => prompt.text.toLowerCase().includes('automatic reviews'));
    expect(automatic?.answer.confirm).toBe(false);
    expect(result.prompts.some((prompt) => /Did this deploy CREATE|Paste the real deployment name/.test(prompt.text))).toBe(false);
    // The automatic workspace-secret confirmation was presented with the
    // exact per-install names and accepted, and real fake PUTs followed.
    const secretWrites = result.prompts.find((prompt) => prompt.text.toLowerCase().includes('automatic provisioning will write'));
    expect(secretWrites?.answer.confirm).toBe(true);
    const provisioning = assertAutomaticSecretProvisioning(stack, stack.home);
    assertSecretNamesInPrompt(secretWrites.text, provisioning);
    assertCleanState(stack, stack.home);
    assertResourceCounts(stack);
    // The browser saw the final outcome page before it was dismissed.
    expect(result.finalText).toContain('Setup complete');
    assertFinalReport(session.output(), `${result.finalText}\n${result.state.html.join('\n')}`, stack);
    assertLocalSecurity(stack, stack.home, session.output(), result.state.html);
  } finally {
    if (session) await session.stop();
    if (context) await context.close();
    await stack.close();
  }
});

test('refusing automatic provisioning in the browser sends no secret PUT and exits non-zero', async ({ browser }) => {
  const stack = await createStack();
  let session;
  let context;
  try {
    session = await startWeb(stack);
    const created = await newBrowserContext(browser, stack);
    context = created.context;
    const page = await context.newPage();
    const result = await driveWebSetup(page, stack, session, { allowSecretWrites: false });
    expect(result.exit.code).not.toBe(0);
    const secretWrites = result.prompts.find((prompt) => prompt.text.toLowerCase().includes('automatic provisioning will write'));
    expect(secretWrites?.answer.confirm).toBe(false);
    // The refusal is fail-closed: no workspace-secret PUT and no replacing
    // deployment PATCH were sent.
    expect(stack.secretPutLog).toHaveLength(0);
    expect(stack.bindingPatchLog).toHaveLength(0);
    expect(readState(stack.home).steps.secrets.status).toBe('failed');
    // The browser saw the stopped outcome with the setup resume instructions.
    expect(result.finalText).toContain('Setup stopped');
    expect(result.finalText).toContain('mistral-review setup');
    assertNoSensitiveText(session.output(), stack, 'refusal output');
    for (const html of result.state.html) assertNoSensitiveText(html, stack, 'refusal HTML');
  } finally {
    if (session) await session.stop();
    if (context) await context.close();
    await stack.close();
  }
});

test('installed process serves the final outcome to the browser and exits when it is dismissed via Close', async ({ browser }) => {
  const stack = await createStack();
  let session;
  let context;
  try {
    session = await startWeb(stack);
    const created = await newBrowserContext(browser, stack);
    context = created.context;
    const page = await context.newPage();
    // Drive the whole journey but leave the final page up for explicit
    // assertion (keepFinalPage).
    const result = await driveWebSetup(page, stack, session, { keepFinalPage: true });
    // The engine has returned, yet the installed process is still alive:
    // stdin is piped (automation-style) but a browser actually loaded the
    // assistant, so it keeps serving the final page (issue #7 lifecycle).
    expect(session.exitCode, session.safeOutput()).toBeNull();
    expect(result.finalText).toContain('Setup complete');
    expect(result.finalText).toContain('Close the assistant');
    expect(session.output()).toContain('stays available briefly');
    // Dismiss the outcome via the native Close form: the confirmation page
    // must be fully delivered before the process exits (flushed response).
    const closingText = await dismissViaClose(page, stack);
    expect(closingText).toContain('The assistant is closed');
    const exit = await session.waitForExit(15_000);
    expect(exit.code, session.safeOutput()).toBe(0);
    expect(session.output()).toContain('Setup finished');
  } finally {
    if (session) await session.stop();
    if (context) await context.close();
    await stack.close();
  }
});

test('stale, repeated, bad-origin, bad-token and abort submissions never advance another prompt', async ({ browser }) => {
  const stack = await createStack();
  let session;
  let context;
  try {
    session = await startWeb(stack);
    const created = await newBrowserContext(browser, stack);
    context = created.context;
    const firstPage = await context.newPage();
    const secondPage = await context.newPage();
    const assistantURL = session.assistantURL();
    await openAssistant(firstPage, stack, assistantURL);
    const firstForm = await waitForResponseForm(firstPage, stack);
    const firstPrompt = await readPrompt(firstForm);
    expect(firstPrompt.id).toMatch(/^[a-f0-9]{32}$/);

    // A second tab has the same rendered form. Answering the first tab moves
    // the engine on; the second tab's native POST must be rejected as stale.
    await openAssistant(secondPage, stack, assistantURL);
    const secondForm = await waitForResponseForm(secondPage, stack);
    expect((await readPrompt(secondForm)).id).toBe(firstPrompt.id);
    const accepted = await submitNativeForm(firstPage, stack, firstForm, { confirm: true });
    expect(accepted.url).not.toContain('/api/respond');
    await waitForResponseForm(firstPage, stack);
    const stale = await submitNativeForm(secondPage, stack, secondForm, { confirm: true });
    expect(stale.response?.status() ?? 409).toBe(409);
    expect(stale.text).toMatch(/no longer current|not accepted|no step/i);
    expect(await secondPage.getByRole('link', { name: /return|setup assistant/i }).count()).toBeGreaterThan(0);

    await firstPage.reload({ waitUntil: 'domcontentloaded' });
    const currentForm = await waitForResponseForm(firstPage, stack);
    const currentPrompt = await readPrompt(currentForm);
    expect(currentPrompt.id).not.toBe(firstPrompt.id);
    const token = await currentForm.locator('input[name="token"]').inputValue();
    const sentinel = 'E2E_SENTINEL_MUST_NOT_BE_ECHOED';
    const badToken = await context.request.post(`${assistantURL}/api/respond`, {
      form: { token: 'wrong', prompt_id: currentPrompt.id, answer: 'yes', value: sentinel },
      headers: { Origin: assistantURL }
    });
    expect(badToken.status()).toBe(403);
    expect(await badToken.text()).not.toContain(sentinel);
    const badOrigin = await context.request.post(`${assistantURL}/api/respond`, {
      form: { token, prompt_id: currentPrompt.id, answer: 'yes', value: sentinel },
      headers: { Origin: 'https://evil.invalid' }
    });
    expect(badOrigin.status()).toBe(403);
    expect(await badOrigin.text()).not.toContain(sentinel);
    await firstPage.reload({ waitUntil: 'domcontentloaded' });
    expect((await readPrompt(await waitForResponseForm(firstPage, stack))).id).toBe(currentPrompt.id);
    expect(readState(stack.home).steps.config.status).not.toBe('done');
    expect(stack.requests.filter((request) => request.service === 'release')).toHaveLength(0);

    // Abort is also a real native form, not a hand-crafted HTTP request.
    const abortForm = firstPage.locator('form[action*="/api/abort"]');
    const abortNavigation = firstPage.waitForNavigation({ waitUntil: 'domcontentloaded' });
    await abortForm.locator('button[type="submit"], button:not([type])').first().click();
    await abortNavigation;
    // The abort cancels the run; because a browser actually loaded the
    // assistant, the installed process keeps it alive and serves the aborted
    // outcome with the resume instructions before exiting.
    await waitForFinalPage(firstPage, stack, assistantURL);
    const abortedText = await capturePage(firstPage, stack);
    expect(abortedText).toContain('Setup aborted');
    expect(abortedText).toContain('mistral-review setup');
    await dismissViaClose(firstPage, stack);
    const exit = await session.waitForExit(15_000);
    expect(exit.code).not.toBe(0);
    expect(stack.requests.filter((request) => request.service === 'release')).toHaveLength(0);
    assertNoSensitiveText(session.output(), stack, 'abort output');
  } finally {
    if (session) await session.stop();
    if (context) await context.close();
    await stack.close();
  }
});

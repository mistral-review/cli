import { FAKE } from './stack.mjs';
import { assertNoSensitiveText, redact } from './process.mjs';

const contexts = new WeakMap();
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

function isTransientPageError(error) {
  return /navigating|changing the content|execution context|target closed|connection/i.test(String(error?.message ?? error));
}

async function settlePageAction(promise) {
  try {
    return await promise;
  } catch (error) {
    if (!isTransientPageError(error)) throw error;
    return null;
  }
}

async function capture(page, stack, state) {
  const deadline = Date.now() + 20_000;
  let lastError;
  while (Date.now() < deadline) {
    let html;
    let body;
    try {
      html = await page.content();
      body = await page.locator('body').innerText();
    } catch (error) {
      lastError = error;
      if (!isTransientPageError(error)) throw error;
      await sleep(25);
      continue;
    }
    // Keep the leak assertion outside the transient-navigation catch: a
    // sensitive-value failure must always fail the journey, never be retried
    // or converted into an empty final page.
    assertNoSensitiveText(html, stack, 'browser HTML');
    state.html.push(html);
    return body;
  }
  throw lastError ?? new Error('browser page capture did not complete');
}

export async function newBrowserContext(browser, stack) {
  const context = await browser.newContext({ javaScriptEnabled: false });
  const state = { html: [], manifestRequests: [], externalAttempts: [], redirectURL: null };
  contexts.set(context, state);
  await context.route('**/*', async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    if (url.hostname === '127.0.0.1' || url.hostname === 'localhost') {
      await route.continue();
      return;
    }
    state.externalAttempts.push({ method: request.method(), url: url.toString() });
    const isManifest = url.hostname === 'github.com' && url.pathname.endsWith('/settings/apps/new') && request.method() === 'POST';
    if (!isManifest) {
      await route.abort('blockedbyclient');
      return;
    }
    let redirectURL = state.redirectURL;
    if (!redirectURL) {
      try {
        const fields = new URLSearchParams(request.postData() ?? '');
        redirectURL = JSON.parse(fields.get('manifest') ?? '{}').redirect_url;
      } catch {
        redirectURL = null;
      }
    }
    if (!redirectURL) {
      await route.fulfill({ status: 400, body: 'missing fake manifest redirect' });
      return;
    }
    const callback = new URL(redirectURL);
    callback.searchParams.set('code', FAKE.manifestCode);
    callback.searchParams.set('state', url.searchParams.get('state') ?? '');
    state.manifestRequests.push({ url: url.toString(), callback: callback.toString() });
    // WebKit rejects synthetic 302 fulfillment in Playwright. A native
    // meta-refresh page simulates GitHub's return navigation without JS and
    // works consistently in Chromium and WebKit; no external request is made.
    const target = callback.toString().replaceAll('&', '&amp;').replaceAll('"', '&quot;').replaceAll('<', '&lt;');
    await route.fulfill({
      status: 200,
      contentType: 'text/html',
      body: `<!doctype html><html><head><meta http-equiv="refresh" content="0;url=${target}"></head><body><a href="${target}">Return to Mistral Review</a></body></html>`
    });
  });
  return { context, state };
}

function stateFor(page) {
  const state = contexts.get(page.context());
  if (!state) throw new Error('browser context was not created by newBrowserContext');
  return state;
}

export async function openAssistant(page, stack, url) {
  const state = stateFor(page);
  await page.goto(url, { waitUntil: 'domcontentloaded' });
  return capture(page, stack, state);
}

export function responseForm(page) {
  return page.locator('form[action*="/api/respond"]').filter({ has: page.locator('input[name="prompt_id"]') }).first();
}

export async function waitForResponseForm(page, stack, timeout = 20_000) {
  const deadline = Date.now() + timeout;
  while (Date.now() < deadline) {
    const form = responseForm(page);
    if (await form.count() && await form.isVisible().catch(() => false)) return form;
    await page.reload({ waitUntil: 'domcontentloaded', timeout: 5_000 }).catch(() => {});
    await sleep(40);
  }
  const body = await page.locator('body').innerText().catch(() => '');
  throw new Error(`no pending native response form appeared\n${redact(body, stack)}`);
}

export async function readPrompt(form) {
  const id = await form.locator('input[name="prompt_id"]').inputValue();
  const section = form.locator('xpath=ancestor::section[1]');
  const textSource = await section.count() ? section : form;
  const text = (await textSource.innerText()).replace(/\s+/g, ' ').trim();
  const value = form.locator('input[name="value"], textarea[name="value"]').first();
  const hasValue = await value.count() > 0;
  const buttons = form.locator('button[type="submit"], button:not([type]), input[type="submit"]');
  const buttonInfo = [];
  for (let index = 0; index < await buttons.count(); index += 1) {
    const button = buttons.nth(index);
    buttonInfo.push({
      text: (await button.innerText().catch(() => '')).trim(),
      value: await button.getAttribute('value'),
      name: await button.getAttribute('name')
    });
  }
  return { id, text, hasValue, value, buttons: buttonInfo };
}

function valueForPrompt(text, stack) {
  const lower = text.toLowerCase();
  if (lower.includes('owner type')) return 'user';
  if (lower.includes('owner login')) return FAKE.owner;
  if (lower.includes('repositories to review')) return FAKE.repository;
  if (lower.includes('allowed trigger authors')) return FAKE.owner;
  if (lower.includes('deployment name')) return FAKE.deploymentName;
  if (lower.includes('webhook url')) return stack.webhookURL;
  if (lower.includes('pull request') && lower.includes('url')) return 'https://github.com/octocat/hello/pull/1';
  if (lower.includes('existing webhook') || lower.includes('existing trigger')) return '';
  return null;
}

export function chooseAnswer(prompt, stack, scenario = {}) {
  if (scenario.onPrompt) {
    const custom = scenario.onPrompt(prompt);
    if (custom) return custom;
  }
  if (prompt.hasValue) return { confirm: true, value: valueForPrompt(prompt.text, stack) };
  const lower = prompt.text.toLowerCase();
  const buttonValues = prompt.buttons.map((button) => button.value).filter(Boolean);
  const isConfirm = buttonValues.includes('no') || prompt.buttons.length > 1;
  if (!isConfirm) return { confirm: true };
  let confirm;
  if (lower.includes('automatic reviews') || lower.includes('customize review budgets') || lower.includes('test a first review') || lower.includes('allow all') || lower.includes('global authorization')) {
    confirm = false;
  } else if (lower.includes('confirm the deployment target')) {
    confirm = !scenario.rejectTarget;
  } else if (lower.includes('deploy the worker')) {
    confirm = !scenario.refuseDeploy;
  } else if (lower.includes('previous answers found') || lower.includes('derived') || lower.includes('bot login') || lower.includes('did this deploy create') || lower.includes('bind these') || lower.includes('secret binding') || lower.includes('create the mistral webhook') || lower.includes('create the trigger') || lower.includes('point the github app') || lower.includes('installation is visible')) {
    confirm = true;
  } else if (lower.includes('automatic provisioning will write')) {
    // Issue #12 automatic workspace-secret writes: accepted in clean
    // journeys; a scenario may refuse to prove that no PUT is sent.
    confirm = scenario.allowSecretWrites !== false;
  } else if (lower.includes('now require a new version')) {
    // Rotation of a previously written secret: fail closed unless the
    // scenario explicitly authorizes the new version.
    confirm = scenario.allowSecretRotation === true;
  } else if (lower.includes('reconciliation required for workspace secret')) {
    // Uncertain PUT outcome: fail closed unless the scenario explicitly
    // authorizes the single reconciled retry.
    confirm = scenario.allowSecretReconciliation === true;
  } else if (lower.includes('reconciliation required for deployment binding')) {
    confirm = scenario.allowBindingReconciliation === true;
  } else if (lower.includes('ambiguous') || lower.includes('previous') || lower.includes('second') || lower.includes('duplicate')) {
    // Ambiguous remote operations fail closed unless a scenario explicitly
    // supplies an informed answer through onPrompt.
    confirm = false;
  } else {
    throw new Error(`no safe scripted answer for confirmation: ${redact(prompt.text, stack)}`);
  }
  return { confirm };
}

async function findButton(form, answer) {
  const wanted = answer.confirm ? 'yes' : 'no';
  const byValue = form.locator(`[name="answer"][value="${wanted}"]`);
  if (await byValue.count()) return byValue.first();
  const buttons = form.locator('button[type="submit"], button:not([type]), input[type="submit"]');
  if (answer.confirm) return buttons.first();
  for (let index = 0; index < await buttons.count(); index += 1) {
    const button = buttons.nth(index);
    const text = `${await button.innerText().catch(() => '')} ${await button.getAttribute('value') ?? ''}`;
    if (/refuse|\bno\b|cancel|decline/i.test(text)) return button;
  }
  throw new Error('native form has no refusal control');
}

export async function submitNativeForm(page, stack, form, answer) {
  if (answer.value !== null && answer.value !== undefined) {
    const value = form.locator('input[name="value"], textarea[name="value"]').first();
    if (await value.count()) await value.fill(answer.value);
  }
  const button = await findButton(form, answer);
  const state = stateFor(page);
  const posted = page.waitForResponse((response) => {
    const request = response.request();
    return request.method() === 'POST' && new URL(response.url()).pathname.endsWith('/api/respond');
  }, { timeout: 20_000 });
  await button.click({ noWaitAfter: true });
  const response = await posted;
  await sleep(40);
  await page.waitForURL((url) => url.pathname === '/' || url.pathname.endsWith('/api/respond'), { waitUntil: 'domcontentloaded', timeout: 20_000 }).catch(() => {});
  const text = await capture(page, stack, state);
  return { response, text, url: page.url() };
}

export async function completeManifest(page, stack, registerURL, assistantURL) {
  const state = stateFor(page);
  await page.goto(registerURL, { waitUntil: 'domcontentloaded' });
  await capture(page, stack, state);
  const manifestValue = await page.locator('textarea[name="manifest"]').inputValue();
  const manifest = JSON.parse(manifestValue);
  state.redirectURL = manifest.redirect_url;
  if (!state.redirectURL?.startsWith('http://127.0.0.1:')) throw new Error('manifest callback is not loopback');
  const form = page.locator('form[action*="github.com"]').first();
  const navigation = page.waitForURL(/\/github\/manifest\/callback/, { timeout: 20_000 });
  await form.locator('button[type="submit"], button:not([type])').first().click();
  await navigation;
  const callbackText = await capture(page, stack, state);
  if (callbackText.includes(FAKE.manifestCode)) throw new Error('manifest code leaked into callback page');
  await page.goto(assistantURL, { waitUntil: 'domcontentloaded' });
  await capture(page, stack, state);
}

async function registrationFromPage(page, stack, state) {
  // Use the shared bounded capture so WebKit navigation races are retried
  // without hiding non-transient errors or bypassing sensitive-text checks.
  await capture(page, stack, state);
  const html = state.html[state.html.length - 1];
  const absolute = html.match(/http:\/\/127\.0\.0\.1:\d+\/github\/manifest\/register\?id=[A-Za-z0-9_-]+/)?.[0];
  if (absolute) return absolute.replaceAll('&amp;', '&');
  const relative = html.match(/href=["'](\/github\/manifest\/register\?id=[^"']+)["']/)?.[1];
  return relative ? new URL(relative.replaceAll('&amp;', '&'), page.url()).toString() : null;
}

export async function capturePage(page, stack) {
  return capture(page, stack, stateFor(page));
}

function closeForm(page) {
  return page.locator('form[action*="/api/close"]');
}

// Dismiss the final page through its native Close form. The confirmation is
// captured with the same sensitive-text checks as every other page; only a
// transient navigation failure may be ignored while the process shuts down.
export async function dismissViaClose(page, stack) {
  const navigation = settlePageAction(page.waitForNavigation({ waitUntil: 'domcontentloaded', timeout: 20_000 }));
  await closeForm(page).locator('button[type="submit"], button:not([type])').first().click();
  await navigation;
  return capturePage(page, stack);
}

export async function waitForFinalPage(page, stack, assistantURL, timeout = 20_000) {
  const deadline = Date.now() + timeout;
  await settlePageAction(page.goto(assistantURL, { waitUntil: 'domcontentloaded', timeout: 5_000 }));
  while (Date.now() < deadline) {
    if (await closeForm(page).count()) return;
    await settlePageAction(page.reload({ waitUntil: 'domcontentloaded', timeout: 5_000 }));
    await sleep(40);
  }
  const body = await page.locator('body').innerText().catch(() => '');
  throw new Error(`final page with the close form never appeared\n${redact(body, stack)}`);
}

// Drive the installed web journey through native forms. A visited assistant
// keeps serving its final page after the engine returns, so detect that page,
// capture the outcome, and dismiss it explicitly instead of waiting for the
// process to exit on its own. keepFinalPage leaves it up for lifecycle
// assertions; all page captures retain the credential-leak checks.
export async function driveWebSetup(page, stack, session, scenario = {}) {
  const state = stateFor(page);
  const assistantURL = session.assistantURL();
  if (!assistantURL) throw new Error(`no loopback assistant URL\n${session.safeOutput()}`);
  await openAssistant(page, stack, assistantURL);
  const prompts = [];
  let handledRegistration = null;
  let finalText = '';
  const deadline = Date.now() + (scenario.timeout ?? 150_000);
  while (Date.now() < deadline) {
    if (session.exitCode !== null) break;
    const registration = session.registrationURL() ?? await registrationFromPage(page, stack, state);
    if (registration && registration !== handledRegistration) {
      await completeManifest(page, stack, registration, assistantURL);
      handledRegistration = registration;
      continue;
    }
    const form = responseForm(page);
    if (await form.count()) {
      // Capture the current prompt before answering it. In particular, the
      // verification prompt is rendered after the engine appends its summary.
      await settlePageAction(page.reload({ waitUntil: 'domcontentloaded', timeout: 5_000 }));
      await capturePage(page, stack);
      const freshForm = responseForm(page);
      if (!await freshForm.count()) continue;
      const prompt = await readPrompt(freshForm);
      const answer = chooseAnswer(prompt, stack, scenario);
      prompts.push({ id: prompt.id, text: prompt.text, answer: { confirm: answer.confirm, value: answer.value ?? null } });
      const result = await submitNativeForm(page, stack, freshForm, answer);
      if (result.url.includes('/api/respond')) throw new Error(`native form was rejected: ${redact(result.text, stack)}`);
      continue;
    }
    // No pending prompt: either the run is still working, or it ended and
    // the assistant serves the final page with its close form.
    if (await closeForm(page).count()) {
      finalText = await capturePage(page, stack);
      if (scenario.keepFinalPage) {
        return { prompts, finalText, state, exit: { code: session.exitCode, signal: session.signal } };
      }
      await dismissViaClose(page, stack);
      break;
    }
    await settlePageAction(page.reload({ waitUntil: 'domcontentloaded', timeout: 5_000 }));
    await sleep(40);
  }
  if (session.exitCode === null) {
    const exit = await session.waitForExit(15_000).catch(() => null);
    if (!exit) throw new Error(`web journey did not finish\n${session.safeOutput()}`);
  }
  if (!finalText) finalText = await capturePage(page, stack);
  return { prompts, finalText, state, exit: { code: session.exitCode, signal: session.signal } };
}

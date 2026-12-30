#!/usr/bin/env node
// Browser checks for the embedded loopback web assistant.
//
// Verifies, in real Chromium and WebKit with JavaScript disabled (native
// HTML forms only):
//
//   Issue #6  — native form POSTs carry a matching Origin header under the
//               same-origin referrer policy (no more "Origin: null" rejections).
//   Issue #10 — every form carries the pending prompt's identifier; stale,
//               repeated and out-of-order submissions are rejected without
//               consuming the pending prompt; abort validates the identifier.
//   Issue #7  — the redesigned assistant renders on the embedded stylesheet
//               (welcome, waiting, prompt, completion states), auto-refreshes
//               the status same-origin without JavaScript only while idle,
//               serves its assets same-origin under the strict CSP, refuses
//               malformed answers BEFORE consuming the prompt, and refuses a
//               stale nonempty abort identifier even with no prompt pending
//               while still honoring an intentional abort while idle.
//   Issue #7 lifecycle — a finished run renders the final completion page
//               with its keyboard-operable close form (native POST, same
//               origin), and a failed run renders the error page with the
//               engine message, the failed stage and the resume command;
//               neither auto-refreshes nor offers abort. A failed UPDATE run
//               renders the update copy (update resume command, update
//               stages only), never setup instructions.
//
// Usage:
//   node browser-check.mjs [--screenshots DIR] [--tag NAME] [--headed]
//
// The script compiles the Go harness (tests/webui/harness) once in a temporary
// directory, runs that binary for each scenario, drives both browsers against
// it, and reports pass/fail per check.
// Screenshots are named {browser}-{scenario}[-mobile]-{tag}.png (default
// tag: "after"; the pre-redesign captures used "before").

import { spawn } from 'node:child_process';
import { fileURLToPath, URL } from 'node:url';
import { dirname, join } from 'node:path';
import { mkdirSync, mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import process from 'node:process';

const __dirname = dirname(fileURLToPath(import.meta.url));
const cliRoot = join(__dirname, '..', '..');
const buildTimeoutMs = 120_000;
const startTimeoutMs = 30_000;
const stopTimeoutMs = 5_000;
const activeHarnesses = new Set();
let harnessBinary = null;

const args = process.argv.slice(2);
const screenshotsDir = args.includes('--screenshots')
  ? args[args.indexOf('--screenshots') + 1]
  : null;
const tag = args.includes('--tag') ? args[args.indexOf('--tag') + 1] : 'after';
const headed = args.includes('--headed');

if (screenshotsDir) {
  mkdirSync(screenshotsDir, { recursive: true });
}

// ---------------------------------------------------------------------------
// Harness process management
// ---------------------------------------------------------------------------

function spawnManaged(command, args, options) {
  // A separate process group lets cleanup reach any compiler or harness
  // descendants, rather than signaling only the immediate wrapper.
  const grouped = process.platform !== 'win32';
  const proc = spawn(command, args, { ...options, detached: grouped });
  let stdout = '';
  let stderr = '';
  let stdinError = null;
  let result = null;

  proc.stdout.on('data', (chunk) => { stdout += chunk.toString(); });
  proc.stderr.on('data', (chunk) => { stderr += chunk.toString(); });
  proc.stdin?.on('error', (error) => { stdinError = error; });

  let spawnError = null;
  const completion = new Promise((resolve) => {
    proc.on('error', (error) => {
      spawnError = error;
      // A kill/reporting error does not prove that a spawned process exited.
      // Wait for close whenever a pid exists so cleanup can still reap it.
      if (!proc.pid) {
        resolve({ error });
      }
    });
    proc.once('close', (code, signal) => resolve({ code, signal, error: spawnError }));
  });
  completion.then((value) => { result = value; });

  return {
    proc,
    completion,
    grouped,
    result: () => result,
    stdout: () => stdout,
    stderr: () => stderr,
    stdinError: () => stdinError,
  };
}

async function waitForCompletion(child, timeoutMs) {
  let timer;
  try {
    return await Promise.race([
      child.completion,
      new Promise((resolve) => {
        timer = setTimeout(() => resolve(null), timeoutMs);
      }),
    ]);
  } finally {
    clearTimeout(timer);
  }
}

function signalManaged(child, signal) {
  if (!child.proc.pid || child.result()) {
    return;
  }
  try {
    if (child.grouped) {
      try {
        process.kill(-child.proc.pid, signal);
      } catch (error) {
        if (error.code !== 'ESRCH') {
          throw error;
        }
        child.proc.kill(signal);
      }
    } else {
      child.proc.kill(signal);
    }
  } catch (error) {
    if (error.code !== 'ESRCH') {
      throw error;
    }
  }
}

function processFailure(label, child, result) {
  const status = result.error
    ? result.error.message
    : `exit code ${result.code ?? 'unknown'}${result.signal ? `, signal ${result.signal}` : ''}`;
  return new Error(`${label}: ${status}\nstdout:\n${child.stdout()}\nstderr:\n${child.stderr()}`);
}

async function terminateManaged(child, label, timeoutMs = stopTimeoutMs) {
  if (child.result()) {
    return child.result();
  }

  let signalError = null;
  try {
    signalManaged(child, 'SIGTERM');
  } catch (error) {
    signalError = error;
  }

  let result = await waitForCompletion(child, timeoutMs);
  if (result === null) {
    try {
      signalManaged(child, 'SIGKILL');
    } catch (error) {
      signalError = error;
    }
    result = await waitForCompletion(child, timeoutMs);
    if (result === null) {
      throw new Error(`${label} did not exit within ${timeoutMs}ms after SIGTERM and SIGKILL`);
    }
    throw processFailure(`${label} required SIGKILL after the SIGTERM timeout`, child, result);
  }
  if (signalError) {
    throw signalError;
  }
  return result;
}

async function buildHarness() {
  const dir = mkdtempSync(join(tmpdir(), 'mistral-review-webui-'));
  const binary = join(dir, process.platform === 'win32' ? 'harness.exe' : 'harness');

  try {
    const child = spawnManaged('go', ['build', '-o', binary, './tests/webui/harness'], {
      cwd: cliRoot,
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    const result = await waitForCompletion(child, buildTimeoutMs);
    if (result === null) {
      const timeoutError = new Error(
        `harness build did not finish within ${buildTimeoutMs}ms\nstdout:\n${child.stdout()}\nstderr:\n${child.stderr()}`,
      );
      try {
        await terminateManaged(child, 'harness build cleanup');
      } catch (cleanupError) {
        throw new AggregateError([timeoutError, cleanupError], 'harness build timeout and cleanup failed');
      }
      throw timeoutError;
    }
    if (result.error || result.code !== 0) {
      throw processFailure('harness build failed', child, result);
    }
    return { dir, binary };
  } catch (error) {
    try {
      rmSync(dir, { recursive: true, force: true });
    } catch (cleanupError) {
      throw new AggregateError([error, cleanupError], 'harness build and temporary-directory cleanup failed');
    }
    throw error;
  }
}

async function startHarness(scenario) {
  if (!harnessBinary) {
    throw new Error('harness binary has not been built');
  }

  const child = spawnManaged(harnessBinary, ['-scenario', scenario], {
    cwd: cliRoot,
    stdio: ['pipe', 'pipe', 'pipe'],
  });
  const h = {
    scenario,
    child,
    proc: child.proc,
    url: null,
    token: null,
    stderr: child.stderr,
    stopPromise: null,
    cleanupReported: false,
  };
  activeHarnesses.add(h);

  let timer;
  let settled = false;
  let resolveReady;
  let rejectReady;
  const ready = new Promise((resolve, reject) => {
    resolveReady = resolve;
    rejectReady = reject;
  });
  const failStartup = (error) => {
    if (settled) {
      return;
    }
    settled = true;
    clearTimeout(timer);
    rejectReady(error);
  };
  timer = setTimeout(() => {
    failStartup(new Error(
      `harness (${scenario}) did not start within ${startTimeoutMs}ms\nstdout:\n${child.stdout()}\nstderr:\n${child.stderr()}`,
    ));
  }, startTimeoutMs);

  child.proc.stdout.on('data', () => {
    if (settled) {
      return;
    }
    const lines = child.stdout().split(/\r?\n/);
    const urlLine = lines.find((line) => line.startsWith('http://127.0.0.1:'));
    const tokenLine = lines.find((line) => line.startsWith('token='));
    if (!urlLine || !tokenLine) {
      return;
    }
    try {
      const url = new URL(urlLine.trim());
      if (
        url.protocol !== 'http:' ||
        url.hostname !== '127.0.0.1' ||
        !url.port ||
        url.username ||
        url.password ||
        url.pathname !== '/' ||
        url.search ||
        url.hash
      ) {
        throw new Error(`harness (${scenario}) reported a non-loopback or invalid URL: ${urlLine.trim()}`);
      }
      const token = tokenLine.slice('token='.length).trim();
      if (!token) {
        throw new Error(`harness (${scenario}) reported an empty token`);
      }
      h.url = url.origin;
      h.token = token;
      settled = true;
      clearTimeout(timer);
      resolveReady(h);
    } catch (error) {
      failStartup(error);
    }
  });
  child.completion.then((result) => {
    failStartup(processFailure(`harness (${scenario}) exited before readiness`, child, result));
  });

  try {
    return await ready;
  } catch (error) {
    try {
      const result = await terminateManaged(child, `harness (${scenario}) startup cleanup`);
      if (result.error || (result.code !== 0 && result.signal !== 'SIGTERM')) {
        throw processFailure(`harness (${scenario}) startup cleanup failed`, child, result);
      }
    } catch (cleanupError) {
      throw new AggregateError([error, cleanupError], `harness (${scenario}) startup and cleanup failed`);
    } finally {
      if (child.result()) {
        activeHarnesses.delete(h);
      }
    }
    throw error;
  } finally {
    clearTimeout(timer);
  }
}

async function stopHarness(h) {
  if (!h.stopPromise) {
    h.stopPromise = (async () => {
      const existing = h.child.result();
      if (existing) {
        throw processFailure(`harness (${h.scenario}) exited before cleanup`, h.child, existing);
      }

      let stdinError = null;
      try {
        h.proc.stdin.end();
      } catch (error) {
        stdinError = error;
      }
      let result = await waitForCompletion(h.child, stopTimeoutMs);
      let requiredSignal = false;
      if (result === null) {
        requiredSignal = true;
        result = await terminateManaged(h.child, `harness (${h.scenario})`);
      }
      if (result.error || result.code !== 0) {
        throw processFailure(`harness (${h.scenario}) shutdown failed`, h.child, result);
      }
      if (stdinError || h.child.stdinError()) {
        throw stdinError || h.child.stdinError();
      }
      if (requiredSignal) {
        throw new Error(`harness (${h.scenario}) did not exit after stdin closed; SIGTERM was required`);
      }
    })();
  }

  try {
    await h.stopPromise;
  } catch (error) {
    // Record cleanup failures as checks so they cannot replace the original
    // scenario error or disappear behind a successful summary.
    if (!h.cleanupReported) {
      h.cleanupReported = true;
      check(`harness/${h.scenario}: clean shutdown`, false, error.message);
    }
    if (!h.child.result()) {
      h.stopPromise = null;
    }
  } finally {
    if (h.child.result()) {
      activeHarnesses.delete(h);
    }
  }
}

async function stopAllHarnesses() {
  await Promise.all([...activeHarnesses].map((h) => stopHarness(h)));
}

// ---------------------------------------------------------------------------
// Check helpers
// ---------------------------------------------------------------------------

const results = [];
function check(name, ok, detail = '') {
  results.push({ name, ok, detail });
  if (!ok) {
    process.exitCode = 1;
  }
  const icon = ok ? 'PASS' : 'FAIL';
  console.log(`  [${icon}] ${name}${detail ? ` — ${detail}` : ''}`);
}

async function getPendingPromptId(page, baseURL) {
  // Fetch the home page HTML and extract the prompt_id from any form.
  const resp = await page.request.get(baseURL + '/');
  const html = await resp.text();
  const match = html.match(/name="prompt_id" value="([^"]+)"/);
  return match ? match[1] : null;
}

async function getHomeHTML(page, baseURL) {
  const resp = await page.request.get(baseURL + '/');
  return { resp, html: await resp.text() };
}

async function shot(page, name) {
  if (screenshotsDir) {
    await page.screenshot({ path: join(screenshotsDir, name), fullPage: true });
  }
}

// ---------------------------------------------------------------------------
// Browser checks
// ---------------------------------------------------------------------------

async function runBrowserChecks(browserType, browserName) {
  const browser = await browserType.launch({ headless: !headed });
  let failure = null;
  try {
    await runBrowserChecksWithBrowser(browser, browserName);
  } catch (error) {
    failure = error;
  }
  try {
    await browser.close();
  } catch (error) {
    failure = failure
      ? new AggregateError([failure, error], `${browserName} checks and browser cleanup failed`)
      : error;
  }
  if (failure) {
    throw failure;
  }
}

async function runBrowserChecksWithBrowser(browser, browserName) {
  console.log(`\n=== ${browserName} ===`);
  const context = await browser.newContext({
    javaScriptEnabled: false, // native HTML forms only
    viewport: { width: 1280, height: 720 },
  });
  const page = await context.newPage();

  // --- Scenario: confirm (issue #6: native form POST must succeed) ---
  {
    const h = await startHarness('confirm');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Action required');

      const promptId = await getPendingPromptId(page, h.url);
      check(`${browserName}/confirm: prompt_id rendered in form`, promptId !== null, promptId || 'missing');

      await shot(page, `${browserName}-confirm-${tag}.png`);

      // The prompt page must not auto-refresh while the user must act.
      const { html } = await getHomeHTML(page, h.url);
      check(
        `${browserName}/confirm: no auto-refresh while a prompt is pending`,
        !html.includes('http-equiv="refresh"'),
      );

      // Native form submission: click Confirm. Under the old no-referrer
      // policy this carried "Origin: null" and was rejected. Under
      // same-origin it must succeed (303 redirect back to /).
      const [response] = await Promise.all([
        page.waitForNavigation({ waitUntil: 'load' }),
        page.click('button:has-text("Confirm")'),
      ]);
      const finalURL = page.url();
      check(
        `${browserName}/confirm: native form POST accepted (issue #6)`,
        finalURL === h.url + '/',
        `landed on ${finalURL}`,
      );

      // The confirm result should appear in the harness stderr.
      await new Promise((r) => setTimeout(r, 500));
      const stderr = h.stderr();
      check(
        `${browserName}/confirm: engine received the answer`,
        stderr.includes('confirm result=true'),
        stderr.includes('confirm result') ? stderr.match(/confirm result[^\n]*/)?.[0] : 'no result line',
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: ask (text input + native form POST) ---
  {
    const h = await startHarness('ask');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Action required');

      await shot(page, `${browserName}-ask-${tag}.png`);

      await page.fill('#answer-value', 'synthetic-owner');
      const [response] = await Promise.all([
        page.waitForNavigation({ waitUntil: 'load' }),
        page.click('button:has-text("Submit")'),
      ]);
      check(
        `${browserName}/ask: native form POST with text input accepted`,
        page.url() === h.url + '/',
        `landed on ${page.url()}`,
      );
      await new Promise((r) => setTimeout(r, 500));
      const stderr = h.stderr();
      check(
        `${browserName}/ask: engine received the value`,
        stderr.includes('synthetic-owner'),
        stderr.includes('ask result') ? stderr.match(/ask result[^\n]*/)?.[0] : 'no result line',
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: manual (instructions + confirm button) ---
  {
    const h = await startHarness('manual');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Action required');

      await shot(page, `${browserName}-manual-${tag}.png`);

      const [response] = await Promise.all([
        page.waitForNavigation({ waitUntil: 'load' }),
        page.click('button:has-text("I created all the secrets")'),
      ]);
      check(
        `${browserName}/manual: native form POST accepted`,
        page.url() === h.url + '/',
        `landed on ${page.url()}`,
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: stale prompt_id rejected (issue #10) ---
  {
    const h = await startHarness('confirm');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Action required');
      const promptId = await getPendingPromptId(page, h.url);

      // Submit with a wrong prompt_id via fetch (simulates a stale tab).
      const resp = await page.request.post(h.url + '/api/respond', {
        form: {
          answer: 'yes',
          token: h.token,
          prompt_id: 'stale-wrong-id',
        },
        headers: { Origin: h.url },
      });
      check(
        `${browserName}/stale: wrong prompt_id rejected with 409`,
        resp.status() === 409,
        `got ${resp.status()}`,
      );
      const body = await resp.text();
      check(
        `${browserName}/stale: recovery page explains the stale form`,
        body.includes('no longer current'),
      );
      check(
        `${browserName}/stale: recovery page does not leak the token`,
        !body.includes(h.token),
      );

      await shot(page, `${browserName}-recovery-stale-${tag}.png`);

      // The pending prompt must still be answerable.
      const promptIdAfter = await getPendingPromptId(page, h.url);
      check(
        `${browserName}/stale: pending prompt not consumed`,
        promptIdAfter === promptId,
        `before=${promptId} after=${promptIdAfter}`,
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: repeated submission rejected (issue #10) ---
  {
    const h = await startHarness('confirm');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Action required');
      const promptId = await getPendingPromptId(page, h.url);

      // First submission: accepted.
      const resp1 = await page.request.post(h.url + '/api/respond', {
        form: { answer: 'yes', token: h.token, prompt_id: promptId },
        headers: { Origin: h.url },
        maxRedirects: 0,
      });
      check(
        `${browserName}/repeat: first submission accepted (303)`,
        resp1.status() === 303,
        `got ${resp1.status()}`,
      );

      // Second submission (double-click): rejected.
      const resp2 = await page.request.post(h.url + '/api/respond', {
        form: { answer: 'yes', token: h.token, prompt_id: promptId },
        headers: { Origin: h.url },
      });
      check(
        `${browserName}/repeat: double-click rejected with 409`,
        resp2.status() === 409,
        `got ${resp2.status()}`,
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: abort with stale prompt_id rejected (issue #10) ---
  {
    const h = await startHarness('confirm');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Action required');
      const promptId = await getPendingPromptId(page, h.url);

      // Abort with wrong prompt_id: rejected.
      const respBad = await page.request.post(h.url + '/api/abort', {
        form: { token: h.token, prompt_id: 'stale-wrong-id' },
        headers: { Origin: h.url },
      });
      check(
        `${browserName}/abort: stale prompt_id rejected with 409`,
        respBad.status() === 409,
        `got ${respBad.status()}`,
      );

      // Abort with correct prompt_id: accepted.
      const respGood = await page.request.post(h.url + '/api/abort', {
        form: { token: h.token, prompt_id: promptId },
        headers: { Origin: h.url },
      });
      check(
        `${browserName}/abort: correct prompt_id accepted`,
        respGood.status() === 200,
        `got ${respGood.status()}`,
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: malformed answer refused BEFORE consuming (issue #7) ---
  {
    const h = await startHarness('confirm');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Action required');
      const promptId = await getPendingPromptId(page, h.url);

      const resp = await page.request.post(h.url + '/api/respond', {
        form: { answer: 'maybe', token: h.token, prompt_id: promptId },
        headers: { Origin: h.url },
      });
      check(
        `${browserName}/malformed: unexpected answer rejected with 400`,
        resp.status() === 400,
        `got ${resp.status()}`,
      );
      const body = await resp.text();
      check(
        `${browserName}/malformed: recovery page explains the incomplete submission`,
        body.includes('incomplete'),
      );
      check(
        `${browserName}/malformed: recovery page does not leak the token`,
        !body.includes(h.token),
      );
      const promptIdAfter = await getPendingPromptId(page, h.url);
      check(
        `${browserName}/malformed: pending prompt not consumed`,
        promptIdAfter === promptId,
        `before=${promptId} after=${promptIdAfter}`,
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: browser-driven stale form lands on the recovery page ---
  {
    const h = await startHarness('stale');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Action required');
      const firstId = await getPendingPromptId(page, h.url);

      // Answer the first prompt through the API; the engine registers the
      // second prompt, and the browser page still shows the first form.
      const respAnswer = await page.request.post(h.url + '/api/respond', {
        form: { answer: 'yes', token: h.token, prompt_id: firstId },
        headers: { Origin: h.url },
        maxRedirects: 0,
      });
      check(
        `${browserName}/stalepage: first prompt answered through the API`,
        respAnswer.status() === 303,
        `got ${respAnswer.status()}`,
      );

      // Wait until the second prompt is pending.
      let secondId = firstId;
      for (let i = 0; i < 50 && secondId === firstId; i++) {
        await new Promise((r) => setTimeout(r, 100));
        secondId = await getPendingPromptId(page, h.url);
      }
      check(
        `${browserName}/stalepage: second prompt registered`,
        secondId !== firstId && secondId !== null,
        `first=${firstId} second=${secondId}`,
      );

      // Submit the stale first form in the browser: native navigation to
      // the recovery page (HTTP 409).
      const [resp] = await Promise.all([
        page.waitForNavigation({ waitUntil: 'load' }),
        page.click('button:has-text("Confirm")'),
      ]);
      check(
        `${browserName}/stalepage: stale form refused with 409 in the browser`,
        resp !== null && resp.status() === 409,
        resp ? `got ${resp.status()}` : 'no response',
      );
      const content = await page.content();
      check(
        `${browserName}/stalepage: recovery page rendered in the browser`,
        content.includes('no longer current'),
      );
      check(
        `${browserName}/stalepage: recovery page does not leak the token`,
        !content.includes(h.token),
      );
      await shot(page, `${browserName}-recovery-page-${tag}.png`);
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: bad origin rejected (CSRF still enforced) ---
  {
    const h = await startHarness('confirm');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Action required');
      const promptId = await getPendingPromptId(page, h.url);

      const resp = await page.request.post(h.url + '/api/respond', {
        form: { answer: 'yes', token: h.token, prompt_id: promptId },
        headers: { Origin: 'https://evil.example.com' },
      });
      check(
        `${browserName}/csrf: foreign origin rejected with 403`,
        resp.status() === 403,
        `got ${resp.status()}`,
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: bad token rejected (CSRF still enforced) ---
  {
    const h = await startHarness('confirm');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Action required');
      const promptId = await getPendingPromptId(page, h.url);

      const resp = await page.request.post(h.url + '/api/respond', {
        form: { answer: 'yes', token: 'wrong-token', prompt_id: promptId },
        headers: { Origin: h.url },
      });
      check(
        `${browserName}/csrf: wrong token rejected with 403`,
        resp.status() === 403,
        `got ${resp.status()}`,
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: exact Host header enforced ---
  {
    const h = await startHarness('idle');
    try {
      const resp = await page.request.get(h.url + '/', {
        headers: { Host: 'evil.example.com' },
      });
      check(
        `${browserName}/host: wrong Host header rejected with 403`,
        resp.status() === 403,
        `got ${resp.status()}`,
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: idle page (waiting state) renders and auto-refreshes ---
  {
    const h = await startHarness('idle');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Working');
      const { resp, html } = await getHomeHTML(page, h.url);
      check(
        `${browserName}/idle: waiting page auto-refreshes same-origin`,
        html.includes('http-equiv="refresh"'),
      );
      check(
        `${browserName}/idle: stylesheet served same-origin`,
        html.includes('/assets/setup.css'),
      );
      const csp = resp.headers()['content-security-policy'] || '';
      check(
        `${browserName}/idle: CSP allows same-origin fonts and images`,
        csp.includes("font-src 'self'") && csp.includes("img-src 'self'") && !csp.includes('unsafe-inline'),
        csp.slice(0, 120),
      );
      await shot(page, `${browserName}-idle-${tag}.png`);
      check(`${browserName}/idle: working page renders`, true);
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: abort identifier rules while idle (issue #7) ---
  {
    const h = await startHarness('idle');
    try {
      // Nonempty identifier with no prompt pending: stale, refused.
      const respStale = await page.request.post(h.url + '/api/abort', {
        form: { token: h.token, prompt_id: 'stale-id-from-an-old-page' },
        headers: { Origin: h.url },
      });
      check(
        `${browserName}/abort-idle: stale nonempty id refused with 409`,
        respStale.status() === 409,
        `got ${respStale.status()}`,
      );

      // Intentional abort while idle: empty identifier, honored.
      const respIdle = await page.request.post(h.url + '/api/abort', {
        form: { token: h.token },
        headers: { Origin: h.url },
      });
      check(
        `${browserName}/abort-idle: intentional idle abort honored (200)`,
        respIdle.status() === 200,
        `got ${respIdle.status()}`,
      );
      await new Promise((r) => setTimeout(r, 300));
      check(
        `${browserName}/abort-idle: abort handler ran`,
        h.stderr().includes('abort requested'),
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: embedded assets served same-origin (issue #7) ---
  {
    const h = await startHarness('idle');
    try {
      const css = await page.request.get(h.url + '/assets/setup.css');
      check(
        `${browserName}/assets: stylesheet served with text/css`,
        css.status() === 200 && (css.headers()['content-type'] || '').includes('text/css'),
        `status=${css.status()} type=${css.headers()['content-type']}`,
      );
      const font = await page.request.get(h.url + '/assets/fonts/bourrasque.woff2');
      check(
        `${browserName}/assets: display font served with font/woff2`,
        font.status() === 200 && (font.headers()['content-type'] || '').includes('font/woff2'),
        `status=${font.status()} type=${font.headers()['content-type']}`,
      );
      const art = await page.request.get(h.url + '/assets/art/logo.svg');
      check(
        `${browserName}/assets: windsock logo served with image/svg+xml`,
        art.status() === 200 && (art.headers()['content-type'] || '').includes('image/svg+xml'),
        `status=${art.status()} type=${art.headers()['content-type']}`,
      );
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: welcome state (issue #7) ---
  {
    const h = await startHarness('welcome');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Set up Mistral Review');
      const { html } = await getHomeHTML(page, h.url);
      check(
        `${browserName}/welcome: explains the two sign-ins`,
        html.includes('Two sign-ins, two different jobs'),
      );
      check(
        `${browserName}/welcome: auto-refreshes while waiting for the first prompt`,
        html.includes('http-equiv="refresh"'),
      );
      check(
        `${browserName}/welcome: no prompt identifier rendered`,
        !html.includes('name="prompt_id"'),
      );
      await shot(page, `${browserName}-welcome-${tag}.png`);
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: completion state (issue #7) ---
  {
    const h = await startHarness('success');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Setup complete');
      const { html } = await getHomeHTML(page, h.url);
      check(
        `${browserName}/success: completion summarizes next commands`,
        html.includes('mistral-review doctor') && html.includes('mistral-review uninstall'),
      );
      check(
        `${browserName}/success: no auto-refresh once complete`,
        !html.includes('http-equiv="refresh"'),
      );
      await shot(page, `${browserName}-success-${tag}.png`);
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: finished run (issue #7 lifecycle: final page + close) ---
  {
    const h = await startHarness('finished');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Setup complete');
      const { html } = await getHomeHTML(page, h.url);
      check(
        `${browserName}/finished: completion page renders the close form`,
        html.includes('/api/close') && html.includes('Close the assistant'),
      );
      check(
        `${browserName}/finished: no auto-refresh on the final page`,
        !html.includes('http-equiv="refresh"'),
      );
      check(
        `${browserName}/finished: no abort form on the final page`,
        !html.includes('/api/abort'),
      );
      await shot(page, `${browserName}-finished-${tag}.png`);

      // Keyboard-operated native close form: focus the button and press
      // Enter — no JavaScript, no mouse.
      await page.locator('button:has-text("Close the assistant now")').focus();
      const [resp] = await Promise.all([
        page.waitForNavigation({ waitUntil: 'load' }),
        page.keyboard.press('Enter'),
      ]);
      check(
        `${browserName}/finished: keyboard close form accepted`,
        resp !== null && resp.status() === 200,
        resp ? `got ${resp.status()}` : 'no response',
      );
      const content = await page.content();
      check(
        `${browserName}/finished: closing page confirms the shutdown`,
        content.includes('The assistant is closed'),
      );
      check(
        `${browserName}/finished: closing page does not leak the token`,
        !content.includes(h.token),
      );
      await shot(page, `${browserName}-closing-${tag}.png`);
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: failed run (issue #7 lifecycle: error + resume page) ---
  {
    const h = await startHarness('failed');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Setup stopped');
      const { html } = await getHomeHTML(page, h.url);
      check(
        `${browserName}/failed: error page renders the engine message`,
        html.includes('synthetic failure'),
      );
      check(
        `${browserName}/failed: error page renders the resume command`,
        html.includes('mistral-review setup'),
      );
      check(
        `${browserName}/failed: error page renders the close form`,
        html.includes('/api/close'),
      );
      check(
        `${browserName}/failed: no auto-refresh on the error page`,
        !html.includes('http-equiv="refresh"'),
      );
      check(
        `${browserName}/failed: failed stage marked in the indicator`,
        html.includes('Failed — action needed'),
      );
      await shot(page, `${browserName}-failed-${tag}.png`);
    } finally {
      await stopHarness(h);
    }
  }

  // --- Scenario: failed UPDATE run (final page names the update, not setup) ---
  {
    const h = await startHarness('update-failed');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Update stopped');
      const { html } = await getHomeHTML(page, h.url);
      check(
        `${browserName}/update-failed: error page names the update`,
        html.includes('Update stopped') && html.includes('The update failed'),
      );
      check(
        `${browserName}/update-failed: resume command is the update command`,
        html.includes('mistral-review update --release-version 0.1.1') && !html.includes('Resume the setup'),
      );
      check(
        `${browserName}/update-failed: indicator shows the update stages only`,
        html.includes('Verification') && !html.includes('GitHub App'),
      );
      check(
        `${browserName}/update-failed: close form rendered`,
        html.includes('/api/close'),
      );
      check(
        `${browserName}/update-failed: no auto-refresh on the error page`,
        !html.includes('http-equiv="refresh"'),
      );
      await shot(page, `${browserName}-update-failed-${tag}.png`);
    } finally {
      await stopHarness(h);
    }
  }

  // --- Mobile viewport screenshots (issue #7: responsive) ---
  await page.setViewportSize({ width: 390, height: 844 });
  for (const [scenario, selector] of [
    ['confirm', 'text=Action required'],
    ['idle', 'text=Working'],
    ['welcome', 'text=Set up Mistral Review'],
    ['success', 'text=Setup complete'],
    ['finished', 'text=Setup complete'],
    ['failed', 'text=Setup stopped'],
  ]) {
    const h = await startHarness(scenario);
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector(selector);
      await shot(page, `${browserName}-${scenario}-mobile-${tag}.png`);
      check(`${browserName}/mobile: ${scenario} renders at 390px`, true);
    } finally {
      await stopHarness(h);
    }
  }
}

// ---------------------------------------------------------------------------
// Main
// ---------------------------------------------------------------------------

async function main() {
  let build = null;
  let failure = null;
  try {
    const { chromium, webkit } = await import('playwright');

    console.log('WebUI browser checks (issues #6, #7 and #10)');
    console.log(`Screenshots: ${screenshotsDir || '(disabled)'} (tag: ${tag})`);
    console.log(`Mode: ${headed ? 'headed' : 'headless'}, JavaScript disabled`);

    build = await buildHarness();
    harnessBinary = build.binary;
    await runBrowserChecks(chromium, 'chromium');
    await runBrowserChecks(webkit, 'webkit');
  } catch (error) {
    failure = error;
  }

  try {
    await stopAllHarnesses();
  } catch (error) {
    failure = failure
      ? new AggregateError([failure, error], 'browser checks and harness cleanup failed')
      : error;
  }

  if (build) {
    try {
      rmSync(build.dir, { recursive: true, force: true });
    } catch (error) {
      failure = failure
        ? new AggregateError([failure, error], 'browser checks and temporary-directory cleanup failed')
        : error;
    }
  }

  const failed = results.filter((r) => !r.ok);
  if (results.length > 0 && !failure) {
    console.log(`\n=== Summary: ${results.length - failed.length}/${results.length} passed ===`);
    if (failed.length > 0) {
      console.log('Failed checks:');
      for (const f of failed) {
        console.log(`  - ${f.name}${f.detail ? `: ${f.detail}` : ''}`);
      }
    }
  }
  if (failure) {
    throw failure;
  }
  if (failed.length > 0) {
    process.exitCode = 1;
  }
}

main().catch((err) => {
  console.error(err);
  process.exitCode = 1;
});

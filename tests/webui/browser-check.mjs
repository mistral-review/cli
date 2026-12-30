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
// The script starts the Go harness (tests/webui/harness) as a subprocess,
// drives both browsers against it, and reports pass/fail per check.
// Screenshots are named {browser}-{scenario}[-mobile]-{tag}.png (default
// tag: "after"; the pre-redesign captures used "before").

import { spawn } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import { mkdirSync } from 'node:fs';
import process from 'node:process';

const __dirname = dirname(fileURLToPath(import.meta.url));
const cliRoot = join(__dirname, '..', '..');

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

function startHarness(scenario) {
  return new Promise((resolve, reject) => {
    const proc = spawn('go', ['run', './tests/webui/harness', '-scenario', scenario], {
      cwd: cliRoot,
      stdio: ['pipe', 'pipe', 'pipe'],
    });
    let stdout = '';
    let stderr = '';
    const timer = setTimeout(() => {
      proc.kill('SIGTERM');
      reject(new Error(`harness (${scenario}) did not start within 30s\nstdout: ${stdout}\nstderr: ${stderr}`));
    }, 30_000);

    proc.stdout.on('data', (chunk) => {
      stdout += chunk.toString();
      const lines = stdout.split('\n');
      const urlLine = lines.find((l) => l.startsWith('http://127.0.0.1:'));
      const tokenLine = lines.find((l) => l.startsWith('token='));
      if (urlLine && tokenLine) {
        clearTimeout(timer);
        resolve({
          proc,
          url: urlLine.trim(),
          token: tokenLine.replace('token=', '').trim(),
          stderr: () => stderr,
        });
      }
    });
    proc.stderr.on('data', (chunk) => { stderr += chunk.toString(); });
    proc.on('error', (err) => { clearTimeout(timer); reject(err); });
  });
}

function stopHarness(h) {
  h.proc.kill('SIGTERM');
}

// ---------------------------------------------------------------------------
// Check helpers
// ---------------------------------------------------------------------------

const results = [];
function check(name, ok, detail = '') {
  results.push({ name, ok, detail });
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
  console.log(`\n=== ${browserName} ===`);
  const browser = await browserType.launch({ headless: !headed });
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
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
      stopHarness(h);
    }
  }

  await browser.close();
}

// ---------------------------------------------------------------------------
// Main
// ---------------------------------------------------------------------------

async function main() {
  const { chromium, webkit } = await import('playwright');

  console.log('WebUI browser checks (issues #6, #7 and #10)');
  console.log(`Screenshots: ${screenshotsDir || '(disabled)'} (tag: ${tag})`);
  console.log(`Mode: ${headed ? 'headed' : 'headless'}, JavaScript disabled`);

  await runBrowserChecks(chromium, 'chromium');
  await runBrowserChecks(webkit, 'webkit');

  const failed = results.filter((r) => !r.ok);
  console.log(`\n=== Summary: ${results.length - failed.length}/${results.length} passed ===`);
  if (failed.length > 0) {
    console.log('Failed checks:');
    for (const f of failed) {
      console.log(`  - ${f.name}${f.detail ? `: ${f.detail}` : ''}`);
    }
    process.exit(1);
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});

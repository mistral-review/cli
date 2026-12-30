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
//
// Usage:
//   node browser-check.mjs [--screenshots DIR] [--headed]
//
// The script starts the Go harness (tests/webui/harness) as a subprocess,
// drives both browsers against it, and reports pass/fail per check.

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

      // Capture BEFORE screenshot.
      if (screenshotsDir) {
        await page.screenshot({ path: join(screenshotsDir, `${browserName}-confirm-before.png`), fullPage: true });
      }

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

      if (screenshotsDir) {
        await page.screenshot({ path: join(screenshotsDir, `${browserName}-ask-before.png`), fullPage: true });
      }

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

      if (screenshotsDir) {
        await page.screenshot({ path: join(screenshotsDir, `${browserName}-manual-before.png`), fullPage: true });
      }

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

      if (screenshotsDir) {
        await page.screenshot({ path: join(screenshotsDir, `${browserName}-recovery-stale.png`), fullPage: true });
      }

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

  // --- Scenario: idle page (no pending prompt) screenshot ---
  {
    const h = await startHarness('idle');
    try {
      await page.goto(h.url + '/');
      await page.waitForSelector('text=Working');
      if (screenshotsDir) {
        await page.screenshot({ path: join(screenshotsDir, `${browserName}-idle-before.png`), fullPage: true });
      }
      check(`${browserName}/idle: working page renders`, true);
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

  console.log('WebUI browser checks (issues #6 and #10)');
  console.log(`Screenshots: ${screenshotsDir || '(disabled)'}`);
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

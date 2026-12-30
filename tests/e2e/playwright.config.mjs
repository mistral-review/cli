import { defineConfig } from '@playwright/test';

const projects = [
  {
    name: 'chromium',
    testMatch: '**/browser.spec.mjs',
    use: { browserName: 'chromium' }
  },
  {
    name: 'terminal',
    testMatch: ['**/terminal.spec.mjs', '**/resume-legacy.spec.mjs']
  },
  {
    name: 'release',
    testMatch: '**/release.spec.mjs'
  },
  {
    // Wire-format contract tests for the fake Mistral API: direct loopback
    // HTTP calls with no browser and no prepared e2e runtime, so this
    // project runs once on every OS (including Windows) in the default run.
    name: 'mock-contract',
    testMatch: '**/mock-contract.spec.mjs'
  }
];

// Playwright's WebKit port is supported on macOS and Linux, not Windows.
// Windows still runs the real Chromium and terminal/release journeys.
if (process.platform !== 'win32') {
  projects.splice(1, 0, {
    name: 'webkit',
    testMatch: '**/browser.spec.mjs',
    use: { browserName: 'webkit' }
  });
}

export default defineConfig({
  testDir: './specs',
  globalSetup: './scripts/global-setup.mjs',
  fullyParallel: false,
  workers: 1,
  retries: 0,
  timeout: 180_000,
  expect: { timeout: 15_000 },
  reporter: [['list'], ['html', { open: 'never', outputFolder: 'playwright-report' }]],
  use: {
    headless: true,
    // The assistant must work as native HTML forms. Playwright still drives
    // the browser, but page JavaScript is disabled for every browser project.
    javaScriptEnabled: false,
    viewport: { width: 1280, height: 720 },
    actionTimeout: 15_000,
    navigationTimeout: 20_000,
    trace: 'retain-on-failure'
  },
  projects
});

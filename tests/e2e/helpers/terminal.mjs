import { FAKE } from './stack.mjs';
import { CliProcess, assertNoSensitiveText, redact } from './process.mjs';

// Kept as a small fixed-script option for exercising the original line UI.
// Normal journeys use the prompt-aware driver below so optional engine prompts
// do not shift all subsequent answers.
export const cleanSetupAnswers = Object.freeze([
  'y', '', FAKE.owner, FAKE.repository, '', '', 'n', FAKE.owner, '', '', 'n',
  'y', 'y', 'y', '', 'y', 'y', 'y', 'y', '', 'n'
]);

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
// Confirm prompts end with the displayed default marker: "[y/N] " for safety
// gates (default No) and "[Y/n] " for routine happy-path confirms (default
// Yes, Enter confirms). Rules identify the prompt by its marker text, so the
// suffix regex accepts both markers.
const confirmRule = (name, marker, answer) => ({ name, marker, regex: /^[\s\S]*?\[[yY]\/[nN]\] $/, answer });
const askRule = (name, marker, answer) => ({ name, marker, regex: /^[\s\S]*? $/, answer });
const manualRule = { name: 'manual', marker: 'Press Enter once done (', regex: /^Press Enter once done[\s\S]*$/, answer: () => '' };

function rulesFor(stack, options) {
  const yes = () => 'y';
  const no = () => 'n';
  const defaultAnswer = () => '';
  return [
    confirmRule('target', 'Confirm the deployment target:', () => options.rejectTarget ? 'n' : 'y'),
    confirmRule('keep-previous', 'Previous answers found', yes),
    askRule('owner-type', 'GitHub owner type (user or org)', () => 'user'),
    askRule('owner-login', 'GitHub owner login (user or organization name)', () => FAKE.owner),
    askRule('repositories', 'Repositories to review, comma-separated owner/repo', () => FAKE.repository),
    confirmRule('allow-all-repositories', 'No repository selected.', no),
    askRule('app-name', 'GitHub App name', defaultAnswer),
    askRule('app-url', 'GitHub App home page URL', defaultAnswer),
    confirmRule('automatic-reviews', 'Enable automatic reviews on pull request', no),
    askRule('pull-request-actions', 'Which pull_request actions?', defaultAnswer),
    askRule('authors', 'Allowed trigger authors, comma-separated GitHub logins', () => FAKE.owner),
    confirmRule('allow-all-authors', 'No author allowlist.', no),
    askRule('model', 'Mistral model', defaultAnswer),
    askRule('effort', 'Reasoning effort (none|minimal|low|medium|high|xhigh|max)', defaultAnswer),
    confirmRule('advanced-budgets', 'Customize review budgets', no),
    askRule('budget-changed-files', 'MAX_CHANGED_FILES', defaultAnswer),
    askRule('budget-context-files', 'MAX_CONTEXT_FILES', defaultAnswer),
    askRule('budget-file-chars', 'MAX_FILE_CHARS', defaultAnswer),
    askRule('budget-diff-chars', 'MAX_DIFF_CHARS', defaultAnswer),
    askRule('budget-findings', 'MAX_FINDINGS', defaultAnswer),
    confirmRule('ambiguous-github-app', 'A previous GitHub App creation attempt ended ambiguously.', () => options.allowAmbiguousApp ? 'y' : 'n'),
    confirmRule('derived-app-identity', 'GitHub created the App with slug', yes),
    confirmRule('reuse-existing-deployment', 'Reuse this existing deployment', () => options.reuseExisting ? 'y' : 'n'),
    confirmRule('ambiguous-deploy', 'A previous deploy attempt ended ambiguously:', () => options.allowAmbiguousDeploy ? 'y' : 'n'),
    confirmRule('deploy-onto-existing', 'Deploy onto the existing deployment shown above', no),
    confirmRule('deploy', 'Deploy the worker to organization', () => options.refuseDeploy ? 'n' : 'y'),
    askRule('candidate-deployment-id', 'Enter the exact deployment ID of the candidate', () => options.candidateDeploymentID ?? ''),
    askRule('fallback-deployment-name', 'The deploy output did not include a deployment name.', () => FAKE.deploymentName),
    confirmRule('created-deployment-legacy', 'Did this deploy CREATE a new deployment', yes),
    confirmRule('automatic-secret-writes', 'Automatic provisioning will write', () => options.allowSecretWrites === false ? 'n' : 'y'),
    confirmRule('secret-rotation', 'Workspace secret(s) previously written by this installer now require a new version', () => options.allowSecretRotation ? 'y' : 'n'),
    confirmRule('reconcile-secret-write', 'Reconciliation required for workspace secret', () => options.allowSecretReconciliation ? 'y' : 'n'),
    confirmRule('reconcile-binding', 'Reconciliation required for deployment binding', () => options.allowBindingReconciliation ? 'y' : 'n'),
    confirmRule('bind-secrets', 'Bind these environment variables on deployment', yes),
    askRule('ambiguous-webhook-id', 'A previous webhook creation attempt ended ambiguously.', () => options.existingWebhookID ?? ''),
    askRule('existing-webhook-url', 'Paste the URL of that existing webhook', () => stack.webhookURL),
    confirmRule('create-webhook', 'Create the Mistral webhook', yes),
    askRule('fallback-webhook-url', 'Paste the Mistral webhook URL from Studio', () => stack.webhookURL),
    askRule('ambiguous-trigger-id', 'A previous trigger creation attempt ended ambiguously.', () => options.existingTriggerID ?? ''),
    confirmRule('create-trigger', 'Create the trigger', yes),
    confirmRule('hook-url', 'Point the GitHub App webhook to', yes),
    confirmRule('installation-visible', 'Do you confirm the installation is visible in GitHub', yes),
    confirmRule('first-review', 'Test a first review now?', no),
    askRule('first-review-url', 'URL of the test pull request where you commented', () => 'https://github.com/octocat/hello/pull/1'),
    manualRule,
    { name: 'select-default', marker: 'Enter a number ', regex: /^Enter a number[\s\S]*$/, answer: defaultAnswer },
    { name: 'multiselect-default', marker: 'Enter numbers comma-separated', regex: /^Enter numbers comma-separated[\s\S]*$/, answer: defaultAnswer }
  ];
}

function findPrompt(output, cursor, rules) {
  const input = output.slice(cursor);
  const candidates = [];
  for (const rule of rules) {
    let index = input.lastIndexOf(rule.marker);
    while (index >= 0) {
      const candidate = input.slice(index);
      if (rule.regex.test(candidate)) {
        candidates.push({ rule, candidate, start: cursor + index, end: cursor + index + candidate.length });
        break;
      }
      index = input.lastIndexOf(rule.marker, index - 1);
    }
  }
  candidates.sort((a, b) => b.start - a.start);
  return candidates[0] ?? null;
}

async function driveTerminalSession(session, stack, options = {}) {
  const rules = rulesFor(stack, options);
  const deadline = Date.now() + (options.timeout ?? 45_000);
  let cursor = 0;
  let handledRegistration = null;
  session.promptAnswers = [];
  while (Date.now() < deadline) {
    if (session.exitCode !== null) break;
    const registration = session.registrationURL();
    if (registration && registration !== handledRegistration && options.manifest !== false) {
      await completeTerminalManifest(stack, session);
      handledRegistration = registration;
      continue;
    }
    const output = session.stdout;
    const match = findPrompt(output, cursor, rules);
    if (match) {
      assertNoSensitiveText(match.candidate, stack, 'terminal prompt');
      if (options.onPrompt) await options.onPrompt({ name: match.rule.name, candidate: match.candidate, session });
      const answer = typeof match.rule.answer === 'function' ? match.rule.answer(match.candidate) : match.rule.answer;
      session.promptAnswers.push({ name: match.rule.name, answer, text: redact(match.candidate, stack) });
      session.write(answer);
      cursor = match.end;
      continue;
    }
    const remaining = output.slice(cursor);
    if (/\[[yY]\/[nN]\] $|Press Enter once done \(|Enter a number \d|Enter numbers comma-separated/.test(remaining)) {
      throw new Error(`unrecognized terminal prompt; refusing to guess an answer\n${session.safeOutput()}`);
    }
    await sleep(20);
  }
  if (session.exitCode === null) throw new Error(`terminal journey did not finish\n${session.safeOutput()}`);
  return { session, exit: { code: session.exitCode, signal: session.signal }, output: session.output(), answers: session.promptAnswers };
}

export function startTerminalSetup(stack, answers = null, options = {}) {
  const home = options.home ?? stack.home;
  const session = new CliProcess(stack, [
    'setup', ...stack.commandArgs(home),
    '--release-version', options.version ?? '0.1.0',
    '--ui', 'terminal', '--no-browser'
  ], { apiKey: options.apiKey });
  if (Array.isArray(answers)) {
    for (const answer of answers) session.write(answer);
    session.endInput();
  } else {
    session.promptTask = driveTerminalSession(session, stack, options);
    // The task is consumed by finishTerminalSetup or by the interruption
    // test. Attach a no-op rejection handler until then to avoid an unhandled
    // rejection if the process is deliberately killed.
    session.promptTask.catch(() => {});
  }
  return session;
}

export async function completeTerminalManifest(stack, session) {
  const registerURL = session.registrationURL();
  if (!registerURL) throw new Error(`no registration URL\n${session.safeOutput()}`);
  const registration = await fetch(registerURL);
  const html = await registration.text();
  if (!registration.ok) throw new Error(`registration page returned ${registration.status}`);
  const state = html.match(/state=([A-Za-z0-9_-]+)/)?.[1];
  if (!state) throw new Error('registration page has no manifest state');
  const callback = new URL('/github/manifest/callback', registerURL);
  callback.searchParams.set('code', FAKE.manifestCode);
  callback.searchParams.set('state', state);
  const response = await fetch(callback);
  const callbackHTML = await response.text();
  if (!response.ok) throw new Error(`manifest callback returned ${response.status}`);
  if (callbackHTML.includes(FAKE.manifestCode)) throw new Error('manifest code leaked into terminal callback page');
  return { registerURL, callback: callback.toString() };
}

export async function finishTerminalSetup(stack, session, options = {}) {
  if (session.promptTask) return session.promptTask;
  if (options.manifest !== false) {
    await session.waitFor((output) => output.includes('/github/manifest/register?id='), options.manifestTimeout ?? 20_000);
    await completeTerminalManifest(stack, session);
  }
  const exit = await session.waitForExit(options.timeout ?? 45_000);
  return { session, exit, output: session.output() };
}

export async function runTerminalSetup(stack, options = {}) {
  const session = startTerminalSetup(stack, options.answers ?? null, options);
  try {
    return await finishTerminalSetup(stack, session, options);
  } catch (error) {
    await session.stop();
    if (session.promptTask) await session.promptTask.catch(() => {});
    throw error;
  }
}

async function runDynamicCommand(stack, args, options = {}) {
  const session = new CliProcess(stack, args, { apiKey: options.apiKey });
  if (Array.isArray(options.answers)) {
    for (const answer of options.answers) session.write(answer);
    session.endInput();
    try {
      const exit = await session.waitForExit(options.timeout ?? 45_000);
      return { session, exit, output: session.output() };
    } catch (error) {
      await session.stop();
      throw error;
    }
  }
  session.promptTask = driveTerminalSession(session, stack, { ...options, manifest: false });
  session.promptTask.catch(() => {});
  try {
    return await session.promptTask;
  } catch (error) {
    await session.stop();
    await session.promptTask.catch(() => {});
    throw error;
  }
}

export async function runTerminalUpdate(stack, options = {}) {
  const home = options.home ?? stack.home;
  return runDynamicCommand(stack, [
    'update', ...stack.commandArgs(home),
    '--release-version', options.version ?? '0.1.1', '--ui', 'terminal'
  ], options);
}

export async function runTerminalDoctor(stack, options = {}) {
  const home = options.home ?? stack.home;
  const session = new CliProcess(stack, ['doctor', ...stack.commandArgs(home)], { apiKey: options.apiKey });
  session.endInput();
  try {
    const exit = await session.waitForExit(options.timeout ?? 30_000);
    return { session, exit, output: session.output() };
  } catch (error) {
    await session.stop();
    throw error;
  }
}

export async function runTerminalResume(stack, options = {}) {
  const home = options.home ?? stack.home;
  return runDynamicCommand(stack, [
    'setup', ...stack.commandArgs(home),
    '--release-version', options.version ?? '0.1.0', '--ui', 'terminal', '--no-browser'
  ], options);
}

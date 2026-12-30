import fs from 'node:fs';
import path from 'node:path';
import { FAKE } from './stack.mjs';
import { assertNoSensitiveText } from './process.mjs';

export function readState(home) {
  return JSON.parse(fs.readFileSync(path.join(home, 'state.json'), 'utf8'));
}

export function readCredentials(home) {
  return JSON.parse(fs.readFileSync(path.join(home, 'credentials.json'), 'utf8'));
}

export function assertFinalReport(output, finalText = '', stack) {
  const combined = `${output}\n${finalText}`;
  assertNoSensitiveText(combined, stack, 'final report');
  for (const expected of ['@my-app review', '@my-app security', 'doctor']) {
    if (!combined.includes(expected)) throw new Error(`final report is missing actionable text: ${expected} (outputBytes=${output.length}, reportBytes=${finalText.length}, outputHasBot=${output.includes('@my-app')}, reportHasBot=${finalText.includes('@my-app')}, reportHasSummary=${finalText.includes('Setup summary')})`);
  }
}

export function assertResourceCounts(stack, expectedDeploys = 1) {
  const expected = [
    ['github', 'POST', /^\/app-manifests\/[^/]+\/conversions$/, 1, 'GitHub App conversion'],
    ['mistral', 'POST', '/v1/webhooks', 1, 'webhook'],
    ['mistral', 'POST', '/v1/triggers', 1, 'trigger'],
    ['github', 'PATCH', '/app/hook/config', 1, 'hook configuration']
  ];
  for (const [service, method, pathName, count, label] of expected) {
    const actual = stack.count(service, method, pathName);
    if (actual !== count) throw new Error(`${label} count=${actual}, expected ${count}`);
  }
  if (stack.deployCalls().length !== expectedDeploys) throw new Error(`deploy count=${stack.deployCalls().length}, expected ${expectedDeploys}`);
}

export function assertNoRemoteMutations(stack, since = 0) {
  const mutations = stack.requests.slice(since).filter((request) => request.method !== 'GET' && request.method !== 'HEAD');
  if (mutations.length) throw new Error(`unexpected remote mutations: ${mutations.map((request) => `${request.service} ${request.method} ${request.path}`).join(', ')}`);
}

export function assertProvisioningKeyContained(stack) {
  for (const request of stack.requests) {
    if (request.body.includes(FAKE.mistralKey)) throw new Error(`${request.service} ${request.method} ${request.path} body contains the provisioning key`);
    if (request.service !== 'mistral' && request.authorization.includes(FAKE.mistralKey)) {
      throw new Error(`${request.service} ${request.method} ${request.path} received the provisioning key`);
    }
  }
}

export function assertWorkspaceSecretWrites(stack) {
  const writes = stack.requests.filter((request) => request.service === 'mistral' && request.method === 'PUT' && /^\/v1\/secrets\/workspaces\//.test(request.path));
  for (const request of writes) {
    if (!request.path.startsWith(`/v1/secrets/workspaces/${FAKE.workspaceId}/mistral-review-`)) throw new Error(`unexpected workspace secret target: ${request.path}`);
    if (request.body.includes(FAKE.mistralKey) || request.body.includes(FAKE.webhookSecret)) throw new Error(`forbidden value in workspace secret write: ${request.path}`);
    if (/webhook|provisioning|mistral-api-key/i.test(request.path)) throw new Error(`forbidden workspace secret name: ${request.path}`);
    if (request.path.endsWith('/mistral-review-github-app-private-key')) {
      const payload = JSON.parse(request.body);
      if (payload.value !== stack.pem) throw new Error('multiline GitHub App private key was not preserved exactly');
    }
  }
  return writes.length;
}

export function assertBindingsPreserved(stack) {
  const patches = stack.requestBodies('mistral', 'PATCH', /^\/v1\/workflows\/deployments\//);
  if (!patches.length) throw new Error('no deployment binding PATCH was observed');
  for (const body of patches) {
    assertNoSensitiveText(body, stack, 'deployment binding request');
    if (!body.includes('UNRELATED_E2E') || !body.includes('unknown_field')) throw new Error('unrelated deployment binding was not preserved byte-faithfully');
    if (body.includes(FAKE.webhookSecret) || body.includes(FAKE.mistralKey)) throw new Error('forbidden secret was bound to the worker');
  }
}

function filesBelow(root) {
  const result = [];
  if (!fs.existsSync(root)) return result;
  for (const entry of fs.readdirSync(root, { withFileTypes: true })) {
    const filename = path.join(root, entry.name);
    if (entry.isDirectory()) result.push(...filesBelow(filename));
    else if (entry.isFile()) result.push(filename);
  }
  return result;
}

export function assertLocalSecurity(stack, home, output, browserHTML = []) {
  assertNoSensitiveText(output, stack, 'CLI output');
  const statePath = path.join(home, 'state.json');
  const stateText = fs.readFileSync(statePath, 'utf8');
  assertNoSensitiveText(stateText, stack, 'state.json');
  for (const html of browserHTML) assertNoSensitiveText(html, stack, 'browser HTML');
  const credentialsPath = path.join(home, 'credentials.json');
  const credentials = readCredentials(home);
  if (credentials.clientSecret !== FAKE.clientSecret || credentials.webhookSecret !== FAKE.webhookSecret || credentials.pem !== stack.pem) {
    throw new Error('credentials store does not contain exactly the generated fake GitHub credentials');
  }
  if (stack.runtime.goos !== 'windows') {
    for (const [filename, mode] of [[credentialsPath, 0o600], [statePath, 0o600], [home, 0o700]]) {
      const actual = fs.statSync(filename).mode & 0o777;
      if (actual !== mode) throw new Error(`unexpected permissions on ${path.basename(filename)}: ${actual.toString(8)}`);
    }
  }
  for (const filename of filesBelow(home)) {
    if (filename === credentialsPath) continue;
    // The state file was checked above; this also covers downloaded and
    // extracted worker archives and any accidental additional persistence.
    assertNoSensitiveText(fs.readFileSync(filename), stack, `persisted file ${path.relative(home, filename)}`);
  }
  assertProvisioningKeyContained(stack);
  assertWorkspaceSecretWrites(stack);
  assertBindingsPreserved(stack);
}

export function assertCleanState(stack, home, expectedVersion = '0.1.0') {
  const state = readState(home);
  for (const step of ['preflight', 'config', 'release', 'github_app', 'deploy', 'secrets', 'webhook', 'trigger', 'hook_url', 'install', 'verify']) {
    if (state.steps?.[step]?.status !== 'done') throw new Error(`step ${step} is ${state.steps?.[step]?.status ?? 'missing'}, expected done`);
  }
  if (state.resources?.releaseVersion !== expectedVersion) throw new Error(`active release=${state.resources?.releaseVersion}, expected ${expectedVersion}`);
  if (state.resources?.githubAppSlug !== 'my-app' || state.resources?.webhookId !== 'wh-1' || state.resources?.triggerId !== 'tr-1' || state.resources?.installationId !== 7) {
    throw new Error('recorded resource identifiers do not match the fake services');
  }
  return state;
}

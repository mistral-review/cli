import fs from 'node:fs';
import path from 'node:path';
import { FAKE } from './stack.mjs';
import { assertNoSensitiveText } from './process.mjs';

export function readState(home) {
  return JSON.parse(fs.readFileSync(path.join(home, 'state.json'), 'utf8'));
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

// Mirrors internal/config Answers.WorkerEnv + RequiredBindings and
// internal/mistralapi WorkspaceSecretName, computed independently from the
// persisted state.json (answers, confirmed stable IDs, app slug) so the
// expected per-install secret names and values do not come from the engine's
// own records. Go zero values are mirrored for absent JSON fields.
const WORKER_DEFAULTS = Object.freeze({
  triggerEvents: 'issue_comment',
  triggerActions: 'created',
  triggerKeyword: '@mistral-review',
  model: 'mistral-5-flash',
  reasoningEffort: 'max',
  reviewMode: 'general',
  botLogin: 'mistral-review[bot]',
  maxChangedFiles: '300',
  maxContextFiles: '100',
  maxFileChars: '200000',
  maxDiffChars: '1000000',
  maxFindings: '100'
});

export function deriveExpectedSecrets(stack, home) {
  const state = readState(home);
  const config = state.config ?? {};
  const resources = state.resources ?? {};
  const namespace = config.workspaceSecretNamespace;
  if (typeof namespace !== 'string' || !/^[0-9a-f]{32}$/.test(namespace)) {
    throw new Error(`state.json config.workspaceSecretNamespace is missing or malformed (expected 32 lowercase hex): ${JSON.stringify(namespace)}`);
  }
  // GitHub App slug is non-secret metadata in state.json resources, not in
  // the vault file (which only stores secret values).
  const slug = resources.githubAppSlug;
  // Exact mirror of desiredWorkspaceSecretsInNamespace: when no bot login is
  // recorded, BOTH bot login and keyword are derived from the app slug.
  let botLogin = resources.botLogin || '';
  let keyword = resources.triggerKeyword || '';
  if (!botLogin) {
    botLogin = slug ? `${slug}[bot]` : '';
    keyword = slug ? `@${slug}` : '';
  }
  const answers = config.answers ?? {};
  const str = (value) => (value === undefined || value === null ? '' : String(value));
  const num = (value) => (value === undefined || value === null ? 0 : Number(value));
  const bool = (value) => (value ? 'true' : 'false');
  const list = (value) => (Array.isArray(value) ? value : []);
  const env = new Map();
  const add = (name, value, def) => {
    if (value !== def) env.set(name, value);
  };
  add('TRIGGER_EVENTS', list(answers.triggerEvents).join(','), WORKER_DEFAULTS.triggerEvents);
  add('TRIGGER_ACTIONS', list(answers.triggerActions).join(','), WORKER_DEFAULTS.triggerActions);
  env.set('ALLOWED_REPOSITORIES', answers.allowAllRepositories ? '*' : list(answers.allowedRepositories).join(','));
  env.set('ALLOWED_TRIGGER_AUTHORS', answers.allowAllAuthors ? '*' : list(answers.allowedTriggerAuthors).join(','));
  add('TRIGGER_KEYWORD', keyword, WORKER_DEFAULTS.triggerKeyword);
  add('MISTRAL_MODEL', str(answers.model), WORKER_DEFAULTS.model);
  add('MISTRAL_REASONING_EFFORT', str(answers.reasoningEffort), WORKER_DEFAULTS.reasoningEffort);
  add('REVIEW_MODE', str(answers.reviewMode), WORKER_DEFAULTS.reviewMode);
  add('POST_INLINE_COMMENTS', bool(answers.postInlineComments), 'true');
  add('POST_SUMMARY', bool(answers.postSummary), 'true');
  add('MAX_CHANGED_FILES', String(num(answers.maxChangedFiles)), WORKER_DEFAULTS.maxChangedFiles);
  add('MAX_CONTEXT_FILES', String(num(answers.maxContextFiles)), WORKER_DEFAULTS.maxContextFiles);
  add('MAX_FILE_CHARS', String(num(answers.maxFileChars)), WORKER_DEFAULTS.maxFileChars);
  add('MAX_DIFF_CHARS', String(num(answers.maxDiffChars)), WORKER_DEFAULTS.maxDiffChars);
  add('MAX_FINDINGS', String(num(answers.maxFindings)), WORKER_DEFAULTS.maxFindings);
  add('GITHUB_APP_BOT_LOGIN', botLogin, WORKER_DEFAULTS.botLogin);
  const envVars = ['GITHUB_APP_ID', 'GITHUB_APP_PRIVATE_KEY', ...[...env.keys()].sort()];
  const nameFor = (envVar) => `mistral-review-${namespace}-${envVar.toLowerCase().replaceAll('_', '-')}`;
  // GitHub App ID is non-secret metadata in state.json resources.
  const appId = resources.githubAppId;
  const valueFor = (envVar) => {
    if (envVar === 'GITHUB_APP_ID') return String(appId);
    if (envVar === 'GITHUB_APP_PRIVATE_KEY') return stack.pem;
    if (!env.has(envVar)) throw new Error(`no derived value for required env var ${envVar}`);
    return env.get(envVar);
  };
  return { state, namespace, workspaceID: state.workspaceId, envVars, nameFor, valueFor, names: envVars.map(nameFor) };
}

// A success journey MUST produce real automatic workspace-secret writes.
// This fails loudly when the engine still uses the manual Studio fallback
// (zero PUTs), when names deviate from the persisted per-install namespace,
// when the multiline PEM is not preserved byte-exactly, when the replacing
// PATCH drops or alters the unrelated binding, or when any credential leaks.
export function assertAutomaticSecretProvisioning(stack, home, options = {}) {
  const expected = deriveExpectedSecrets(stack, home);
  const { state, namespace, workspaceID, envVars, nameFor, valueFor, names } = expected;
  if (!workspaceID) throw new Error('state.json has no confirmed stable workspaceId; automatic provisioning must refuse to run without it');
  if (!state.resources?.deploymentId) throw new Error('state.json records no stable deploymentId; the secrets step must target a verified deployment identity');

  const puts = stack.successfulSecretPuts();
  if (puts.length === 0) {
    throw new Error('SUCCESS JOURNEY REQUIRED actual fake PUT /v1/secrets/workspaces/... writes but none succeeded — the engine still uses the manual Studio secret fallback (integration missing)');
  }
  const byName = new Map();
  for (const put of puts) {
    if (put.workspaceId !== workspaceID) throw new Error(`secret PUT for ${put.name} targeted workspace ${put.workspaceId}, expected the confirmed stable workspace ${workspaceID}`);
    if (!put.name.startsWith(`mistral-review-${namespace}-`)) throw new Error(`secret name ${put.name} does not carry this install's persisted namespace mistral-review-${namespace}-`);
    if (/webhook|provisioning|mistral-api-key/i.test(put.name)) throw new Error(`forbidden workspace secret name: ${put.name}`);
    if (byName.has(put.name)) throw new Error(`duplicate successful PUT for workspace secret ${put.name}`);
    byName.set(put.name, put);
    let payload;
    try {
      payload = JSON.parse(put.body);
    } catch {
      throw new Error(`PUT body for ${put.name} is not JSON`);
    }
    if (Object.keys(payload).join(',') !== 'value') throw new Error(`PUT body for ${put.name} must be exactly {"value": ...}, got keys ${Object.keys(payload)}`);
    if (typeof payload.value !== 'string' || payload.value === '') throw new Error(`PUT body for ${put.name} has an empty or non-string value`);
    for (const forbidden of [FAKE.mistralKey, FAKE.clientSecret, FAKE.webhookSecret]) {
      if (put.body.includes(forbidden)) throw new Error(`forbidden credential value in workspace secret write ${put.name}`);
    }
  }
  const actualNames = [...byName.keys()].sort();
  const expectedNames = [...names].sort();
  if (JSON.stringify(actualNames) !== JSON.stringify(expectedNames)) {
    throw new Error(`workspace-secret PUT names ${JSON.stringify(actualNames)} do not equal the exact expected per-install names ${JSON.stringify(expectedNames)}`);
  }
  for (const envVar of envVars) {
    const name = nameFor(envVar);
    const payload = JSON.parse(byName.get(name).body);
    const want = valueFor(envVar);
    if (payload.value !== want) {
      const label = envVar === 'GITHUB_APP_PRIVATE_KEY' ? 'the full multiline PEM' : `the derived value for env ${envVar}`;
      throw new Error(`workspace secret ${name} was not written with ${label} preserved exactly`);
    }
  }
  const pemPayload = JSON.parse(byName.get(nameFor('GITHUB_APP_PRIVATE_KEY')).body);
  if (pemPayload.value !== stack.pem || !pemPayload.value.includes('\n')) {
    throw new Error('the multiline GitHub App private key was not preserved byte-exactly in its workspace secret PUT');
  }

  const patches = stack.successfulBindingPatches();
  const expectedPatches = options.expectedSuccessfulPatches ?? 1;
  if (patches.length !== expectedPatches) throw new Error(`successful deployment binding PATCH count=${patches.length}, expected ${expectedPatches}`);
  for (const patch of patches) {
    let body;
    try {
      body = JSON.parse(patch.body);
    } catch {
      throw new Error('deployment binding PATCH body is not JSON');
    }
    const secrets = body?.spec?.secrets;
    if (!Array.isArray(secrets)) throw new Error('deployment binding PATCH body has no spec.secrets list');
    const unrelated = secrets.find((binding) => binding?.env_var_name === stack.unrelatedBinding.env_var_name);
    if (!unrelated) throw new Error('the unrelated pre-existing binding was dropped by the replacing PATCH');
    if (JSON.stringify(unrelated) !== JSON.stringify(stack.unrelatedBinding)) {
      throw new Error('the unrelated pre-existing binding changed across the PATCH (unknown fields must be preserved byte-faithfully)');
    }
    for (const envVar of envVars) {
      const binding = secrets.find((candidate) => candidate?.env_var_name === envVar);
      if (!binding) throw new Error(`required binding ${envVar} is missing from the replacing PATCH`);
      const wantReference = `secret:workspace:${nameFor(envVar)}`;
      if (binding.reference !== wantReference) throw new Error(`binding ${envVar} references ${binding.reference}, expected ${wantReference}`);
    }
    const allowed = new Set([stack.unrelatedBinding.env_var_name, ...envVars]);
    for (const binding of secrets) {
      if (!allowed.has(binding?.env_var_name)) throw new Error(`unexpected binding ${binding?.env_var_name} in the replacing PATCH`);
    }
    for (const forbidden of [FAKE.mistralKey, FAKE.clientSecret, FAKE.webhookSecret, stack.pem]) {
      if (patch.body.includes(forbidden)) throw new Error('forbidden credential value in the deployment binding PATCH');
    }
  }

  // The fake's own record of what was written must match exactly, with no
  // name written twice.
  const recorded = [...stack.workspaceSecrets.keys()].sort();
  if (JSON.stringify(recorded) !== JSON.stringify(expectedNames)) {
    throw new Error(`fake-recorded workspace secrets ${JSON.stringify(recorded)} do not equal the expected names ${JSON.stringify(expectedNames)}`);
  }
  for (const [name, entry] of stack.workspaceSecrets) {
    if (entry.count !== 1) throw new Error(`workspace secret ${name} was written ${entry.count} times (duplicated write)`);
  }

  // Persisted metadata must be consistent with the observed writes and hold
  // no leftover intents after a fully successful journey.
  const ops = state.config?.workspaceSecretOperations ?? {};
  if (JSON.stringify(Object.keys(ops).sort()) !== JSON.stringify(expectedNames)) {
    throw new Error(`persisted workspaceSecretOperations keys ${JSON.stringify(Object.keys(ops).sort())} do not match the observed PUT names ${JSON.stringify(expectedNames)}`);
  }
  for (const [name, op] of Object.entries(ops)) {
    if (op.namespace !== namespace || op.workspaceId !== workspaceID || op.secretName !== name || op.kind !== 'created' || !/^[0-9a-f]{64}$/.test(op.valueSha256 ?? '')) {
      throw new Error(`persisted operation metadata for ${name} is inconsistent with the observed write`);
    }
  }
  const writeIntents = state.config?.workspaceSecretWriteIntents ?? {};
  if (Object.keys(writeIntents).length !== 0) throw new Error('workspace-secret write intents remain after a fully successful journey');
  if (state.config?.workspaceSecretBindingIntent) throw new Error('a binding intent remains after a fully successful journey');
  const binding = state.config?.workspaceSecretBinding;
  if (!binding?.verified) throw new Error('no verified workspaceSecretBinding record was persisted');
  if (binding.namespace !== namespace || binding.workspaceId !== workspaceID) throw new Error('the verified binding record targets a different namespace or workspace');
  if (JSON.stringify([...(binding.envVars ?? [])].sort()) !== JSON.stringify([...envVars].sort())) {
    throw new Error(`the verified binding record envVars ${JSON.stringify(binding.envVars)} do not match the required ${JSON.stringify(envVars)}`);
  }
  return expected;
}

// Verifies that a confirmation prompt communicates every expected workspace
// secret name. The engine renders the compact form (common namespace prefix
// printed once, then each suffix beside its env var) when all names share the
// per-install prefix, and falls back to full names otherwise. Both forms let
// the user reconstruct every exact name, so the assertion accepts either
// without weakening the check.
export function assertSecretNamesInPrompt(text, provisioning) {
  const prefix = `mistral-review-${provisioning.namespace}-`;
  const compact = provisioning.names.every((name) => name.startsWith(prefix) && name.length > prefix.length);
  if (compact) {
    if (!text.includes(prefix)) {
      throw new Error(`prompt is missing the namespace prefix ${JSON.stringify(prefix)}; cannot reconstruct the exact secret names`);
    }
    for (const name of provisioning.names) {
      const suffix = name.slice(prefix.length);
      if (!text.includes(suffix)) {
        throw new Error(`prompt is missing the suffix ${JSON.stringify(suffix)} for secret ${JSON.stringify(name)}`);
      }
    }
    return;
  }
  for (const name of provisioning.names) {
    if (!text.includes(name)) {
      throw new Error(`prompt is missing the full secret name ${JSON.stringify(name)}`);
    }
  }
}

// Marks the request log so a later resume/update can prove it sent no new
// secret PUT and no new replacing deployment PATCH (no duplicated writes).
export function secretMutationMark(stack) {
  return stack.requests.length;
}

export function assertNoSecretMutationsSince(stack, mark) {
  const fresh = stack.requests.slice(mark);
  const puts = fresh.filter((request) => request.service === 'mistral' && request.method === 'PUT' && request.path.startsWith('/v1/secrets/workspaces/'));
  const patches = fresh.filter((request) => request.service === 'mistral' && request.method === 'PATCH' && /^\/v1\/workflows\/deployments\//.test(request.path));
  if (puts.length !== 0 || patches.length !== 0) {
    throw new Error(`resume/update duplicated secret mutations: ${puts.length} PUT(s) and ${patches.length} deployment PATCH(es) after the mark`);
  }
}

// Ordering proof from the request log: every secret mutation must be
// preceded by a FRESH deployment read (GET /v1/workflows/deployments list or
// detail) that postdates the GitHub App creation, so the engine re-verifies
// the stable deployment ID, the confirmed workspace and the active worker
// immediately before the PUT queue and again before the replacing PATCH —
// never from a stale earlier read.
export function assertFreshDeploymentReadsBeforeMutations(stack) {
  const requests = stack.requests;
  const isDeploymentRead = (request) => request.service === 'mistral' && request.method === 'GET' && /^\/v1\/workflows\/deployments(\/|$)/.test(request.path);
  const putIndexes = requests
    .map((request, index) => ({ request, index }))
    .filter(({ request }) => request.service === 'mistral' && request.method === 'PUT' && request.path.startsWith('/v1/secrets/workspaces/'))
    .map(({ index }) => index);
  if (putIndexes.length === 0) throw new Error('no workspace-secret PUT observed; freshness ordering cannot be verified');
  const firstPut = putIndexes[0];
  const lastPut = putIndexes[putIndexes.length - 1];
  const patchIndex = requests.findIndex((request) => request.service === 'mistral' && request.method === 'PATCH' && /^\/v1\/workflows\/deployments\//.test(request.path));
  if (patchIndex === -1) throw new Error('no deployment binding PATCH observed; freshness ordering cannot be verified');
  const appConversion = requests.findIndex((request) => request.service === 'github' && request.method === 'POST' && /^\/app-manifests\//.test(request.path));
  if (appConversion === -1) throw new Error('no GitHub App conversion observed; freshness ordering cannot be verified');
  const freshBeforePut = requests.some((request, index) => index > appConversion && index < firstPut && isDeploymentRead(request));
  if (!freshBeforePut) {
    throw new Error('no fresh deployment read (GET /v1/workflows/deployments...) after the App creation and before the first secret PUT');
  }
  const freshBeforePatch = requests.some((request, index) => index > lastPut && index < patchIndex && isDeploymentRead(request));
  if (!freshBeforePatch) {
    throw new Error('no fresh deployment read between the last secret PUT and the replacing binding PATCH — the engine must re-verify the stable deployment ID, workspace and active worker immediately before the PATCH');
  }
}

// Credential containment across the whole request log: the GitHub App client
// secret is never sent anywhere; the webhook signing secret travels only in
// the two requests that legitimately share it (Mistral webhook creation and
// the GitHub App hook-config PATCH that points the App webhook at Mistral
// with the same signing secret); the PEM travels only in its own
// workspace-secret PUT; the provisioning key is only a Mistral Bearer token
// (assertProvisioningKeyContained covers headers and bodies).
export function assertSecretLeakFree(stack) {
  for (const request of stack.requests) {
    if (request.body.includes(FAKE.clientSecret) || request.authorization.includes(FAKE.clientSecret)) {
      throw new Error(`${request.service} ${request.method} ${request.path} received the GitHub App client secret`);
    }
    if (request.body.includes(FAKE.webhookSecret)) {
      const isWebhookCreation = request.service === 'mistral' && request.method === 'POST' && request.path === '/v1/webhooks';
      const isHookConfig = request.service === 'github' && request.method === 'PATCH' && request.path === '/app/hook/config';
      if (!isWebhookCreation && !isHookConfig) {
        throw new Error(`${request.service} ${request.method} ${request.path} body contains the webhook signing secret outside webhook creation and hook configuration`);
      }
    }
    if (request.body.includes(stack.pem)) {
      const isOwnPut = request.service === 'mistral' && request.method === 'PUT' &&
        /^\/v1\/secrets\/workspaces\/[^/]+\/mistral-review-[0-9a-f]{32}-github-app-private-key$/.test(request.path);
      if (!isOwnPut) throw new Error(`${request.service} ${request.method} ${request.path} body contains the GitHub App private key outside its own workspace-secret PUT`);
    }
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
  // Credentials live in vault-credentials.json (file backend) as a flat
  // map of installation-scoped keys to secret values. The legacy
  // credentials.json must NOT exist.
  const legacyPath = path.join(home, 'credentials.json');
  if (fs.existsSync(legacyPath)) {
    throw new Error('legacy credentials.json must not exist after vault-backed setup');
  }
  const vaultPath = path.join(home, 'vault-credentials.json');
  const vaultRaw = fs.readFileSync(vaultPath, 'utf8');
  const vault = JSON.parse(vaultRaw);
  // Assert the EXACT expected key set: exactly 3 entries, all sharing one
  // installation scope prefix, with the expected field suffixes. An extra
  // copy of a secret under another key must not be hideable.
  const vaultKeys = Object.keys(vault);
  if (vaultKeys.length !== 3) {
    throw new Error(`vault must have exactly 3 entries, got ${vaultKeys.length}: ${vaultKeys.join(', ')}`);
  }
  const prefixes = new Set(vaultKeys.map((k) => k.split('/').slice(0, 2).join('/')));
  if (prefixes.size !== 1) {
    throw new Error(`vault entries must share one installation scope, got: ${[...prefixes].join(', ')}`);
  }
  const prefix = [...prefixes][0];
  // The vault scope prefix must match the installation ID recorded in
  // state.json — this catches a mismatched or copied state directory where
  // the vault entries belong to a different installation.
  const stateForScope = readState(home);
  const recordedInstallationId = stateForScope.config?.credentialsInstallationId;
  if (recordedInstallationId && prefix !== `mistral-review/${recordedInstallationId}`) {
    throw new Error(`vault scope prefix ${prefix} does not match state.json installation ID ${recordedInstallationId}`);
  }
  const expectedKeys = new Set([
    `${prefix}/github-app-pem`,
    `${prefix}/github-app-client-secret`,
    `${prefix}/github-app-webhook-secret`,
  ]);
  for (const k of vaultKeys) {
    if (!expectedKeys.has(k)) throw new Error(`unexpected vault key: ${k}`);
  }
  // Assert exact fake values for each expected key.
  if (vault[`${prefix}/github-app-client-secret`] !== FAKE.clientSecret ||
      vault[`${prefix}/github-app-webhook-secret`] !== FAKE.webhookSecret ||
      vault[`${prefix}/github-app-pem`] !== stack.pem) {
    throw new Error('vault does not contain exactly the generated fake GitHub credentials');
  }
  // Scan a SANITIZED representation of the vault for every OTHER sensitive
  // value (especially FAKE.mistralKey, which must never be persisted). The
  // three expected GitHub App secret values are replaced with a placeholder
  // before scanning; any other sensitive value leaks are caught here.
  // Both raw AND JSON-escaped forms are redacted: the vault file is JSON,
  // so the PEM's newlines appear as literal backslash-n in the raw text.
  const escapeJson = (v) => JSON.stringify(v).slice(1, -1);
  let sanitizedVault = vaultRaw;
  for (const [raw, label] of [[FAKE.clientSecret, 'CLIENT-SECRET'], [FAKE.webhookSecret, 'WEBHOOK-SECRET'], [stack.pem, 'PEM']]) {
    sanitizedVault = sanitizedVault.split(raw).join(`[REDACTED-${label}]`);
    sanitizedVault = sanitizedVault.split(escapeJson(raw)).join(`[REDACTED-${label}-ESCAPED]`);
  }
  assertNoSensitiveText(sanitizedVault, stack, 'vault-credentials.json (sanitized)');
  if (stack.runtime.goos !== 'windows') {
    for (const [filename, mode] of [[vaultPath, 0o600], [statePath, 0o600], [home, 0o700]]) {
      const actual = fs.statSync(filename).mode & 0o777;
      if (actual !== mode) throw new Error(`unexpected permissions on ${path.basename(filename)}: ${actual.toString(8)}`);
    }
  }
  // Guard: ensure all path variables used in the scan are defined strings.
  // An undefined path would cause a ReferenceError deep in the suite; fail
  // fast here with a clear message instead.
  for (const [name, value] of [['vaultPath', vaultPath], ['statePath', statePath], ['legacyPath', legacyPath], ['home', home]]) {
    if (typeof value !== 'string' || value.length === 0) {
      throw new Error(`assertLocalSecurity: ${name} is undefined or empty — fix the helper before running the full suite`);
    }
  }
  for (const filename of filesBelow(home)) {
    // The vault file is scanned above in sanitized form (expected secret
    // values replaced, everything else checked). Skip the raw file here to
    // avoid double-scanning; the sanitized scan is strictly stronger.
    // The legacy credentials.json is NOT skipped: it must not exist (checked
    // above), and if it somehow does, its contents are scanned raw.
    if (filename === vaultPath) continue;
    // The state file was checked above; this also covers downloaded and
    // extracted worker archives and any accidental additional persistence.
    assertNoSensitiveText(fs.readFileSync(filename), stack, `persisted file ${path.relative(home, filename)}`);
  }
  assertProvisioningKeyContained(stack);
  assertSecretLeakFree(stack);
  // Success journeys REQUIRE the automatic workspace-secret writes: exact
  // per-install names, byte-exact multiline PEM, preserved unrelated
  // bindings and consistent persisted metadata. This throws when the engine
  // still falls back to the manual Studio flow.
  assertAutomaticSecretProvisioning(stack, home);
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

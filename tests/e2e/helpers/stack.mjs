import { createHash, generateKeyPairSync } from 'node:crypto';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { tarGz } from '../scripts/archives.mjs';
import { readRuntime } from '../scripts/prepare.mjs';

export const FAKE = Object.freeze({
  mistralKey: 'E2E_FAKE_MISTRAL_PROVISIONING_KEY',
  clientId: 'E2E_FAKE_GITHUB_CLIENT_ID',
  clientSecret: 'E2E_FAKE_GITHUB_CLIENT_SECRET',
  webhookSecret: 'E2E_FAKE_GITHUB_WEBHOOK_SECRET',
  manifestCode: 'e2e-manifest-code',
  owner: 'octocat',
  repository: 'octocat/hello',
  deploymentName: 'mistral-review-worker',
  organization: 'E2E Org',
  workspace: 'E2E Workspace',
  organizationId: 'org-e2e',
  workspaceId: 'ws-e2e'
});

const defaultControl = Object.freeze({
  organization: FAKE.organization,
  workspace: FAKE.workspace,
  organizationId: FAKE.organizationId,
  workspaceId: FAKE.workspaceId,
  deploymentName: FAKE.deploymentName,
  whoamiJson: JSON.stringify({ signedIn: true, expired: false, apiKeySet: false }),
  deployExitCode: 0,
  deployDelayMs: 0,
  writeBeforeDelay: false,
  deployStdout: '',
  deployStderr: ''
});

async function listen(server) {
  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', resolve);
  });
  return `http://127.0.0.1:${server.address().port}`;
}

async function bodyOf(req) {
  const chunks = [];
  let size = 0;
  for await (const chunk of req) {
    size += chunk.length;
    if (size > 4 * 1024 * 1024) throw new Error('fake service request body too large');
    chunks.push(chunk);
  }
  return Buffer.concat(chunks).toString('utf8');
}

function json(res, status, value) {
  const data = JSON.stringify(value);
  res.writeHead(status, { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(data) });
  res.end(data);
}

function workerArchive(version) {
  const manifest = `${JSON.stringify({
    schemaVersion: 4,
    kind: 'app',
    name: 'mistral-review',
    modules: [{ type: 'app', name: 'worker', path: 'apps/worker' }]
  }, null, 2)}\n`;
  return tarGz([
    { name: 'mistral.json', data: manifest },
    { name: 'apps/worker/main.py', data: `# synthetic e2e worker ${version}\nprint('worker')\n` },
    { name: 'README.md', data: `Synthetic worker ${version}; no credentials.\n` }
  ]);
}

function workerRelease(version) {
  const asset = `mistral-review-workflow_${version}.tar.gz`;
  return {
    tag_name: `v${version}`,
    name: `v${version}`,
    draft: false,
    prerelease: false,
    published_at: '2024-01-01T00:00:00Z',
    body: version === '0.1.0' ? '' : 'minimum-cli-version: 0.1.0',
    assets: [{ name: asset }, { name: 'checksums.txt' }]
  };
}

export class FakeStack {
  constructor(runtime, root) {
    this.runtime = runtime;
    this.root = root;
    this.home = path.join(root, 'home');
    this.tmp = path.join(root, 'tmp');
    this.stubDir = path.join(root, 'bin');
    this.controlPath = path.join(root, 'control.json');
    this.requests = [];
    this.servers = [];
    this.events = [];
    this.mistralFailureStatus = 0;
    this.deployments = new Map();
    // Status-aware logs of the automatic workspace-secret flow. Every PUT
    // attempt and every replacing deployment PATCH is recorded with the
    // status the fake returned, so tests can require real writes, detect
    // duplicates and inject definite (4xx) or uncertain (5xx) failures.
    this.secretPutLog = [];
    this.bindingPatchLog = [];
    this.workspaceSecrets = new Map();
    this.secretPutFailure = null;
    this.bindingPatchFailure = null;
    // Bindings seeded into the fake deployment before the installer first
    // reads it (collision and preservation fixtures).
    this.deploymentSeedBindings = [];
    this.unrelatedBinding = Object.freeze({
      env_var_name: 'UNRELATED_E2E',
      reference: 'secret:workspace:unrelated',
      unknown_field: { preserve: true }
    });
    this.hookConfig = { url: 'https://example.com/github/webhook', content_type: 'json', insecure_ssl: '0' };
    // Worker activity of the fake deployment, served coherently by BOTH the
    // deployments list and the deployment detail endpoints through the
    // documented fields: is_active, worker_count, active_worker_count,
    // managed.status.phase and managed.stopped. The follow-up engine
    // contract verifies a fresh deployment ID + workspace and an actual
    // active worker before any secret PUT/PATCH; flipping this to false
    // serves a registered-but-stale worker (worker_count=1,
    // active_worker_count=0, is_active=false) that must make those journeys
    // refuse before any mutation.
    this.deploymentActive = true;
    this.webhookURL = 'https://hooks.e2e.invalid/wh-1';
    this.releaseAssets = new Map();
    const { privateKey } = generateKeyPairSync('rsa', {
      modulusLength: 2048,
      publicKeyEncoding: { type: 'pkcs1', format: 'pem' },
      privateKeyEncoding: { type: 'pkcs1', format: 'pem' }
    });
    this.pem = privateKey;
  }

  async start() {
    fs.mkdirSync(this.tmp, { recursive: true, mode: 0o700 });
    fs.mkdirSync(this.stubDir, { recursive: true, mode: 0o700 });
    fs.chmodSync(this.root, 0o700);
    const stubName = this.runtime.goos === 'windows' ? 'mistral.exe' : 'mistral';
    fs.copyFileSync(this.runtime.stubBinary, path.join(this.stubDir, stubName));
    fs.chmodSync(path.join(this.stubDir, stubName), 0o755);
    this.writeControl({});

    for (const version of ['0.1.0', '0.1.1']) {
      const asset = `mistral-review-workflow_${version}.tar.gz`;
      const archive = workerArchive(version);
      const checksum = createHash('sha256').update(archive).digest('hex');
      this.releaseAssets.set(`/worker/v${version}/${asset}`, archive);
      this.releaseAssets.set(`/worker/v${version}/checksums.txt`, Buffer.from(`${checksum}  ${asset}\n`));
    }

    this.githubOrigin = await listen(this.makeServer('github', (req, res, body, url) => this.handleGitHub(req, res, body, url)));
    this.mistralOrigin = await listen(this.makeServer('mistral', (req, res, body, url) => this.handleMistral(req, res, body, url)));
    this.releaseOrigin = await listen(this.makeServer('release', (req, res, _body, url) => {
      const asset = this.releaseAssets.get(url.pathname);
      if (!asset || req.method !== 'GET') {
        json(res, 404, { error: 'not found' });
        return;
      }
      res.writeHead(200, { 'Content-Type': 'application/octet-stream', 'Content-Length': asset.length });
      res.end(asset);
    }));
    return this;
  }

  makeServer(service, handler) {
    const server = http.createServer(async (req, res) => {
      try {
        const body = await bodyOf(req);
        const url = new URL(req.url, 'http://127.0.0.1');
        // Authorization is kept only in this in-memory fake for leak
        // assertions. It is never included in test failure output.
        this.requests.push({ service, method: req.method, path: url.pathname, query: url.searchParams, body, authorization: req.headers.authorization ?? '' });
        await handler(req, res, body, url);
      } catch {
        if (!res.headersSent) json(res, 400, { error: 'bad fake request' });
        else res.end();
      }
    });
    if (service === 'github') this.githubServer = server;
    if (service === 'mistral') this.mistralServer = server;
    if (service === 'release') this.releaseServer = server;
    this.servers.push(server);
    return server;
  }

  handleGitHub(req, res, body, url) {
    const tagMatch = url.pathname.match(/^\/repos\/mistral-review\/workflow\/releases\/tags\/v(\d+\.\d+\.\d+)$/);
    if (req.method === 'GET' && tagMatch && ['0.1.0', '0.1.1'].includes(tagMatch[1])) {
      json(res, 200, workerRelease(tagMatch[1]));
      return;
    }
    if (req.method === 'GET' && url.pathname === '/repos/mistral-review/workflow/releases') {
      json(res, 200, ['0.1.1', '0.1.0'].map((version) => workerRelease(version)));
      return;
    }
    if (req.method === 'POST' && /^\/app-manifests\/[^/]+\/conversions$/.test(url.pathname)) {
      json(res, 201, {
        id: 42,
        slug: 'my-app',
        client_id: FAKE.clientId,
        client_secret: FAKE.clientSecret,
        webhook_secret: FAKE.webhookSecret,
        pem: this.pem
      });
      return;
    }
    if (url.pathname === '/app/hook/config' && req.method === 'PATCH') {
      const parsed = JSON.parse(body || '{}');
      this.hookConfig = { url: parsed.url, content_type: parsed.content_type, insecure_ssl: parsed.insecure_ssl };
      json(res, 200, {});
      return;
    }
    if (url.pathname === '/app/hook/config' && req.method === 'GET') {
      json(res, 200, { ...this.hookConfig, secret: '********' });
      return;
    }
    if (url.pathname === '/app/installations' && req.method === 'GET') {
      json(res, 200, [{ id: 7, account: { login: FAKE.owner }, repository_selection: 'selected' }]);
      return;
    }
    json(res, 404, { error: 'unexpected fake GitHub request' });
  }

  // Wire-format builders aligned with the public OpenAPI schema at
  // https://docs.mistral.ai/openapi.yaml. Only documented fields are served:
  // no `active` alias, no top-level `status` string, no `workspace_id` on
  // individual deployment items (it lives only on the list envelope), and
  // bindings/status/stopped live under `managed.*`.
  //
  // Activity model (coherent across list, detail and managed status):
  //   - active:   is_active=true,  worker_count=1, active_worker_count=1,
  //               managed.status.phase="active",  managed.stopped=false
  //   - inactive: is_active=false, worker_count=1, active_worker_count=0,
  //               managed.status.phase="inactive", managed.stopped=false
  //     (a registered worker whose heartbeat is stale — NOT a fresh
  //     zero-worker deployment awaiting initial provisioning, which would
  //     have worker_count=0 and active_worker_count=0)

  // ManagedDeploymentResponse — served inside `managed` on list/detail and
  // as the direct response body of POST/PATCH /v1/workflows/deployments.
  managedDeploymentView(deployment) {
    const active = this.deploymentActive;
    return {
      service_id: `svc-${deployment.id}`,
      name: deployment.name,
      spec: {
        github_url: '',
        type: 'workflows_worker',
        repository_url: null,
        revision: null,
        archive_id: null,
        image: null,
        registry_secret: null,
        build_directory: null,
        dockerfile_path: null,
        skip_submodules: null,
        secrets: deployment.bindings.map((binding) => JSON.parse(JSON.stringify(binding))),
        backend_spec: { type: 'mistral_cloud', build_directory: null, dockerfile_path: null, secrets: null },
        restarted_at: null,
        commit: null,
        requested_roles: null
      },
      resources: { replicas: 1 },
      status: {
        phase: active ? 'active' : 'inactive',
        available_replicas: active ? 1 : 0,
        ready_replicas: active ? 1 : 0,
        endpoint: null,
        message: null,
        last_seen: deployment.updated_at,
        deployed_revision: null,
        generation: null,
        last_phase_changed_at: null,
        build_state: null
      },
      created_at: deployment.created_at,
      updated_at: deployment.updated_at,
      stopped: false,
      rollout_status: null,
      created_by: null,
      updated_by: null,
      deployed_by: null,
      deployed_at: null,
      is_hardened: false,
      runtime_credential_id: null,
      runtime_principal_type: null
    };
  }

  // DeploymentResponse — one item of the deployments list. NO workspace_id
  // (that is only on the DeploymentListResponse envelope), NO top-level
  // status string, NO `active` alias.
  deploymentListView(deployment) {
    const active = this.deploymentActive;
    return {
      id: deployment.id,
      name: deployment.name,
      is_active: active,
      is_hardened: false,
      created_at: deployment.created_at,
      last_heartbeat: deployment.updated_at,
      updated_at: deployment.updated_at,
      owner: null,
      worker_count: 1,
      active_worker_count: active ? 1 : 0,
      locations: ['managed'],
      managed: this.managedDeploymentView(deployment)
    };
  }

  // DeploymentDetailResponse — DeploymentResponse plus the workers array.
  deploymentDetailView(deployment) {
    const active = this.deploymentActive;
    return {
      ...this.deploymentListView(deployment),
      workers: [
        {
          name: `${deployment.name}-worker-1`,
          created_at: deployment.created_at,
          last_heartbeat: deployment.updated_at,
          updated_at: deployment.updated_at,
          is_active: active,
          location: { location_type: 'managed', k8s_cluster: null, k8s_namespace: null }
        }
      ]
    };
  }

  findDeployment(nameOrID) {
    return this.deployments.get(nameOrID) ?? [...this.deployments.values()].find((deployment) => deployment.id === nameOrID) ?? null;
  }

  ensureDeploymentFromStub() {
    for (const call of this.calls()) {
      if (call.args?.[0] !== 'apps' || call.args?.[1] !== 'deploy') continue;
      try {
        const manifest = JSON.parse(fs.readFileSync(path.join(call.cwd, 'mistral.json'), 'utf8'));
        const block = manifest.deployment;
        if (!block?.organizationId || !block?.workspaceId) continue;
        const name = block.workflow || FAKE.deploymentName;
        if (!this.deployments.has(name)) {
          this.deployments.set(name, {
            id: `dep-e2e-${name}`,
            name,
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
            bindings: [
              ...this.deploymentSeedBindings.map((binding) => JSON.parse(JSON.stringify(binding))),
              JSON.parse(JSON.stringify(this.unrelatedBinding))
            ]
          });
        }
      } catch {
        // A failed or not-yet-written deploy has no observable deployment.
      }
    }
  }

  handleMistral(req, res, body, url) {
    if (this.mistralFailureStatus && url.pathname === '/v1/workflows/deployments') {
      json(res, this.mistralFailureStatus, { error: 'synthetic authentication or permission failure' });
      return;
    }
    this.ensureDeploymentFromStub();
    if (url.pathname === '/v1/webhooks' && req.method === 'POST') {
      // Webhook response per the public OpenAPI schema.
      const parsed = JSON.parse(body || '{}');
      json(res, 201, {
        id: 'wh-1',
        creator_id: 'user-e2e',
        creator_type: 'user',
        organization_id: FAKE.organizationId,
        workspace_id: FAKE.workspaceId,
        owner_type: 'workspace',
        provider: 'github',
        name: parsed.name || 'e2e-webhook',
        description: null,
        url: this.webhookURL,
        http_method: 'POST',
        url_verified: null,
        url_verification_token: null,
        signature_hash_algorithm: 'sha256',
        signature_header_name: 'X-Hub-Signature-256',
        validity_period_second: null,
        signature_extractor_regex: null,
        timestamp_extractor_regex: null,
        signature_payload_pattern: null,
        signature_encoding: 'hex',
        success_status_code: null,
        event_type_path: null,
        event_type_pattern: null,
        event_id_pattern: null,
        timestamp_pattern: null,
        expires_at: null,
        created_at: '2026-01-01T00:00:00Z',
        updated_at: '2026-01-01T00:00:00Z'
      });
      return;
    }
    if (url.pathname === '/v1/triggers' && req.method === 'POST') {
      // Trigger response per the public OpenAPI schema.
      const parsed = JSON.parse(body || '{}');
      json(res, 201, {
        id: 'tr-1',
        creator_id: 'user-e2e',
        creator_type: 'user',
        workspace_id: FAKE.workspaceId,
        organization_id: FAKE.organizationId,
        customer_id: 'customer-e2e',
        owner_type: 'workspace',
        event_source: {
          id: 'wh-1',
          creator_id: 'user-e2e',
          creator_type: 'user',
          organization_id: FAKE.organizationId,
          workspace_id: FAKE.workspaceId,
          owner_type: 'workspace',
          provider: 'github',
          name: 'e2e-webhook',
          description: null,
          url: this.webhookURL,
          http_method: 'POST',
          url_verified: null,
          url_verification_token: null,
          signature_hash_algorithm: 'sha256',
          signature_header_name: 'X-Hub-Signature-256',
          validity_period_second: null,
          signature_extractor_regex: null,
          timestamp_extractor_regex: null,
          signature_payload_pattern: null,
          signature_encoding: 'hex',
          success_status_code: null,
          event_type_path: null,
          event_type_pattern: null,
          event_id_pattern: null,
          timestamp_pattern: null,
          expires_at: null,
          created_at: '2026-01-01T00:00:00Z',
          updated_at: '2026-01-01T00:00:00Z'
        },
        handler: 'workflows',
        action: { primitive_id: parsed.action?.primitive_id ?? FAKE.deploymentName, type: 'start_workflow' },
        filters: null,
        title: parsed.title || 'e2e-trigger',
        description: null,
        metadata: {},
        state: 'active',
        deactivated_at: null
      });
      return;
    }
    const eventsMatch = url.pathname.match(/^\/v1\/triggers\/([^/]+)\/events$/);
    if (eventsMatch && req.method === 'GET') {
      // TriggerEventList per the public OpenAPI schema: { data: [...] }.
      json(res, 200, { data: this.events });
      return;
    }
    if (url.pathname === '/v1/workflows/deployments' && req.method === 'GET') {
      // DeploymentListResponse: workspace_id is ONLY on this envelope, never
      // on individual DeploymentResponse items.
      json(res, 200, {
        deployments: [...this.deployments.values()].map((deployment) => this.deploymentListView(deployment)),
        next_cursor: null,
        workspace_id: FAKE.workspaceId
      });
      return;
    }
    if (url.pathname === '/v1/workflows/deployments' && req.method === 'POST') {
      // CreateDeploymentRequest -> 202 + ManagedDeploymentResponse.
      const parsed = JSON.parse(body || '{}');
      const name = parsed.name || FAKE.deploymentName;
      const deployment = {
        id: `dep-e2e-${name}`,
        name,
        created_at: '2026-01-01T00:00:00Z',
        updated_at: '2026-01-01T00:00:00Z',
        bindings: Array.isArray(parsed.spec?.secrets) ? parsed.spec.secrets.map((binding) => JSON.parse(JSON.stringify(binding))) : []
      };
      this.deployments.set(name, deployment);
      json(res, 202, this.managedDeploymentView(deployment));
      return;
    }
    const deploymentMatch = url.pathname.match(/^\/v1\/workflows\/deployments\/(.+)$/);
    if (deploymentMatch) {
      // The detail endpoint answers by exact name OR by stable ID so a fresh
      // identity verification can read the deployment either way.
      const deployment = this.findDeployment(decodeURIComponent(deploymentMatch[1]));
      if (!deployment) {
        json(res, 404, { error: 'deployment not found' });
        return;
      }
      if (req.method === 'GET') {
        // DeploymentDetailResponse per the public OpenAPI schema.
        json(res, 200, this.deploymentDetailView(deployment));
        return;
      }
      if (req.method === 'PATCH') {
        // UpdateDeploymentRequest { spec: { secrets: [...] } } -> 202 +
        // ManagedDeploymentResponse. The request keeps spec.secrets at the
        // top level of the spec object, as documented.
        const failure = this.bindingPatchFailure;
        if (failure && (failure.times === undefined || failure.times > 0)) {
          if (failure.times !== undefined) failure.times -= 1;
          this.bindingPatchLog.push({ deployment: deployment.name, body, status: failure.status });
          json(res, failure.status, { error: 'synthetic binding PATCH failure' });
          return;
        }
        const parsed = JSON.parse(body || '{}');
        if (Array.isArray(parsed.spec?.secrets)) {
          deployment.bindings = parsed.spec.secrets.map((binding) => JSON.parse(JSON.stringify(binding)));
        }
        deployment.updated_at = '2026-01-01T00:00:01Z';
        this.bindingPatchLog.push({ deployment: deployment.name, body, status: 202 });
        json(res, 202, this.managedDeploymentView(deployment));
        return;
      }
    }
    const secretMatch = url.pathname.match(/^\/v1\/secrets\/workspaces\/([^/]+)\/(.+)$/);
    if (secretMatch && req.method === 'PUT') {
      // Documented at https://docs.mistral.ai/studio/deployments/managed/workflows/deploy-paths
      // Request body is exactly {"value": "..."}. The response schema is not
      // documented; the client drains the body without parsing it.
      const workspaceId = decodeURIComponent(secretMatch[1]);
      const name = decodeURIComponent(secretMatch[2]);
      const failure = this.secretPutFailure;
      if (failure && (failure.times === undefined || failure.times > 0) && (!failure.names || failure.names.includes(name))) {
        if (failure.times !== undefined) failure.times -= 1;
        this.secretPutLog.push({ workspaceId, name, body, status: failure.status });
        json(res, failure.status, { error: 'synthetic workspace secret write failure' });
        return;
      }
      const entry = this.workspaceSecrets.get(name) ?? { workspaceId, value: null, count: 0 };
      entry.count += 1;
      try {
        entry.value = JSON.parse(body).value;
      } catch {
        entry.value = null;
      }
      this.workspaceSecrets.set(name, entry);
      this.secretPutLog.push({ workspaceId, name, body, status: 201 });
      json(res, 201, { workspace_id: workspaceId, name, version: entry.count });
      return;
    }
    if (url.pathname === '/v1/users/me' && req.method === 'GET') {
      // UserIdentity per the public OpenAPI schema.
      json(res, 200, {
        id: 'user-e2e',
        email: null,
        first_name: null,
        last_name: null,
        workspace: { id: FAKE.workspaceId, name: FAKE.workspace },
        organization: { id: FAKE.organizationId, name: FAKE.organization },
        api_key: null
      });
      return;
    }
    if (url.pathname === '/v1/whoami' && req.method === 'GET') {
      // WhoamiResponse per the public OpenAPI schema.
      json(res, 200, {
        principal: {
          principal_type: 'user',
          id: 'user-e2e',
          email: null,
          first_name: null,
          last_name: null
        },
        customer_id: 'customer-e2e',
        organization: { id: FAKE.organizationId, name: FAKE.organization, org_tier: null, internal: false, kind: 'S' },
        workspace: { id: FAKE.workspaceId, name: FAKE.workspace }
      });
      return;
    }
    if (url.pathname === '/v1/users/me/workspaces' && req.method === 'GET') {
      // ListWorkspacesResponse per the public OpenAPI schema: { workspaces: [...] }.
      json(res, 200, {
        workspaces: [
          { id: FAKE.workspaceId, name: FAKE.workspace, organization_id: FAKE.organizationId }
        ]
      });
      return;
    }
    json(res, 404, { error: 'unexpected fake Mistral request' });
  }

  writeControl(patch) {
    let current = { ...defaultControl };
    if (fs.existsSync(this.controlPath)) current = { ...current, ...JSON.parse(fs.readFileSync(this.controlPath, 'utf8')) };
    const next = { ...current, ...patch };
    fs.writeFileSync(this.controlPath, `${JSON.stringify(next, null, 2)}\n`, { mode: 0o600 });
  }

  calls() {
    const filename = path.join(this.root, 'calls.jsonl');
    if (!fs.existsSync(filename)) return [];
    return fs.readFileSync(filename, 'utf8').split(/\r?\n/).filter(Boolean).map((line) => JSON.parse(line));
  }

  deployCalls() {
    return this.calls().filter((call) => call.args?.[0] === 'apps' && call.args?.[1] === 'deploy' && call.args.includes('--organization'));
  }

  count(service, method, pathName) {
    return this.requests.filter((request) => request.service === service && request.method === method && (pathName instanceof RegExp ? pathName.test(request.path) : request.path === pathName)).length;
  }

  requestBodies(service, method, pathName) {
    return this.requests.filter((request) => request.service === service && request.method === method && (pathName instanceof RegExp ? pathName.test(request.path) : request.path === pathName)).map((request) => request.body);
  }

  // Successful (2xx) workspace-secret PUTs, in order. Failed attempts stay
  // visible in secretPutLog with their status for failure-journey assertions.
  successfulSecretPuts() {
    return this.secretPutLog.filter((put) => put.status < 400);
  }

  // Successful (2xx) replacing deployment PATCHes, in order.
  successfulBindingPatches() {
    return this.bindingPatchLog.filter((patch) => patch.status < 400);
  }

  commandArgs(home = this.home) {
    return ['--home', home, '--release-base-url', `${this.releaseOrigin}/worker`, '--github-api-url', this.githubOrigin, '--mistral-api-url', this.mistralOrigin];
  }

  childEnv(apiKey = FAKE.mistralKey) {
    const env = {
      PATH: `${this.stubDir}${path.delimiter}${process.env.PATH ?? ''}`,
      HOME: path.join(this.root, 'user-home'),
      USERPROFILE: path.join(this.root, 'user-home'),
      LOCALAPPDATA: path.join(this.root, 'local-app-data'),
      TMPDIR: this.tmp,
      TMP: this.tmp,
      TEMP: this.tmp,
      NO_COLOR: '1',
      MISTRAL_REVIEW_E2E_CONTROL: this.controlPath,
      // E2E tests run headless in CI without a native OS vault. Explicitly
      // opt into the restricted-file backend — the product correctly refuses
      // "auto" when no native vault is available, and tests must select the
      // intended backend rather than failing during setup.
      MISTRAL_REVIEW_CREDENTIALS_BACKEND: 'file'
    };
    if (apiKey !== null) env.MISTRAL_API_KEY = apiKey;
    if (this.runtime.goos === 'windows') {
      env.SYSTEMROOT = process.env.SYSTEMROOT ?? 'C:\\Windows';
      env.COMSPEC = process.env.COMSPEC ?? 'C:\\Windows\\system32\\cmd.exe';
      env.PATHEXT = process.env.PATHEXT ?? '.COM;.EXE;.BAT;.CMD';
    }
    return env;
  }

  sensitiveValues() {
    const raw = [FAKE.mistralKey, FAKE.clientSecret, FAKE.webhookSecret, this.pem];
    // Also include JSON-escaped forms: when a secret is persisted inside a
    // JSON file (state.json, vault-credentials.json), newlines and quotes
    // are escaped (e.g. PEM newlines become literal backslash-n). Without
    // the escaped forms, a PEM leaked into state.json would be undetected.
    const escaped = raw.map((v) => JSON.stringify(v).slice(1, -1));
    return [...raw, ...escaped];
  }

  async close() {
    for (const server of this.servers.filter(Boolean)) {
      server.closeAllConnections?.();
      await new Promise((resolve) => server.close(resolve));
    }
    fs.rmSync(this.root, { recursive: true, force: true });
  }
}

export async function createStack() {
  const runtime = readRuntime();
  const root = fs.mkdtempSync(path.join(runtime.workRoot, 'run-'));
  const stack = new FakeStack(runtime, root);
  try {
    return await stack.start();
  } catch (error) {
    await stack.close();
    throw error;
  }
}

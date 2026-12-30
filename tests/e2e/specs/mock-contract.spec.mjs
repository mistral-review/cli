import { test, expect } from '@playwright/test';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { FakeStack, FAKE } from '../helpers/stack.mjs';

// Wire-format contract tests for the fake Mistral API. These tests make
// direct HTTP calls to the loopback mock and validate that responses match
// the public OpenAPI schema at https://docs.mistral.ai/openapi.yaml — not
// the Go implementation. They construct FakeStack directly, without the
// prepared e2e runtime (no Go build, no installer, no stub binary), and each
// test runs in its own temporary directory that is removed afterwards.
//
// Covered contracts:
//   - DeploymentListResponse: workspace_id ONLY on the envelope, never on items
//   - DeploymentResponse: is_active, worker_count, active_worker_count,
//     managed.{spec.secrets, status, stopped}; NO `active` alias, NO top-level
//     `status` string, NO top-level `spec`
//   - DeploymentDetailResponse: DeploymentResponse + workers array
//   - ManagedDeploymentResponse: returned by POST (202) and PATCH (202)
//   - UpdateDeploymentRequest: PATCH body keeps { spec: { secrets: [...] } }
//   - TriggerEventList: { data: [...] } with received_at/submitted_at/triggered_at
//   - Webhook / Trigger create responses carry documented required fields
//   - UserIdentity / WhoamiResponse / ListWorkspacesResponse shapes
//   - Secret PUT request is exactly { "value": "..." }
//   - Lost identity (404) and recreated deployment (new stable ID) scenarios

// Build a FakeStack with only the Mistral HTTP server listening — no stub
// binary, no release server, no control file. The constructor only needs
// `runtime` for start()'s stub copy, which these tests never call. Each
// stack lives in its own mkdtemp directory under the OS temp dir, removed by
// stack.close() in the test's finally block (and here if listen fails).
async function createIsolatedStack() {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'mock-contract-'));
  // Use the GOOS-style names the rest of the harness uses ('windows', not
  // 'win32') so runtime.goos stays correct on Windows.
  const goos = process.platform === 'win32' ? 'windows' : process.platform;
  const stack = new FakeStack({ goos, stubBinary: '' }, root);
  try {
    stack.mistralOrigin = await new Promise((resolve, reject) => {
      const server = stack.makeServer('mistral', (req, res, body, url) => stack.handleMistral(req, res, body, url));
      server.once('error', reject);
      server.listen(0, '127.0.0.1', () => resolve(`http://127.0.0.1:${server.address().port}`));
    });
  } catch (error) {
    await stack.close();
    throw error;
  }
  return stack;
}

async function getJSON(url, options = {}) {
  const response = await fetch(url, {
    ...options,
    headers: { Authorization: `Bearer ${FAKE.mistralKey}`, Accept: 'application/json', ...options.headers }
  });
  return { status: response.status, body: await response.json() };
}

function seedDeployment(stack, name = FAKE.deploymentName, id = `dep-e2e-${name}`, bindings = null) {
  stack.deployments.set(name, {
    id,
    name,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    bindings: bindings ?? [JSON.parse(JSON.stringify(stack.unrelatedBinding))]
  });
}

test('deployments list serves DeploymentListResponse with workspace_id only on the envelope', async () => {
  const stack = await createIsolatedStack();
  try {
    seedDeployment(stack);

    const { status, body } = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments`);
    expect(status).toBe(200);

    // Envelope: DeploymentListResponse requires deployments, next_cursor, workspace_id.
    expect(body).toHaveProperty('deployments');
    expect(body).toHaveProperty('next_cursor');
    expect(body).toHaveProperty('workspace_id', FAKE.workspaceId);
    expect(Array.isArray(body.deployments)).toBe(true);
    expect(body.deployments.length).toBe(1);

    const item = body.deployments[0];

    // DeploymentResponse required fields.
    expect(item).toHaveProperty('id');
    expect(item).toHaveProperty('name');
    expect(item).toHaveProperty('is_active');
    expect(item).toHaveProperty('created_at');
    expect(item).toHaveProperty('last_heartbeat');
    expect(item).toHaveProperty('updated_at');

    // Documented activity fields.
    expect(item).toHaveProperty('worker_count');
    expect(item).toHaveProperty('active_worker_count');
    expect(typeof item.is_active).toBe('boolean');
    expect(typeof item.worker_count).toBe('number');
    expect(typeof item.active_worker_count).toBe('number');

    // workspace_id must NOT appear on individual items — only on the envelope.
    expect(item).not.toHaveProperty('workspace_id');
    expect(item).not.toHaveProperty('workspaceId');
    expect(item).not.toHaveProperty('organization_id');

    // No undocumented aliases on the wire.
    expect(item).not.toHaveProperty('active');
    expect(item).not.toHaveProperty('isActive');
    expect(item).not.toHaveProperty('status');
    expect(item).not.toHaveProperty('spec');

    // managed must be a ManagedDeploymentResponse.
    expect(item).toHaveProperty('managed');
    const managed = item.managed;
    expect(managed).toHaveProperty('service_id');
    expect(managed).toHaveProperty('name');
    expect(managed).toHaveProperty('spec');
    expect(managed).toHaveProperty('resources');
    expect(managed).toHaveProperty('status');
    expect(managed).toHaveProperty('created_at');
    expect(managed).toHaveProperty('updated_at');
    expect(managed).toHaveProperty('stopped');

    // managed.spec.secrets carries the bindings (DeploymentSecretBinding list).
    expect(managed.spec).toHaveProperty('secrets');
    expect(Array.isArray(managed.spec.secrets)).toBe(true);
    for (const binding of managed.spec.secrets) {
      expect(binding).toHaveProperty('env_var_name');
      expect(binding).toHaveProperty('reference');
    }

    // managed.status is a DeploymentObservedState object, not a string.
    expect(typeof managed.status).toBe('object');
    expect(managed.status).toHaveProperty('phase');
    expect(managed.status).toHaveProperty('available_replicas');
    expect(managed.status).toHaveProperty('ready_replicas');

    // managed.stopped is a boolean.
    expect(typeof managed.stopped).toBe('boolean');

    // Coherent activity: active deployment has is_active=true and matching counts.
    expect(item.is_active).toBe(true);
    expect(item.worker_count).toBe(1);
    expect(item.active_worker_count).toBe(1);
    expect(managed.status.phase).toBe('active');
    expect(managed.stopped).toBe(false);
  } finally {
    await stack.close();
  }
});

test('deployment detail serves DeploymentDetailResponse with workers array', async () => {
  const stack = await createIsolatedStack();
  try {
    seedDeployment(stack);

    const { status, body } = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments/${FAKE.deploymentName}`);
    expect(status).toBe(200);

    // DeploymentDetailResponse = DeploymentResponse + workers.
    expect(body).toHaveProperty('id');
    expect(body).toHaveProperty('name');
    expect(body).toHaveProperty('is_active');
    expect(body).toHaveProperty('managed');
    expect(body).toHaveProperty('workers');
    expect(Array.isArray(body.workers)).toBe(true);
    expect(body.workers.length).toBeGreaterThan(0);

    // DeploymentWorkerResponse required fields.
    for (const worker of body.workers) {
      expect(worker).toHaveProperty('name');
      expect(worker).toHaveProperty('created_at');
      expect(worker).toHaveProperty('last_heartbeat');
      expect(worker).toHaveProperty('updated_at');
      expect(worker).toHaveProperty('is_active');
    }

    // Same prohibitions as the list item.
    expect(body).not.toHaveProperty('workspace_id');
    expect(body).not.toHaveProperty('active');
    expect(body).not.toHaveProperty('status');
    expect(body).not.toHaveProperty('spec');

    // managed.spec.secrets is present on detail too.
    expect(body.managed.spec).toHaveProperty('secrets');
    expect(Array.isArray(body.managed.spec.secrets)).toBe(true);
  } finally {
    await stack.close();
  }
});

test('inactive deployment serves coherent is_active=false with registered-but-stale worker', async () => {
  const stack = await createIsolatedStack();
  try {
    stack.deploymentActive = false;
    seedDeployment(stack, FAKE.deploymentName, `dep-e2e-${FAKE.deploymentName}`, []);

    // List and detail must agree on the activity state.
    const list = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments`);
    const detail = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments/${FAKE.deploymentName}`);

    for (const body of [list.body.deployments[0], detail.body]) {
      expect(body.is_active).toBe(false);
      // A registered worker whose heartbeat is stale: worker_count=1 but
      // active_worker_count=0. This is NOT a fresh zero-worker deployment
      // awaiting initial provisioning (which would have both counts at 0).
      expect(body.worker_count).toBe(1);
      expect(body.active_worker_count).toBe(0);
      expect(body.managed.status.phase).toBe('inactive');
      expect(body.managed.status.available_replicas).toBe(0);
      expect(body.managed.status.ready_replicas).toBe(0);
      expect(body.managed.stopped).toBe(false);
      // No undocumented aliases.
      expect(body).not.toHaveProperty('active');
      expect(body).not.toHaveProperty('status');
    }

    // Detail workers reflect the same inactive state.
    expect(detail.body.workers[0].is_active).toBe(false);
  } finally {
    await stack.close();
  }
});

test('POST deployments returns 202 with ManagedDeploymentResponse', async () => {
  const stack = await createIsolatedStack();
  try {
    const { status, body } = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        name: 'test-deploy',
        spec: {
          repository_url: 'https://github.com/octocat/hello',
          revision: 'main',
          secrets: [{ env_var_name: 'FOO', reference: 'secret:workspace:foo' }]
        }
      })
    });

    // Documented status code for create is 202.
    expect(status).toBe(202);

    // ManagedDeploymentResponse required fields.
    expect(body).toHaveProperty('service_id');
    expect(body).toHaveProperty('name', 'test-deploy');
    expect(body).toHaveProperty('spec');
    expect(body).toHaveProperty('resources');
    expect(body).toHaveProperty('status');
    expect(body).toHaveProperty('created_at');
    expect(body).toHaveProperty('updated_at');
    expect(body).toHaveProperty('stopped');

    // The spec.secrets sent in the request are reflected in managed.spec.secrets.
    expect(body.spec.secrets).toHaveLength(1);
    expect(body.spec.secrets[0]).toHaveProperty('env_var_name', 'FOO');
    expect(body.spec.secrets[0]).toHaveProperty('reference', 'secret:workspace:foo');

    // No top-level workspace_id or undocumented aliases on the response.
    expect(body).not.toHaveProperty('workspace_id');
    expect(body).not.toHaveProperty('active');
  } finally {
    await stack.close();
  }
});

test('PATCH deployments accepts { spec: { secrets } } and returns 202 with ManagedDeploymentResponse', async () => {
  const stack = await createIsolatedStack();
  try {
    seedDeployment(stack);

    const replacing = [
      JSON.parse(JSON.stringify(stack.unrelatedBinding)),
      { env_var_name: 'GITHUB_APP_ID', reference: 'secret:workspace:mistral-review-abc123-github-app-id' }
    ];

    const { status, body } = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments/${FAKE.deploymentName}`, {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ spec: { secrets: replacing } })
    });

    // Documented status code for update is 202.
    expect(status).toBe(202);

    // ManagedDeploymentResponse shape.
    expect(body).toHaveProperty('service_id');
    expect(body).toHaveProperty('spec');
    expect(body).toHaveProperty('status');
    expect(body).toHaveProperty('stopped');

    // The replacing spec.secrets list is applied to managed.spec.secrets.
    expect(body.spec.secrets).toHaveLength(2);
    const unrelated = body.spec.secrets.find((b) => b.env_var_name === 'UNRELATED_E2E');
    expect(unrelated).toBeDefined();
    // Unknown fields on bindings are preserved byte-faithfully.
    expect(JSON.stringify(unrelated)).toBe(JSON.stringify(stack.unrelatedBinding));

    // The internal record was updated for subsequent reads.
    const detail = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments/${FAKE.deploymentName}`);
    expect(detail.body.managed.spec.secrets).toHaveLength(2);
  } finally {
    await stack.close();
  }
});

test('trigger events list serves TriggerEventList { data: [...] }', async () => {
  const stack = await createIsolatedStack();
  try {
    const { status, body } = await getJSON(`${stack.mistralOrigin}/v1/triggers/tr-1/events`);
    expect(status).toBe(200);

    // TriggerEventList requires a `data` array — not a bare array.
    expect(body).toHaveProperty('data');
    expect(Array.isArray(body.data)).toBe(true);
    expect(Array.isArray(body)).toBe(false);
  } finally {
    await stack.close();
  }
});

test('webhook create returns 201 with documented Webhook required fields', async () => {
  const stack = await createIsolatedStack();
  try {
    const { status, body } = await getJSON(`${stack.mistralOrigin}/v1/webhooks`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ provider: 'github', name: 'e2e', secret: FAKE.webhookSecret, owner_type: 'workspace' })
    });

    expect(status).toBe(201);
    // Webhook required fields per OpenAPI.
    for (const field of ['id', 'creator_id', 'organization_id', 'workspace_id', 'owner_type', 'provider', 'name', 'url', 'http_method', 'created_at', 'updated_at']) {
      expect(body).toHaveProperty(field);
    }
    expect(body.id).toBe('wh-1');
    expect(body.url).toBe(stack.webhookURL);
    expect(body.provider).toBe('github');
  } finally {
    await stack.close();
  }
});

test('trigger create returns 201 with documented Trigger required fields', async () => {
  const stack = await createIsolatedStack();
  try {
    const { status, body } = await getJSON(`${stack.mistralOrigin}/v1/triggers`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        event_source_id: 'wh-1',
        handler: 'workflows',
        action: { primitive_id: FAKE.deploymentName, type: 'start_workflow' },
        owner_type: 'workspace',
        title: 'e2e-trigger'
      })
    });

    expect(status).toBe(201);
    // Trigger required fields per OpenAPI.
    for (const field of ['id', 'creator_id', 'workspace_id', 'organization_id', 'customer_id', 'owner_type', 'event_source', 'handler', 'action', 'filters', 'title']) {
      expect(body).toHaveProperty(field);
    }
    expect(body.id).toBe('tr-1');
    expect(body.handler).toBe('workflows');
    expect(body.action.type).toBe('start_workflow');
  } finally {
    await stack.close();
  }
});

test('users/me serves UserIdentity shape', async () => {
  const stack = await createIsolatedStack();
  try {
    const { status, body } = await getJSON(`${stack.mistralOrigin}/v1/users/me`);
    expect(status).toBe(200);
    // UserIdentity required fields.
    for (const field of ['id', 'email', 'first_name', 'last_name']) {
      expect(body).toHaveProperty(field);
    }
    expect(body).toHaveProperty('workspace');
    expect(body).toHaveProperty('organization');
    expect(body.workspace).toHaveProperty('id', FAKE.workspaceId);
    expect(body.organization).toHaveProperty('id', FAKE.organizationId);
  } finally {
    await stack.close();
  }
});

test('whoami serves WhoamiResponse shape with principal discriminator', async () => {
  const stack = await createIsolatedStack();
  try {
    const { status, body } = await getJSON(`${stack.mistralOrigin}/v1/whoami`);
    expect(status).toBe(200);
    expect(body).toHaveProperty('principal');
    expect(body.principal).toHaveProperty('principal_type', 'user');
    expect(body).toHaveProperty('organization');
    expect(body).toHaveProperty('workspace');
  } finally {
    await stack.close();
  }
});

test('users/me/workspaces serves ListWorkspacesResponse { workspaces: [...] }', async () => {
  const stack = await createIsolatedStack();
  try {
    const { status, body } = await getJSON(`${stack.mistralOrigin}/v1/users/me/workspaces`);
    expect(status).toBe(200);
    // ListWorkspacesResponse wraps the array in a `workspaces` key.
    expect(body).toHaveProperty('workspaces');
    expect(Array.isArray(body.workspaces)).toBe(true);
    expect(Array.isArray(body)).toBe(false);
    expect(body.workspaces[0]).toHaveProperty('id', FAKE.workspaceId);
    expect(body.workspaces[0]).toHaveProperty('name', FAKE.workspace);
    expect(body.workspaces[0]).toHaveProperty('organization_id', FAKE.organizationId);
  } finally {
    await stack.close();
  }
});

test('secret PUT accepts exactly { value } and records the write', async () => {
  const stack = await createIsolatedStack();
  try {
    const { status } = await getJSON(`${stack.mistralOrigin}/v1/secrets/workspaces/${FAKE.workspaceId}/test-secret`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ value: 'super-secret-value' })
    });

    expect(status).toBe(201);
    expect(stack.secretPutLog).toHaveLength(1);
    expect(stack.secretPutLog[0].workspaceId).toBe(FAKE.workspaceId);
    expect(stack.secretPutLog[0].name).toBe('test-secret');

    // The request body must be exactly { "value": "..." }.
    const sent = JSON.parse(stack.secretPutLog[0].body);
    expect(Object.keys(sent)).toEqual(['value']);
    expect(sent.value).toBe('super-secret-value');
  } finally {
    await stack.close();
  }
});

test('lost identity: detail returns 404 for an unknown deployment name or ID', async () => {
  const stack = await createIsolatedStack();
  try {
    const byName = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments/nonexistent`);
    expect(byName.status).toBe(404);

    const byID = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments/dep-e2e-nonexistent`);
    expect(byID.status).toBe(404);
  } finally {
    await stack.close();
  }
});

test('recreated deployment: same name with a different stable ID is served coherently', async () => {
  const stack = await createIsolatedStack();
  try {
    // First deployment with ID dep-e2e-alpha.
    seedDeployment(stack, 'alpha', 'dep-e2e-alpha', []);

    // The deployment is deleted and recreated: same name, new stable ID.
    stack.deployments.delete('alpha');
    seedDeployment(stack, 'alpha', 'dep-e2e-alpha-recreated', []);
    stack.deployments.get('alpha').created_at = '2026-01-02T00:00:00Z';
    stack.deployments.get('alpha').updated_at = '2026-01-02T00:00:00Z';

    const list = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments`);
    expect(list.body.deployments).toHaveLength(1);
    expect(list.body.deployments[0].id).toBe('dep-e2e-alpha-recreated');
    expect(list.body.deployments[0].name).toBe('alpha');

    // Detail by name resolves to the recreated deployment.
    const detail = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments/alpha`);
    expect(detail.body.id).toBe('dep-e2e-alpha-recreated');

    // The old stable ID no longer resolves (lost identity).
    const stale = await getJSON(`${stack.mistralOrigin}/v1/workflows/deployments/dep-e2e-alpha`);
    expect(stale.status).toBe(404);
  } finally {
    await stack.close();
  }
});

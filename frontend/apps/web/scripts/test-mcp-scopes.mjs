import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  MCP_APP_DEPLOY_SCOPE,
  MCP_APP_ROLES_SCOPE,
  MCP_MQTT_MANAGE_SCOPE,
  mcpCanRequestAppDeploy,
  mcpGrantPreset,
  mcpPresetScopes,
} from '../src/utils/mcp-scopes.ts';

const client = ['uns.read', 'uns.write', 'uns.delete', 'uns.app.manage', MCP_APP_DEPLOY_SCOPE];

const streamScopes = [
  'uns.stream.deploy',
  'uns.stream.execute',
  'stream.requests.read',
  'stream.requests.invoke',
  'stream.requests.write',
];

test('Full Access includes the requested Stream scopes without granting unrelated permissions', () => {
  const requested = [
    'uns.read',
    'uns.source',
    'uns.stream',
    'uns.app.read',
    'uns.model.manage',
    'uns.write',
    'uns.source.manage',
    'uns.stream.manage',
    ...streamScopes,
    'uns.app.manage',
    MCP_APP_DEPLOY_SCOPE,
    MCP_APP_ROLES_SCOPE,
    MCP_MQTT_MANAGE_SCOPE,
    'uns.delete',
    'offline_access',
  ];
  const granted = mcpPresetScopes('all', requested, requested);
  assert.deepEqual(granted.sort(), requested.filter((scope) => scope !== 'offline_access').sort());
  const extended = [...requested, 'fleet.manage', 'unknown.scope'];
  assert.deepEqual(mcpPresetScopes('all', extended, extended).sort(), granted);
});

test('each Stream scope requires Full Access, a client request and an account grant', () => {
  const read = ['uns.read'];
  for (const scope of streamScopes) {
    const request = [...read, scope];
    assert.deepEqual(mcpPresetScopes('all', request, request), request);
    assert.equal(mcpGrantPreset(request), 'all');
    assert.deepEqual(mcpPresetScopes('all', request, read), read);
    assert.deepEqual(mcpPresetScopes('all', read, request), read);
    for (const preset of ['read', 'write']) {
      assert.deepEqual(mcpPresetScopes(preset, request, request, { deploy: true, mqtt: true }), read);
    }
  }
});

test('read and write allow deployment only when selected and never grant workspace roles', () => {
  const requested = [...client, MCP_APP_ROLES_SCOPE];
  for (const preset of ['read', 'write']) {
    const selected = mcpPresetScopes(preset, requested, requested);
    assert.ok(!selected.includes(MCP_APP_DEPLOY_SCOPE));
    assert.equal(mcpGrantPreset(selected), preset);
    const approved = mcpPresetScopes(preset, requested, requested, { deploy: true });
    assert.ok(!approved.includes(MCP_APP_ROLES_SCOPE));
    assert.ok(approved.includes(MCP_APP_DEPLOY_SCOPE));
    assert.ok(approved.includes('uns.app.manage'));
    assert.equal(new Set(approved).size, approved.length);
    assert.equal(mcpGrantPreset(approved), preset);
  }
  assert.deepEqual(mcpPresetScopes('read', client, client, { deploy: true }), [
    'uns.read',
    'uns.app.manage',
    MCP_APP_DEPLOY_SCOPE,
  ]);
});

test('deployment requires both the client request and current account permissions', () => {
  for (const scope of ['uns.read', 'uns.app.manage', MCP_APP_DEPLOY_SCOPE]) {
    const partial = client.filter((value) => value !== scope);
    for (const [requested, available] of [
      [partial, client],
      [client, partial],
    ]) {
      assert.ok(!mcpCanRequestAppDeploy(requested, available));
      assert.deepEqual(
        mcpPresetScopes('read', requested, available, { deploy: true }),
        mcpPresetScopes('read', requested, available)
      );
    }
  }
});

test('full access grants the requested app scopes even without delete or data writes', () => {
  const requested = ['uns.read', 'uns.app.manage', MCP_APP_DEPLOY_SCOPE, MCP_APP_ROLES_SCOPE];
  const granted = mcpPresetScopes('all', requested, requested);
  assert.deepEqual(granted, requested);
  assert.equal(mcpGrantPreset(granted), 'all');
  const all = [...client, MCP_APP_ROLES_SCOPE];
  assert.deepEqual(mcpPresetScopes('all', all, all).sort(), [...all].sort());
  assert.deepEqual(mcpPresetScopes('all', client, all).sort(), [...client].sort());
});

test('full access cannot grant roles if any required scope is missing', () => {
  const requested = [...client, MCP_APP_ROLES_SCOPE];
  for (const missing of ['uns.read', 'uns.app.manage', MCP_APP_DEPLOY_SCOPE, MCP_APP_ROLES_SCOPE]) {
    const partial = requested.filter((scope) => scope !== missing);
    for (const [asked, permitted] of [
      [partial, requested],
      [requested, partial],
    ]) {
      const granted = mcpPresetScopes('all', asked, permitted);
      assert.ok(!granted.includes(MCP_APP_ROLES_SCOPE));
      assert.equal(granted.includes(MCP_APP_DEPLOY_SCOPE), missing === MCP_APP_ROLES_SCOPE);
    }
  }
});

test('MQTT requires Full Access or a manual choice independent of app deployment', () => {
  const requested = [...client, MCP_MQTT_MANAGE_SCOPE];
  for (const preset of ['read', 'write']) {
    for (const deploy of [false, true]) {
      const defaults = mcpPresetScopes(preset, requested, requested, { deploy });
      assert.ok(!defaults.includes(MCP_MQTT_MANAGE_SCOPE));
      const approved = mcpPresetScopes(preset, requested, requested, { deploy, mqtt: true });
      assert.deepEqual(approved, [...defaults, MCP_MQTT_MANAGE_SCOPE]);
      assert.equal(mcpGrantPreset(approved), preset);
    }
  }
  const mqttOnly = ['uns.read', MCP_MQTT_MANAGE_SCOPE];
  assert.deepEqual(mcpPresetScopes('all', mqttOnly, mqttOnly), mqttOnly);
  assert.deepEqual(mcpPresetScopes('all', requested, requested).sort(), [...requested].sort());
});

test('neither manual nor Full Access grants MQTT outside the client and account intersection', () => {
  const complete = ['uns.read', MCP_MQTT_MANAGE_SCOPE];
  for (const only of complete) {
    for (const [request, available] of [
      [[only], complete],
      [complete, [only]],
    ]) {
      for (const preset of ['read', 'write', 'all']) {
        assert.ok(!mcpPresetScopes(preset, request, available, { mqtt: true }).includes(MCP_MQTT_MANAGE_SCOPE));
      }
    }
  }
});

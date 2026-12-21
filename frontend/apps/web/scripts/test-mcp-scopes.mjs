import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  MCP_APP_DEPLOY_SCOPE,
  MCP_APP_ROLES_SCOPE,
  mcpCanRequestAppDeploy,
  mcpGrantPreset,
  mcpPresetScopes,
} from '../src/utils/mcp-scopes.ts';

const client = ['uns.read', 'uns.write', 'uns.delete', 'uns.app.manage', MCP_APP_DEPLOY_SCOPE];

test('read and write allow deployment only when selected and never grant workspace roles', () => {
  const requested = [...client, MCP_APP_ROLES_SCOPE];
  for (const preset of ['read', 'write']) {
    const selected = mcpPresetScopes(preset, requested, requested);
    assert.ok(!selected.includes(MCP_APP_DEPLOY_SCOPE));
    assert.equal(mcpGrantPreset(selected), preset);
    const approved = mcpPresetScopes(preset, requested, requested, true);
    assert.ok(!approved.includes(MCP_APP_ROLES_SCOPE));
    assert.ok(approved.includes(MCP_APP_DEPLOY_SCOPE));
    assert.ok(approved.includes('uns.app.manage'));
    assert.equal(new Set(approved).size, approved.length);
    assert.equal(mcpGrantPreset(approved), preset);
  }
  assert.deepEqual(mcpPresetScopes('read', client, client, true), ['uns.read', 'uns.app.manage', MCP_APP_DEPLOY_SCOPE]);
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
        mcpPresetScopes('read', requested, available, true),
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

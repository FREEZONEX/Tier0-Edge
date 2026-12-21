import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  MCP_APP_DEPLOY_SCOPE,
  mcpCanRequestAppDeploy,
  mcpGrantPreset,
  mcpPresetScopes,
} from '../src/utils/mcp-scopes.ts';

const client = ['uns.read', 'uns.write', 'uns.delete', 'uns.app.manage', MCP_APP_DEPLOY_SCOPE];

test('no preset grants deployment without separate consent', () => {
  for (const preset of ['read', 'write', 'all']) {
    const selected = mcpPresetScopes(preset, client, client);
    assert.ok(!selected.includes(MCP_APP_DEPLOY_SCOPE));
    assert.equal(mcpGrantPreset(selected), preset);
    const approved = mcpPresetScopes(preset, client, client, true);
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

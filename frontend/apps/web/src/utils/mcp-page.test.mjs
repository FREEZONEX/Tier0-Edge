import assert from 'node:assert/strict';
import { test } from 'node:test';
import { mcpPagePrefix } from './mcp-page.ts';

test('OAuth consent and login share the configured mount path', () => {
  for (const prefix of ['/qa1741', '/site-1/edge.2']) {
    for (const page of ['/mcp-authorize', '/tier0-login']) {
      assert.equal(mcpPagePrefix(prefix + page, prefix), prefix);
      assert.equal(mcpPagePrefix(page, prefix), '');
      assert.equal(mcpPagePrefix(prefix + page, ''), '');
    }
    assert.equal(mcpPagePrefix(prefix + '/uns', prefix), '');
    assert.equal(mcpPagePrefix(prefix + '/mcp-authorize', '/another'), '');
  }
});

test('MCP authorization does not rebase App management or kiosk routes', () => {
  const prefix = '/site/edge';
  for (const path of ['/app', '/__tier0/kiosk/', '/__tier0/kiosk/admin/apps', '/__tier0/kiosk/screen/line']) {
    assert.equal(mcpPagePrefix(path, prefix), '');
    assert.equal(mcpPagePrefix(prefix + path, prefix), '');
  }
});

test('rejects unsafe mount paths and leaves the root entry alone', () => {
  for (const prefix of ['', '/', '//other', '/a//b', '/a/..', '/.', '/%2e', '/path?', '/path#', '/a\\b']) {
    assert.equal(mcpPagePrefix(prefix + '/mcp-authorize', prefix), '');
  }
});

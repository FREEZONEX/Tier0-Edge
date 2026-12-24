import assert from 'node:assert/strict';
import { test } from 'node:test';
import { mcpPagePrefix, mcpRoutePath } from './mcp-page.ts';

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

test('rejects unsafe mount paths and leaves the root entry alone', () => {
  for (const prefix of ['', '/', '//other', '/a//b', '/a/..', '/.', '/%2e', '/path?', '/path#', '/a\\b']) {
    assert.equal(mcpPagePrefix(prefix + '/mcp-authorize', prefix), '');
  }
});

test('session checks normalize only the two trusted MCP entry paths', () => {
  for (const prefix of ['', '/qa1741', '/nested/site']) {
    assert.equal(mcpRoutePath(prefix + '/tier0-login', prefix), '/tier0-login');
    assert.equal(mcpRoutePath(prefix + '/mcp-authorize', prefix), '/mcp-authorize');
  }
  assert.equal(mcpRoutePath('/untrusted/tier0-login', '/qa1741'), '/untrusted/tier0-login');
  assert.equal(mcpRoutePath('/qa1741/uns', '/qa1741'), '/qa1741/uns');
});

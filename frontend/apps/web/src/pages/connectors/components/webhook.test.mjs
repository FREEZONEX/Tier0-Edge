import assert from 'node:assert/strict';
import test from 'node:test';
import {
  DEFAULT_TEMPLATE,
  headerIssue,
  insertVariable,
  previewBody,
  validCredential,
  webhookInput,
  webhookOrigin,
} from './webhook.ts';

test('preview hides credentials and keeps numeric identifiers intact', () => {
  assert.equal(webhookOrigin('https://hooks.example:8443/key?code=secret'), 'https://hooks.example:8443');
  for (const url of ['https://user:pass@hooks.example', 'file:///secret', 'https://', 'https://hooks.example:0']) {
    assert.equal(webhookOrigin(url), undefined);
  }
  const template = '{"id":9007199254740993,"reading":0.1234567890123456789,"nested":["{{severity}}: {{content}}"]}';
  assert.equal(
    previewBody(template, '').body,
    template.replace('{{severity}}: {{content}}', 'warning: Connector test')
  );
  assert.deepEqual(JSON.parse(previewBody(DEFAULT_TEMPLATE, '').body), { title: 'Tier0', content: 'Connector test' });
  const escaped = '{"message":"a\\" {{timestamp}}\\n\\u007b\\u007btitle}}"}';
  assert.equal(JSON.parse(previewBody(escaped, 'UTC').body).message, 'a" UTC\nTier0');
});

test('only supported variables in JSON string values are accepted', () => {
  for (const invalid of [
    '[]',
    'null',
    '',
    '{"a":{{content}}}',
    '{"{{title}}":1}',
    '{"a":"{{foo}}"}',
    '{"a":"{{{title}}}"}',
    '{"a":"{{ title }}"}',
    '{"a":"{{title"}',
    '{"a":"content}}"}',
  ]) {
    assert.ok(previewBody(invalid, '').error, invalid);
  }
  assert.equal(previewBody(JSON.stringify({ a: '汉'.repeat(5500) }), '').error, 'connector.templateSize');
});

test('variable insertion respects text selection and JSON quoting', () => {
  const text = '{"x":"prefix \\"value\\""}';
  const start = text.indexOf('value');
  const changed = insertVariable(text, 'title', start, start + 5);
  assert.equal(JSON.parse(changed.text).x, 'prefix "{{title}}"');
  assert.equal(JSON.parse(insertVariable('{"x":}', 'content', 5, 5).text).x, '{{content}}');
  assert.equal(JSON.parse(insertVariable(DEFAULT_TEMPLATE, 'timestamp', 0, 0).text).timestamp, '{{timestamp}}');
});

test('changing authentication and resetting the body discard hidden values', () => {
  const config = { authType: 'none', username: 'name', password: 'pw', token: 'key', bodyTemplate: '{}' };
  const cleared = webhookInput({ config, bodyMode: 'default' });
  for (const secret of ['username', 'password', 'token']) assert.ok(!(secret in cleared));
  assert.equal(cleared.bodyTemplate, '');
  assert.deepEqual(cleared.headers, []);
  assert.ok(!('password' in webhookInput({ config: { ...config, authType: 'bearer' } })));
  assert.ok(!('token' in webhookInput({ config: { ...config, authType: 'basic' } })));
});

test('header and credential checks match name, scope and UTF-8 constraints', () => {
  assert.equal(headerIssue('X-API-Key', []), undefined);
  assert.equal(headerIssue('X-API-Key', [{ name: 'X-api-key' }, { name: 'X-API-Key' }]), 'connector.duplicateHeader');
  for (const name of ['Content_type', 'AUTHORIZATION', 'Host', 'Proxy-Connection', 'x_forwarded_for']) {
    assert.equal(headerIssue(name, []), 'connector.reservedHeader');
  }
  for (const name of ['Name:Value', '名', 'x'.repeat(129)])
    assert.equal(headerIssue(name, []), 'connector.invalidHeader');
  assert.ok(validCredential('a'.repeat(4096), 'secret'));
  assert.ok(!validCredential('汉'.repeat(1400), 'secret'));
  assert.ok(!validCredential('a:b', 'username'));
  assert.ok(!validCredential('a b', 'token'));
  assert.ok(!validCredential('a\r\nb', 'secret'));
});

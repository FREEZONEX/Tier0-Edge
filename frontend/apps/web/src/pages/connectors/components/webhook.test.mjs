import assert from 'node:assert/strict';
import test from 'node:test';
import {
  DEFAULT_TEMPLATE,
  JSON_VARIABLES,
  bodyIssue,
  headerIssue,
  validCredential,
  webhookInput,
  webhookOrigin,
} from './webhook.ts';

test('webhook URLs reject invalid ports, embedded credentials and non-HTTP schemes', () => {
  assert.equal(webhookOrigin('https://hooks.example:8443/key?code=secret'), 'https://hooks.example:8443');
  for (const url of ['https://user:pass@hooks.example', 'file:///secret', 'https://', 'https://hooks.example:0']) {
    assert.equal(webhookOrigin(url), undefined);
  }
});

test('custom JSON starts with the default request and maps the four common message fields', () => {
  assert.deepEqual(JSON.parse(DEFAULT_TEMPLATE), { title: '{{title}}', content: '{{content}}' });
  assert.deepEqual(JSON_VARIABLES, ['{{title}}', '{{content}}', '{{severity}}', '{{timestamp}}']);
  const template = '{"id":9007199254740993,"reading":0.1234567890123456789,"nested":["{{severity}}: {{content}}"]}';
  const escaped = '{"message":"a\\" {{timestamp}}\\n\\u007b\\u007btitle}}"}';
  for (const bodyTemplate of [DEFAULT_TEMPLATE, template, escaped]) {
    assert.equal(bodyIssue(bodyTemplate), undefined);
    assert.equal(webhookInput({ config: { bodyTemplate }, bodyMode: 'custom' }).bodyTemplate, bodyTemplate);
  }
});

test('existing alarm field mappings stay editable and are preserved verbatim', () => {
  const bodyTemplate = '{"message":"{{deviceName}} {{streamName}} {{pointName}} {{value}} > {{threshold}} {{unit}}"}';
  assert.equal(bodyIssue(bodyTemplate), undefined);
  assert.equal(webhookInput({ config: { bodyTemplate }, bodyMode: 'custom' }).bodyTemplate, bodyTemplate);
});

test('a JSON object is required and variables must be supported tokens inside string values', () => {
  for (const invalid of ['[]', 'null', '', '{"a":{{content}}}']) {
    assert.equal(bodyIssue(invalid), 'connector.invalidJson', invalid);
  }
  for (const invalid of [
    '{"{{title}}":1}',
    '{"nested":[{"\\u007b\\u007btitle}}":"value"}]}',
    '{"a":"{{foo}}"}',
    '{"a":"{{{title}}}"}',
    '{"a":"{{ title }}"}',
    '{"a":"{{title"}',
    '{"a":"content}}"}',
  ]) {
    assert.equal(bodyIssue(invalid), 'connector.invalidVariable', invalid);
  }
  assert.equal(bodyIssue(JSON.stringify({ a: '汉'.repeat(5500) })), 'connector.templateSize');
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

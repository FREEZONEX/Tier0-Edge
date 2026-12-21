import assert from 'node:assert/strict';
import test from 'node:test';
import {
  chatDefaults,
  chatInput,
  chatText,
  hasMessageSettings,
  mentionedUsers,
  validDetailUrl,
  validMentions,
} from './chat.ts';
import { sampleMessage } from './webhook.ts';

test('simple chat connectors only need their URL and do not inherit other channels’ settings', () => {
  const defaults = chatDefaults();
  defaults.config.url = 'https://example.invalid/hook';
  assert.equal(hasMessageSettings(), false);
  for (const kind of ['teams', 'slack', 'discord']) {
    assert.deepEqual(JSON.parse(JSON.stringify(chatInput(kind, defaults))), { url: defaults.config.url });
  }
  const stored = { enabled: false, config: { senderName: 'Maintenance', titleTemplate: '[Ops] {{title}}' } };
  const values = chatDefaults(stored);
  assert.equal(hasMessageSettings(stored), true);
  assert.equal(values.enabled, false);
  assert.equal(chatInput('discord', values).senderName, 'Maintenance');
  assert.equal(chatInput('slack', values).senderName, undefined);
  assert.equal(chatInput('slack', values).titleTemplate, '[Ops] {{title}}');
  assert.equal(chatInput('slack', values).url, undefined);
});

test('Feishu signatures are optional and removable even when card mode is enabled', () => {
  const values = { config: { messageFormat: 'card', signingSecret: ' value ' } };
  assert.equal(hasMessageSettings({ hasSigningSecret: true }), true);
  assert.equal(chatInput('feishu', values).signingSecret, 'value');
  const clear = chatInput('feishu', { ...values, clearSigningSecret: true });
  assert.equal(clear.signingSecret, undefined);
  assert.equal(clear.messageFormat, 'card');
});

test('WeCom accepts explicit members in text messages only', () => {
  const config = { messageFormat: 'text', mentionUsers: ['user.1', 'a_b-c@example'], mentionMobiles: ['+123456'] };
  assert.ok(validMentions(config.mentionUsers, false));
  assert.ok(validMentions(config.mentionMobiles, true));
  assert.equal(mentionedUsers(chatInput('wecom', { config })).length, 3);
  for (const id of ['@all', 'a b', 'x'.repeat(65), '#ops']) assert.ok(!validMentions([id], false));
  for (const phone of ['@all', '1234', '+123+123', '9'.repeat(21)]) assert.ok(!validMentions([phone], true));
  assert.ok(
    !validMentions(
      Array.from({ length: 21 }, (_, i) => String(i)),
      false
    )
  );
  config.messageFormat = 'markdown';
  assert.deepEqual(mentionedUsers(config), []);
  assert.equal(chatInput('wecom', { config }).mentionUsers, undefined);
  assert.equal(chatInput('wecom', { config }).mentionMobiles, undefined);
});

test('Teams details accept HTTP(S) fragments but reject credentials, invalid ports and oversized UTF-8 URLs', () => {
  assert.ok(validDetailUrl('http://factory.local:8080/alerts#area'));
  for (const url of [
    'https://user:pass@example.invalid',
    'javascript:alert(1)',
    'https://example.invalid:70000',
    'https://example.invalid/a b',
    'https://example.invalid/' + '泵'.repeat(700),
  ])
    assert.ok(!validDetailUrl(url));
});

test('templates share the webhook variables, preserve Markdown indentation and reject malformed variables', () => {
  const messageTemplate = '  {{title}} {{content}}\n[{{severity}}] {{timestamp}}\n';
  const template = chatInput('wecom', { config: { messageTemplate, messageFormat: 'markdown' } }).messageTemplate;
  assert.equal(sampleMessage(template, 'UTC'), '  Tier0 Connector test\n[warning] UTC\n');
  for (const invalid of ['{{ title }}', '{{unknown}}', '{{title', '}}']) {
    assert.equal(sampleMessage(invalid, 'UTC'), undefined);
  }
});

test('preview truncation and inline mentions match provider behavior without splitting Unicode', () => {
  assert.equal(chatText('wecom', '泵'.repeat(700), false), '泵'.repeat(681) + '…');
  assert.equal(chatText('wecom', '泵'.repeat(700), true), '泵'.repeat(700));
  assert.equal(chatText('discord', '𠮷'.repeat(1000), false), '𠮷'.repeat(1000));
  assert.equal(chatText('discord', '𠮷'.repeat(1001), false), '𠮷'.repeat(999) + '…');
  assert.equal(chatText('wecom', 'alert <@all>', false), 'alert ＜@all>');
  assert.equal(chatText('feishu', 'alert <at id=all>', false), 'alert ＜at id=all>');
});

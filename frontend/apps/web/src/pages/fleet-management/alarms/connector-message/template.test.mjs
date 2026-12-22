import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';
import {
  alarmExample,
  ALARM_VARIABLES,
  DEFAULT_TEMPLATES,
  invalidMessage,
  MESSAGE_VARIABLES,
  previewMessage,
  withConnectorMessage,
} from './template.ts';

function localizedExample(language) {
  const path = new URL('../../../../../../../../backend/etc/i18n/' + language + '.json', import.meta.url);
  const messages = JSON.parse(readFileSync(path, 'utf8'));
  return alarmExample((key) => messages['fleet.alarm.' + key]);
}

test('localized previews distinguish equipment from streams and support every listed variable', () => {
  for (const language of ['zh_CN', 'en_US', 'ja_JP', 'ko_KR', 'ru_RU', 'th_TH']) {
    const sample = localizedExample(language);
    assert.notEqual(sample.deviceName, sample.streamName);
    for (const name of [...ALARM_VARIABLES, ...MESSAGE_VARIABLES]) {
      assert.ok(sample[name], name);
      const template = { messageTemplate: '{{' + name + '}}' };
      assert.equal(invalidMessage(template), false);
      assert.equal(previewMessage(template, sample).content, sample[name]);
    }
  }
});

test('a blank field falls back to the original alarm, without expanding substituted values twice', () => {
  const sample = localizedExample('zh_CN');
  const original = {
    title: '采集告警触发 · critical',
    content: '空压站采集 · 排气温度 · 92.6 > 85 °C · 2026-12-21T08:30:00Z',
  };
  assert.deepEqual(previewMessage(DEFAULT_TEMPLATES, sample), original);
  assert.deepEqual(previewMessage({ messageTemplate: ' \n ' }, sample), original);
  const template = {
    titleTemplate: '{{deviceName}} · {{pointName}}',
    messageTemplate: '  {{value}} {{unit}}\n{{threshold}} {{unit}}',
  };
  assert.deepEqual(previewMessage(template, sample), { title: '2 号空压机 · 排气温度', content: '  92.6 °C\n85 °C' });
  assert.equal(previewMessage(template, { ...sample, deviceName: '{{title}}\r\nA' }).title, '{{title}} A · 排气温度');
});

test('invalid variables, controls and oversized Unicode templates block saving', () => {
  for (const messageTemplate of [
    '{{{title}}}',
    '{{ title }}',
    '{{unknown}}',
    '{{value',
    '}}',
    '\0',
    '温'.repeat(4097),
  ]) {
    assert.equal(invalidMessage({ messageTemplate }), true);
  }
  assert.equal(invalidMessage({ titleTemplate: '温度\n告警' }), true);
  assert.equal(invalidMessage({ titleTemplate: '𠮷'.repeat(201) }), true);
  assert.equal(invalidMessage({ titleTemplate: '𠮷'.repeat(200), messageTemplate: '𠮷'.repeat(4096) }), false);
});

test('template fields only follow selected connectors and never replace other recipients', () => {
  const targets = { revision: 5, connectorIds: ['line'], userIds: ['2'], groupIds: ['3'] };
  const template = { titleTemplate: '{{deviceName}}', messageTemplate: '{{value}} {{unit}}' };
  const saved = withConnectorMessage(targets, template);
  assert.deepEqual(saved, { ...targets, ...template });
  assert.deepEqual(withConnectorMessage(saved, {}), targets);
  assert.deepEqual(withConnectorMessage({ ...saved, connectorIds: [] }, template), { ...targets, connectorIds: [] });
  const point = { mode: 'custom', connectorIds: ['pump'] };
  assert.deepEqual(withConnectorMessage(point, saved), { ...point, ...template });
  assert.deepEqual(withConnectorMessage(point, {}), point);
  assert.deepEqual(withConnectorMessage({ mode: 'inherit' }, template), { mode: 'inherit' });
});

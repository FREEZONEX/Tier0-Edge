import assert from 'node:assert/strict';
import { test } from 'node:test';
import { languageFiles } from './i18n-fallback-keys.mjs';
import { languageOptions, resolveLanguage } from '../src/utils/languages.ts';

test('language menu and generated packs cover the same platform languages', () => {
  const codes = languageOptions.map(({ value }) => value);
  assert.deepEqual(codes, ['en-US', 'zh-CN', 'ja-JP', 'ko-KR', 'th-TH', 'ru-RU']);
  assert.deepEqual(
    languageFiles.map(({ frontend }) => frontend),
    codes.map((code) => code + '.json')
  );
  for (const code of codes) {
    assert.equal(resolveLanguage(code.split('-')[0]), code);
    assert.equal(resolveLanguage(code.replace('-', '_').toLowerCase()), code);
  }
});

test('use English by default and respect the first supported explicit preference', () => {
  assert.equal(resolveLanguage(), 'en-US');
  assert.equal(resolveLanguage('ru', 'ja', 'ko', 'zh-CN'), 'ru-RU');
  assert.equal(resolveLanguage('de-DE', 'ja', 'ko', 'zh-CN'), 'ja-JP');
  assert.equal(resolveLanguage(null, undefined, 'fr', 'th-TH', 'zh-CN'), 'th-TH');
  assert.equal(resolveLanguage('', 'unsupported', 'zh-TW'), 'zh-CN');
  assert.equal(resolveLanguage('  EN-gb '), 'en-US');
  assert.equal(resolveLanguage(null, 'es'), 'en-US');
});

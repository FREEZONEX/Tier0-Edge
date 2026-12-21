import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';

// Translation sources are maintained separately from generated Swagger output.
// Match complete source text so contract changes cannot silently retain stale prose.
const english = JSON.parse(readFileSync(new URL('./translations.en.json', import.meta.url), 'utf8'));
const chinese = JSON.parse(readFileSync(new URL('./translations.zh.json', import.meta.url), 'utf8'));
const han = /[\u3400-\u9fff]/u;

export function englishOpenAPISpec(spec) {
  const missing = new Set();
  function translate(value) {
    if (typeof value === 'string') {
      if (!han.test(value)) return value;
      const result = english[value];
      if (typeof result !== 'string' || !result.trim() || han.test(result)) {
        missing.add(value);
        return value;
      }
      return result;
    }
    if (Array.isArray(value)) return value.map(translate);
    if (value && typeof value === 'object') return Object.fromEntries(Object.entries(value).map(([key, child]) => [key, translate(child)]));
    return value;
  }
  const result = translate(spec);
  assert.equal(missing.size, 0, `Missing English OpenAPI translations:\n${[...missing].map(text => JSON.stringify(text)).join('\n')}`);
  return result;
}

export function chineseOpenAPISpec(spec) {
  function translate(value) {
    if (typeof value === 'string') {
      if (Object.hasOwn(chinese, value)) return chinese[value];
      // Shared operation descriptions append Chinese permission guidance to
      // their English summary. Translate the prefix while retaining that guidance.
      const separator = value.indexOf('\n\n');
      if (separator !== -1 && Object.hasOwn(chinese, value.slice(0, separator))) {
        return chinese[value.slice(0, separator)] + value.slice(separator);
      }
      return value;
    }
    if (Array.isArray(value)) return value.map(translate);
    if (value && typeof value === 'object') return Object.fromEntries(Object.entries(value).map(([key, child]) => [key, translate(child)]));
    return value;
  }
  const result = translate(spec);
  for (const item of Object.values(result.paths)) {
    for (const operation of Object.values(item)) {
      for (const key of ['summary', 'description']) {
        if (operation[key]) assert.ok(han.test(operation[key]), `Missing Chinese operation ${key}: ${operation[key]}`);
      }
    }
  }
  function checkDescriptions(value) {
    if (!value || typeof value !== 'object') return;
    for (const [key, child] of Object.entries(value)) {
      if (['description', 'summary'].includes(key) && typeof child === 'string' && /[a-z]{3}/i.test(child) && !/^[A-Z0-9_ /]+$/.test(child)) {
        assert.ok(han.test(child), `Missing Chinese OpenAPI translation: ${child}`);
      }
      checkDescriptions(child);
    }
  }
  checkDescriptions(result);
  return result;
}

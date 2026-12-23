import assert from 'node:assert/strict';
import { test } from 'node:test';
import { savedSecretStatus } from './environment.ts';

for (const [from, to] of [
  ['build', 'runtime'],
  ['runtime', 'build'],
]) {
  test(`a saved ${from} secret needs a replacement when moved to ${to}`, () => {
    const old = { key: 'TOKEN', secret: true, configured: true, scope: from };
    const moved = { ...old, scope: to };
    const saved = [old];
    assert.equal(savedSecretStatus(saved, [moved], moved), 'moved');
    assert.equal(savedSecretStatus(saved, [moved], { ...moved, value: 'replacement' }), undefined);
    assert.equal(savedSecretStatus(saved, [old], old), 'retained');
    assert.equal(savedSecretStatus(saved, [moved, old], moved), undefined);
    assert.equal(savedSecretStatus(saved, [moved, old], old), 'retained');
    assert.equal(savedSecretStatus([old, moved], [moved], moved), 'retained');
    assert.equal(savedSecretStatus([], [moved], moved), undefined);
    const both = { ...old, scope: 'both' };
    assert.equal(savedSecretStatus(saved, [both], both), 'retained');
    assert.equal(savedSecretStatus([both], [moved], moved), 'retained');
  });
}

import assert from 'node:assert/strict';
import { test } from 'node:test';
import asyncValidator from '@rc-component/async-validator';
import { MAX_LENGTHS } from './limits.ts';
import { validNameRegex } from './pattern.ts';
import { userDisplayNameRules } from './user-display-name.ts';

function validate(firstName, required = true) {
  const rules = userDisplayNameRules((id) => id, required);
  return new asyncValidator.default({ firstName: rules }).validate({ firstName });
}

test('display names allow spaces without changing login names', async () => {
  for (const name of ['Ada Lovelace', ' 王  小明 ', '山田　太郎', 'R&D + QA_1-2.3@HQ']) {
    await validate(name);
    await validate(name, false);
    assert.equal(validNameRegex.test(name), false);
  }
});

test('only account management accepts an omitted name, and neither form accepts blank or invalid names', async () => {
  await validate('', false);
  await assert.rejects(validate(''));
  for (const name of ['   ', '　', 'a\tb', 'a\nb', 'a*b']) {
    await assert.rejects(validate(name));
    await assert.rejects(validate(name, false));
  }
});

test('the length limit counts Unicode characters and internal spaces after trimming', async () => {
  const name = '𠀀'.repeat(MAX_LENGTHS.userDisplayName - 2) + ' 李';
  await validate('  ' + name + '  ');
  await assert.rejects(validate(name + '华'));
});

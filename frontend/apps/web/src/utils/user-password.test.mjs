import assert from 'node:assert/strict';
import { test } from 'node:test';
import asyncValidator from '@rc-component/async-validator';
import { changePasswordRules } from './user-password.ts';

const rules = changePasswordRules((id) => id);

function validate(values) {
  const form = { getFieldValue: (name) => values[name] };
  const fields = Object.fromEntries(
    Object.entries(rules).map(([name, items]) => [
      name,
      items.map((item) => (typeof item === 'function' ? item(form) : item)),
    ])
  );
  return new asyncValidator.default(fields).validate(values, { firstFields: true });
}

const change = (oldPassword, password, confirmPassword = password) =>
  validate({ oldPassword, password, confirmPassword });

test('the current password is required but does not have to satisfy the new password policy', async () => {
  for (const current of ['tier0', 'x'.repeat(48), '旧口令[]']) {
    await change(current, 'a'.repeat(32));
  }
  for (const current of ['', '   ']) {
    await assert.rejects(change(current, 'password8'));
  }
});

test('new passwords follow the IAM limits in Unicode characters and UTF-8 bytes after trimming', async () => {
  for (const valid of ['x'.repeat(8), 'x'.repeat(32), '界'.repeat(24), '𠀀'.repeat(18)]) {
    await change('tier0', valid);
  }
  for (const invalid of ['', ' 1234567 ', 'x'.repeat(33), '界'.repeat(25), '𠀀'.repeat(19)]) {
    await assert.rejects(change('tier0', invalid));
  }
});

test('the new password must differ from the current password and match the confirmation', async () => {
  await assert.rejects(change('oldpass1', ' oldpass1 '));
  await assert.rejects(change('oldpass1', 'newpass1', ''));
  await assert.rejects(change('oldpass1', 'newpass1', 'newpass2'));
});

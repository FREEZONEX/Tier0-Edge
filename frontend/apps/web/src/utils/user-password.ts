import type { Rule } from 'antd/es/form';
import type { useTranslate } from '@/hooks';
import { passwordLength } from './pattern.ts';

// bcrypt limits UTF-8 bytes separately from the IAM character count.
const passwordMaxBytes = 72;

export function changePasswordRules(
  t: ReturnType<typeof useTranslate>
): Record<'oldPassword' | 'password' | 'confirmPassword', Rule[]> {
  const required = { required: true, whitespace: true, message: t('rule.required') };
  return {
    // Existing credentials include both short defaults and long installer-generated passwords.
    oldPassword: [required],
    password: [
      required,
      ({ getFieldValue }) => ({
        async validator(_, value: string) {
          const password = value.trim();
          const length = Array.from(password).length;
          if (length < passwordLength.min || length > passwordLength.max) {
            throw new Error(t('rule.passwordLength', passwordLength));
          }
          if (new TextEncoder().encode(password).byteLength > passwordMaxBytes) {
            throw new Error(t('rule.passwordBytes', { max: passwordMaxBytes }));
          }
          if (password === getFieldValue('oldPassword')?.trim()) {
            throw new Error(t('account.passwordSame'));
          }
        },
      }),
    ],
    confirmPassword: [
      required,
      ({ getFieldValue }) => ({
        async validator(_, value: string) {
          if (value !== getFieldValue('password')) {
            throw new Error(t('account.passwordMatch'));
          }
        },
      }),
    ],
  };
}

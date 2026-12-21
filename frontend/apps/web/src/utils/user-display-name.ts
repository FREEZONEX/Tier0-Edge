import type { Rule } from 'antd/es/form';
import type { useTranslate } from '@/hooks';
import { MAX_LENGTHS } from './limits.ts';

export const userDisplayNameRules = (formatMessage: ReturnType<typeof useTranslate>, required: boolean): Rule[] => [
  {
    required,
    whitespace: true,
    message: formatMessage(required ? 'rule.required' : 'common.prohibitSpacesTip'),
  },
  {
    pattern: /^[\p{L}\p{N}\p{Zs}_\-.@&+]+$/u,
    message: formatMessage('rule.userDisplayName'),
  },
  {
    transform: (value?: string) => value?.trim(),
    max: MAX_LENGTHS.userDisplayName,
    message: formatMessage('uns.labelMaxLength', {
      label: formatMessage('account.displayName'),
      length: MAX_LENGTHS.userDisplayName,
    }),
  },
];

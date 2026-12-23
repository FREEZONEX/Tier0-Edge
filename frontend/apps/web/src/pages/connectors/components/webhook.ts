import type { ConnectorInput, WebhookHeader } from '@/apis/core-api/connector';

export type EditorValues = ConnectorInput & { bodyMode?: 'default' | 'custom' };

export const MAX_HEADERS = 20;
export const DEFAULT_TEMPLATE = JSON.stringify({ title: '{{title}}', content: '{{content}}' }, null, 2);
export const JSON_VARIABLES = ['{{title}}', '{{content}}', '{{severity}}', '{{timestamp}}'];
// 保持已有 Webhook 请求体可编辑，告警字段只在告警配置中提供给用户。
const supportedVariables = new Set([
  ...JSON_VARIABLES,
  '{{deviceName}}',
  '{{pointName}}',
  '{{streamName}}',
  '{{value}}',
  '{{threshold}}',
  '{{unit}}',
]);

const encoder = new TextEncoder();
const reserved = new Set([
  'host',
  'authorization',
  'content-type',
  'content-length',
  'content-encoding',
  'connection',
  'keep-alive',
  'transfer-encoding',
  'te',
  'trailer',
  'upgrade',
  'expect',
  'cookie',
  'set-cookie',
  'forwarded',
  'via',
  'x-real-ip',
  'proxy',
]);

export function webhookOrigin(url?: string) {
  if (!url || !/^https?:\/\/[^/?#@]/i.test(url) || /[\s#\\]/.test(url)) return;
  try {
    const target = new URL(url);
    if (!target.username && !target.password && target.port !== '0') return target.origin;
  } catch {
    return;
  }
}

export function headerIssue(name: string, headers: WebhookHeader[]) {
  if (!/^[!#$%&'*+.^_\x60|~0-9A-Za-z-]{1,128}$/.test(name)) return 'connector.invalidHeader';
  const key = name.toLowerCase();
  const canonical = key.replaceAll('_', '-');
  if (reserved.has(canonical) || /^(proxy-|x-forwarded-)/.test(canonical)) return 'connector.reservedHeader';
  if (headers.filter((header) => header.name?.toLowerCase() === key).length > 1) return 'connector.duplicateHeader';
}

export function validCredential(value: string, field: 'username' | 'token' | 'secret') {
  if (!value.trim() || encoder.encode(value).length > 4096 || /\p{Cc}/u.test(value)) return false;
  if (field === 'username') return !value.includes(':');
  if (field === 'token') return !/\s/.test(value);
  return true;
}

export function webhookInput({ config, bodyMode }: EditorValues): ConnectorInput['config'] {
  const { method, url, authType, headers, bodyTemplate, username, password, token } = config;
  return {
    method,
    url: url?.trim(),
    authType,
    ...(authType === 'basic' && { username, password }),
    ...(authType === 'bearer' && { token }),
    headers: headers || [],
    bodyTemplate: bodyMode === 'custom' ? bodyTemplate : '',
  };
}

// 仅校验，直接提交原文，避免重新序列化改变大整数和小数精度。
export function bodyIssue(template: string) {
  if (encoder.encode(template).length > 16 * 1024) return 'connector.templateSize';
  let invalidVariable = false;
  try {
    const parsed = JSON.parse(template, (key, value) => {
      if (key.includes('{{') || key.includes('}}')) invalidVariable = true;
      if (typeof value === 'string') {
        const tokens = value.match(/\{\{[a-zA-Z]+\}\}|\{\{|\}\}/g);
        if (tokens?.some((token) => !supportedVariables.has(token))) invalidVariable = true;
      }
      return value;
    });
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return 'connector.invalidJson';
  } catch {
    return 'connector.invalidJson';
  }
  if (invalidVariable) return 'connector.invalidVariable';
}

import type { ConnectorInput, WebhookHeader } from '@/apis/core-api/connector';

export type EditorValues = ConnectorInput & { bodyMode?: 'default' | 'custom' };

export const MAX_HEADERS = 20;
export const DEFAULT_TEMPLATE = JSON.stringify({ title: '{{title}}', content: '{{content}}' }, null, 2);
export const VARIABLES = ['title', 'content', 'severity', 'timestamp'] as const;
type Variable = (typeof VARIABLES)[number];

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

// 预览只显示源站，路径和查询参数可能携带凭据。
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

const hasBraces = (text: string) => text.includes('{{') || text.includes('}}');

export function sampleMessage(text: string, timestamp: string) {
  if (text.includes('{{{')) return;
  const sample = { title: 'Tier0', content: 'Connector test', severity: 'warning', timestamp };
  const result = text.replace(/\{\{(title|content|severity|timestamp)\}\}/g, (_, name: Variable) => sample[name]);
  return hasBraces(result) ? undefined : result;
}

// 先校验完整 JSON，再单独替换字符串值。保留原文中的大整数和小数精度。
export function previewBody(template: string, timestamp: string) {
  if (encoder.encode(template).length > 16 * 1024) return { error: 'connector.templateSize' };
  try {
    const parsed = JSON.parse(template);
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return { error: 'connector.invalidJson' };
  } catch {
    return { error: 'connector.invalidJson' };
  }
  let invalidVariable = false;
  const body = template.replace(/("(?:[^"\\]|\\.)*")(\s*:)?/g, (raw, quoted: string, colon?: string) => {
    const value: string = JSON.parse(quoted);
    if (!hasBraces(value)) return raw;
    const result = sampleMessage(value, timestamp);
    if (colon || result === undefined) {
      invalidVariable = true;
      return raw;
    }
    return JSON.stringify(result);
  });
  return invalidVariable ? { error: 'connector.invalidVariable' } : { body };
}

export function insertVariable(text: string, name: string, start: number, end: number) {
  const token = '{{' + name + '}}';
  const before = text.slice(0, start);
  // 直接从菜单添加变量时，未定位的光标通常在文档开头或末尾。
  if (start === end && (!before.trim() || !text.slice(end).trim() || /^\s*\{\s*\}\s*$/.test(text))) {
    const found = text.indexOf(token);
    if (found >= 0) return { text, cursor: found + token.length };
    if (!text.trim() || /^\s*\{\s*\}\s*$/.test(text)) {
      const body = JSON.stringify({ [name]: token }, null, 2);
      return { text: body, cursor: body.indexOf(token) + token.length };
    }
    if (text.trim().endsWith('}') && !text.includes(JSON.stringify(name))) {
      const prefix = text.slice(0, text.lastIndexOf('}')).trimEnd();
      const row = prefix + ',\n  ' + JSON.stringify(name) + ': "' + token;
      return { text: row + '"\n}', cursor: row.length };
    }
  }
  const insideString = (before.replace(/\\./g, '').match(/"/g)?.length ?? 0) % 2 === 1;
  const insertion = insideString ? token : JSON.stringify(token);
  return { text: before + insertion + text.slice(end), cursor: start + insertion.length };
}

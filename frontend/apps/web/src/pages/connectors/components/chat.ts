import type { ChatKind, ChatSettings, Connector, ConnectorInput } from '@/apis/core-api/connector';

export const MAX_MENTIONS = 20;
export const TITLE_LIMIT = 200;
export const MESSAGE_LIMIT = 4096;
export const DEFAULT_TITLE = '{{title}}';
export const DEFAULT_MESSAGE = '{{content}}';
const encoder = new TextEncoder();

export function chatDefaults(initial?: Connector) {
  const config = initial?.config;
  return {
    enabled: initial?.enabled ?? true,
    name: initial?.name,
    config: {
      ...config,
      messageFormat: config?.messageFormat || 'text',
      titleTemplate: config?.titleTemplate || DEFAULT_TITLE,
      messageTemplate: config?.messageTemplate || DEFAULT_MESSAGE,
    },
  };
}

export function mentionedUsers(config: ChatSettings = {}) {
  return config.messageFormat === 'markdown' ? [] : [...(config.mentionUsers || []), ...(config.mentionMobiles || [])];
}

export function hasMessageSettings(initial?: Connector) {
  const config = initial?.config;
  return !!(
    initial?.hasSigningSecret ||
    config?.detailUrl ||
    config?.senderName ||
    mentionedUsers(config).length ||
    config?.titleTemplate ||
    config?.messageTemplate ||
    (config?.messageFormat && config.messageFormat !== 'text')
  );
}

export function chatInput(kind: ChatKind, { config, clearSigningSecret }: ConnectorInput): ConnectorInput['config'] {
  const { titleTemplate, messageTemplate, messageFormat, mentionUsers, mentionMobiles } = config;
  return {
    url: config.url?.trim(),
    titleTemplate: titleTemplate === DEFAULT_TITLE ? undefined : titleTemplate?.trim(),
    messageTemplate: messageTemplate === DEFAULT_MESSAGE || !messageTemplate?.trim() ? undefined : messageTemplate,
    ...(kind === 'teams' && { detailUrl: config.detailUrl?.trim() }),
    ...(kind === 'discord' && { senderName: config.senderName?.trim() }),
    ...(kind === 'feishu' && {
      messageFormat,
      signingSecret: clearSigningSecret ? undefined : config.signingSecret?.trim(),
    }),
    ...(kind === 'wecom' && { messageFormat, ...(messageFormat === 'text' && { mentionUsers, mentionMobiles }) }),
  };
}

export function validDetailUrl(value: string) {
  if (!/^https?:\/\/[^/?#@]/i.test(value) || /[\s\\]/.test(value) || encoder.encode(value).length > 2048) return false;
  try {
    const url = new URL(value);
    return !url.username && !url.password && url.port !== '0';
  } catch {
    return false;
  }
}

export function validMentions(values: string[], mobile: boolean) {
  const pattern = mobile ? /^\+?\d{5,20}$/ : /^[a-zA-Z0-9][a-zA-Z0-9_.@-]{0,63}$/;
  return values.length <= MAX_MENTIONS && values.every((item) => pattern.test(item));
}

// 企业微信按 UTF-8 字节截断，Discord 按 UTF-16 长度截断。预览不拆分字符。
export function chatText(kind: ChatKind, message: string, markdown: boolean) {
  if (kind === 'wecom') message = message.replaceAll('<@', '＜@');
  if (kind === 'feishu') message = message.replace(/<at([\s>])/gi, '＜at$1');
  const limit = kind === 'wecom' ? (markdown ? 4096 : 2048) : 2000;
  const length = (value: string) => (kind === 'wecom' ? encoder.encode(value).length : value.length);
  if ((kind !== 'wecom' && kind !== 'discord') || length(message) <= limit) return message;
  let remaining = limit - length('…');
  let text = '';
  for (const character of message) {
    remaining -= length(character);
    if (remaining < 0) break;
    text += character;
  }
  return text + '…';
}

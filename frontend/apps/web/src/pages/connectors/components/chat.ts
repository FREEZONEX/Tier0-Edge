import type { ChatKind, ChatSettings, Connector, ConnectorInput } from '@/apis/core-api/connector';

export const MAX_MENTIONS = 20;
const encoder = new TextEncoder();

export function chatDefaults(initial?: Connector) {
  const config = initial?.config;
  return {
    enabled: initial?.enabled ?? true,
    name: initial?.name,
    config: {
      ...config,
      messageFormat: config?.messageFormat || 'text',
    },
  };
}

export function mentionedUsers(config: ChatSettings = {}) {
  return config.messageFormat === 'markdown' ? [] : [...(config.mentionUsers || []), ...(config.mentionMobiles || [])];
}

export function chatInput(kind: ChatKind, { config, clearSigningSecret }: ConnectorInput): ConnectorInput['config'] {
  const { messageFormat, mentionUsers, mentionMobiles } = config;
  return {
    url: config.url?.trim(),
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

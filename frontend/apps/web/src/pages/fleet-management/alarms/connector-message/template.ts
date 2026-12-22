import type { AlarmConnectorMessage } from '@/apis/core-api/fleet-alarms';

export const DEFAULT_TEMPLATES = { titleTemplate: '{{title}}', messageTemplate: '{{content}}' };
export type TemplateField = keyof AlarmConnectorMessage;
const limits = { titleTemplate: 200, messageTemplate: 4096 };
export const ALARM_VARIABLES = [
  'deviceName',
  'pointName',
  'value',
  'threshold',
  'unit',
  'streamName',
  'severity',
] as const;
export const MESSAGE_VARIABLES = ['title', 'content', 'timestamp'] as const;
export type Variable = (typeof MESSAGE_VARIABLES)[number] | (typeof ALARM_VARIABLES)[number];
export type Sample = Record<Variable, string>;
const variables = new Set<string>([...MESSAGE_VARIABLES, ...ALARM_VARIABLES]);

// 示例统一使用同一条越上限告警。设备名来自点位记录，不能用数据流名称替代。
export function alarmExample(t: (key: string) => string): Sample {
  const deviceName = t('exampleDevice');
  const streamName = t('exampleStream');
  const pointName = t('examplePoint');
  const value = '92.6';
  const threshold = '85';
  const unit = '°C';
  const severity = 'critical';
  const timestamp = '2026-12-21T08:30:00Z';
  return {
    deviceName,
    streamName,
    pointName,
    value,
    threshold,
    unit,
    severity,
    timestamp,
    title: [t('notice.open'), severity].join(' · '),
    content: [streamName, pointName, value + ' > ' + threshold + ' ' + unit, timestamp].join(' · '),
  };
}

function expand(text: string, sample?: Sample) {
  // 与服务端一致，按原模板顺序匹配，替换后的内容不再解析。
  let invalid = false;
  const result = text.replace(/\{\{([a-zA-Z]+)\}\}|\{\{|\}\}/g, (_, name: Variable) => {
    if (!variables.has(name)) invalid = true;
    return sample?.[name] ?? '';
  });
  return invalid ? undefined : result;
}

export function templateIssue(field: TemplateField, value = '') {
  if ([...value].length > limits[field]) return { key: 'rule.customCharacterLimit', length: limits[field] };
  if (field === 'titleTemplate' ? /\p{Cc}/u.test(value) : value.includes('\0'))
    return { key: 'connector.controlInvalid' };
  if (expand(value) === undefined) return { key: 'fleet.alarm.unknownVariable' };
}

export function invalidMessage({ titleTemplate, messageTemplate }: AlarmConnectorMessage) {
  return !!(templateIssue('titleTemplate', titleTemplate) || templateIssue('messageTemplate', messageTemplate));
}

export function previewMessage({ titleTemplate = '', messageTemplate = '' }: AlarmConnectorMessage, sample: Sample) {
  const title = expand(titleTemplate, sample);
  const content = expand(messageTemplate, sample);
  if (title === undefined || content === undefined) return;
  return {
    title: title.trim().replace(/\r\n?|\n/g, ' ') || sample.title,
    content: content.trim() ? content : sample.content,
  };
}

// 模板属于本组连接器。切回默认或移除最后一个连接器后，不带出原模板。
export function withConnectorMessage<T extends { connectorIds?: string[] }>(
  targets: T,
  template: AlarmConnectorMessage
): T & AlarmConnectorMessage {
  const next: T & AlarmConnectorMessage = { ...targets };
  delete next.titleTemplate;
  delete next.messageTemplate;
  if (targets.connectorIds?.length) {
    if (template.titleTemplate !== undefined) next.titleTemplate = template.titleTemplate;
    if (template.messageTemplate !== undefined) next.messageTemplate = template.messageTemplate;
  }
  return next;
}

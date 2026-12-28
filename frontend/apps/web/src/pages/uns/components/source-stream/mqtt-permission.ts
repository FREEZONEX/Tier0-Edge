export type MqttPermissionMode = 'all' | 'specified' | 'none';
export type MqttPermissionKind = 'publish' | 'subscribe';
export type MqttPermissionIssue = 'required' | 'all' | 'wildcards';

export function modeOfPermissionTopics(topics: readonly string[] | undefined): MqttPermissionMode {
  if (!topics?.length) return 'none';
  if (topics.length === 1 && topics[0] === '#') return 'all';
  return 'specified';
}

export function topicsForPermissionMode(
  mode: MqttPermissionMode,
  topics: readonly string[] | undefined = []
): string[] {
  if (mode === 'all') return ['#'];
  if (mode === 'none') return [];
  if (modeOfPermissionTopics(topics) === 'all') return [];
  return [...(topics ?? [])];
}

export function validatePermissionTopics(
  mode: MqttPermissionMode,
  topics: readonly string[],
  kind: MqttPermissionKind
): MqttPermissionIssue | undefined {
  if (mode !== 'specified') return;
  if (!topics.length || topics.every((topic) => !topic.trim())) return 'required';
  if (topics.some((topic) => topic.trim() === '#')) return 'all';
  if (kind === 'subscribe' && topics.some((topic) => /[+#]/.test(topic))) return 'wildcards';
}

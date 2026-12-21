import { matchesFilter } from '../metadata/connections/namespace-topic-subscription.ts';

export function topicMatcher(pattern: string) {
  const levels = pattern.split('/');
  const system = pattern.startsWith('$');
  return (topic: string) =>
    !/[+#]/.test(topic) && (system || !topic.startsWith('$')) && matchesFilter(topic.split('/'), levels);
}

export function topicFolders(topics: string[]) {
  const counts = new Map<string, number>();
  for (const topic of topics) {
    for (let i = topic.indexOf('/'); i >= 0; i = topic.indexOf('/', i + 1)) {
      const path = topic.slice(0, i);
      counts.set(path, (counts.get(path) ?? 0) + 1);
    }
  }
  return Array.from(counts, ([path, count]) => ({
    value: path + '/#',
    label: (path || '/') + ' · ' + count.toLocaleString(),
  }));
}

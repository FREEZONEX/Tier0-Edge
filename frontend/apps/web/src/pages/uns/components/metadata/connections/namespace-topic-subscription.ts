import type { MqttClient } from 'mqtt';

export type NamespaceTopicMessage = { sourceID: string; payload: string; receivedAt: number; truncated?: boolean };
export type TopicSnapshot = {
  status: 'idle' | 'connecting' | 'live' | 'partial' | 'unavailable';
  topics: ReadonlyMap<string, readonly NamespaceTopicMessage[]>;
  limited: boolean;
};
export type TopicSource = { sourceID: string; prefix: string; filters: string[] };
type Session = { client: MqttClient; sources: TopicSource[]; partial: boolean };

// Bound both rendering frequency and per-view memory for high-rate telemetry.
const FRAME_MS = 250;
const MAX_TOPICS = 512;
const HISTORY_LENGTH = 5;
const MAX_PAYLOAD_BYTES = 4096;
export const idleTopics: TopicSnapshot = { status: 'idle', topics: new Map(), limited: false };

export function matchesFilter(path: string[], filter: string[]) {
  for (let i = 0; i < filter.length; i++) {
    if (filter[i] === '#') return i === filter.length - 1;
    if (i >= path.length || (filter[i] !== '+' && filter[i] !== path[i])) return false;
  }
  return path.length === filter.length;
}

export type TopicPayloadMode = 'history' | 'latest';
export function observeNamespaceTopics(
  open: () => Promise<Session>,
  onUpdate: (state: TopicSnapshot) => void,
  mode: TopicPayloadMode = 'history'
) {
  let stopped = false;
  let current: MqttClient | undefined;
  let retry: ReturnType<typeof setTimeout> | undefined;
  let frame: ReturnType<typeof setTimeout> | undefined;
  let retryDelay = 1000;
  // A short-lived observer renews its session while the panel is open. Keep
  // samples across renewal only after the identical scopes are granted again.
  let previousScope: string | undefined;
  let topics = new Map<string, NamespaceTopicMessage[]>();
  let limited = false;

  async function start() {
    if (stopped) return;
    onUpdate({ ...idleTopics, status: 'connecting' });
    let session: Session;
    try {
      session = await open();
    } catch {
      if (!stopped) onUpdate({ ...idleTopics, status: 'unavailable' });
      return;
    }
    const { client, sources } = session;
    if (stopped) {
      client.end(true);
      return;
    }
    current = client;
    const scope = JSON.stringify(sources.map(({ prefix, filters }) => [prefix, [...filters].sort()]).sort());
    if (scope !== previousScope) {
      previousScope = scope;
      topics = new Map();
      limited = false;
    }
    const allowed = new Map(
      sources.map(({ sourceID, prefix, filters }) => [
        sourceID,
        { prefix, localFilters: filters.map((filter) => filter.slice(prefix.length).split('/')) },
      ])
    );
    // The registry keeps complete latest messages. Evict older topics as a whole
    // rather than clipping JSON or retaining five copies of each large payload.
    let latestChars = 0;
    for (const history of topics.values()) latestChars += history[0].payload.length;
    let partial = session.partial;
    let live = false;

    const publish = () => {
      frame = undefined;
      if (current === client && live)
        onUpdate({ status: partial ? 'partial' : 'live', topics: new Map(topics), limited });
    };
    const finish = (reconnect: boolean) => {
      if (current !== client) return;
      current = undefined;
      clearTimeout(frame);
      frame = undefined;
      if (!reconnect) topics.clear();
      client.end(true);
      if (stopped) return;
      onUpdate({ ...idleTopics, status: 'unavailable' });
      if (reconnect) {
        retry = setTimeout(start, retryDelay);
        retryDelay = Math.min(30000, retryDelay * 2);
      }
    };
    const subscribe = () => {
      let pending = sources.length;
      if (!pending) return finish(false);
      for (const { sourceID, filters } of sources) {
        client.subscribe(filters, { qos: 0 }, (err, granted) => {
          if (current !== client) return;
          if (err || !granted || granted.length !== filters.length || granted.some((grant) => grant.qos !== 0)) {
            allowed.delete(sourceID);
            partial = true;
          }
          if (--pending) return;
          if (!allowed.size) return finish(false);
          // Retained messages can arrive before SUBACK. Expose only sources confirmed by the broker.
          if (allowed.size !== sources.length) {
            for (const [path, history] of topics) {
              const visible = history.filter((message) => allowed.has(message.sourceID));
              if (visible.length) topics.set(path, visible);
              else {
                latestChars -= history[0].payload.length;
                topics.delete(path);
              }
            }
          }
          live = true;
          retryDelay = 1000;
          publish();
        });
      }
    };
    client.on('error', () => finish(true));
    client.once('close', () => finish(true));
    client.on('message', (wireTopic, bytes) => {
      if (current !== client) return;
      // Enterprise managed topics use $tier0/source/{sourceId}/{credentialRef}/.
      const sourceID = wireTopic.split('/', 3)[2];
      const source = sourceID && allowed.get(sourceID);
      if (!source || !wireTopic.startsWith(source.prefix)) return;
      const topic = wireTopic.slice(source.prefix.length);
      const levels = topic.split('/');
      if (!topic || !source.localFilters.some((filter) => matchesFilter(levels, filter))) return;
      if (mode === 'latest') {
        const payload = bytes.toString('utf8');
        latestChars -= topics.get(topic)?.[0].payload.length ?? 0;
        topics.delete(topic);
        topics.set(topic, [{ sourceID, payload, receivedAt: Date.now() }]);
        latestChars += payload.length;
        const budget = MAX_TOPICS * HISTORY_LENGTH * MAX_PAYLOAD_BYTES;
        while (topics.size > MAX_TOPICS || (topics.size > 1 && latestChars > budget)) {
          const oldest = topics.entries().next().value!;
          latestChars -= oldest[1][0].payload.length;
          topics.delete(oldest[0]);
          limited = true;
        }
      } else if (!topics.has(topic) && topics.size >= MAX_TOPICS) {
        if (limited) return;
        limited = true;
      } else {
        const truncated = bytes.length > MAX_PAYLOAD_BYTES;
        const payload = truncated
          ? new TextDecoder('utf-8', { ignoreBOM: true }).decode(bytes.subarray(0, MAX_PAYLOAD_BYTES), {
              stream: true,
            }) + '…'
          : bytes.toString('utf8');
        topics.set(topic, [
          { sourceID, payload, receivedAt: Date.now(), truncated },
          ...(topics.get(topic) ?? []).slice(0, HISTORY_LENGTH - 1),
        ]);
      }
      if (live && frame === undefined) frame = setTimeout(publish, FRAME_MS);
    });
    if (client.connected) subscribe();
    else client.once('connect', subscribe);
  }
  void start();
  return () => {
    stopped = true;
    clearTimeout(retry);
    clearTimeout(frame);
    const client = current;
    current = undefined;
    topics.clear();
    client?.end(true);
  };
}

import { listMqttAuthClients, listMqttSessions, type MqttAuthClient, type MqttSession } from './mqtt-auth';

export type ConnectionRow = {
  key: string;
  credential?: MqttAuthClient;
  sessions: MqttSession[];
  child?: boolean;
  children?: ConnectionRow[];
};
export type ConnectionSnapshot = { list: ConnectionRow[]; brokerAvailable: boolean; credentialsAvailable: boolean };

// 与后端 MQTT 鉴权的 allowInternalMqttUsername 保持一致。
const internalMqttUsernames = new Set(['backend', 'sourceflow', 'eventflow']);

export function mergeConnections(credentials: MqttAuthClient[], sessions: MqttSession[]): ConnectionRow[] {
  const byUsername = new Map<string, ConnectionRow>();
  const saved = credentials.map((credential) => {
    const row = { key: `credential:${credential.id}`, credential, sessions: [] as MqttSession[] };
    if (credential.username) byUsername.set(credential.username, row);
    return row;
  });
  const rows = new Set<ConnectionRow>();
  for (const session of sessions) {
    if (internalMqttUsernames.has(session.username.trim())) continue;
    if (session.username === '1&open' && /^1&h\.[A-Za-z0-9_-]{1,64}\.[a-z0-9]{8,32}$/.test(session.clientId)) continue;
    const row = byUsername.get(session.username) ?? { key: `session:${session.clientId}`, sessions: [] };
    row.sessions.push(session);
    rows.add(row);
  }
  saved.forEach((row) => rows.add(row));
  return [...rows];
}

export async function loadConnections(signal: AbortSignal): Promise<ConnectionSnapshot> {
  const sessions = new Map<string, MqttSession>();
  const broker = async () => {
    let total: number | undefined;
    let complete = true;
    try {
      for (let page = 1; ; page++) {
        signal.throwIfAborted();
        const result = await listMqttSessions({ page, size: 100 }, signal);
        if (result.total === undefined || !Number.isSafeInteger(result.total) || result.total < 0) return false;
        total ??= result.total;
        if (total !== result.total) complete = false;
        result.list.forEach((session) => sessions.set(session.clientId, session));
        if (!result.hasNext || !result.list.length || page * 100 >= Math.min(total, result.total)) break;
      }
      return complete && sessions.size === total;
    } catch {
      signal.throwIfAborted();
      return false;
    }
  };
  const [credentials, brokerAvailable] = await Promise.all([
    listMqttAuthClients({ type: 'device' }, signal).then(
      (result) => result.data as MqttAuthClient[],
      () => undefined
    ),
    broker(),
  ]);
  signal.throwIfAborted();
  return {
    list: mergeConnections(credentials ?? [], [...sessions.values()]),
    brokerAvailable,
    credentialsAvailable: credentials !== undefined,
  };
}

export function filterConnections(
  snapshot: ConnectionSnapshot,
  keyword: string,
  exactClientId: string,
  status: string
) {
  const needle = keyword.trim().toLowerCase();
  return snapshot.list.filter(({ credential, sessions }) => {
    if (status === 'online' && !sessions.length) return false;
    if (status === 'offline' && (sessions.length || !snapshot.brokerAvailable)) return false;
    if (exactClientId)
      return credential?.clientId === exactClientId || sessions.some((s) => s.clientId === exactClientId);
    return (
      !needle ||
      [
        credential?.name,
        credential?.username,
        credential?.clientId,
        credential?.description,
        ...sessions.flatMap((s) => [s.clientId, s.username, s.ip]),
      ].some((value) => value?.toLowerCase().includes(needle))
    );
  });
}

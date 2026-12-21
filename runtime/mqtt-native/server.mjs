// Native validation broker. MQTT 3.1.1; sessions/retained messages are in memory.
// Product authentication and topic ACLs remain owned by Backend.
import { Aedes } from 'aedes';
import net from 'node:net';
import http from 'node:http';
import https from 'node:https';
import { timingSafeEqual } from 'node:crypto';
import { WebSocketServer, createWebSocketStream } from 'ws';

const env = process.env;
for (const key of ['MQTT_BACKEND_PASSWORD', 'EMQX_API_KEY', 'EMQX_API_SECRET', 'NATIVE_BACKEND_URL']) {
  if (!env[key]) throw new Error(`Missing ${key}`);
}
const same = (a, b) => {
  const x = Buffer.from(a || ''); const y = Buffer.from(b || '');
  return x.length === y.length && timingSafeEqual(x, y);
};
const decisionURLs = {
  auth: new URL(`${env.NATIVE_BACKEND_URL}/api/core/mqtt/auth`),
  acl: new URL(`${env.NATIVE_BACKEND_URL}/api/core/mqtt/acl`),
};
function decision(path, data) {
  return new Promise(resolve => {
    const url = decisionURLs[path];
    const transport = url.protocol === 'https:' ? https : http;
    const body = Buffer.from(JSON.stringify(data));
    const request = transport.request(url, {
      method: 'POST',
      headers: { 'content-type': 'application/json', 'content-length': body.length },
      signal: AbortSignal.timeout(4000),
    }, response => {
      response.on('error', () => resolve(false));
      if (response.statusCode < 200 || response.statusCode >= 300) {
        response.resume();
        resolve(false);
        return;
      }
      response.setEncoding('utf8');
      let result = '';
      response.on('data', chunk => { result += chunk; });
      response.on('end', () => {
        try {
          const response = JSON.parse(result);
          resolve(response.result === 'allow' ? response : null);
        } catch {
          resolve(false);
        }
      });
    });
    request.on('error', () => resolve(false));
    request.end(body);
  }).catch(() => false);
}
const broker = await Aedes.createBroker();
// Only Backend can identify a device. Keep its canonical username separate
// from ClientID (which may have a random suffix) and account aliases.
const pending = new Set();
function manageable(client) {
  return client && !client.closed && !client.internalAccount;
}
broker.authenticate = (client, username, password, callback) => {
  client.ip = client.conn.remoteAddress || client.connDetails?.remoteAddress;
  client.nativeUsername = username || '';
  client.nativeInternal = username === 'backend' && same(password, env.MQTT_BACKEND_PASSWORD);
  if (client.nativeInternal) {
    client.internalAccount = true;
    return callback(null, true);
  }
  pending.add(client);
  decision('auth', {
    username: client.nativeUsername, password: password?.toString() || '',
    clientid: client.id, peerhost: client.ip, protoName: 'MQTT',
  }).then(result => {
    pending.delete(client);
    if (!result || client.invalidated?.has(result.deviceUsername)) return callback(null, false);
    delete client.invalidated;
    client.deviceUsername = result.deviceUsername;
    client.internalAccount = result.is_superuser || result.systemClient ||
      ['backend', 'sourceflow', 'eventflow'].includes(client.nativeUsername.trim()) ||
      /^(topic-observer|stream-publisher|fleet:v2):/.test(client.nativeUsername) ||
      (client.nativeUsername === '1&open' && /^1&h\.[A-Za-z0-9_-]{1,64}\.[a-z0-9]{8,32}$/.test(client.id));
    callback(null, true);
  });
};
broker.on('clientReady', client => { client.connectedAt = new Date().toISOString(); });
const acl = (client, topic, action) => client?.nativeInternal ? Promise.resolve(true) : decision('acl', {
  username: client?.nativeUsername || '', clientid: client?.id || '', topic, action,
});
broker.authorizePublish = (client, packet, callback) => {
  acl(client, packet.topic, 'publish').then(allow => callback(allow ? null : new Error('publish denied')));
};
broker.authorizeSubscribe = (client, sub, callback) => {
  acl(client, sub.topic, 'subscribe').then(allow => callback(null, allow ? sub : null));
};
// Avoid logging usernames, credentials or business payloads.
broker.on('clientError', () => {});
broker.on('connectionError', () => {});
const tcp = net.createServer(broker.handle);
tcp.listen(Number(env.NATIVE_MQTT_PORT), '127.0.0.1');

function listClients(query, res) {
  const page = Number(query.get('page') ?? 1);
  const limit = Number(query.get('limit') ?? 100);
  const keyword = query.get('like_clientid') || '';
  if (!Number.isInteger(page) || page < 1 || page > 100000 ||
      !Number.isInteger(limit) || limit < 1 || limit > 100 ||
      Buffer.byteLength(keyword) > 1024 || (query.has('conn_state') && query.get('conn_state') !== 'connected')) {
    res.writeHead(400).end();
    return;
  }
  const clients = Object.values(broker.clients).filter(client =>
    manageable(client) && client.connected && client.id.includes(keyword));
  const start = (page - 1) * limit;
  const data = clients.slice(start, start + limit).map(client => ({
    clientid: client.id, username: client.deviceUsername || client.nativeUsername, ip_address: client.ip,
    connected_at: client.connectedAt, connected: true,
  }));
  const meta = { count: clients.length, hasnext: start + limit < clients.length, page, limit };
  res.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify({ data, meta }));
}
function disconnect(client) {
  return new Promise(resolve => client.close(resolve));
}
function disconnectDevice(username) {
  // An authentication started before a password reset can finish after it.
  for (const client of pending) (client.invalidated ??= new Set()).add(username);
  return Promise.all(Object.values(broker.clients)
    .filter(client => manageable(client) && client.deviceUsername === username)
    .map(disconnect));
}
const clientsPath = '/api/v5/clients';
const expected = `Basic ${Buffer.from(`${env.EMQX_API_KEY}:${env.EMQX_API_SECRET}`).toString('base64')}`;
const admin = http.createServer((req, res) => {
  if (req.url === '/readyz' && req.method === 'GET') { res.end('ready'); return; }
  res.setHeader('Cache-Control', 'no-store');
  if (!same(req.headers.authorization, expected)) { res.writeHead(401).end(); return; }
  const [path, search] = req.url.split('?', 2);
  if (path === clientsPath) {
    const query = new URLSearchParams(search);
    if (req.method === 'GET') return listClients(query, res);
    if (req.method === 'DELETE') {
      const username = query.get('username');
      if (!username?.trim() || query.size !== 1) { res.writeHead(400).end(); return; }
      disconnectDevice(username).then(() => res.writeHead(204).end(), () => res.writeHead(500).end());
      return;
    }
  }
  if (req.method === 'DELETE' && path.startsWith(clientsPath + '/')) {
    let id;
    try { id = decodeURIComponent(path.slice(clientsPath.length + 1)); } catch { res.writeHead(400).end(); return; }
    const client = broker.clients[id];
    if (!manageable(client)) { res.writeHead(404).end(); return; }
    disconnect(client).then(() => res.writeHead(204).end());
    return;
  }
  res.writeHead(404).end();
});
const ws = new WebSocketServer({ server: admin, path: '/mqtt', maxPayload: 1024 * 1024 });
ws.on('connection', (socket, req) => {
  broker.handle(createWebSocketStream(socket), { connDetails: { remoteAddress: req.socket.remoteAddress } });
});
admin.listen(Number(env.NATIVE_MQTT_WS_PORT), '127.0.0.1');
const stop = () => { tcp.close(); ws.close(); admin.close(); broker.close(() => process.exit(0)); };
process.on('SIGINT', stop); process.on('SIGTERM', stop);

// Run with Node 22 after npm ci in runtime/mqtt-native. No installed Edge instance is used.
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { once } from 'node:events';
import http from 'node:http';
import { createRequire } from 'node:module';
import net from 'node:net';
import { test } from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';

const runtime = new URL('../runtime/mqtt-native/', import.meta.url);
const require = createRequire(new URL('package.json', runtime));
const mqtt = require('mqtt-packet');
const { WebSocket, createWebSocketStream } = require('ws');
const host = '127.0.0.1';
const secret = () => randomBytes(24).toString('hex');

async function listen(server) {
  server.listen(0, host);
  await once(server, 'listening');
  return server.address().port;
}

test('native MQTT sessions over TCP and WebSocket', { timeout: 15000 }, async t => {
  const internalPassword = secret();
  const password = secret();
  const token = secret();
  const pending = Promise.withResolvers();
  const release = Promise.withResolvers();
  const backend = http.createServer(async (req, res) => {
    let body = '';
    for await (const chunk of req) body += chunk;
    const input = JSON.parse(body);
    const allow = req.url === '/api/core/mqtt/auth' && input.password === password;
    if (input.clientid === '42-pending') {
      pending.resolve();
      await release.promise;
    }
    const device = ['42', '42&edgeNode'].includes(input.username);
    res.end(JSON.stringify({
      result: allow ? 'allow' : 'deny',
      deviceUsername: device ? '42' : undefined,
      systemClient: input.username === '88',
    }));
  });
  const backendPort = await listen(backend);
  const reserved = [net.createServer(), net.createServer()];
  const [tcpPort, adminPort] = await Promise.all(reserved.map(listen));
  await Promise.all(reserved.map(s => new Promise(resolve => s.close(resolve))));
  const broker = spawn(process.execPath, ['server.mjs'], {
    cwd: runtime,
    stdio: 'ignore',
    env: {
      MQTT_BACKEND_PASSWORD: internalPassword, EMQX_API_KEY: 'native', EMQX_API_SECRET: token,
      NATIVE_BACKEND_URL: `http://${host}:${backendPort}`,
      NATIVE_MQTT_PORT: tcpPort, NATIVE_MQTT_WS_PORT: adminPort,
    },
  });
  const streams = [];
  t.after(async () => {
    release.resolve();
    for (const stream of streams) stream.destroy();
    if (broker.exitCode === null && broker.signalCode === null) {
      const exited = once(broker, 'exit');
      broker.kill('SIGKILL');
      await exited;
    }
    backend.closeAllConnections();
    backend.close();
  });
  const url = `http://${host}:${adminPort}`;
  for (let i = 0; ; i++) {
    if (await fetch(url + '/readyz').then(r => r.ok, () => false)) break;
    assert.ok(i < 150 && broker.exitCode === null, 'isolated MQTT broker did not start');
    await delay(20);
  }
  const authorization = 'Basic ' + Buffer.from('native:' + token).toString('base64');
  const request = (suffix = '', method = 'GET', auth = authorization) =>
    fetch(url + '/api/v5/clients' + suffix, { method, headers: { authorization: auth } });
  const list = async (suffix = '') => {
    const res = await request(suffix);
    assert.equal(res.status, 200);
    return res.json();
  };
  async function connect(clientId, username, { ws = false, denied = false } = {}) {
    const socket = ws ? new WebSocket(`ws://${host}:${adminPort}/mqtt`) : net.connect(tcpPort, host);
    const stream = ws ? createWebSocketStream(socket) : socket;
    streams.push(stream);
    const parser = mqtt.parser();
    stream.on('data', chunk => parser.parse(chunk));
    const reply = once(parser, 'packet');
    stream.write(mqtt.generate({
      cmd: 'connect', protocolId: 'MQTT', protocolVersion: 4, clean: true,
      keepalive: 30, clientId, username, password: username === 'backend' ? internalPassword : password,
    }));
    const [ack] = await reply;
    assert.equal(ack.cmd, 'connack');
    assert.equal(ack.returnCode, denied ? 5 : 0);
    return socket;
  }

  assert.equal((await request('', 'GET', '')).status, 401);
  assert.equal((await request('?username=42', 'DELETE', '')).status, 401);
  for (const suffix of ['?page=0', '?limit=101', '?limit=1.2', '?conn_state=disconnected']) {
    assert.equal((await request(suffix)).status, 400);
  }
  for (const [id, username] of [
    ['edge_server_1', 'backend'], ['observer-1', 'topic-observer:1'], ['publisher-1', 'stream-publisher:1'],
    ['fleet-v2-1', 'fleet:v2:1'], ['88', '88'], ['1&h.test.12345678', '1&open'],
  ]) {
    await connect(id, username);
    assert.equal((await request('/' + encodeURIComponent(id), 'DELETE')).status, 404);
  }
  assert.deepEqual((await list()).data, []);
  const first = await connect('42-one', '42');
  const second = await connect('42_two', '42&edgeNode', { ws: true });
  const external = await connect('source/flow?#', 'source:7');
  const records = await list('?conn_state=connected&page=1&limit=1&like_clientid=42');
  assert.deepEqual(records.meta, { page: 1, limit: 1, count: 2, hasnext: true });
  const next = await list('?page=2&limit=1&like_clientid=42');
  assert.equal(next.meta.hasnext, false);
  assert.equal(records.data[0].clientid, '42-one');
  assert.equal(next.data[0].clientid, '42_two');
  for (const item of [...records.data, ...next.data]) {
    assert.deepEqual(Object.keys(item).sort(), ['clientid', 'connected', 'connected_at', 'ip_address', 'username']);
    assert.equal(item.username, '42');
    assert.equal(item.ip_address, host);
    assert.ok(item.connected && Number.isFinite(Date.parse(item.connected_at)));
  }
  assert.equal((await list('?like_clientid=source%2Fflow%3F%23')).meta.count, 1);
  assert.equal((await request('', 'DELETE')).status, 400);
  assert.equal((await request('?username=4', 'DELETE')).status, 204);
  assert.equal((await list()).meta.count, 3);
  const inFlight = connect('42-pending', '42', { denied: true });
  await pending.promise;
  const closed = Promise.all([once(first, 'close'), once(second, 'close')]);
  assert.equal((await request('?username=42', 'DELETE')).status, 204);
  release.resolve();
  await Promise.all([inFlight, closed]);
  assert.equal((await request('?username=42', 'DELETE')).status, 204);
  assert.equal((await list()).meta.count, 1);
  const sourceClosed = once(external, 'close');
  assert.equal((await request('/source%2Fflow%3F%23', 'DELETE')).status, 204);
  await sourceClosed;
  assert.equal((await request('/source%2Fflow%3F%23', 'DELETE')).status, 404);
  assert.deepEqual((await list()).data, []);
});

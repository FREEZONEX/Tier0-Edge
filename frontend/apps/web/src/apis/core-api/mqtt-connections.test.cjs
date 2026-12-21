const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { stripTypeScriptTypes } = require('node:module');
async function service(credentials, pages) {
  const key = '__mqtt_' + crypto.randomUUID().replaceAll('-', '');
  globalThis[key] = {
    listMqttAuthClients: async () => {
      if (credentials instanceof Error) throw credentials;
      return { data: credentials };
    },
    listMqttSessions: async ({ page }) => {
      const value = pages[page - 1];
      if (value instanceof Error) throw value;
      return value;
    },
  };
  const source = fs
    .readFileSync(path.join(__dirname, 'mqtt-connections.ts'), 'utf8')
    .replace(
      /^import .* from '.\/mqtt-auth';/m,
      `const {listMqttAuthClients,listMqttSessions} = globalThis['${key}'];`
    );
  try {
    return await import(`data:text/javascript;base64,${Buffer.from(stripTypeScriptTypes(source)).toString('base64')}`);
  } finally {
    delete globalThis[key];
  }
}
const saved = [
  { id: 1, name: 'Line A', username: 'shared', clientId: 'base' },
  { id: 2, name: 'Offline', username: 'off', clientId: 'off' },
];
const sessions = [
  { username: 'shared', clientId: 'base-one', ip: '10.0.0.1' },
  { username: 'shared', clientId: 'base-two', ip: '10.0.0.2' },
  { username: 'external', clientId: 'unmanaged', ip: '10.0.0.3' },
];
test('groups shared credentials, retains unknown live sessions and offline credentials', async () => {
  const api = await service(saved, [{ list: sessions, total: 3, hasNext: false }]);
  const snapshot = await api.loadConnections(new AbortController().signal);
  assert.equal(snapshot.list.length, 3);
  assert.deepEqual(
    snapshot.list[0].sessions.map((s) => s.clientId),
    ['base-one', 'base-two']
  );
  assert.equal(snapshot.list[1].key, 'session:unmanaged');
  assert.equal(api.filterConnections(snapshot, '', '', 'offline')[0].credential.id, 2);
  assert.equal(api.filterConnections(snapshot, '10.0.0.2', '', 'all')[0].credential.id, 1);
  assert.equal(api.filterConnections(snapshot, '', 'base-two', 'all').length, 1);
  assert.equal(api.filterConnections(snapshot, '', 'base', 'all').length, 1);
});
test('broker failure never reports saved credentials offline', async () => {
  const api = await service(saved, [new Error('unavailable')]);
  const snapshot = await api.loadConnections(new AbortController().signal);
  assert.equal(snapshot.brokerAvailable, false);
  assert.equal(snapshot.credentialsAvailable, true);
  assert.equal(snapshot.list.length, 2);
  assert.equal(api.filterConnections(snapshot, '', '', 'offline').length, 0);
});
test('credential failure preserves broker sessions without credential actions', async () => {
  const api = await service(new Error('unavailable'), [{ list: sessions, total: 3, hasNext: false }]);
  const snapshot = await api.loadConnections(new AbortController().signal);
  assert.equal(snapshot.credentialsAvailable, false);
  assert.equal(snapshot.brokerAvailable, true);
  assert.ok(snapshot.list.every((row) => !row.credential));
});
test('changing totals and partial pages cannot prove offline status', async () => {
  const first = Array.from({ length: 100 }, (_, i) => ({ username: 'shared', clientId: 'client' + i }));
  const api = await service(saved, [
    { list: first, total: 101, hasNext: true },
    { list: [first[0]], total: 100, hasNext: false },
  ]);
  const snapshot = await api.loadConnections(new AbortController().signal);
  assert.equal(snapshot.brokerAvailable, false);
  assert.equal(snapshot.list[0].sessions.length, 100);
});
test('loads all broker pages before deciding credentials are offline', async () => {
  const first = Array.from({ length: 100 }, (_, i) => ({ username: 'external', clientId: 'client' + i }));
  const api = await service(saved, [
    { list: first, total: 101, hasNext: true },
    { list: [sessions[0]], total: 101, hasNext: false },
  ]);
  const snapshot = await api.loadConnections(new AbortController().signal);
  assert.equal(snapshot.brokerAvailable, true);
  assert.equal(api.filterConnections(snapshot, '', '', 'online').length, 101);
  assert.equal(api.filterConnections(snapshot, '', 'base-one', 'online')[0].credential.id, 1);
  assert.deepEqual(
    api.filterConnections(snapshot, '', '', 'offline').map((row) => row.credential.id),
    [2]
  );
});
test('aborted navigation rejects rather than returning a stale snapshot', async () => {
  const api = await service(saved, [{ list: [], total: 0, hasNext: false }]);
  const controller = new AbortController();
  controller.abort();
  await assert.rejects(api.loadConnections(controller.signal), { name: 'AbortError' });
});
test('a fresh installation with only internal broker sessions has an empty connection list', async () => {
  const internal = [
    { username: 'backend', clientId: 'edge-backend-sink' },
    { username: 'backend', clientId: 'edge_server_fleet_center_node' },
    { username: 'sourceflow', clientId: 'sourceflow-runtime' },
    { username: 'eventflow', clientId: 'eventflow-runtime' },
  ];
  const api = await service([], [{ list: internal, total: internal.length, hasNext: false }]);
  const snapshot = await api.loadConnections(new AbortController().signal);
  assert.equal(snapshot.brokerAvailable, true);
  assert.deepEqual(snapshot.list, []);

  const device = { username: 'backend-device', clientId: 'edge_server_device' };
  assert.deepEqual(api.mergeConnections([], [...internal, device]).map((row) => row.sessions), [[device]]);
});
test('hides only hosted App sessions after verifying complete broker pagination', async () => {
  const hosted = Array.from({length: 101}, (_,i) => ({username:'1&open',clientId:`1&h.line-app.${String(i).padStart(8,'0')}`}));
  const sdk={username:'1&open',clientId:'1&external-sdk'};
  const device={username:'device',clientId:'1&h.line-app.a1234567'};
  const api=await service(saved,[{list:hosted.slice(0,100),total:103,hasNext:true},{list:[hosted[100],sdk,device],total:103,hasNext:false}]);
  const snapshot=await api.loadConnections(new AbortController().signal);
  assert.equal(snapshot.brokerAvailable,true);
  assert.deepEqual(snapshot.list.flatMap(row=>row.sessions),[sdk,device]);
  assert.equal(api.filterConnections(snapshot,'','','offline').length,2);
});

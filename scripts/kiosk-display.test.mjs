// Run the example's real HTTP handlers and inline script without an Edge installation.
import assert from 'node:assert/strict';
import { once } from 'node:events';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import vm from 'node:vm';
import { createDisplayServer } from '../runtime/native-app-examples/kiosk-display/server.mjs';

const root = new URL('../runtime/native-app-examples/kiosk-display/', import.meta.url);
const html = readFileSync(new URL('index.html', root), 'utf8');
const [view] = JSON.parse(readFileSync(new URL('kiosk.json', root))).views;
const start = Date.UTC(2026, 0, 1);

for (const base of ['', '/apps/example']) {
  test('read-only JSON and SSE carry the same full alarm cycle at ' + (base || '/'), { timeout: 10000 }, async t => {
    t.mock.timers.enable({ apis: ['Date', 'setInterval'], now: start });
    const server = createDisplayServer(base).listen(0, '127.0.0.1');
    let reader;
    t.after(async () => {
      await reader?.cancel();
      const closed = new Promise(resolve => server.close(resolve));
      server.closeAllConnections();
      await closed;
    });
    await once(server, 'listening');
    const origin = 'http://127.0.0.1:' + server.address().port;
    const headers = { 'X-Tier0-Kiosk-View': view.key };
    const get = (path, options) => fetch(origin + base + path, { headers, ...options });
    assert.equal(await (await fetch(origin + '/healthz')).text(), 'ok');
    assert.deepEqual(view.readPaths, ['/sample', '/events']);
    assert.equal(await (await get(view.entryPath)).text(), html);
    for (const path of [view.entryPath, ...view.readPaths]) {
      assert.equal((await get(path, { headers: {} })).status, 403);
      assert.equal((await get(path, { headers: { 'X-Tier0-Kiosk-View': 'other' } })).status, 403);
      assert.equal((await get(path, { method: 'POST' })).status, 405);
      assert.equal((await get(path + '?all')).status, 404);
    }
    if (base) assert.equal((await fetch(origin + '/sample', { headers })).status, 404);
    const stream = await get('/events');
    assert.equal(stream.headers.get('content-type'), 'text/event-stream');
    reader = stream.body.pipeThrough(new TextDecoderStream()).getReader();
    let buffer = '';
    const axis = { axis: 2, code: 'E-017' };
    const sensor = { device: '出料传感器', code: null };
    const cycle = [[], [axis], [axis, sensor], [sensor], []];
    for (let second = 0; second <= 24; second++) {
      if (second) t.mock.timers.tick(1000);
      const snapshot = await (await get('/sample')).json();
      assert.equal(snapshot.at, start + second * 1000);
      assert.ok(snapshot.speed >= 0 && snapshot.speed <= 120);
      assert.deepEqual(snapshot.alarms, cycle[Math.floor(second / 6)]);
      while (!buffer.includes('\n\n')) {
        const chunk = await reader.read();
        assert.equal(chunk.done, false);
        buffer += chunk.value;
      }
      assert.equal(buffer, 'data: ' + JSON.stringify(snapshot) + '\n\n');
      buffer = '';
    }
  });
}

class Element {
  style = {};
  children = [];
  textContent = '';
  append(...nodes) { this.children.push(...nodes); }
  replaceChildren(...nodes) { this.children = nodes; }
  set innerHTML(_) { throw new Error('Alarm data must be rendered as text'); }
}

function display() {
  const nodes = Object.fromEntries([...html.matchAll(/id="(\w+)"/g)].map(([, id]) => [id, new Element()]));
  const sent = [], timers = new Map();
  const parent = { postMessage: ({ type, path }) => sent.push([type, path]) };
  let receive, elapsed = 0, wall = start;
  vm.runInNewContext(html.match(/<script>([\s\S]+?)<\/script>/)[1], {
    parent, performance: { timeOrigin: start, now: () => elapsed },
    Date: class extends Date { static now() { return wall; } },
    document: { getElementById: id => nodes[id], createElement: () => new Element() },
    addEventListener(type, fn) { if (type === 'message') receive = fn; },
    setInterval(fn, ms) { timers.set(ms, fn); }
  });
  const message = (data, source = parent) => receive({ source, data });
  return {
    ...nodes, sent, message,
    rows: () => nodes.alarms.children.map(row => row.children.map(cell => cell.textContent)),
    frame(alarms, speed = 80, path = '/events', at = wall) {
      message({ type: 'tier0-data', path, data: JSON.stringify({ at, speed, alarms }) });
    },
    advance(ms, wallMs = ms) {
      elapsed += ms;
      wall += wallMs;
      for (const [period, fn] of timers) if (Math.floor(elapsed / period) > Math.floor((elapsed - ms) / period)) fn();
    }
  };
}

const motor = { axis: 0, code: '0x00AF' };
const sensor = { device: '入口检测', code: 'S-12' };

test('both paths refresh speed and replace the whole alarm list, including partial recovery', () => {
  const s = display();
  assert.deepEqual(s.sent, [['tier0-ready', undefined], ['tier0-stream', '/events'], ['tier0-read', '/sample']]);
  s.frame([], 80, '/sample');
  assert.equal(s.summary.textContent, '当前无报警');
  assert.equal(s.stamp.textContent, '2026-01-01 08:00:00');
  s.advance(1000);
  s.frame([motor], 81.2);
  assert.equal(s.value.textContent, '81.2');
  assert.equal(s.state.textContent, '实时同步');
  assert.equal(s.diagnostics.className, 'fault');
  assert.deepEqual(s.rows(), [['轴 0', '0x00AF']]);
  s.advance(1000);
  s.frame([motor, sensor, { axis: 7, code: null }], 90, '/sample');
  assert.equal(s.value.textContent, '90.0');
  assert.equal(s.fill.style.width, '75%');
  assert.equal(s.stamp.textContent, '2026-01-01 08:00:02');
  assert.equal(s.summary.textContent, '设备报警 · 3 项');
  assert.deepEqual(s.rows(), [['轴 0', '0x00AF'], ['入口检测', 'S-12'], ['轴 7', '未上报码']]);
  s.advance(1000);
  s.frame([sensor], 88);
  assert.deepEqual(s.rows(), [['入口检测', 'S-12']]);
  s.advance(1000);
  s.frame([], 0);
  assert.equal(s.value.textContent, '0.0');
  assert.equal(s.diagnostics.className, 'clear');
  assert.deepEqual(s.rows(), []);
});

test('untrusted messages, older reads and duplicates cannot clear or prolong a live alarm', () => {
  const s = display();
  s.frame([motor]);
  s.advance(2000);
  assert.deepEqual(s.sent.at(-1), ['tier0-read', '/sample']);
  const clear = JSON.stringify({ at: start + 2000, speed: 50, alarms: [] });
  s.message({ type: 'tier0-data', path: '/sample', data: clear }, {});
  s.message({ type: 'tier0-data', path: '/unknown', data: clear });
  s.message({ type: 'tier0-error', path: '/sample' });
  s.frame([], 50, '/sample', start - 1);
  s.frame([], 51, '/sample', start);
  s.frame([], 52, '/sample', start + 10000);
  assert.deepEqual(s.rows(), [['轴 0', '0x00AF']]);
  assert.equal(s.value.textContent, '80.0');
  s.advance(3000);
  assert.equal(s.state.textContent, '数据源中断');
  assert.equal(s.summary.textContent, '设备状态未知');
  assert.equal(s.value.textContent, '—');
  assert.equal(s.fill.style.width, '0%');
  assert.deepEqual(s.rows(), []);
  assert.equal(s.stamp.textContent, '2026-01-01 08:00:00');
  s.frame([sensor], 64, '/sample', start);
  assert.deepEqual(s.rows(), []);
  s.frame([motor], 82, '/sample');
  assert.deepEqual(s.rows(), [['轴 0', '0x00AF']]);
  assert.equal(s.value.textContent, '82.0');
});

test('stream interruption drops readings, requests a snapshot and never revives the last frame', () => {
  const s = display();
  s.frame([motor]);
  s.message({ type: 'tier0-error', path: '/events' });
  assert.equal(s.state.textContent, '数据源中断');
  assert.deepEqual(s.sent.at(-1), ['tier0-read', '/sample']);
  s.frame([motor], 80, '/sample');
  assert.equal(s.value.textContent, '—');
  assert.deepEqual(s.rows(), []);
  s.advance(1000);
  s.frame([sensor], 66, '/sample');
  assert.deepEqual(s.rows(), [['入口检测', 'S-12']]);
  s.message({ type: 'tier0-error', path: '/events' });
  assert.equal(s.value.textContent, '66.0');
  s.message({ type: 'tier0-error', path: '/sample' });
  assert.equal(s.value.textContent, '—');
  assert.deepEqual(s.rows(), []);
  s.advance(1000);
  s.frame([]);
  assert.equal(s.summary.textContent, '当前无报警');
});

test('a late malformed read cannot erase a newer stream alarm, but a current invalid read hides it', () => {
  const s = display();
  s.advance(1000);
  s.frame([motor]);
  const broken = { type: 'tier0-data', path: '/sample', data: '{', requestStartedAt: start };
  s.message(broken);
  s.message({ ...broken, data: '{}' });
  assert.deepEqual(s.rows(), [['轴 0', '0x00AF']]);
  s.advance(1000);
  s.message({ ...broken, requestStartedAt: start + 2000 });
  assert.equal(s.state.textContent, '采样无效');
  assert.deepEqual(s.rows(), []);
});

test('a sustained alarm keeps updating speed without announcing the same fault again', () => {
  const s = display();
  s.frame([motor]);
  const row = s.alarms.children[0];
  for (let second = 1; second <= 8; second++) {
    s.advance(1000);
    s.frame([motor], 80 + second);
    assert.equal(s.alarms.children[0], row);
    assert.equal(s.value.textContent, (80 + second).toFixed(1));
    assert.equal(s.state.className, 'live');
  }
  s.advance(1000);
  s.frame([{ ...motor, code: 'E-123' }]);
  assert.deepEqual(s.rows(), [['轴 0', 'E-123']]);
});

test('transport delay counts against the deadline even if the wall clock steps back', () => {
  const s = display();
  s.frame([motor], 80, '/events', start - 5000);
  assert.notEqual(s.state.className, 'live');
  s.frame([motor], 80, '/events', start - 4000);
  assert.equal(s.state.className, 'live');
  s.advance(1000, -10000);
  assert.equal(s.value.textContent, '—');
  assert.deepEqual(s.rows(), []);
});

test('a broken snapshot never implies no alarms or mixes new speed with old diagnostics', () => {
  const s = display();
  for (const alarms of [undefined, null, {}, [null], [motor, {}], [motor, { axis: -1, code: 'E' }],
    [{ axis: 1, device: 'both', code: 'E' }], [{ device: ' ', code: 'E' }], [{ axis: 1, code: 0 }],
    [{ axis: 1 }], [{ axis: 1, code: ' ' }], [{ device: 'x'.repeat(49), code: 'E' }], Array(17).fill(motor)]) {
    s.frame([motor]);
    const stamp = s.stamp.textContent;
    s.advance(1000);
    s.frame(alarms, 100);
    assert.equal(s.state.textContent, '采样无效');
    assert.equal(s.value.textContent, '—');
    assert.equal(s.summary.textContent, '设备状态未知');
    assert.equal(s.stamp.textContent, stamp);
    assert.deepEqual(s.rows(), []);
    s.frame([], 90, '/sample', start);
    assert.equal(s.value.textContent, '—');
    s.advance(1000);
  }
  s.frame([sensor]);
  s.advance(1000);
  s.frame([], 121);
  assert.equal(s.value.textContent, '—');
  assert.deepEqual(s.rows(), []);
  s.advance(1000);
  s.frame([{ device: '<b>line</b>', code: '<img src=x>' }]);
  assert.deepEqual(s.rows(), [['<b>line</b>', '<img src=x>']]);
  s.message({ type: 'tier0-data', path: '/events', data: '{' });
  assert.equal(s.state.textContent, '采样无效');
  assert.deepEqual(s.rows(), []);
});

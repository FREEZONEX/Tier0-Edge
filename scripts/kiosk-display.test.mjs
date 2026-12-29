// Run the example's real HTTP handlers and inline script without an Edge installation.
import assert from 'node:assert/strict';
import { once } from 'node:events';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { setImmediate as settle } from 'node:timers/promises';
import vm from 'node:vm';
import { createDisplayServer } from '../runtime/native-app-examples/kiosk-display/server.mjs';

const root = new URL('../runtime/native-app-examples/kiosk-display/', import.meta.url);
const html = readFileSync(new URL('index.html', root), 'utf8');
const screenHtml = readFileSync(new URL('../backend/internal/gateway/kiosk/screen.html', import.meta.url), 'utf8');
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
    let run;
    for (let second = 0; second <= 24; second++) {
      if (second) t.mock.timers.tick(1000);
      const snapshot = await (await get('/sample')).json();
      assert.equal(snapshot.at, start + second * 1000);
      assert.ok(snapshot.speed >= 0 && snapshot.speed <= 120);
      assert.deepEqual(snapshot.alarms, cycle[Math.floor(second / 6)]);
      if (second >= 6 && second < 18) {
        assert.equal(snapshot.speedRun, null);
      } else if (second === 0 || second === 18) {
        assert.match(snapshot.speedRun, /^[A-Za-z0-9_-]{1,64}$/);
        assert.notEqual(snapshot.speedRun, run);
        run = snapshot.speedRun;
      } else {
        assert.equal(snapshot.speedRun, run);
      }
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
  const sent = [], timers = [];
  const parent = { postMessage: ({ type, path }) => sent.push([type, path]) };
  let receive, elapsed = 0, wall = start;
  vm.runInNewContext(html.match(/<script>([\s\S]+?)<\/script>/)[1], {
    parent, performance: { timeOrigin: start, now: () => elapsed },
    Date: class extends Date { static now() { return wall; } },
    document: { getElementById: id => nodes[id], createElement: () => new Element() },
    addEventListener(type, fn) { if (type === 'message') receive = fn; },
    setInterval(fn, ms) { timers.push({ ms, fn, next: ms }); }
  });
  const message = (data, source = parent) => receive({ source, data });
  return {
    ...nodes, sent, message,
    now: () => elapsed,
    wall: () => wall,
    rows: () => nodes.alarms.children.map(row => row.children.map(cell => cell.textContent)),
    frame(alarms, speed = 80, path = '/events', at = wall, speedRun = 'line-1') {
      message({ type: 'tier0-data', path, data: JSON.stringify({ at, speed, alarms, speedRun }) });
    },
    advance(ms, wallMs = ms) {
      const target = elapsed + ms;
      const targetWall = wall + wallMs;
      if (wallMs !== ms) wall = targetWall;
      while (elapsed < target) {
        let next = target;
        for (const timer of timers) if (timer.next < next) next = timer.next;
        const step = next - elapsed;
        elapsed = next;
        if (wallMs === ms) wall += step;
        for (const timer of timers) {
          if (timer.next <= elapsed) {
            timer.next += timer.ms;
            timer.fn();
          }
        }
      }
    }
  };
}

const motor = { axis: 0, code: '0x00AF' };
const sensor = { device: '入口检测', code: 'S-12' };

test('setting and replacing a zero-speed reference affects only the local delta', () => {
  const a = display(), b = display();
  for (const s of [a, b]) s.frame([], 0);
  a.zero.onclick();
  assert.equal(a.delta.textContent, '0.0');
  for (const s of [a, b]) {
    s.advance(1000);
    s.frame([motor, sensor], 0.7, '/sample');
  }
  assert.equal(a.delta.textContent, '+0.7');
  assert.equal(b.delta.textContent, '—');
  a.zero.onclick();
  assert.equal(a.delta.textContent, '0.0');
  assert.equal(a.value.textContent, '0.7');
  assert.deepEqual(a.rows(), [['轴 0', '0x00AF'], ['入口检测', 'S-12']]);
  assert.deepEqual(a.sent, b.sent);
  a.advance(1000);
  a.frame([], 0);
  assert.equal(a.delta.textContent, '-0.7');
});

test('a brief outage hides the delta but only a continuous new snapshot restores it', () => {
  const s = display();
  s.frame([]);
  s.zero.onclick();
  for (const [dt, expected] of [[204, '-1.0'], [4999, '-1.0'], [5000, '—']]) {
    s.message({ type: 'tier0-error', path: '/events' });
    s.message({ type: 'tier0-error', path: '/sample' });
    assert.equal(s.value.textContent, '—');
    assert.equal(s.delta.textContent, '—');
    assert.ok(s.zero.disabled);
    s.advance(dt);
    s.frame([], 79, '/sample');
    assert.equal(s.value.textContent, '79.0');
    assert.equal(s.delta.textContent, expected);
  }
});

test('a reference expires independently on monotonic, wall or source time, even between timer checks', () => {
  for (const [elapsed, wall, source] of [[5000, 4000, 4000], [1, 5000, 4999], [4000, 4000, 5000]]) {
    const s = display();
    s.frame([]);
    s.zero.onclick();
    s.advance(elapsed, wall);
    s.frame([], 81, '/events', start + source);
    assert.equal(s.value.textContent, '81.0');
    assert.equal(s.delta.textContent, '—');
  }
});

test('axis 2, a different run or missing or invalid run metadata drops the reference, not the speed', () => {
  const drive = { axis: 2, code: null };
  for (const speedRun of [undefined, null, 1, '', 'a.b', 'x'.repeat(65), 'line-1', 'next']) {
    const s = display();
    s.frame([]);
    s.zero.onclick();
    s.advance(1000);
    const alarms = speedRun === 'line-1' ? [drive] : [];
    s.message({ type: 'tier0-data', path: '/events', data: JSON.stringify({ at: s.wall(), speed: 81, alarms, speedRun }) });
    assert.equal(s.value.textContent, '81.0');
    assert.equal(s.delta.textContent, '—');
    assert.equal(s.zero.disabled, speedRun !== 'next');
    s.advance(1000);
    s.frame([], 82);
    assert.equal(s.delta.textContent, '—');
    assert.equal(s.zero.disabled, false);
  }
});

test('conflicting same-time snapshots block zeroing without changing absolute data or extending its life', () => {
  for (const conflict of [{ speed: 81 }, { alarms: [] }, { speedRun: 'line-2' }]) {
    const s = display();
    s.frame([motor]);
    s.zero.onclick();
    s.advance(1000);
    const data = { at: start, speed: 80, alarms: [motor], speedRun: 'line-1', ...conflict };
    s.message({ type: 'tier0-data', path: '/sample', data: JSON.stringify(data) });
    s.frame([motor], 80, '/events', start);
    assert.equal(s.value.textContent, '80.0');
    assert.deepEqual(s.rows(), [['轴 0', '0x00AF']]);
    assert.equal(s.delta.textContent, '—');
    assert.ok(s.zero.disabled);
    s.advance(4000);
    assert.equal(s.value.textContent, '—');
    s.frame([]);
    assert.equal(s.zero.disabled, false);
    assert.equal(s.delta.textContent, '—');
  }
});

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

test('stream error probes /sample without flashing alarms away, and dual-path outage drops readings without reviving the last frame', () => {
  const s = display();
  s.frame([motor]);
  s.message({ type: 'tier0-error', path: '/events' });
  assert.deepEqual(s.sent.at(-1), ['tier0-read', '/sample']);
  assert.equal(s.state.textContent, '实时同步');
  assert.equal(s.value.textContent, '80.0');
  assert.deepEqual(s.rows(), [['轴 0', '0x00AF']]);
  // Same-second snapshot from /sample does not flash outage or extend expiry.
  s.frame([motor], 80, '/sample');
  assert.equal(s.state.textContent, '实时同步');
  // If /sample also fails while /events is down, drop readings immediately.
  s.message({ type: 'tier0-error', path: '/sample' });
  assert.equal(s.state.textContent, '数据源中断');
  assert.equal(s.summary.textContent, '设备状态未知');
  assert.equal(s.value.textContent, '—');
  assert.deepEqual(s.rows(), []);
  // The last frame from before the outage cannot revive the display.
  s.frame([motor], 80, '/sample');
  assert.equal(s.value.textContent, '—');
  assert.deepEqual(s.rows(), []);
  // Recover over /sample while /events stays unavailable.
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

test('a stalled stream with a frozen /sample snapshot still expires at maxAge', () => {
  const s = display();
  s.frame([motor]);
  s.zero.onclick();
  s.advance(200);
  s.message({ type: 'tier0-error', path: '/events' });
  s.frame([motor], 80, '/sample', start);
  assert.equal(s.state.textContent, '实时同步');
  assert.equal(s.delta.textContent, '0.0');
  s.advance(4800);
  assert.equal(s.delta.textContent, '—');
  assert.ok(s.zero.disabled);
  assert.equal(s.state.textContent, '数据源中断');
  assert.equal(s.summary.textContent, '设备状态未知');
  assert.equal(s.value.textContent, '—');
  assert.deepEqual(s.rows(), []);
});

test('routine five-minute shell SSE lease rotation keeps live readings and alarms visible without flicker', async () => {
  const grant = { grantId: 'g1', appId: 'a1', viewKey: view.key, entryPath: view.entryPath, readPaths: view.readPaths, expiresAt: 0, renewAfterSeconds: 30 };
  const shellNodes = {}, listeners = {}, streams = [], shellTimers = new Map();
  let clock = start, seq = 0, sampleStatus = 200;
  const snapshot = speed => JSON.stringify({ at: clock, speed, alarms: [motor], speedRun: 'line-1' });
  let latestSnapshot = snapshot(84.4);
  let frameEl, childReceive, childTimers = [];
  const childNodes = Object.fromEntries([...html.matchAll(/id="(\w+)"/g)].map(([, id]) => [id, new Element()]));
  const childParent = {
    postMessage(data) { listeners.message({ source: frameEl.contentWindow, origin: 'null', data }); }
  };
  const getShellEl = id => shellNodes[id] ??= { hidden: true, textContent: '' };
  vm.runInNewContext(screenHtml.match(/<script>([\s\S]+?)<\/script>/)[1], {
    window: { addEventListener: (type, fn) => { listeners[type] = fn; } },
    navigator: { onLine: true },
    location: { origin: 'https://edge.example', pathname: '/__tier0/kiosk/' },
    performance: { timeOrigin: start, now: () => clock - start },
    Date: class extends Date { static now() { return clock; } },
    document: {
      getElementById: getShellEl,
      createElement: () => (frameEl = {
        hidden: true,
        setAttribute() {},
        remove() { this.removed = true; },
        contentWindow: { postMessage: data => childReceive({ source: childParent, data }) }
      }),
      body: { append() {} }
    },
    setTimeout(fn, delay) { shellTimers.set(++seq, { fn, time: clock + delay }); return seq; },
    clearTimeout: id => shellTimers.delete(id),
    AbortController,
    EventSource: class {
      constructor(url) { this.url = url; this.readyState = 1; streams.push(this); }
      close() { this.readyState = 2; }
    },
    async fetch(url) {
      if (url.endsWith('device/renew')) return Response.json(grant);
      if (url.endsWith('/sample')) return new Response(sampleStatus === 200 ? latestSnapshot : '{}', { status: sampleStatus, headers: { 'Content-Type': 'application/json' } });
      throw new Error('unexpected url: ' + url);
    }
  });
  await settle();
  vm.runInNewContext(html.match(/<script>([\s\S]+?)<\/script>/)[1], {
    parent: childParent,
    performance: { timeOrigin: start, now: () => clock - start },
    Date: class extends Date { static now() { return clock; } },
    document: { getElementById: id => childNodes[id], createElement: () => new Element() },
    addEventListener: (type, fn) => { if (type === 'message') childReceive = fn; },
    setInterval: (fn, ms) => childTimers.push({ ms, fn, next: clock + ms })
  });
  await settle();
  const rows = () => childNodes.alarms.children.map(row => row.children.map(cell => cell.textContent));
  async function tick(ms) {
    const limit = clock + ms;
    for (;;) {
      let nextTime = limit, shellKey = null, childTimer = null;
      for (const [k, t] of shellTimers) if (t.time <= nextTime) { nextTime = t.time; shellKey = k; childTimer = null; }
      for (const t of childTimers) if (t.next <= nextTime) { nextTime = t.next; childTimer = t; shellKey = null; }
      if (shellKey === null && childTimer === null) break;
      clock = nextTime;
      if (shellKey !== null) {
        const job = shellTimers.get(shellKey);
        shellTimers.delete(shellKey);
        job.fn();
      } else {
        childTimer.next += childTimer.ms;
        childTimer.fn();
      }
      await settle();
    }
    clock = limit;
  }

  // Stream runs cleanly for 5 minutes with an active alarm.
  childNodes.zero.onclick();
  for (let sec = 1; sec <= 300; sec++) {
    await tick(1000);
    latestSnapshot = snapshot(84.4);
    streams.at(-1).onmessage({ data: latestSnapshot });
  }
  assert.equal(streams.length, 1);
  assert.equal(childNodes.state.textContent, '实时同步');
  assert.deepEqual(rows(), [['轴 0', '0x00AF']]);

  // Mid-second lease expiry closes SSE cleanly; shell emits tier0-error and reconnects after 250ms.
  await tick(200);
  streams.at(-1).onerror();
  await settle();
  assert.equal(childNodes.state.textContent, '实时同步');
  assert.equal(childNodes.value.textContent, '84.4');
  assert.equal(childNodes.delta.textContent, '0.0');
  assert.deepEqual(rows(), [['轴 0', '0x00AF']]);

  // Reconnected SSE sends the same 1Hz snapshot at +250ms; display stays uninterrupted until the next tick.
  await tick(250);
  assert.equal(streams.length, 2);
  streams.at(-1).onmessage({ data: latestSnapshot });
  await tick(549);
  assert.equal(childNodes.state.textContent, '实时同步');
  assert.equal(childNodes.summary.textContent, '设备报警 · 1 项');
  assert.deepEqual(rows(), [['轴 0', '0x00AF']]);

  await tick(1);
  latestSnapshot = snapshot(85.1);
  streams.at(-1).onmessage({ data: latestSnapshot });
  assert.equal(childNodes.value.textContent, '85.1');
  assert.equal(childNodes.delta.textContent, '+0.7');
  assert.equal(childNodes.state.textContent, '实时同步');

  // A genuine dual-path failure (SSE drops and /sample returns 502) drops readings immediately.
  sampleStatus = 502;
  streams.at(-1).onerror();
  await settle();
  assert.equal(childNodes.state.textContent, '数据源中断');
  assert.equal(childNodes.summary.textContent, '设备状态未知');
  assert.equal(childNodes.value.textContent, '—');
  assert.equal(childNodes.delta.textContent, '—');
  assert.deepEqual(rows(), []);
});

test('/sample fallback polling stays near two seconds with non-zero RTT and avoids false expiry', () => {
  const s = display();
  const rtt = 10, serverOffset = 950, skewMs = 100;
  let serverAt = start - serverOffset - skewMs;
  let inFlight = { startedAt: 0, payloadAt: serverAt };
  const pollTimes = [0];
  let sentCount = s.sent.length;
  for (let t = 1; t <= 12500; t++) {
    s.advance(1);
    if ((t + serverOffset) % 1000 === 0) serverAt = start + t - skewMs;
    while (sentCount < s.sent.length) {
      if (s.sent[sentCount][0] === 'tier0-read') {
        pollTimes.push(t);
        if (!inFlight) inFlight = { startedAt: t, payloadAt: serverAt };
      }
      sentCount++;
    }
    if (inFlight && t === inFlight.startedAt + rtt) {
      s.message({
        type: 'tier0-data', path: '/sample', requestStartedAt: start + inFlight.startedAt,
        data: JSON.stringify({ at: inFlight.payloadAt, speed: 85.0, alarms: [motor] })
      });
      inFlight = null;
    }
    if (t >= 200) {
      assert.equal(s.state.textContent, '实时同步', 'unexpected dropout at t=' + t);
      assert.deepEqual(s.rows(), [['轴 0', '0x00AF']]);
    }
  }
  assert.ok(pollTimes.length >= 6, 'expected ~2s fallback polling, got: ' + pollTimes.join(', '));
  for (let i = 1; i < pollTimes.length; i++) {
    assert.ok(pollTimes[i] - pollTimes[i - 1] <= 2500, 'fallback poll gap too wide: ' + pollTimes.join(', '));
  }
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

test('a failed read predating the last event gets a new probe during stream rotation', () => {
  for (const late of [{ type: 'tier0-error' }, { type: 'tier0-data', data: '{' }]) {
    const s = display();
    s.advance(1000);
    s.frame([motor]);
    s.zero.onclick();
    s.message({ type: 'tier0-error', path: '/events' });
    const count = s.sent.length;
    s.message({ ...late, path: '/sample', requestStartedAt: start });
    assert.deepEqual(s.sent.slice(count), [['tier0-read', '/sample']]);
    assert.equal(s.delta.textContent, '0.0');
    assert.deepEqual(s.rows(), [['轴 0', '0x00AF']]);
    s.message({ type: 'tier0-error', path: '/sample', requestStartedAt: s.wall() });
    assert.equal(s.value.textContent, '—');
    assert.equal(s.delta.textContent, '—');
    s.advance(1000);
    s.frame([], 81);
    assert.equal(s.delta.textContent, '+1.0');
  }
});

test('a click cannot capture a sample that expired between timer ticks', () => {
  const s = display();
  s.frame([], 70, '/events', start - 4900);
  s.advance(101);
  s.zero.onclick();
  assert.equal(s.value.textContent, '—');
  assert.ok(s.zero.disabled);
  s.frame([], 81);
  assert.equal(s.delta.textContent, '—');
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

test('transport delay counts against the deadline and synchronized backward clock steps recover after expiry', () => {
  const s = display();
  s.frame([motor], 80, '/events', start - 5000);
  assert.notEqual(s.state.className, 'live');
  s.frame([motor], 80, '/events', start - 4000);
  assert.equal(s.state.className, 'live');
  s.zero.onclick();
  s.advance(1000, -10000);
  assert.equal(s.value.textContent, '—');
  assert.deepEqual(s.rows(), []);
  // An unsynchronized server frame still ahead of the stepped-back browser clock is rejected.
  s.frame([sensor], 70, '/events', start - 3000);
  assert.equal(s.value.textContent, '—');
  assert.deepEqual(s.rows(), []);
  // Once both server and browser share the stepped-back clock, fresh frames recover immediately.
  s.frame([sensor], 72.5, '/events', s.wall());
  assert.equal(s.state.textContent, '实时同步');
  assert.equal(s.value.textContent, '72.5');
  assert.equal(s.delta.textContent, '—');
  assert.deepEqual(s.rows(), [['入口检测', 'S-12']]);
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
  s.zero.onclick();
  s.advance(1000);
  s.frame([], 121);
  assert.equal(s.value.textContent, '—');
  assert.deepEqual(s.rows(), []);
  s.advance(1000);
  s.frame([{ device: '<b>line</b>', code: '<img src=x>' }]);
  assert.equal(s.delta.textContent, '—');
  assert.deepEqual(s.rows(), [['<b>line</b>', '<img src=x>']]);
  s.message({ type: 'tier0-data', path: '/events', data: '{' });
  assert.equal(s.state.textContent, '采样无效');
  assert.deepEqual(s.rows(), []);
});

// Exercise the actual embedded page, including its request and timer guards.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { setImmediate as settle } from 'node:timers/promises';
import vm from 'node:vm';

const base = '/__tier0/kiosk/';
const html = readFileSync(new URL('../backend/internal/gateway/kiosk/screen.html', import.meta.url), 'utf8');
const script = html.match(/<script>([\s\S]+?)<\/script>/)[1];
const grant = {grantId: 'one', appId: 'app', viewKey: 'view', entryPath: '/show', readPaths: ['/events']};
const ok = () => Response.json(grant);

async function screen(path, ...responses) {
  const listeners = {}, nodes = {}, frames = [], calls = [], timers = new Map();
  let elapsed = 0;
  const get = id => nodes[id] ??= {hidden: true};
  const document = {
    getElementById: get,
    body: {append: frame => frames.push(frame)},
    createElement: () => ({contentWindow: {}, setAttribute() {}, remove() { this.removed = true; }})
  };
  const context = {
    window: {addEventListener(type, fn) { listeners[type] = fn; }},
    performance: {timeOrigin: 1000, now: () => elapsed},
    navigator: {onLine: false}, location: {pathname: path, origin: 'http://192.168.10.2'},
    document, AbortController, clearTimeout: timer => timers.delete(timer),
    setTimeout(fn, delay) { timers.set(fn, delay); return fn; },
    async fetch(url, init) { calls.push({url, init}); return responses.shift()(); }
  };
  vm.runInNewContext(script, context);
  await settle();
  return {listeners, get, frames, calls, timers, advance(ms) { elapsed += ms; }};
}

test('failed single reads report their own start time even when the response arrives late', async () => {
  const path = '/sample';
  const s = await screen(base, () => Response.json({...grant, readPaths: [path]}),
    () => { throw new TypeError('network'); },
    () => new Response('', {headers: {'Content-Type': 'text/event-stream'}}),
    () => new Response('', {status: 502}),
    () => ({ok: true, headers: new Headers(), text: async () => { throw new TypeError('body'); }}));
  const source = s.frames[0].contentWindow;
  const replies = [];
  source.postMessage = message => replies.push(message);
  const send = type => s.listeners.message({source, origin: 'null', data: {type, path}});
  send('tier0-ready');
  for (let i = 0; i < 4; i++) {
    send('tier0-read');
    s.advance(50);
    await settle();
    assert.equal(replies.length, i + 1);
    assert.equal(replies[i].type, 'tier0-error');
    assert.equal(replies[i].path, path);
    assert.equal(replies[i].requestStartedAt, 1000 + i * 50);
  }
});

for (const path of [base, base + 'screen/app']) {
  test('offline signal with a reachable gateway rechecks immediately at ' + path, async () => {
    const s = await screen(path, ok, ok);
    s.listeners.offline();
    assert.equal(s.frames[0].removed, true);
    assert.equal(s.calls.length, 2);
    s.listeners.online();
    await settle();
    assert.equal(s.frames.length, 2);
    assert.equal(s.calls.length, 2);
    assert.equal(s.calls[1].url, base + 'device/renew');
    assert.equal(s.calls[1].init.body, s.calls[0].init.body);
    assert.ok(![...s.timers.values()].includes(5000));
  });
}

test('offline signal preserves a valid pairing code and never replays a pairing POST', async () => {
  const pending = {code: 'TESTCODE23', expiresAt: Date.now() + 60000};
  const s = await screen(base + 'screen/app', () => Response.json({}, {status: 401}),
    () => Response.json(pending), () => Response.json(pending, {status: 202}));
  s.listeners.offline();
  assert.equal(s.get('code').textContent, pending.code);
  await settle();
  assert.equal(s.get('pairing').hidden, false);
  assert.deepEqual(s.calls.map(c => c.url), ['renew', 'pair', 'renew'].map(part => base + 'device/' + part));
});

test('lost gateway clears the old view and retries even without an online event', async () => {
  const s = await screen(base, ok, () => { throw new TypeError('network'); }, ok);
  s.listeners.offline();
  assert.equal(s.frames[0].removed, true);
  await settle();
  assert.equal(s.get('title').textContent, '网络已断开');
  const retry = [...s.timers].find(([, delay]) => delay === 5000);
  assert.ok(retry);
  retry[0]();
  await settle();
  assert.equal(s.frames.length, 2);
});

test('denied renewal stays blocked through subsequent connectivity events', async () => {
  const s = await screen(base, ok, () => Response.json({error: 'revoked'}, {status: 403}));
  s.listeners.offline();
  await settle();
  s.listeners.offline();
  s.listeners.online();
  assert.equal(s.get('title').textContent, '专屏授权已撤销');
  assert.equal(s.calls.length, 2);
  assert.equal(s.frames.length, 1);
  assert.equal(s.frames[0].removed, true);
  assert.equal(s.timers.size, 0);
});

test('connectivity changes during pairing do not abort or replay the pending request', async () => {
  const pending = Promise.withResolvers();
  const s = await screen(base, () => Response.json({}, {status: 401}), () => pending.promise);
  s.listeners.offline();
  s.listeners.online();
  assert.equal(s.calls[1].init.signal.aborted, false);
  pending.resolve(Response.json({code: 'CURRENT234', expiresAt: Date.now() + 60000}));
  await settle();
  assert.equal(s.get('code').textContent, 'CURRENT234');
  s.listeners.pagehide();
  s.listeners.offline();
  s.listeners.online();
  assert.equal(s.calls.length, 2);
  assert.equal(s.timers.size, 0);
});

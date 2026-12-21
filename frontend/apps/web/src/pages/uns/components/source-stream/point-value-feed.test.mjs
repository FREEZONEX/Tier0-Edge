import assert from 'node:assert/strict';
import test from 'node:test';
import { pointValueFeed } from './point-value-feed.ts';

function fixture() {
  const connections = [];
  const feed = pointValueFeed(['t', 'p'], (listener) => {
    const socket = {
      ...listener,
      closed: false,
      close() {
        this.closed = true;
      },
    };
    connections.push(socket);
    return socket;
  });
  const stop = feed.start();
  return { feed, connections, stop };
}

test('the visible page only receives its keys and replaces all values on a snapshot', () => {
  const {
    feed,
    connections: [c],
    stop,
  } = fixture();
  let updates = 0;
  const unsubscribe = feed.subscribe(() => updates++);
  const first = { key: 't', value: 0, quality: 'Good', sampleTime: 1 };
  c.onReadings([first, { key: 'p', value: 42 }, { key: 'off-page', value: 17 }], true);
  assert.equal(feed.read('off-page'), undefined);
  c.onReadings([{ key: 'p', value: false, quality: 'Uncertain', sampleTime: 2 }], false);
  assert.equal(updates, 2);
  assert.equal(feed.read('t'), first);
  assert.equal(feed.read('p').value, false);
  c.onReadings([], true);
  assert.equal(feed.read('t'), undefined);
  assert.equal(feed.read('p'), undefined);
  unsubscribe();
  stop();
  assert.equal(c.closed, true);
  assert.equal(updates, 3);
});

test('disconnect discards old readings and late frames, while page close cancels a pending reconnect', (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const { feed, connections, stop } = fixture();
  const first = connections[0];
  first.onReadings([{ key: 't', value: 1 }], true);
  first.onDisconnect(true);
  assert.equal(feed.offline(), true);
  assert.equal(feed.read('t'), undefined);
  t.mock.timers.tick(1000);
  assert.equal(connections.length, 2);
  first.onReadings([{ key: 't', value: 2 }], false);
  assert.equal(feed.read('t'), undefined);
  connections[1].onReadings([{ key: 't', value: 3 }], true);
  assert.equal(feed.read('t').value, 3);
  connections[1].onDisconnect(true);
  stop();
  t.mock.timers.tick(30000);
  assert.equal(connections.length, 2);
});

test('a version or permission reset stops the feed even after hiding and reopening the tab', (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const { feed, connections, stop } = fixture();
  connections[0].onReadings([{ key: 't', value: 0 }], true);
  connections[0].onDisconnect(false);
  stop();
  const hide = feed.start();
  t.mock.timers.tick(30000);
  assert.equal(feed.offline(), true);
  assert.equal(feed.read('t'), undefined);
  assert.equal(connections.length, 1);
  hide();
});

import assert from 'node:assert/strict';
import test from 'node:test';
import { observeMqttTagValues } from './observe-mqtt-tag-values.ts';

test('refreshes only visible MQTT collection inputs, serially, until the panel closes', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const doc = new EventTarget();
  doc.hidden = false;
  globalThis.document = doc;
  t.after(() => delete globalThis.document);

  const mqtt = { key: 'vibration', protocol: 'mqtt', direction: 'collect', targetCollectionId: 'sensors' };
  const rows = [
    mqtt,
    { ...mqtt, direction: 'writeback' },
    { ...mqtt, protocol: 'opcua' },
    { ...mqtt, targetCollectionId: '' },
  ];
  const calls = [];
  let finish;
  const stop = observeMqttTagValues(rows, async (selected, { controller }) => {
    assert.deepEqual(selected, [mqtt]);
    calls.push(controller.signal);
    await new Promise((resolve) => {
      finish = resolve;
    });
  });

  t.mock.timers.tick(1000);
  t.mock.timers.tick(5000);
  assert.equal(calls.length, 1);
  finish();
  await new Promise(setImmediate);
  t.mock.timers.tick(1000);
  assert.equal(calls.length, 2);

  doc.hidden = true;
  doc.dispatchEvent(new Event('visibilitychange'));
  assert.ok(calls[1].aborted);
  finish();
  await new Promise(setImmediate);
  t.mock.timers.tick(5000);
  assert.equal(calls.length, 2);
  doc.hidden = false;
  doc.dispatchEvent(new Event('visibilitychange'));
  assert.equal(calls.length, 3);
  stop();
  assert.ok(calls[2].aborted);
  finish();
  await new Promise(setImmediate);
  doc.dispatchEvent(new Event('visibilitychange'));
  t.mock.timers.tick(5000);
  assert.equal(calls.length, 3);
});

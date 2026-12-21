import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  alarmCondition,
  previewThreshold,
  thresholdPeriods,
  thresholdSeries,
  recoveryCondition,
  preferredField,
  measurementUnit,
  timeoutTooShort,
} from './alarm-preview.ts';

test('threshold requires sustained samples on the same side and sustained recovery inside the deadband', () => {
  const rule = { low: 0, high: 80, delayMs: 2000, hysteresis: 2, recoveryMs: 1000 };
  const points = [80, 81, -1, 81, 82, 83, 79, 78, 79, 78, 78, 0, -1, -1, -2, 2, 3].map((value, i) => ({
    value,
    time: i * 1000,
  }));
  assert.deepEqual(previewThreshold(points, rule), [
    { time: 5000, open: true, value: 83 },
    { time: 10000, open: false, value: 78 },
    { time: 14000, open: true, value: -2 },
    { time: 16000, open: false, value: 3 },
  ]);
});

test('gaps, bad quality and missing fields interrupt delay, duplicates do not advance it', () => {
  const streamId = '9007199254740993';
  const rule = { binding: { field: 'temp', streamId }, high: 0, expectedIntervalMs: 1000, delayMs: 1000 };
  const sample = (receivedAt, data = { temp: 1 }, quality = 'Good') => ({
    streamId,
    time: 1,
    receivedAt,
    data,
    quality,
  });
  const points = thresholdSeries(
    [
      sample(9000, { temp: 0 }),
      sample(8000),
      sample(7000),
      sample(6000, {}),
      sample(5000),
      sample(4000, { temp: 1 }, 'Bad'),
      sample(3000),
      sample(1000),
      sample(1000),
      { ...sample(2000), streamId: '9007199254740992' },
    ],
    rule
  );
  assert.deepEqual(previewThreshold(points, rule), [
    { time: 8000, open: true, value: 1 },
    { time: 9000, open: false, value: 0 },
  ]);
});

test('zero and false are valid trigger values', () => {
  const t = (key, args) => args?.condition ?? args?.value ?? key;
  assert.equal(alarmCondition({ kind: 'state', stateValue: false }, t), 'false');
  assert.equal(alarmCondition({ kind: 'threshold', high: 0, binding: { unit: '℃' } }, t), '0 ℃');
});

test('prefer the measured value while retaining explicit selections and schema units', () => {
  const fields = [
    ['unit', { type: 'string' }],
    ['value', { type: 'number' }],
  ];
  assert.equal(preferredField(fields)[0], 'value');
  assert.equal(preferredField(fields, 'unit')[0], 'unit');
  assert.equal(preferredField(fields, 'removed'), undefined);
  assert.equal(preferredField([fields[0], ['rpm', { type: 'integer' }]])[0], 'rpm');
  assert.equal(measurementUnit('value', undefined, ' °C '), '°C');
  assert.equal(measurementUnit('value', 'bar', 'kPa'), 'bar');
  assert.equal(measurementUnit('rpm', undefined, 'bar'), '');
});

test('regular samples must arrive before the timeout, including the boundary', () => {
  assert.equal(timeoutTooShort(3000, 10000), true);
  assert.equal(timeoutTooShort(10000, 10000), true);
  assert.equal(timeoutTooShort(10001, 10000), false);
});

test('each limit recovers independently with a shared delay and a display-only unit', () => {
  const rule = { kind: 'threshold', binding: {}, high: 8, low: 6, hysteresis: 0.2, recoveryMs: 5000 };
  const t = (key, args) => ({ key, ...args });
  assert.deepEqual(recoveryCondition(rule, t, 'bar'), {
    key: 'recoverEachDelay',
    condition: { key: 'recoverEach', high: '7.8 bar', low: '6.2 bar' },
    duration: 5,
  });
  for (const values of [
    [8.1, 6.1, 6.1],
    [5.9, 7.9, 7.9],
  ]) {
    const events = previewThreshold(
      values.map((value, i) => ({ value, time: i * 10000 })),
      rule
    );
    assert.deepEqual(
      events.map((e) => [e.time, e.open]),
      [
        [0, true],
        [20000, false],
      ]
    );
  }
  assert.deepEqual(rule.binding, {});
});

test('trial keeps independent intervals, ignores duplicates and leaves open events unresolved', () => {
  const samples = [10, 12, 15, 7, 0, -3, 5, 6].map((value, time) => ({ value, time: time * 1000 }));
  samples.splice(3, 0, { time: 2000, value: 99 });
  assert.deepEqual(thresholdPeriods(samples, { low: 2, high: 10, hysteresis: 1, recoveryMs: 2000 }), [
    { start: 1000, end: 5000, side: 'high', extreme: 15 },
    { start: 4000, end: undefined, side: 'low', extreme: -3 },
  ]);
});
test('delayed threshold skips a spike and does not count an ineligible peak', () => {
  const samples = [11, 7, 15, 11, 13, null, 10, 9].map((value, time) => ({ value, time: time * 1000 }));
  assert.deepEqual(thresholdPeriods(samples, { high: 10, delayMs: 1000, hysteresis: 1 }), [
    { start: 3000, end: 7000, side: 'high', extreme: 13 },
  ]);
  assert.deepEqual(thresholdPeriods(samples, {}), []);
});

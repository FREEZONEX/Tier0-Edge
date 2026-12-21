import assert from 'node:assert/strict';
import test from 'node:test';
import { activityTimeline } from './stream-activity.ts';

const minute = 60_000;

test('only reported minutes can open diagnostics, including acquisition failures without inputs or writes', () => {
  const first = { bucketStart: minute, inputs: 17, committedWrites: 8 };
  const last = { bucketStart: 3 * minute, inputs: 0, committedWrites: 0, issueCount: 12 };
  const { series, rows } = activityTimeline({ from: minute, to: 4 * minute - 1, minutes: [first, last] });
  assert.deepEqual(series, [first, { bucketStart: 2 * minute, inputs: 0, committedWrites: 0 }, last]);
  assert.deepEqual(rows, [last, first]);
});

test('chart and minute history share the same 60-minute window without mutating the response', () => {
  const minutes = Object.freeze(
    Array.from({ length: 62 }, (_, index) => ({ bucketStart: index * minute, inputs: 1, committedWrites: 1 }))
  );
  const { series, rows } = activityTimeline({ from: 0, to: 60 * minute, minutes });
  assert.equal(series.length, 60);
  assert.deepEqual(rows, minutes.slice(1, 61).reverse());
  assert.deepEqual(series, minutes.slice(1, 61));
});

test('no receipts or selectable groups are invented for empty activity', () => {
  const { series, rows } = activityTimeline({ from: minute, to: minute, minutes: [] });
  assert.equal(series.length, 1);
  assert.deepEqual(rows, []);
});

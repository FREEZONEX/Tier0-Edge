import test from 'node:test';
import assert from 'node:assert/strict';
import {
  indexRules,
  isBooleanTag,
  limitChange,
  limitsFor,
  numericField,
  pointKey,
  prepareLimitTargets,
  sampledTag,
  singleInput,
  singleOutput,
  targetGroup,
} from './tag-alarms.ts';

const binding = { streamId: '1', versionId: '4', entryId: 'run', collectionId: 'c', recordId: 'a', field: 'value' };
const target = { binding, name: 'pressure', unit: 'bar' };
const existing = {
  kind: 'threshold',
  id: 't',
  binding,
  enabled: false,
  revision: 2,
  severity: 'critical',
  low: 0,
  high: 8,
  delayMs: 1000,
  hysteresis: 1,
  recipients: { mode: 'custom', userIds: ['7'] },
};

test('boolean tags bypass numeric limits even when false or waiting for the first sample', () => {
  assert.equal(isBooleanTag('number', false), true);
  assert.equal(isBooleanTag('boolean', undefined), true);
  assert.equal(isBooleanTag('BOOL', null), true);
  assert.equal(isBooleanTag('int16', 0), false);
  assert.equal(isBooleanTag('boolean', 42), false);
  assert.equal(isBooleanTag('float32', undefined), false);
});

test('only published sample tags are eligible and ambiguous measurements are not guessed', () => {
  const row = { direction: 'collect', sampled: true, streamId: '1', targetCollectionId: 'c', streamState: 'active' };
  assert.ok(sampledTag(row));
  for (const change of [
    { direction: 'writeback' },
    { streamState: 'draft' },
    { sampled: false },
    { streamId: undefined },
  ])
    assert.equal(sampledTag({ ...row, ...change }), false);
  const numeric = { type: 'number' };
  assert.equal(numericField({ text: { type: 'string' }, pressure: numeric })[0], 'pressure');
  assert.equal(numericField({ x: numeric, y: numeric }), undefined);
  assert.equal(numericField({ x: numeric, value: numeric })[0], 'value');
});

test('threshold columns preserve zero and never mix streams, fields or stale revisions', () => {
  const other = { ...existing, id: 'u', binding: { ...binding, streamId: '2' } };
  const key = pointKey('1', 'c', 'a');
  const index = indexRules([existing, other, { ...existing, id: 'q', kind: 'quality' }], ['u'], '4');
  assert.equal(limitsFor(index.get(key)).low, 0);
  assert.equal(limitsFor(index.get(pointKey('2', 'c', 'a'))), undefined);
  assert.equal(limitsFor(indexRules([existing], [], '5').get(key)), undefined);
  assert.equal(
    limitsFor(indexRules([existing, { ...existing, binding: { ...binding, field: 'second' } }], [], '4').get(key)),
    undefined
  );
});

test('bulk selection skips existing limits by default, groups units and fields and deduplicates aliases', () => {
  const saved = { ...target, binding: { ...binding, recordId: 'b' }, existing };
  const rows = [target, target, saved, { ...target, unit: 'kPa' }, { ...target, binding: { ...binding, field: 'x' } }];
  assert.deepEqual(prepareLimitTargets(rows, targetGroup(target), false), [target]);
  assert.deepEqual(prepareLimitTargets(rows, targetGroup(target), true), [target, saved]);
});

test('editing limits retains recipients, delay, enabled state and revision and validates deadband', () => {
  const saved = { ...target, existing };
  assert.deepEqual(limitChange(saved, 0, 10), { ...existing, high: 10 });
  assert.equal(limitChange(saved, 4, 5), undefined);
  assert.equal(limitChange(target, 3, 3), undefined);
  assert.equal(limitChange(target, undefined, undefined), undefined);
  assert.equal(limitChange(target, NaN, 3), undefined);
  assert.equal(limitChange(target, 0, undefined).enabled, true);
  assert.equal(limitChange(target, undefined, 0).high, 0);
});

test('scripted tags resolve only a unique input and a single current-version output', () => {
  const input = { alarmEntryId: 'collect', active: { sources: [{ resources: ['modbus:pressure'] }] } };
  const point = { id: 'air', collectionId: 'measurements' };
  const page = { list: [point], total: 1, summary: { activeVersion: '4' } };
  assert.ok(singleInput(input));
  assert.equal(singleOutput(page, '4'), point);
  assert.equal(singleOutput({ ...page, total: 2 }, '4'), undefined);
  assert.equal(singleOutput(page, '3'), undefined);
  assert.ok(!singleInput({ ...input, extensions: { tagTable: {} } }));
  assert.ok(!singleInput({ ...input, active: { sources: [{ resources: ['a', 'b'] }] } }));
});

import test from 'node:test';
import assert from 'node:assert/strict';
import {
  applyPointRules,
  filterOutputPoints,
  pointPolicy,
  pointsWithTypeIssue,
  remapPointOutput,
  effectiveThreshold,
  outputUnits,
  pointOutputIssue,
  policyIssue,
  supportsTagOutput,
} from './point-output.ts';

test('only supported industrial protocols use the tag output editor', () => {
  for (const protocol of ['mqtt', 'opcda']) assert.equal(supportsTagOutput(protocol), false);
  for (const protocol of ['modbus-tcp', 's7', 'bacnet-ip', 'knxnet-ip', 'snmp'])
    assert.equal(supportsTagOutput(protocol), true);
});

test('typed output preserves each point schema, including overrides and automatic discovery', () => {
  const avg = { mode: 'window', windowMs: 1000, aggregation: 'avg' };
  const count = { ...avg, aggregation: 'count' };
  const integer = { key: 'i', type: 'integer' };
  const bool = { key: 'b', type: 'boolean' };
  const num = { key: 'n', type: 'number' };
  assert.equal(pointOutputIssue({ policy: avg }, [num, integer]), 'averageError');
  assert.deepEqual(pointsWithTypeIssue({ policy: avg }, [num, integer, bool], 'averageError'), [integer]);
  assert.equal(pointOutputIssue({ policy: count }, [integer, bool]), 'numericError');
  assert.equal(
    pointOutputIssue({ policy: avg, overrides: { i: count, b: { mode: 'change' } } }, [num, integer, bool]),
    undefined
  );
  assert.equal(pointOutputIssue({ policy: count }, [], 'declared'), 'numericError');
  assert.equal(pointOutputIssue({ policy: { ...avg, aggregation: 'last' } }, [], 'declared'), undefined);
  assert.equal(pointOutputIssue({ policy: { mode: 'every' }, overrides: { b: avg } }, [bool]), 'numericError');
});

test('validate output windows, silence, engineering limits and inherited policies', () => {
  for (const aggregation of ['last', 'avg', 'min', 'max', 'count']) {
    assert.equal(policyIssue({ mode: 'window', windowMs: 1000, aggregation }), undefined);
  }
  for (const ms of [999, 86400001]) {
    assert.equal(policyIssue({ mode: 'window', aggregation: 'last', windowMs: ms }), 'windowError');
    assert.equal(policyIssue({ mode: 'change', maxSilenceMs: ms }), 'silenceError');
  }
  const percent = { mode: 'change', deadband: 'percent', threshold: 1, low: -40, high: 100 };
  assert.equal(policyIssue({ ...percent, threshold: 101 }), 'percentError');
  assert.equal(policyIssue({ ...percent, low: 100 }), 'rangeError');
  assert.equal(policyIssue({ ...percent, threshold: -1 }), 'thresholdError');
  const output = { policy: percent };
  const points = [
    { key: 'temp', unit: '°C', type: 'number' },
    { key: 'pressure', unit: 'bar', type: 'number' },
  ];
  assert.equal(pointOutputIssue(output, points), 'unitError');
  assert.equal(pointOutputIssue({ ...output, overrides: { pressure: { mode: 'change' } } }, points), undefined);
});

test('range preview uses engineering units from points that inherit the group rule', () => {
  const policy = { mode: 'change', deadband: 'percent', threshold: 1, low: -2, high: 8 };
  const points = [
    { key: 'p', unit: 'bar' },
    { key: 't', unit: '°C' },
  ];
  assert.equal(effectiveThreshold(policy), 0.1);
  assert.equal(effectiveThreshold({ ...policy, low: 8 }), undefined);
  assert.deepEqual([...outputUnits({ policy, overrides: { t: { mode: 'every' } } }, points)], ['bar']);
  assert.deepEqual([...outputUnits({ policy }, points)], ['bar', '°C']);
});

test('point overrides follow renamed rows and stop applying to deleted or disabled tags', () => {
  const policy = { mode: 'every' };
  const rule = { mode: 'change' };
  const value = { policy, overrides: { x: rule, y: rule } };
  assert.deepEqual(remapPointOutput(value, new Map([['x', 'z']])), { policy, overrides: { z: rule } });
  assert.equal(remapPointOutput(value, new Map()), undefined);
  assert.deepEqual(remapPointOutput({ ...value, policy: rule }, new Map()), { policy: rule });
});

test('batch output targets every match across pages and preserves unrelated rules on apply and restore', () => {
  const points = Array.from({ length: 10000 }, (_, i) => ({
    key: 'id' + i,
    label: (i < 400 ? '温度 TMP_' : '压力 PRS_') + i,
    address: 'DB1.' + i,
    group: 'Line 1',
    type: i < 700 ? 'number' : 'boolean',
    unit: i < 400 ? '°C' : i < 700 ? 'kPa' : '',
  }));
  const policy = { mode: 'every' };
  const base = { policy, overrides: { id700: { mode: 'change' } } };
  const rule = { mode: 'change', deadband: 'absolute', threshold: 0.4 };
  const mixed = { ...base, policy: { mode: 'window', windowMs: 1000, aggregation: 'max' } };
  const invalid = pointsWithTypeIssue(mixed, points, 'numericError');
  assert.equal(invalid.length, 9299);
  const fixed = applyPointRules(
    mixed,
    invalid.map((point) => point.key),
    policy
  );
  assert.equal(pointOutputIssue(fixed, points), undefined);
  assert.equal(pointPolicy(fixed, 'id699'), mixed.policy);
  assert.equal(pointPolicy(fixed, 'id700'), base.overrides.id700);
  assert.equal(pointPolicy(fixed, 'id9999'), policy);
  assert.equal(filterOutputPoints(points, base, '', '', 'all', 'Line 11').length, 0);
  const temps = filterOutputPoints(points, base, 'line TMP_ °c', 'number', 'inherited');
  assert.equal(temps.length, 400);
  assert.equal(filterOutputPoints(points, base, '', 'boolean', 'inherited').length, 9299);
  const ids = temps.map((p) => p.key);
  const next = applyPointRules(base, ids, rule);
  assert.equal(filterOutputPoints(points, next, '', '', 'custom').length, 401);
  assert.equal(filterOutputPoints(points, next, '压力', '', 'custom').length, 1);
  assert.equal(filterOutputPoints(points, next, 'kPa', 'number', 'inherited').length, 300);
  assert.deepEqual(filterOutputPoints(points, next, 'db1.399', '', 'custom'), [points[399]]);
  assert.equal(pointPolicy(next, 'id399'), rule);
  assert.equal(pointPolicy(next, 'id400'), policy);
  assert.equal(pointPolicy(next, 'id700'), base.overrides.id700);
  assert.equal(pointPolicy(base, 'id399'), policy);
  assert.equal(pointOutputIssue(next, points), undefined);
  const restored = applyPointRules(next, ids);
  assert.deepEqual(Object.keys(restored.overrides), ['id700']);
  assert.equal(applyPointRules(restored, ['id700']), undefined);
});

test('custom points with keys shared with Object properties can inherit, override and restore', () => {
  const keys = ['constructor', '__proto__'];
  const policy = { mode: 'change' };
  const rule = { mode: 'every' };
  const value = applyPointRules({ policy }, keys, rule);
  for (const k of keys) {
    assert.equal(pointPolicy({ policy, overrides: {} }, k), policy);
    assert.equal(pointPolicy(value, k), rule);
  }
  assert.deepEqual(applyPointRules(value, keys), { policy });
});

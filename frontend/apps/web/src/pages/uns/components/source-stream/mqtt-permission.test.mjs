import test from 'node:test';
import assert from 'node:assert/strict';
import { modeOfPermissionTopics, topicsForPermissionMode, validatePermissionTopics } from './mqtt-permission.ts';

test('maps empty, exact all, and specified topic lists to the three modes', () => {
  assert.equal(modeOfPermissionTopics(undefined), 'none');
  assert.equal(modeOfPermissionTopics([]), 'none');
  assert.equal(modeOfPermissionTopics(['#']), 'all');
  assert.equal(modeOfPermissionTopics(['devices/+/state']), 'specified');
  assert.equal(modeOfPermissionTopics(['#', 'devices/state']), 'specified');
});

test('converts permission modes without leaking the all sentinel into specified topics', () => {
  assert.deepEqual(topicsForPermissionMode('all', ['devices/state']), ['#']);
  assert.deepEqual(topicsForPermissionMode('none', ['devices/state']), []);
  assert.deepEqual(topicsForPermissionMode('specified', []), []);
  assert.deepEqual(topicsForPermissionMode('specified', ['#']), []);
  assert.deepEqual(topicsForPermissionMode('specified', ['devices/state']), ['devices/state']);
});

test('requires at least one topic for specified permission', () => {
  assert.equal(validatePermissionTopics('specified', [], 'publish'), 'required');
  assert.equal(validatePermissionTopics('specified', ['  '], 'subscribe'), 'required');
  assert.equal(validatePermissionTopics('all', [], 'subscribe'), undefined);
  assert.equal(validatePermissionTopics('none', [], 'publish'), undefined);
});

test('permits publish filters but rejects MQTT wildcards for subscribe topics', () => {
  assert.equal(validatePermissionTopics('specified', ['devices/+/state/#'], 'publish'), undefined);
  assert.equal(validatePermissionTopics('specified', ['devices/state'], 'subscribe'), undefined);
  assert.equal(validatePermissionTopics('specified', ['devices/+/state'], 'subscribe'), 'wildcards');
});

test('only the explicit all mode grants a bare # for either permission', () => {
  for (const kind of ['publish', 'subscribe']) {
    assert.equal(validatePermissionTopics('specified', ['#'], kind), 'all');
    assert.equal(validatePermissionTopics('specified', ['devices/status', ' # '], kind), 'all');
    assert.equal(validatePermissionTopics('all', ['#'], kind), undefined);
  }
});

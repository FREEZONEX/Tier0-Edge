import { test } from 'node:test';
import assert from 'node:assert/strict';
import { operationUnavailableReason, readinessReasonKey } from '../../../../apis/core-api/capability-operation.ts';
test('UI uses operation grants and actual proof expiry, never aggregate read-ready', () => {
  const operation = {
    operation: 'execute',
    state: 'ready',
    reasonCode: 'READY',
    requiresResourceCheck: true,
    checkedAt: '2026-10-28T00:00:00Z',
    validUntil: '2026-10-28T00:00:02Z',
  };
  assert.equal(operationUnavailableReason(operation, Date.parse('2026-10-28T00:00:01Z')), undefined);
  assert.equal(operationUnavailableReason(operation, Date.parse(operation.validUntil)), 'READINESS_EXPIRED');
  for (const patch of [
    { state: 'unavailable' },
    { state: 'disabled' },
    { state: 'readiness_unknown' },
    { validUntil: 'bad' },
  ])
    assert.ok(operationUnavailableReason({ ...operation, reasonCode: undefined, ...patch }, 0));
  assert.equal(operationUnavailableReason(undefined), 'DEPENDENCIES_NOT_READY');
  const read = { ...operation, operation: 'read', validUntil: undefined };
  assert.equal(operationUnavailableReason(read), undefined);
  const disable = { ...read, operation: 'disable' };
  assert.equal(operationUnavailableReason(disable), undefined);
});
test('unknown/private readiness reason falls back to a localized safe message', () => {
  assert.equal(readinessReasonKey('postgres://private-host/secret'), 'SourceStream.readiness.dependencies');
  assert.equal(readinessReasonKey('READINESS_EXPIRED'), 'SourceStream.readiness.expired');
});

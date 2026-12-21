import assert from 'node:assert/strict';
import test from 'node:test';
import {
  isDownstreamBlockedByTrace,
  parseStepTestFailure,
  summarizeTraceOutput,
} from './workflow-diagnostics.ts';

test('parseStepTestFailure extracts explicit runtime step prefix', () => {
  assert.deepEqual(
    parseStepTestFailure('Step step-abc: HTTP request failed: 502', 'step-fallback'),
    { stepId: 'step-abc', message: 'HTTP request failed: 502' }
  );
  assert.deepEqual(
    parseStepTestFailure('Upstream error: Step step_2: Missing field: trigger.id', 'trigger'),
    { stepId: 'step_2', message: 'Missing field: trigger.id' }
  );
});

test('parseStepTestFailure falls back to selected step when message has no prefix', () => {
  assert.deepEqual(parseStepTestFailure('Connection refused', 'step-1'), {
    stepId: 'step-1',
    message: 'Connection refused',
  });
  assert.deepEqual(parseStepTestFailure('   ', 'step-1'), {
    stepId: 'step-1',
    message: '',
  });
});

test('summarizeTraceOutput summarizes arrays, write counts, objects, and scalars', () => {
  assert.deepEqual(summarizeTraceOutput([1, 2, 3]), { kind: 'items', count: 3 });
  assert.deepEqual(summarizeTraceOutput({ count: 5, records: [{}, {}] }), { kind: 'items', count: 2 });
  assert.deepEqual(summarizeTraceOutput({ count: 7 }), { kind: 'items', count: 7 });
  assert.deepEqual(summarizeTraceOutput({ a: 1, b: 2 }), { kind: 'fields', count: 2 });
  assert.deepEqual(summarizeTraceOutput('ok'), { kind: 'scalar', text: 'ok' });
  assert.equal(summarizeTraceOutput(null), undefined);
  assert.equal(summarizeTraceOutput({}), undefined);
});

test('isDownstreamBlockedByTrace marks untested steps after failed or stopped step', () => {
  const ids = ['trigger', 'step-1', 'step-2', 'step-3'];
  const stoppedTraces = [
    { id: 'trigger', input: {}, output: {} },
    { id: 'step-1', input: {}, output: {}, stopped: true },
  ];
  assert.equal(isDownstreamBlockedByTrace(ids, 'trigger', stoppedTraces), false);
  assert.equal(isDownstreamBlockedByTrace(ids, 'step-1', stoppedTraces), false);
  assert.equal(isDownstreamBlockedByTrace(ids, 'step-2', stoppedTraces), true);
  assert.equal(isDownstreamBlockedByTrace(ids, 'step-3', stoppedTraces), true);

  const failedAtStep1 = { stepId: 'step-1', message: 'boom' };
  assert.equal(isDownstreamBlockedByTrace(ids, 'step-1', [], failedAtStep1), false);
  assert.equal(isDownstreamBlockedByTrace(ids, 'step-2', [], failedAtStep1), true);
});

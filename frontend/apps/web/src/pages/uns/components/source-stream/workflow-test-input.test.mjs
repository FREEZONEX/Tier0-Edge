import assert from 'node:assert/strict';
import test from 'node:test';
import { adsTag } from './tag-table-acquisition.ts';
import {
  adsSampleMismatch,
  matchingTestOutput,
  tagSamplePlaceholder,
  workflowTestOutput,
} from './workflow-test-input.ts';

test('ADS sample validation uses the configured engineering type and never coerces a string to REAL', () => {
  for (const [type, valid, invalid] of [
    ['REAL', 102.35, 'abc'],
    ['LREAL', 0, '102.35'],
    ['DINT', -12, 1.5],
    ['BOOL', false, 0],
    ['STRING', 'online', true],
    ['LINT', '9007199254740993', 9007199254740992],
  ]) {
    const tag = adsTag({ id: 'speed', address: 'symbol:MAIN.Speed', dataType: type });
    const spec = { protocol: 'ads', tags: [tag] };
    const sample = (value) => ({ recordId: tag.tagCode, value });
    assert.equal(adsSampleMismatch(spec, sample(valid)), undefined);
    assert.equal(adsSampleMismatch(spec, sample(invalid)), tag);
    assert.equal(adsSampleMismatch(spec, JSON.parse(tagSamplePlaceholder(spec))), undefined);
    assert.equal(adsSampleMismatch(spec, { ...sample(null), quality: 'bad' }), undefined);
    assert.equal(adsSampleMismatch({ ...spec, protocol: 'mqtt' }, sample(invalid)), undefined);
  }
});

const workflow = {
  trigger: { id: 'trigger', kind: 'interval', intervalMs: 1000 },
  actions: [
    { id: 'normalize', kind: 'script', code: 'return input;' },
    { id: 'write', kind: 'write', target: 'collection:1' },
  ],
};
const traces = ['trigger', 'normalize', 'write'].map((id) => ({ id, output: { speed: 102.35 } }));

test('full test results survive reopening a step and expire from the first changed step', () => {
  const run = { workflow, input: '{}', resource: 'mqtt:line/1', traces, targets: [{ collectionId: '1' }] };
  const current = (flow) => matchingTestOutput(run, flow, run.input, run.resource);
  assert.deepEqual(current(structuredClone(workflow)).traces, traces);
  assert.deepEqual(current({ ...workflow, actions: workflow.actions.slice(0, 1) }), { traces: traces.slice(0, 2) });
  const changed = structuredClone(workflow);
  changed.actions[0].code = 'return input.speed;';
  assert.deepEqual(current(changed), { traces: traces.slice(0, 1) });
  changed.trigger.intervalMs = 2000;
  assert.deepEqual(current(changed), { traces: [] });
  assert.deepEqual(matchingTestOutput(run, workflow, 'null', run.resource), { traces: [] });
  assert.deepEqual(matchingTestOutput(run, workflow, run.input, 'mqtt:line/2'), { traces: [] });
});

test('step and full tests preserve failures, filtered steps and blocked write previews', () => {
  const output = (data, targets) => workflowTestOutput(workflow, { result: { data }, targets }, (key) => key);
  const failed = output({ steps: traces.slice(0, 1), failure: { step: 'normalize', message: 'Bad input' } });
  assert.deepEqual(failed.failure, { stepId: 'normalize', message: 'Bad input' });
  assert.deepEqual(failed.traces, traces.slice(0, 1));
  const filtered = output({ steps: [traces[0], { ...traces[1], stopped: true }] });
  assert.equal(filtered.traces.at(-1).stopped, true);
  const blocked = output({ steps: traces }, [{ preview: { status: 'error' } }]);
  assert.deepEqual(
    blocked.traces.filter((step) => step.failed).map((step) => step.id),
    ['write']
  );
  assert.equal(traces[2].failed, undefined);
});

import assert from 'node:assert/strict';
import test from 'node:test';
import { editorProgramDocument, nativeProgramDocument } from '../../../../apis/core-api/source-stream-program-codec.ts';
import { acquisitionProgram, initialAcquisition } from './opcua-collection.ts';
import { programPreview } from './program-preview.ts';
import {
  collectionWorkflow,
  newWorkflow,
  newWorkflowAction,
  readWorkflow,
  withWorkflow,
  workflowCodeDraft,
} from './program-workflow.ts';
import { initialTagTableSpec, tagTableProgram } from './tag-table-acquisition.ts';
import { initialWritebackSpec, writebackProgram } from './writeback-program.ts';

const base = { name: 'Preview', description: '', script: '', timeoutMs: 5000 };
const source = { id: '9007199254740993', configRevision: 1, protocol: 'opcua', document: {}, resources: [] };

test('a quick collection and its converted Workflow show the same points, output and destination without rewriting the draft', () => {
  const document = acquisitionProgram(base, {
    ...initialAcquisition,
    sourceId: source.id,
    revision: source.configRevision,
    storage: 'pointTable',
    points: [{ ref: 'opcua:ns=2;s=T', key: '["urn:plant","s=T"]', type: 'number' }],
    pointOutput: { policy: { mode: 'change' } },
    target: 'temperatures',
  });
  const before = structuredClone(document);
  const quick = programPreview(document);
  assert.equal(quick.kind, 'collection');
  assert.equal(quick.workflow.trigger.source.id, source.id);
  assert.deepEqual(quick.points.refs, ['opcua:ns=2;s=T']);
  assert.equal(quick.points.targets.get('temperatures'), 1);
  assert.equal(quick.points.output.policy.mode, 'change');
  assert.equal(readWorkflow(document), undefined);
  assert.deepEqual(document, before);
  const flow = collectionWorkflow(document.sources[0], 'opcua', 'Plant');
  const converted = programPreview(withWorkflow(document, flow));
  assert.equal(converted.kind, 'workflow');
  assert.deepEqual(converted.points, quick.points);
  assert.equal(programPreview({ ...document, script: document.script + '\n// changed' }), undefined);
});

test('switching to code preserves the draft and its bindings and never converts a placeholder script', () => {
  const flow = newWorkflow();
  flow.actions = [newWorkflowAction('write', 'save', 'trigger')];
  assert.equal(workflowCodeDraft(withWorkflow(base, flow)), undefined);

  flow.actions = [newWorkflowAction('script', 'normalize', 'trigger')];
  const original = withWorkflow(
    {
      ...base,
      sourceBindings: [{ sourceId: source.id, configRevision: 3 }],
      extensions: { custom: { enabled: true } },
    },
    flow
  );
  const before = structuredClone(original);
  const code = workflowCodeDraft(original);
  assert.equal(code.script, original.script.slice(original.script.indexOf('\n') + 1));
  assert.deepEqual(code.extensions, { custom: { enabled: true } });
  assert.deepEqual(code.sourceBindings, before.sourceBindings);
  assert.equal(programPreview(code), undefined);
  assert.equal(programPreview(original).kind, 'workflow');
  assert.deepEqual(original, before);
});

test('tag table preview counts enabled points under their actual target collections', () => {
  const spec = initialTagTableSpec({ ...source, protocol: 'modbus-tcp' }, 'line1');
  const first = spec.tags[0];
  spec.tags.push({ ...first, id: 'other', tagCode: 'second', targetCollectionId: 'line2' });
  spec.tags.push({ ...first, id: 'off', tagCode: 'disabled', enabled: false });
  const result = programPreview(tagTableProgram(base, spec));
  assert.equal(result.kind, 'collection');
  assert.deepEqual(
    result.points.refs.map((ref) => ref.split(' · ')[0]),
    [first.tagCode, 'second']
  );
  assert.deepEqual(Object.fromEntries(result.points.targets), { line1: 1, line2: 1 });
});

test('historical writeback uses only the matching saved script and source binding', () => {
  const spec = initialWritebackSpec(source);
  spec.targets.push({
    id: 'speed',
    label: 'Speed',
    resourceRef: 'opcua:ns=2;s=Speed',
    valueKind: 'number',
    allowOverride: false,
    defaultValue: 0,
  });
  const document = writebackProgram(base, spec);
  const historical = editorProgramDocument(nativeProgramDocument(document));
  const preview = programPreview(historical);
  assert.equal(preview.kind, 'writeback');
  assert.equal(preview.writeback.verifyReadback, true);
  assert.equal(preview.writeback.targets[0].defaultValue, 0);
  assert.equal(programPreview({ ...historical, script: 'module.exports = () => {};' }), undefined);
  assert.equal(programPreview({ ...historical, sources: [{ ...document.sources[0], sourceId: '42' }] }), undefined);
});

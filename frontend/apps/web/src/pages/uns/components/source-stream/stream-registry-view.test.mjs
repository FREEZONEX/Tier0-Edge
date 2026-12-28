import test from 'node:test';
import assert from 'node:assert/strict';
import {
  resolveStreamFlow,
  streamAttentionState,
  streamHasRunnableEntry,
  streamVersionLabel,
} from './stream-registry-view.ts';

function makeStream(overrides = {}) {
  return {
    id: 1,
    sourceId: 0,
    name: 'MES Work Order Sync',
    model: 'program',
    revision: 5,
    activeVersion: 1005,
    activeRelease: 5,
    status: 'enabled',
    executionState: 'ready',
    manifest: {
      sources: [{ id: '10', resources: ['orders'] }],
      topics: [{ collectionId: 'col-orders', access: 'write', space: 'metadata' }],
      entries: [{ id: 'poll', kind: 'interval', intervalMs: 60000 }],
    },
    document: { name: 'MES Work Order Sync', description: '', script: 'export default () => {}', timeoutMs: 5000 },
    createdAt: 1000,
    updatedAt: 2000,
    ...overrides,
  };
}

test('resolveStreamFlow formats standard source to collection flow', () => {
  const flow = resolveStreamFlow(makeStream(), { 10: 'MES' }, { 'col-orders': '工单集合' });
  assert.deepEqual(flow, {
    text: 'MES → 工单集合',
    tooltip: 'MES → 工单集合',
  });
});

test('flow labels fall back to IDs without permission, including names stored in the workflow', () => {
  const stream = makeStream();
  stream.document.extensions = { workflow: { connections: [{ id: '10', name: 'MES' }] } };
  assert.equal(resolveStreamFlow(stream, {}, {}).text, 'MES → col-orders');
  assert.equal(resolveStreamFlow(stream, undefined, { 'col-orders': '工单集合' }).text, '#10 → 工单集合');
  assert.equal(resolveStreamFlow(stream, { 10: 'MES' }).tooltip, 'MES → col-orders');
  assert.deepEqual(resolveStreamFlow(stream), { text: '#10 → col-orders', tooltip: '#10 → col-orders' });
});

test('resolveStreamFlow reverses direction for writeback streams', () => {
  const flow = resolveStreamFlow(
    makeStream({
      manifest: {
        sources: [{ id: '10', resources: ['mes-api'] }],
        topics: [{ collectionId: 'col-qc', access: 'read', space: 'metadata' }],
        entries: [{ id: 'trigger', kind: 'request' }],
      },
      document: {
        name: 'QC Report',
        description: '',
        script: 'export default () => {}',
        timeoutMs: 5000,
        extensions: { writeback: { version: 1 } },
      },
    }),
    { 10: 'MES' },
    { 'col-qc': '视觉检测' }
  );
  assert.deepEqual(flow, {
    text: '视觉检测 → MES',
    tooltip: '视觉检测 → MES',
  });
});

test('resolveStreamFlow collapses multiple targets with +N suffix and preserves full tooltip', () => {
  const flow = resolveStreamFlow(
    makeStream({
      manifest: {
        sources: [{ id: '10', resources: [] }],
        topics: [
          { collectionId: 'c1', access: 'write' },
          { collectionId: 'c2', access: 'write' },
          { collectionId: 'c3', access: 'write' },
        ],
        entries: [{ id: 'sub', kind: 'source-event' }],
      },
    }),
    { 10: 'OPC UA' },
    { c1: '温度时序库', c2: '压力时序库', c3: '电流时序库' }
  );
  assert.deepEqual(flow, {
    text: 'OPC UA → 温度时序库 +2',
    tooltip: 'OPC UA → 温度时序库, 压力时序库, 电流时序库',
  });
});

test('streamVersionLabel, streamHasRunnableEntry, and streamAttentionState handle normal and abnormal states', () => {
  const ready = makeStream();
  assert.equal(streamVersionLabel(ready), 'v5');
  assert.equal(streamHasRunnableEntry(ready), false);
  assert.equal(streamAttentionState(ready), undefined);

  const manual = makeStream({
    manifest: {
      sources: [],
      topics: [],
      entries: [{ id: 'run', kind: 'request' }],
    },
  });
  assert.equal(streamHasRunnableEntry(manual), true);
  assert.equal(streamHasRunnableEntry(makeStream({ runOnceEntryIds: ['poll'] })), true);

  const draft = makeStream({ status: 'draft', activeVersion: 0, activeRelease: undefined });
  assert.equal(streamVersionLabel(draft), undefined);
  assert.deepEqual(streamAttentionState(draft), { tone: 'muted', labelKey: 'SourceStream.status.draft' });

  const unhealthy = makeStream({ executionState: 'source-unhealthy' });
  assert.deepEqual(streamAttentionState(unhealthy), {
    tone: 'error',
    labelKey: 'SourceStream.execution.source-unhealthy',
  });

  const disabled = makeStream({ status: 'disabled', executionState: 'disabled' });
  assert.equal(streamAttentionState(disabled), undefined);
});

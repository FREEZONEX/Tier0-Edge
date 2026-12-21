import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  addWorkflowPoint,
  addWorkflowPoints,
  removeWorkflowPoints,
  readableNodeId,
  removeWorkflowPoint,
  selectedPointLabels,
} from './workflow-opcua-selection.ts';

const resource = (id, namespaceUri = 'urn:plant', models = ['publish']) => ({
  id: 'opcua:' + id,
  name: 'Temperature',
  metadata: { nodeId: id, namespaceUri },
  models,
});
const first = { nodeIds: ['ns=2;s=Boiler'], namespaceUris: { 2: 'urn:plant' } };

test('selection verifies the observed namespace for every new point and keeps saved points', () => {
  const next = addWorkflowPoint(first, resource('ns=3;s=Room', 'urn:room'));
  assert.deepEqual(next, {
    nodeIds: [...first.nodeIds, 'ns=3;s=Room'],
    namespaceUris: { 2: 'urn:plant', 3: 'urn:room' },
  });
  assert.equal(addWorkflowPoint(first, resource('ns=2;s=Room', 'urn:changed')), undefined);
  assert.equal(addWorkflowPoint(first, resource('ns=2;s=Room', '')), undefined);
  assert.equal(readableNodeId(resource('ns=2;s=WriteOnly', 'urn:plant', ['subscribe'])), undefined);
});

test('manual resolution recognizes namespace zero aliases and can repair verified legacy selections', () => {
  const saved = { nodeIds: ['ns=0;i=123', 'ns=3;s=Remote'] };
  const result = addWorkflowPoint(saved, resource('i=123', 'http://opcfoundation.org/UA/'));
  assert.deepEqual(result, { ...saved, namespaceUris: { 0: 'http://opcfoundation.org/UA/' } });
  assert.deepEqual(removeWorkflowPoint(result, 'i=123'), { nodeIds: ['ns=3;s=Remote'], namespaceUris: {} });
});

test('removing one point prunes only namespaces that no remaining point uses', () => {
  const next = addWorkflowPoint(first, resource('ns=2;s=Pressure'));
  assert.deepEqual(removeWorkflowPoint(next, 'ns=2;s=Pressure'), first);
  assert.deepEqual(removeWorkflowPoint(first, 'ns=2;s=Boiler'), { nodeIds: [], namespaceUris: {} });
});

test('same-name points use observed paths or their opaque Node IDs while unique names stay short', () => {
  const ids = ['ns=2;i=10', 'ns=2;s=a.b', 'ns=2;i=11'];
  const names = new Map(ids.map((id, index) => [id, index < 2 ? 'Temp' : 'Pressure']));
  assert.deepEqual(selectedPointLabels(ids, names, new Map()), [ids[0], ids[1], 'Pressure']);
  const paths = new Map([
    [ids[0], 'Plant / Line 1'],
    [ids[1], 'Plant / Line 2'],
  ]);
  assert.deepEqual(selectedPointLabels(ids, names, paths), [
    'Plant / Line 1 / Temp',
    'Plant / Line 2 / Temp',
    'Pressure',
  ]);
  paths.set(ids[1], 'Plant / Line 1');
  assert.deepEqual(selectedPointLabels(ids, names, paths), [ids[0], ids[1], 'Pressure']);
  assert.deepEqual(selectedPointLabels(ids.slice(1), names, paths), ['Temp', 'Pressure']);
});

test('a folder selects every readable descendant once, including a 10,000-point batch', () => {
  const points = Array.from({ length: 10000 }, (_, i) => resource('ns=2;s=Tag' + i));
  const selected = addWorkflowPoints(first, [
    ...points,
    points[0],
    resource('ns=3;s=NoRead', 'urn:other', ['subscribe']),
  ]);
  assert.equal(selected.nodeIds.length, 10001);
  assert.deepEqual(selected.namespaceUris, first.namespaceUris);
  assert.deepEqual(removeWorkflowPoints(selected, new Set(points.map(readableNodeId))), first);
});

test('a namespace conflict anywhere in the folder rejects the entire selection', () => {
  assert.equal(
    addWorkflowPoints(first, [resource('ns=3;i=1', 'urn:ok'), resource('ns=2;i=2', 'urn:changed')]),
    undefined
  );
  assert.deepEqual(first, { nodeIds: ['ns=2;s=Boiler'], namespaceUris: { 2: 'urn:plant' } });
});

test('point output rules and resolved types follow the selected namespace and are pruned on removal', () => {
  const point = resource('ns=2;s=Temperature');
  Object.assign(point.metadata, { dataType: 'i=11', valueRank: -1, engineeringUnit: { symbol: '°C' } });
  const selected = addWorkflowPoint(first, point);
  const key = JSON.stringify(['urn:plant', 's=Temperature']);
  assert.deepEqual(selected.descriptions[key], { type: 'number', unit: '°C' });
  selected.pointOutput = { policy: { mode: 'every' }, overrides: { [key]: { mode: 'change' } } };
  const after = removeWorkflowPoint(selected, 'ns=2;s=Temperature');
  assert.equal(after.pointOutput, undefined);
  assert.deepEqual(after.descriptions, {});
  assert.deepEqual(after.nodeIds, first.nodeIds);
});

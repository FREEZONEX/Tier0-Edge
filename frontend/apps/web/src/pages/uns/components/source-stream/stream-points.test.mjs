import assert from 'node:assert/strict';
import test from 'node:test';
import { acquisitionProgram, initialAcquisition } from './opcua-collection.ts';
import { programPreview } from './program-preview.ts';
import { matchingSubscriptions, readmeTriggers } from './stream-readme.ts';
import { collectionWorkflow, newWorkflow, newWorkflowAction, withWorkflow } from './program-workflow.ts';
import {
  activeSubscription,
  configuredPointCount,
  configuredPoints,
  fixedPointSubscription,
  pointSearch,
  sampleRows,
  subscriptionRow,
} from './stream-points.ts';
import { initialTagTableSpec, tagTableProgram } from './tag-table-acquisition.ts';
import { initialWritebackSpec, writebackProgram } from './writeback-program.ts';

const base = { name: 'Points', description: '', script: '', timeoutMs: 5000 };
const source = { id: '9007199254740993', configRevision: 1, protocol: 'opcua', document: {}, resources: [] };
const ua = { ...initialAcquisition, sourceId: source.id, revision: 1, storage: 'pointTable', target: 'temperatures' };
const change = { mode: 'change', deadband: 'absolute', threshold: 0.5 };
const average = { mode: 'window', aggregation: 'avg', windowMs: 5000 };

test('only long source-event lists collapse, with other trigger modes preserved and searchable point refs', () => {
  const events = Array.from({ length: 1000 }, (_, i) => ({
    kind: 'source-event',
    id: 'entry-' + i,
    resourceRefs: ['opcua:ns=2;s=T' + i],
  }));
  const other = ['interval', 'uns-event', 'request', 'http-request'].map((kind) => ({ kind, id: kind }));
  const small = [...events.slice(0, 5), ...other];
  assert.deepEqual(readmeTriggers(small), { triggers: small, subscriptions: [] });
  const { triggers, subscriptions } = readmeTriggers([events[0], ...other, ...events.slice(1)]);
  assert.deepEqual(triggers, other);
  assert.deepEqual(subscriptions, events);
  assert.deepEqual(matchingSubscriptions(subscriptions, '  eNtry-998 '), [events[998]]);
  assert.deepEqual(matchingSubscriptions(subscriptions, 's=t999'), [events[999]]);
  assert.deepEqual(matchingSubscriptions(subscriptions, 'missing'), []);
});

test('an unpublished 10,000-point selection is searchable by alias, address, folder and unit without samples', () => {
  const points = Array.from({ length: 10_000 }, (_, i) => ({
    ref: `opcua:ns=2;s=T${i}`,
    key: JSON.stringify(['urn:plant', `s=T${i}`]),
    type: 'number',
  }));
  Object.assign(points.at(-1), {
    alias: 'Outlet',
    name: 'Probe',
    unit: '°C',
    path: [{ id: 'ns=2;s=A', namespaceUri: 'urn:plant', name: 'Boiler' }],
  });
  const preview = programPreview(acquisitionProgram(base, { ...ua, points }));
  assert.equal(configuredPointCount(preview), 10_000);
  const rows = configuredPoints(preview);
  assert.equal(rows.length, 10_000);
  assert.deepEqual(pointSearch(rows, '  BOILER outlet  probe °c T9999 '), [rows.at(-1)]);
  assert.deepEqual(pointSearch(rows, 'outlet T123'), []);
  assert.equal(rows.at(-1).record, undefined);
  assert.deepEqual(rows.at(-1).policy, { mode: 'every' });
});

test('active samples resolve OPC UA namespace URIs after renumbering and only inherit the mapped collection policy', () => {
  const points = [2, 3].map((ns) => ({
    ref: `opcua:ns=${ns};s=T`,
    key: JSON.stringify([`urn:line${ns}`, 's=T']),
    type: 'number',
    name: `Line ${ns}`,
  }));
  const second = points[1].key;
  const preview = programPreview(
    acquisitionProgram(base, {
      ...ua,
      points,
      storage: 'recordTable',
      target: '',
      mapping: {
        single: true,
        depth: 0,
        targets: { single: 'main', alternate: 'aux' },
        routes: { [second]: 'alternate' },
      },
      pointOutput: { policy: change, overrides: { [second]: average } },
    })
  );
  assert.deepEqual(
    configuredPoints(preview).map(({ collectionId, policy }) => [collectionId, policy]),
    [
      ['main', change],
      ['aux', average],
    ]
  );
  const sample = sampleRows(preview);
  const record = { collectionId: 'aux', id: 'sensor', data: { namespaceUri: 'urn:line3', nodeId: 'ns=2;s=T' } };
  assert.equal(sample(record).name, 'Line 3');
  assert.deepEqual(sample(record).policy, average);
  assert.equal(sample({ ...record, collectionId: 'main' }).policy, undefined);
  assert.equal(sample({ ...record, data: { nodeId: 'ns=3;s=T', namespaceUri: 'urn:other' } }).policy, undefined);
  assert.deepEqual(sample({ ...record, data: { address: 'opcua:ns=3;s=T' } }).policy, average);
  assert.equal(sampleRows()(record).record, record);
});

for (const [protocol, address] of [
  ['modbus-tcp', 'holding-register @0'],
  ['s7', 'DB1.0 (float32)'],
  ['bacnet-ip', 'AI#1.prop:85'],
]) {
  test(`${protocol} excludes disabled tags and matches shared addresses by tag code`, () => {
    const spec = initialTagTableSpec({ ...source, protocol }, 'line');
    const first = spec.tags[0];
    spec.tags.push(
      { ...first, id: 'second', tagCode: 'second', name: 'Second' },
      { ...first, id: 'off', tagCode: 'off', enabled: false }
    );
    spec.pointOutput = { policy: change, overrides: { second: average } };
    const preview = programPreview(tagTableProgram(base, spec));
    assert.equal(configuredPointCount(preview), 2);
    assert.deepEqual(
      configuredPoints(preview).map((row) => row.address),
      [address, address]
    );
    const sample = sampleRows(preview);
    const record = { id: first.tagCode, collectionId: 'line', data: { address } };
    assert.deepEqual(sample(record).policy, change);
    assert.deepEqual(sample({ ...record, id: 'second' }).policy, average);
    assert.equal(sample({ ...record, id: 'off' }).policy, undefined);
  });
}

test('writeback lists targets without a collection policy', () => {
  const spec = initialWritebackSpec(source);
  spec.targets.push({
    id: 'speed',
    label: 'Speed',
    resourceRef: 'opcua:ns=2;s=Speed',
    valueKind: 'number',
    allowOverride: false,
    defaultValue: 0,
  });
  const preview = programPreview(writebackProgram(base, spec));
  assert.equal(configuredPointCount(preview), 1);
  const [row] = configuredPoints(preview);
  assert.equal(row.name, 'Speed');
  assert.equal(row.address, 'opcua:ns=2;s=Speed');
  assert.equal(row.policy, undefined);
});

test('MQTT trigger topics and publish destinations are not configured points', () => {
  const flow = newWorkflow();
  const broker = { id: source.id, configRevision: 1, name: 'Broker', resource: 'mqtt:factory/in' };
  flow.trigger = { ...flow.trigger, kind: 'source-event', source: broker };
  flow.actions.push({
    ...newWorkflowAction('mqtt', 'publish', 'trigger'),
    source: { ...broker, resource: 'mqtt:factory/out' },
  });
  const preview = programPreview(withWorkflow(base, flow));
  assert.deepEqual(preview.points.refs, ['mqtt:factory/in']);
  assert.equal(configuredPointCount(preview), 0);
  assert.deepEqual(configuredPoints(preview), []);
});

test('sample-only records keep a supplied point description and never invent one for an unnamed field', () => {
  const sample = sampleRows();
  const point = {
    collectionId: 'line',
    id: 'T01',
    data: { name: 'Outlet', description: 'Supply temperature', unit: '°C' },
  };
  const row = sample(point);
  assert.equal(row.description, 'Supply temperature');
  assert.equal(row.unit, '°C');
  assert.equal(sample({ ...point, data: { name: 'Outlet' } }).description, undefined);
  assert.deepEqual(pointSearch([row], 'outlet supply'), [row]);
});

const discovery = { root: 'ns=2;s=Plant', namespaceUri: 'urn:plant', recursive: true, intervalMs: 10000, prefix: 'T' };
const entry = { id: 'trigger', kind: 'source-event', sourceId: source.id, resourceRefs: ['opcua:' + discovery.root] };
const version = '9007199254740995';

test('a published UA discovery workflow with only MQTT output has a subscription even with no configured tags', () => {
  const flow = newWorkflow();
  flow.trigger = {
    ...flow.trigger,
    kind: 'source-event',
    source: { id: source.id, name: 'UA', configRevision: 1, resource: '' },
    opcua: { nodeIds: [], method: 'subscribe', samplingIntervalMs: 1000, discovery },
  };
  flow.actions.push({
    ...newWorkflowAction('mqtt', 'publish', 'trigger'),
    source: { id: '24', configRevision: 1, name: 'MQTT', resource: 'mqtt:qa/out' },
  });
  const activeDocument = withWorkflow(base, flow);
  const stream = { activeVersion: version, activeDocument, document: base, manifest: { entries: [entry], topics: [] } };
  assert.equal(configuredPointCount(programPreview(activeDocument)), 0);
  assert.deepEqual(activeSubscription(stream), { activeVersion: version, entryId: 'trigger', polling: false });
  assert.equal(activeSubscription({ ...stream, activeVersion: 0 }), undefined);
  assert.equal(activeSubscription({ ...stream, activeDocument: base, document: activeDocument }), undefined);
});

test('polling discovery uses the published entry ID and rejects unrelated or ambiguous source events', () => {
  const binding = { sourceId: source.id, acquisition: { method: 'poll', discovery } };
  const document = { ...base, sourceBindings: [binding] };
  const resolve = (...entries) => activeSubscription({ activeVersion: 8, document, manifest: { entries } });
  const actual = { ...entry, id: 'collect' };
  const wrongSource = { ...entry, sourceId: '3' };
  const wrongRoot = { ...entry, resourceRefs: ['opcua:ns=2;s=Other'] };
  assert.deepEqual(resolve(actual, wrongSource, wrongRoot), { activeVersion: '8', entryId: 'collect', polling: true });
  assert.equal(resolve(wrongSource, wrongRoot, { ...entry, kind: 'request' }), undefined);
  assert.equal(resolve(actual, entry), undefined);
  assert.equal(resolve(), undefined);
});

test('runtime tags use namespace-aware identities and never invent readings, policy or destination', () => {
  const point = { name: 'Outlet', namespaceUri: 'urn:unit:1', nodeId: 'ns=2;s=T', dataType: 'i=11', unit: '°C' };
  const row = subscriptionRow(point);
  assert.equal(row.name, 'Outlet');
  assert.equal(row.address, point.nodeId);
  assert.equal(row.type, 'i=11');
  assert.equal(row.unit, '°C');
  assert.notEqual(row.key, subscriptionRow({ ...point, namespaceUri: 'urn:unit:2' }).key);
  assert.equal(row.record, undefined);
  assert.equal(row.policy, undefined);
  assert.equal(row.collectionId, undefined);
});

test('fixed UA points use the active source-event even with downstream table and MQTT actions', () => {
  const point = { ref: 'opcua:ns=2;s=Temp', key: '["urn:plant","s=Temp"]', type: 'number' };
  const collection = acquisitionProgram(base, { ...ua, points: [point] });
  const flow = collectionWorkflow(collection.sources[0], 'opcua', 'UA');
  flow.actions.push({
    ...newWorkflowAction('mqtt', 'publish', 'trigger'),
    source: { id: '24', name: 'Broker', configRevision: 1, resource: 'mqtt:qa/out' },
  });
  const activeDocument = withWorkflow(collection, flow);
  const stream = {
    activeDocument,
    activeVersion: version,
    manifest: { entries: [{ ...entry, id: 'collect', resourceRefs: [point.ref] }] },
  };
  const preview = programPreview(activeDocument);
  assert.deepEqual(fixedPointSubscription(stream, preview), { activeVersion: version, entryId: 'collect' });
  assert.equal(configuredPoints(preview)[0].key, point.key);
  assert.equal(fixedPointSubscription({ ...stream, activeVersion: 0 }, preview), undefined);
  assert.equal(
    fixedPointSubscription({ ...stream, manifest: { entries: [entry, { ...entry, id: 'other' }] } }, preview),
    undefined
  );
  assert.equal(
    fixedPointSubscription({ ...stream, manifest: { entries: [{ ...entry, sourceId: '8' }] } }, preview),
    undefined
  );
});

test('UA keys track namespace URI across renumbering and preserve the index without a URI', () => {
  const row = (id, uri) => subscriptionRow({ nodeId: id, namespaceUri: uri, name: 'Outlet' });
  assert.equal(row('ns=2;s=T', 'urn:line').key, row('ns=8;s=T', 'urn:line').key);
  assert.equal(row('ns=2;s=T', 'urn:line').key, '["urn:line","s=T"]');
  assert.equal(row('ns=2;s=T', '').key, '["","ns=2;s=T"]');
  assert.notEqual(row('ns=2;s=T', '').key, row('ns=3;s=T', '').key);
});

test('fieldbus live view requires the published output mapping', () => {
  for (const protocol of ['modbus-tcp', 's7', 'bacnet-ip']) {
    const spec = initialTagTableSpec({ ...source, protocol }, 'line');
    function detect(pointOutput) {
      const activeDocument = tagTableProgram(base, { ...spec, pointOutput });
      const manifest = { entries: [{ ...entry, resourceRefs: [spec.tags[0].resourceRef] }] };
      return fixedPointSubscription(
        { activeDocument, activeVersion: version, manifest },
        programPreview(activeDocument)
      );
    }
    assert.equal(detect(), undefined);
    assert.deepEqual(detect({ policy: change }), { activeVersion: version, entryId: entry.id });
  }
});

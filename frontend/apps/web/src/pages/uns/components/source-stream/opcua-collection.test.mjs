import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import {
  groupByDestination,
  pointGroupKey,
  removeTableSlot,
  resetTableRouting,
  routeFolder,
  routedTableGroups,
  routePoints,
  SINGLE_TABLE_KEY,
  tableGroups,
} from './opcua-table-groups.ts';
import { readProgramDocument } from './program-document.ts';
import { activeTableDrafts } from './opcua-table-plan.ts';
import { applyTableWrites, plannedTableWrites } from './opcua-table-writes.ts';
import {
  acquisitionProgram,
  acquisitionReady,
  initialAcquisition,
  isPointTable,
  pointTableSchemas,
  pointOf,
  matchesPointType,
  discoveryTypes,
  scalarNames,
  recordTableSchemas,
  isRecordTable,
  savedAcquisition,
  targetConfigured,
} from './opcua-collection.ts';

const points = [
  { ref: 'opcua:ns=2;s=T', key: '["urn:plant","s=T"]', type: 'number', name: 'Temperature', alias: 'Room temperature' },
  { ref: 'opcua:ns=2;i=72', key: '["urn:plant","i=72"]', type: 'boolean', name: 'Running' },
];
const config = { ...initialAcquisition, sourceId: 9, revision: 3, target: 'test', storage: 'pointTable', points };
function collect(doc) {
  const writes = [];
  const tables = [];
  const receivedBy = [];
  let handler;
  const api = {
    sources: { use: () => ({}) },
    uns: {
      use: ({ collectionId }) => {
        tables.push(collectionId);
        return {
          write: (output) => {
            receivedBy.push(collectionId);
            writes.push(output);
          },
        };
      },
    },
    stream: {
      onMessage: (_opts, callback) => {
        handler = callback;
      },
    },
  };
  const module = {};
  new Function('module', doc.script)(module);
  module.exports(api);
  const emit = (nodeId, value, fields) =>
    handler({
      opcuaPoint:
        doc.extensions?.opcuaPointOptions?.points[
          JSON.stringify([fields?.namespaceUri ?? 'urn:plant', nodeId.replace(/^ns=\d+;/, '')])
        ],
      input: {
        nodeId,
        recordId: 'stable-id',
        namespaceUri: 'urn:plant',
        value,
        sampleTime: 1234,
        good: true,
        ...fields,
      },
    });
  return { writes, emit, tables, receivedBy };
}

test('mixed points share one history schema and keep their own names, units, timestamps and native values', async () => {
  assert.ok(acquisitionReady(config));
  assert.ok(isPointTable(pointTableSchemas));
  const doc = acquisitionProgram({}, config);
  assert.deepEqual(savedAcquisition(doc), config);
  const old = {
    ...doc,
    script: doc.script
      .replace(
        'unit: point.engineeringUnit?.symbol || ""};',
        'unit: point.engineeringUnit?.symbol || "", current: sample};'
      )
      .replace('unset: ["current"], ', ''),
  };
  assert.deepEqual(savedAcquisition(old), config);
  const { emit, writes } = collect(doc);
  await emit('ns=4;s=T', 0, { engineeringUnit: { symbol: '°C' } });
  await emit('ns=4;i=72', false);
  await emit('ns=4;s=state', '');
  await emit('ns=4;i=72', false, { good: false, statusCode: 'BadSensorFailure' });
  await emit('ns=4;i=72', false, { good: false, statusCode: 'UncertainLastUsableValue' });
  await emit('ns=4;i=72', true, { good: true, statusCode: 'GoodClamped' });
  await emit('ns=4;s=T', [5]);
  assert.equal(writes.length, 6);
  assert.deepEqual(
    writes.map((w) => w.quality),
    ['Good', 'Good', 'Good', 'BadSensorFailure', 'UncertainLastUsableValue', 'GoodClamped']
  );
  assert.deepEqual(
    writes.map(({ record }) => [record.name, record.unit]),
    [
      ['Room temperature', '°C'],
      ['Running', ''],
      ['ns=4;s=state', ''],
      ['Running', ''],
      ['Running', ''],
      ['Running', ''],
    ]
  );
  assert.deepEqual(
    writes.map(({ sample }) => sample),
    [{ numberValue: 0 }, { booleanValue: false }, { textValue: '' }, {}, {}, { booleanValue: true }]
  );
  for (const write of writes) {
    assert.equal(write.recordId, 'stable-id');
    assert.equal(write.time, 1234);
    assert.ok(!Object.hasOwn(write.record, 'current'));
    assert.deepEqual(write.unset, ['current']);
  }
});

test('existing mapped streams use their original field names, and edited JS stays in code mode', async () => {
  const form = {
    ...config,
    points: [points[0]],
    storage: undefined,
    type: 'number',
    field: 'latest',
    sample: 'historical',
  };
  const doc = acquisitionProgram({}, form);
  assert.deepEqual(savedAcquisition(doc), form);
  assert.equal(savedAcquisition({ ...doc, script: doc.script + '\n// custom' }), undefined);
  const { emit, writes } = collect(doc);
  await emit('ns=2;s=T', 5);
  assert.deepEqual(writes[0].record, {});
  assert.equal(writes[0].unset, undefined);
  const old = { ...doc, script: doc.script.replace('const record = {};', 'const record = {["latest"]: value};') };
  assert.deepEqual(savedAcquisition(old), form);
  const recordOnly = collect(acquisitionProgram({}, { ...form, sample: '' }));
  await recordOnly.emit('ns=2;s=T', 5);
  assert.ok(acquisitionReady({ ...form, field: '', sample: 'historical' }));
  assert.deepEqual(recordOnly.writes[0].record, { latest: 5 });
  assert.equal(recordOnly.writes[0].sample, undefined);
  assert.deepEqual(writes[0].sample, { historical: 5 });
  assert.equal(acquisitionReady({ ...form, points }), false);
});

test('an existing guided fixed selection reopens with its former explicit resources and authoring fields', () => {
  const form = { ...config, storage: undefined, field: 'temperature', sample: '', type: 'number', points: [points[0]] };
  const current = acquisitionProgram({}, form);
  const refs = JSON.stringify(current.sources[0].resources);
  const script = current.script.replace('source: source},', 'source: source, resourceRefs: ' + refs + '},');
  assert.notEqual(script, current.script);
  const original = { ...current, extensions: { opcuaCollection: form }, script };
  assert.deepEqual(savedAcquisition(original), form);
  assert.equal(savedAcquisition({ ...original, script: script.replace('temperature', 'pressure') }), undefined);
});

test('guided acquisition reopens a ten-second Stream and preserves an edited execution timeout', () => {
  const original = acquisitionProgram({ name: 'Temperature', timeoutMs: 10_000 }, config);
  const document = readProgramDocument(JSON.stringify(original));
  assert.deepEqual(savedAcquisition(document), config);
  assert.equal(document.timeoutMs, 10_000);
  for (const timeoutMs of [1, 2501, 60_000]) {
    const updated = acquisitionProgram({ ...document, timeoutMs }, config);
    const reopened = readProgramDocument(JSON.stringify(updated));
    assert.equal(reopened.timeoutMs, timeoutMs);
    assert.deepEqual(savedAcquisition(reopened), config);
  }
  for (const timeoutMs of [0, 1.5, 60_001]) {
    assert.equal(readProgramDocument(JSON.stringify({ ...original, timeoutMs })), undefined);
  }
});

test('manual subscriptions retain stable namespace URIs and only re-open a matching acquisition draft', () => {
  const standard = { ref: 'opcua:i=72', key: '["http://opcfoundation.org/UA/","i=72"]', type: 'number' };
  const form = { ...config, points: [standard, ...points] };
  const doc = acquisitionProgram({}, form);
  assert.deepEqual(doc.sources[0].acquisition.namespaceUris, { 0: 'http://opcfoundation.org/UA/', 2: 'urn:plant' });
  doc.sources[0].acquisition.namespaceUris[2] = 'urn:other';
  assert.equal(savedAcquisition(doc), undefined);
  delete doc.sources[0].acquisition.namespaceUris;
  assert.deepEqual(savedAcquisition(doc), form);
  const mixed = { ...points[1], key: '["urn:other","i=72"]' };
  assert.equal(acquisitionReady({ ...config, points: [points[0], mixed] }), false);
});

test('discovery uses one explicit value type and retains the folder and approval policy', () => {
  const rule = {
    ...config,
    mode: 'rule',
    root: 'ns=2;s=Line',
    namespaceUri: 'urn:plant',
    policy: 'confirm',
    type: 'boolean',
    points: [points[1]],
  };
  assert.ok(acquisitionReady(rule));
  const [source] = acquisitionProgram({}, rule).sources;
  assert.deepEqual(source.resources, ['opcua:ns=2;s=Line']);
  assert.equal(source.acquisition.discovery.valueType, 'boolean');
  assert.deepEqual(source.acquisition.discovery.approved, [points[1].key]);
  assert.equal(acquisitionReady({ ...rule, type: '' }), false);
});

test('point declarations distinguish scalar, array and a structure whose only member is named value', () => {
  const resource = {
    id: 'opcua:ns=4;s=A',
    name: 'A',
    models: ['publish'],
    metadata: { nodeId: 'ns=4;s=A', namespaceUri: 'urn:plant', valueRank: -1, dataType: 'i=11' },
  };
  const declare = (kind, properties) =>
    pointOf({
      ...resource,
      metadata: { ...resource.metadata, sampleKind: kind, sampleSchema: { type: 'object', properties } },
    });
  const speed = { ...resource, metadata: { ...resource.metadata, dataType: 'i=8' } };
  assert.equal(pointOf(speed).type, 'unsupported');
  const int64 = pointOf({
    ...speed,
    metadata: {
      ...speed.metadata,
      sampleKind: 'scalar',
      sampleSchema: { type: 'object', properties: { value: { type: 'integer' } } },
    },
  });
  assert.equal(int64.dataType, 'Int64');
  assert.equal(int64.type, 'integer');
  assert.equal(declare('scalar', { value: { type: 'number' } }).dataType, 'Double');
  assert.equal(declare('array', { value: { type: 'array', items: { type: 'number' } } }).type, 'array');
  assert.equal(declare('structure', { value: { type: 'number' } }).type, 'object');
  assert.equal(
    pointOf({ ...resource, metadata: { ...resource.metadata, sampleSchemaStatus: 'unsupported' } }).type,
    'unsupported'
  );
  assert.equal(pointOf({ ...resource, models: ['subscribe'] }), undefined);
});

test('each point keeps its metadata stable and writes typed readings and quality to Samples', async () => {
  const form = { ...config, storage: 'recordTable' };
  const struct = { type: 'object', properties: { Speed: { type: 'number' }, Running: { type: 'boolean' } } };
  const array = { type: 'object', properties: { value: { type: 'array', items: { type: 'number' } } } };
  assert.ok(acquisitionReady(form));
  assert.ok(isRecordTable(recordTableSchemas));
  assert.ok(!isRecordTable(pointTableSchemas));
  assert.ok(!isPointTable(recordTableSchemas));
  const doc = acquisitionProgram({}, form);
  assert.deepEqual(savedAcquisition(doc), form);
  assert.deepEqual(doc.sources[0].acquisition, {
    samplingIntervalMs: 1000,
    pointIdentity: true,
    pointSchema: true,
    namespaceUris: { 2: 'urn:plant' },
  });
  const { emit, writes } = collect(doc);
  await emit('ns=4;s=T', 0, {
    name: 'From server',
    sample: { Speed: 0, Running: false },
    sampleSchema: struct,
    dataType: 'ns=4;i=9',
    valueRank: -1,
    statusCode: 'GoodLocalOverride',
  });
  await emit('ns=4;i=72', null, {
    name: 'Waveform',
    sample: { value: [0, 2] },
    sampleSchema: array,
    dataType: 'i=11',
    valueRank: 1,
  });
  await emit('ns=4;i=72', 3);
  await emit('ns=4;i=72', 3, {
    name: 'Waveform',
    good: false,
    statusCode: 'BadSensorFailure',
    sample: { value: 3 },
    sampleSchema: array,
    dataType: 'i=11',
    valueRank: 1,
  });
  await emit('ns=4;i=72', null, {
    name: 'Waveform',
    good: false,
    statusCode: 'UncertainLastUsableValue',
    sample: {},
    sampleSchema: array,
    dataType: 'i=11',
    valueRank: 1,
  });
  assert.equal(writes.length, 4);
  assert.deepEqual(writes[0].sample, { Speed: 0, Running: false });
  assert.equal(writes[0].record.name, 'Room temperature');
  assert.deepEqual(writes[0].record.sampleSchema, struct);
  assert.equal(writes[0].quality, 'GoodLocalOverride');
  assert.equal(writes[0].time, 1234);
  assert.deepEqual(writes[1].sample, { value: [0, 2] });
  assert.equal(writes[1].record.name, 'Waveform');
  assert.equal(writes[1].quality, 'Good');
  // Bad/Uncertain quality records exact OPC UA statusCode with empty {} (never leaks stale value 3).
  assert.deepEqual(writes[2].sample, {});
  assert.equal(writes[2].quality, 'BadSensorFailure');
  assert.deepEqual(writes[2].record.sampleSchema, array);
  assert.deepEqual(writes[3].sample, {});
  assert.equal(writes[3].quality, 'UncertainLastUsableValue');
  for (const write of writes) {
    assert.ok(!Object.hasOwn(write.record, 'current') && !Object.hasOwn(write.record, 'quality'));
    assert.deepEqual(write.unset, ['current', 'quality']);
  }
  assert.ok(!Object.hasOwn(recordTableSchemas.recordSchema.properties, 'current'));
  assert.ok(!Object.hasOwn(recordTableSchemas.recordSchema.properties, 'quality'));
  // Existing recordTable schemas created without quality remain recognized as record tables.
  const legacyRecordTable = {
    ...recordTableSchemas,
    recordSchema: {
      ...recordTableSchemas.recordSchema,
      properties: { ...recordTableSchemas.recordSchema.properties, current: { type: 'object' } },
    },
  };
  assert.ok(isRecordTable(legacyRecordTable));
  // Previously saved recordTable Streams still load in Guided mode for seamless upgrade.
  const mirrored = doc.script
    .replace('sampleSchema: point.sampleSchema};', 'current: sample, quality, sampleSchema: point.sampleSchema};')
    .replace('unset: ["current","quality"], ', '');
  assert.deepEqual(savedAcquisition({ ...doc, script: mirrored }), form);
  const legacyScript = mirrored
    .replace(
      [
        '    if (!point.recordId || !point.sampleSchema) return;',
        '    const good = !!point.good && !!point.sample;',
        '    if (point.good && !point.sample) return;',
        '    const sample = good ? point.sample : {};',
        '    const quality = point.statusCode || (good ? "Good" : "Bad");',
      ].join('\n'),
      '    if (!point.good || !point.recordId || !point.sample || !point.sampleSchema) return;'
    )
    .replace(
      'current: sample, quality, sampleSchema: point.sampleSchema',
      'current: point.sample, sampleSchema: point.sampleSchema'
    )
    .replace(
      'await output.write({recordId: point.recordId, mode: "upsert", record, sample, time: point.sampleTime, quality});',
      'await output.write({recordId: point.recordId, mode: "upsert", record, sample: point.sample, time: point.sampleTime, quality: point.statusCode});'
    );
  assert.deepEqual(savedAcquisition({ ...doc, script: legacyScript }), form);
  for (const type of ['declared', 'number']) {
    const rule = { ...form, type, mode: 'rule' };
    assert.ok(acquisitionReady(rule));
    assert.equal(acquisitionProgram({}, rule).sources[0].acquisition.discovery.valueType, type);
  }
});

test('scheduled preview follows declared Sample types for new destinations and built-in scalar NodeIds for legacy watchers', () => {
  const filter = (storage, type, target = 'table') => ({
    ...config,
    mode: 'rule',
    policy: 'confirm',
    storage,
    type,
    target,
  });
  const describe = (dataType, type, sampleKind = 'scalar') =>
    pointOf({
      id: 'opcua:ns=2;s=Point',
      name: 'Point',
      models: ['publish'],
      metadata: {
        nodeId: 'ns=2;s=Point',
        namespaceUri: 'urn:plant',
        dataType,
        valueRank: sampleKind === 'array' ? 1 : -1,
        sampleKind,
        sampleSchema: { type: 'object', properties: { value: { type } } },
      },
    });
  for (const [dataType, type] of [
    ['i=290', 'number'],
    ['ns=0;i=13', 'string'],
    ['i=294', 'string'],
  ]) {
    const point = describe(dataType, type);
    assert.ok(matchesPointType(filter('recordTable', type), point));
    assert.ok(matchesPointType(filter(undefined, type, ''), point));
    for (const storage of ['pointTable', undefined]) {
      const form = filter(storage, type);
      assert.equal(matchesPointType(form, point), false);
      assert.equal(acquisitionReady({ ...form, field: 'v', points: [point] }), false);
    }
  }
  for (const [dataType, type, filterType] of [
    ['ns=0;i=7', 'integer', 'number'],
    ['ns=0;i=8', 'integer', 'integer'],
    ['i=12', 'string', 'string'],
  ]) {
    const p = describe(dataType, type);
    for (const storage of ['recordTable', 'pointTable', undefined])
      assert.ok(matchesPointType(filter(storage, filterType), p));
  }
  const array = describe('i=11', 'array', 'array');
  const structure = describe('ns=2;i=4', 'number', 'structure');
  for (const p of [array, structure]) {
    assert.ok(matchesPointType(filter('recordTable', 'declared'), p));
    for (const storage of ['pointTable', 'recordTable'])
      assert.equal(matchesPointType(filter(storage, 'number'), p), false);
  }
  assert.ok(matchesPointType(filter('pointTable', 'number'), { ref: 'opcua:ns=2;s=A', key: 'A', type: 'integer' }));
  assert.ok(matchesPointType({ ...filter('pointTable', 'string'), mode: 'manual' }, describe('i=13', 'string')));
});

test('scheduled discovery filters by the exact UA scalar declaration across preview, save and storage', () => {
  const form = { ...config, mode: 'rule', policy: 'confirm', storage: 'recordTable', type: 'declared' };
  assert.deepEqual(
    discoveryTypes(form).map((id) => scalarNames[id] ?? id),
    [
      'declared',
      'Boolean',
      'SByte',
      'Byte',
      'Int16',
      'UInt16',
      'Int32',
      'UInt32',
      'Int64',
      'Float',
      'Double',
      'String',
      'DateTime',
    ]
  );
  assert.deepEqual(discoveryTypes({ ...form, type: 'number' }), discoveryTypes(form));
  for (const [id, name] of Object.entries(scalarNames)) {
    const type =
      id === 'i=1'
        ? 'boolean'
        : ['i=12', 'i=13'].includes(id)
          ? 'string'
          : ['i=10', 'i=11'].includes(id)
            ? 'number'
            : 'integer';
    const point = { ...points[0], type, dataType: name };
    const rule = { ...form, type: id, points: [point] };
    assert.ok(acquisitionReady(rule));
    const doc = acquisitionProgram({}, rule);
    assert.equal(doc.sources[0].acquisition.discovery.valueType, id);
    assert.deepEqual(savedAcquisition(doc), rule);
    for (const filter of Object.keys(scalarNames)) {
      assert.equal(matchesPointType({ ...rule, type: filter }, point), id === filter);
    }
    assert.equal(matchesPointType(rule, { ...point, type: 'array' }), false);
    assert.equal(matchesPointType(rule, { ...point, dataType: 'ns=2;' + id }), false);
    assert.equal(matchesPointType(rule, { ...point, type: 'unsupported' }), false);
  }
});

test('manual groups register only assigned tables and route by stable point identity', async () => {
  const folders = [
    { id: 'ns=2;s=Line1', name: 'Line', namespaceUri: 'urn:plant' },
    { id: 'ns=2;s=Line2', name: 'Line', namespaceUri: 'urn:plant' },
    { id: 'ns=2;s=Utility', name: 'Utility', namespaceUri: 'urn:plant' },
  ];
  const selections = [
    { ...points[0], path: [folders[0]] },
    { ...points[1], path: [folders[1]] },
    { ref: 'opcua:ns=2;s=R', key: '["urn:plant","s=R"]', type: 'number', path: [folders[2]] },
  ];
  const targets = {
    [pointGroupKey(selections[0], 0)]: 'machine-log',
    [pointGroupKey(selections[1], 0)]: 'device-state',
    [pointGroupKey(selections[2], 0)]: 'machine-log',
  };
  const form = { ...config, points: selections, storage: 'recordTable', target: '', mapping: { depth: 0, targets } };
  assert.ok(acquisitionReady(form));
  for (const change of [{ mode: 'rule' }, { storage: 'pointTable' }, { mapping: { depth: -1, targets } }])
    assert.equal(acquisitionReady({ ...form, ...change }), false);
  const doc = acquisitionProgram({}, form);
  assert.deepEqual(savedAcquisition(doc), form);
  const sample = { sample: { value: 8 }, sampleSchema: { type: 'object', properties: { value: { type: 'number' } } } };
  const { emit, tables, receivedBy, writes } = collect(doc);
  assert.deepEqual(tables, ['machine-log', 'device-state']);
  const planned = groupByDestination(tableGroups(selections, 0), (group) => targets[group.key]);
  assert.deepEqual([...planned.keys()], tables);
  assert.deepEqual(
    planned.get('machine-log').flatMap((group) => group.points),
    [selections[0], selections[2]]
  );
  assert.deepEqual(
    planned.get('device-state').flatMap((group) => group.points),
    [selections[1]]
  );
  await emit('ns=9;s=T', 8, sample);
  await emit('ns=9;i=72', 8, sample);
  await emit('ns=9;s=R', 8, sample);
  await emit('ns=9;s=T', 8, { ...sample, namespaceUri: 'another-source-namespace' });
  assert.deepEqual(receivedBy, ['machine-log', 'device-state', 'machine-log']);
  assert.equal(writes[0].record.name, 'Room temperature');

  const partial = {
    ...form,
    target: 'old-target',
    mapping: { depth: 0, targets: { [pointGroupKey(selections[1], 0)]: 'device-state' } },
  };
  assert.equal(acquisitionReady(partial), false);
  const draft = acquisitionProgram({}, partial);
  assert.deepEqual(savedAcquisition(draft), partial);
  const preview = collect(draft);
  await preview.emit('ns=3;s=T', 8, sample);
  assert.deepEqual(preview.tables, ['device-state']);
  assert.equal(preview.writes.length, 0);
});

test('dragging points from one branch to new and existing tables matches the generated write routes', async () => {
  const [temp, running] = points;
  const control = { name: 'Control', id: 's=Control', namespaceUri: 'urn:plant' };
  const speed = { ref: 'opcua:ns=2;s=S', key: '["urn:plant","s=S"]', type: 'number', path: [control] };
  const selected = [temp, running, speed];
  const [machineSlot, controlSlot] = tableGroups(selected, 0).map((g) => g.key);
  const mapping = {
    depth: 0,
    targets: { existing: 'existing-table' },
    drafts: {
      [machineSlot]: { name: '', parentId: '' },
      [controlSlot]: { name: 'Control', parentId: '' },
    },
  };
  const moved = routePoints(routePoints(mapping, [running], controlSlot), [temp], 'existing');
  const form = { ...config, points: selected, mapping: moved, target: '', storage: 'recordTable' };
  assert.ok(acquisitionReady(form, true));
  const grouped = routedTableGroups(selected, moved);
  assert.deepEqual(
    grouped.map((g) => [g.key, g.points]),
    [
      ['existing', [temp]],
      [controlSlot, [running, speed]],
    ]
  );
  const planned = activeTableDrafts(grouped, moved.drafts, moved.targets);
  assert.deepEqual(
    planned.map((d) => d.key),
    [controlSlot]
  );
  const writes = plannedTableWrites(planned, undefined, () => 'control-id');
  const persisted = applyTableWrites(form, writes);
  assert.deepEqual(persisted.mapping.routes, moved.routes);
  assert.deepEqual(persisted.mapping.targets, { existing: 'existing-table', [controlSlot]: 'control-id' });
  assert.ok(acquisitionReady(persisted));
  const doc = acquisitionProgram({}, persisted);
  assert.deepEqual(savedAcquisition(doc), persisted);
  const run = collect(doc);
  for (const p of selected) await run.emit(p.ref.slice(6), 8, { sample: { value: 8 }, sampleSchema: {} });
  assert.deepEqual(run.receivedBy, ['existing-table', 'control-id', 'control-id']);
  const allInControl = routePoints(moved, selected, controlSlot);
  const final = applyTableWrites({ ...form, mapping: allInControl }, writes);
  assert.deepEqual(collect(acquisitionProgram({}, final)).tables, ['control-id']);
  assert.equal(routePoints(allInControl, [temp], machineSlot).routes[temp.key], undefined);
  assert.deepEqual(applyTableWrites({ ...form, points: [speed], mapping: allInControl }, writes).mapping, {
    depth: 0,
    targets: { [controlSlot]: 'control-id' },
  });
});

test('one table mapping preserves existing single-table acquisition behavior and its compact program', () => {
  const original = { ...config, storage: 'recordTable' };
  const mapping = { depth: 0, single: true, targets: { [SINGLE_TABLE_KEY]: original.target } };
  const form = { ...original, target: '', mapping };
  assert.equal(routedTableGroups(points, mapping).length, 1);
  assert.ok(acquisitionReady(form));
  assert.equal(acquisitionProgram({}, form).script, acquisitionProgram({}, original).script);
  assert.deepEqual(applyTableWrites(form, []), form);
});

test('multi-table save keeps confirmed tables on failure and retries the same uncertain table request', () => {
  const selections = points.map((point, index) => ({
    ...point,
    path: [{ name: 'Device' + index, id: 'ns=2;s=d' + index, namespaceUri: 'urn:plant' }],
  }));
  const groups = tableGroups(selections, 0);
  const [first, second] = groups.map(({ key }) => key);
  const mapping = {
    depth: 0,
    parentId: 'folder',
    targets: { removed: 'stale' },
    drafts: {
      [first]: { name: 'Press  ', parentId: 'folder' },
      [second]: { name: 'Control', parentId: '' },
      inactive: { name: 'Unused', parentId: '' },
    },
  };
  const form = { ...config, storage: 'recordTable', target: '', points: selections, mapping };
  let counter = 0;
  const newId = () => 'id-' + ++counter;
  const requests = plannedTableWrites(activeTableDrafts(groups, mapping.drafts, mapping.targets), undefined, newId);
  assert.deepEqual(
    requests.map(({ request }) => [request.document.name, request.document.parentId]),
    [
      ['Press', 'folder'],
      ['Control', undefined],
    ]
  );
  assert.equal(acquisitionReady(form), false);
  assert.equal(acquisitionReady(form, true), true);
  const partial = applyTableWrites(form, [requests[0]]);
  assert.deepEqual(partial.mapping.targets, { [first]: requests[0].request.id });
  assert.deepEqual(Object.keys(partial.mapping.drafts), [second]);
  const pending = activeTableDrafts(groups, partial.mapping.drafts, partial.mapping.targets);
  const retry = plannedTableWrites(pending, requests[1], newId);
  assert.equal(retry.length, 1);
  assert.equal(retry[0], requests[1]);
  const final = applyTableWrites(partial, retry);
  assert.deepEqual(final.mapping, {
    depth: 0,
    targets: { [first]: requests[0].request.id, [second]: requests[1].request.id },
  });
  assert.ok(acquisitionReady(final));
  const doc = acquisitionProgram({}, final);
  assert.deepEqual(savedAcquisition(doc), final);
  assert.deepEqual(
    collect(doc).tables,
    requests.map(({ request }) => request.id)
  );
});

test('automatic discovery upserts newly sampled points into the existing Record table', async () => {
  const form = {
    ...config,
    mode: 'rule',
    storage: 'recordTable',
    type: 'declared',
    points: [],
    target: 'existing-points',
    root: 'ns=2;s=Cell',
    namespaceUri: 'urn:plant',
    prefix: 'New',
    policy: 'auto',
  };
  assert.ok(acquisitionReady(form));
  const doc = acquisitionProgram({}, form);
  assert.deepEqual(savedAcquisition(doc), form);
  assert.deepEqual(doc.sources[0].resources, ['opcua:ns=2;s=Cell']);
  assert.deepEqual(doc.sources[0].acquisition.discovery, {
    root: form.root,
    namespaceUri: form.namespaceUri,
    prefix: form.prefix,
    intervalMs: 60000,
    valueType: 'declared',
    autoInclude: true,
    approved: null,
  });
  const run = collect(doc);
  const schema = { type: 'object', properties: { value: { type: 'string' } } };
  for (const [recordId, value] of [
    ['point-A', 'low'],
    ['point-B', 'high'],
    ['point-A', 'high'],
  ]) {
    await run.emit('ns=2;s=' + recordId, value, { recordId, sample: { value }, sampleSchema: schema });
  }
  assert.deepEqual(run.tables, ['existing-points']);
  assert.deepEqual(run.receivedBy, ['existing-points', 'existing-points', 'existing-points']);
  assert.deepEqual(
    run.writes.map((w) => [w.mode, w.recordId, w.sample]),
    [
      ['upsert', 'point-A', { value: 'low' }],
      ['upsert', 'point-B', { value: 'high' }],
      ['upsert', 'point-A', { value: 'high' }],
    ]
  );
});

test('recursive automatic acquisition stores one device directory and admits future points for either method', () => {
  for (const method of ['subscribe', 'poll']) {
    const form = {
      ...config,
      mode: 'rule',
      method,
      recursive: true,
      root: 'ns=2;s=Machine',
      namespaceUri: 'urn:plant',
      type: 'declared',
      policy: 'auto',
      points: [],
      storage: 'recordTable',
    };
    const doc = acquisitionProgram({}, form);
    assert.deepEqual(savedAcquisition(doc), form);
    assert.deepEqual(doc.sources[0].resources, ['opcua:ns=2;s=Machine']);
    const { acquisition } = doc.sources[0];
    assert.equal(acquisition.method, method);
    assert.equal(acquisition.discovery.recursive, true);
    assert.equal(acquisition.discovery.autoInclude, true);
    assert.ok(!acquisition.discovery.approved?.length);
  }
});

test('removing a custom table slot and resetting routing restore default level groups', () => {
  const [temp, running] = points;
  const control = { name: 'Control', id: 's=Control', namespaceUri: 'urn:plant' };
  const speed = { ref: 'opcua:ns=2;s=S', key: '["urn:plant","s=S"]', type: 'number', path: [control] };
  const selected = [temp, running, speed];
  const [defaultSlot, controlSlot] = tableGroups(selected, 0).map((g) => g.key);
  const customDraft = 'draft:extra';
  const customExisting = 'table:existing-1';
  const mapping = {
    depth: 0,
    targets: { [customExisting]: 'existing-1' },
    drafts: {
      [defaultSlot]: { name: 'Default', parentId: '' },
      [controlSlot]: { name: 'Control', parentId: '' },
      [customDraft]: { name: 'Extra', parentId: '' },
    },
    routes: {
      [temp.key]: customDraft,
      [running.key]: customExisting,
    },
  };
  const removed = removeTableSlot(mapping, customDraft);
  assert.equal(removed.drafts?.[customDraft], undefined);
  assert.equal(removed.routes?.[temp.key], undefined);
  assert.equal(removed.routes?.[running.key], customExisting);
  assert.equal(routedTableGroups(selected, removed).find((g) => g.key === defaultSlot)?.points.length, 1);

  const reset = resetTableRouting(mapping);
  assert.equal(reset.routes, undefined);
  assert.deepEqual(reset.targets, {});
  assert.deepEqual(Object.keys(reset.drafts ?? {}), [defaultSlot, controlSlot]);
});

for (const destination of [{ database: 'plant' }, { org: 'Plant A', bucket: 'history & QA' }]) {
  test('UA to Influx writes selected points with the correct API for ' + JSON.stringify(destination), async () => {
    const form = {
      ...initialAcquisition,
      sourceId: 9,
      revision: 3,
      points,
      influx: {
        sourceId: 12,
        revision: 5,
        name: 'Historian',
        ...destination,
        measurement: 'line 1',
      },
    };
    assert.equal(acquisitionReady(form), true);
    assert.equal(acquisitionReady({ ...form, points: [{ ...points[0], type: 'object' }] }), false);
    assert.equal(acquisitionReady({ ...form, influx: { ...form.influx, sourceId: 0 } }), false);
    const v2 = 'bucket' in destination;
    if (v2) {
      for (const invalid of [{ org: '' }, { bucket: '  ' }]) {
        assert.equal(acquisitionReady({ ...form, influx: { ...form.influx, ...invalid } }), false);
      }
    }
    const doc = acquisitionProgram({}, form);
    assert.deepEqual(savedAcquisition(doc), form);
    assert.deepEqual(
      doc.sources.map((s) => [s.sourceId, s.configRevision, s.resources]),
      [
        ['9', 3, points.map((p) => p.ref).sort()],
        ['12', 5, undefined],
      ]
    );
    const module = {};
    new Function('module', doc.script)(module);
    let onMessage,
      request,
      status = 204,
      token = 'test-write-only';
    module.exports({
      sources: {
        use: (name) =>
          name === 'points'
            ? {}
            : {
                secrets: () => {
                  assert.ok(v2);
                  return { token };
                },
                request: (options) => {
                  request = options;
                  return { status };
                },
              },
      },
      stream: {
        onMessage: (_, handler) => {
          onMessage = handler;
        },
      },
    });
    const emit = (value, good = true) =>
      onMessage({
        input: {
          nodeId: 'ns=2;s=T',
          recordId: 'point-key',
          sampleTime: 1234,
          value,
          good,
          statusCode: good ? 'Good' : 'Bad',
        },
      });
    await emit(0);
    assert.equal(request.path, v2 ? 'api/v2/write' : 'write');
    assert.deepEqual(request.query, v2 ? { ...destination, precision: 'ms' } : { db: 'plant', precision: 'ms' });
    assert.equal(request.headers.Authorization, v2 ? 'Token ' + token : undefined);
    assert.ok(!JSON.stringify(doc).includes(token));
    assert.equal(request.body, 'line\\ 1,source=9,point=point-key nodeId="ns=2;s=T",quality="Good",numberValue=0 1234');
    await emit(false);
    assert.match(request.body, /booleanValue=false /);
    await emit('text"with quote');
    assert.ok(request.body.includes('textValue="text\\"with quote"'));
    await emit(null, false);
    assert.ok(request.body.endsWith('quality="Bad" 1234'));
    status = 400;
    await assert.rejects(emit(2), /400/);
    if (v2) {
      token = '';
      request = undefined;
      await assert.rejects(emit(2), /token required/);
      assert.equal(request, undefined);
    }
  });
}

test('scheduled discovery routes new points only within mapped folders across namespace renumbering', async () => {
  const folder = (id, uri = 'urn:plant') => ({ id, name: 'Line', namespaceUri: uri });
  const objects = folder('i=85', initialAcquisition.namespaceUri);
  const plant = folder('ns=2;s=Plant');
  const line1 = folder('ns=2;s=Line1');
  const line2 = folder('ns=2;s=Line2');
  const selected = [
    { ...points[0], path: [objects, plant, line1] },
    { ...points[1], path: [objects, plant, line2] },
  ];
  const a = pointGroupKey(selected[0], 1);
  const b = pointGroupKey(selected[1], 1);
  const mapping = routeFolder(
    {
      depth: 1,
      targets: { [b]: 'line2', shared: 'line1', override: 'special' },
      routes: { [selected[0].key]: 'override' },
    },
    a,
    'shared'
  );
  const form = {
    ...config,
    mode: 'rule',
    recursive: true,
    type: 'declared',
    storage: 'recordTable',
    target: '',
    root: plant.id,
    namespaceUri: plant.namespaceUri,
    rootPath: [objects, plant],
    mapping,
    points: selected,
  };
  const persisted = applyTableWrites(form, []);
  assert.ok(acquisitionReady(persisted));
  const doc = acquisitionProgram({}, persisted);
  assert.deepEqual(savedAcquisition(doc), persisted);
  assert.equal(doc.sources[0].acquisition.discovery.approved, null);
  const template = readFileSync(
    new URL(
      '../../../../../../../../backend/internal/domain/sourcestream/opcua_folder_program.js.tmpl',
      import.meta.url
    ),
    'utf8'
  ).trimEnd();
  const constants = {
    outputs: ['special', 'line1', 'line2']
      .map((collectionId) => 'api.uns.use(' + JSON.stringify({ collectionId, access: 'write' }) + ')')
      .join(', '),
    routes: JSON.stringify({ [selected[0].key]: 0 }),
    folderRoutes: JSON.stringify({ [a]: 1, [b]: 2 }),
    aliases: JSON.stringify({ [selected[0].key]: selected[0].alias }),
    resources: JSON.stringify(['opcua:' + plant.id]),
    ancestors: JSON.stringify([[objects.namespaceUri, objects.id]]),
    depth: 2,
  };
  assert.equal(
    doc.script,
    template.replace(/{{(\w+)}}/g, (_, name) => constants[name])
  );
  const { emit, receivedBy } = collect(doc);
  const report = (id, path) => emit(id, 12, { sample: { value: 12 }, sampleSchema: {}, folderPath: path });
  const livePlant = folder('ns=7;s=Plant');
  await report('ns=7;s=brandNew', [livePlant, folder('ns=7;s=Line1'), folder('s=Station2')]);
  await report('ns=7;s=second', [livePlant, line2]);
  await report('ns=7;s=T', [livePlant, line2]);
  await report('ns=7;s=other', [livePlant, folder('s=Line3')]);
  await report('ns=7;s=other', [livePlant, folder('s=Line1', 'urn:other')]);
  await report('ns=7;s=other', undefined);
  assert.deepEqual(receivedBy, ['line1', 'line2', 'special']);
});

test('手选纯 Record 保留严格类型，时序可采集带必填业务字段的既有 Record', () => {
  const target = {
    data: {
      recordSchema: { type: 'object', properties: { business: { type: 'number' } }, required: ['business'] },
      sampleSchema: { type: 'object', properties: { reading: { type: 'number' } } },
    },
  };
  const mapping = { ...config, storage: undefined, mode: 'manual', field: 'business', sample: '', type: 'integer' };
  assert.equal(targetConfigured(mapping, target), false);
  assert.equal(targetConfigured({ ...mapping, type: 'number' }, target), true);
  assert.equal(targetConfigured({ ...mapping, mode: 'rule' }, target), true);
  assert.equal(targetConfigured({ ...mapping, field: '', sample: 'reading' }, target), true);
  assert.equal(targetConfigured({ ...mapping, field: '', sample: 'reading', type: 'boolean' }, target), false);
});

test('structure notifications reuse the published table routes and default to disabled', () => {
  const form = {
    ...config,
    storage: 'recordTable',
    structureNotifications: true,
    mapping: {
      depth: 0,
      single: true,
      targets: { single: 'normal', other: 'overrides' },
      routes: { [points[1].key]: 'other' },
    },
  };
  const doc = acquisitionProgram({ name: 'Monitor' }, form);
  const notice = doc.extensions.structureNotifications;
  assert.equal(notice.outputs[notice.routes[points[1].key]], 'overrides');
  assert.equal(notice.outputs[notice.routes[points[0].key]], 'normal');
  assert.equal(savedAcquisition(doc).structureNotifications, true);
  assert.equal(
    acquisitionProgram(doc, { ...form, structureNotifications: false }).extensions.structureNotifications,
    undefined
  );
});

test('manual selection admits readable points before a declaration is available', () => {
  const resource = {
    id: 'opcua:ns=2;s=T',
    name: 'Temperature',
    models: ['publish'],
    metadata: { selectionOnly: true, nodeId: 'ns=2;s=T', namespaceUri: 'urn:plant', nodeClass: 2 },
  };
  const point = pointOf(resource);
  assert.equal(point.type, 'unresolved');
  assert.equal(pointOf({ ...resource, models: [] }), undefined);
  const form = {
    ...initialAcquisition,
    sourceId: 1,
    revision: 1,
    target: 'records',
    storage: 'recordTable',
    points: [point],
  };
  assert.equal(acquisitionReady(form), true);
  assert.equal(acquisitionReady({ ...form, storage: 'pointTable' }), false);
});

test('OPC UA output round trips stable point overrides without changing the collector or its bindings', async () => {
  const pointOutput = {
    policy: { mode: 'change', deadband: 'percent', threshold: 1, low: 0, high: 100, maxSilenceMs: 60000 },
    overrides: { [points[1].key]: { mode: 'every' } },
  };
  const form = { ...config, pointOutput };
  assert.equal(acquisitionReady(form), true);
  assert.equal(acquisitionReady({ ...config, pointOutput: { ...pointOutput, overrides: undefined } }), false);
  const doc = JSON.parse(JSON.stringify(acquisitionProgram({}, form)));
  const original = acquisitionProgram({}, config);
  assert.deepEqual(doc.sources, original.sources);
  assert.equal(doc.script, original.script);
  assert.deepEqual(doc.extensions.pointOutput, pointOutput);
  assert.equal(doc.extensions.opcuaCollection.pointOutput, undefined);
  assert.deepEqual(savedAcquisition(doc), form);
  const { emit, writes } = collect(doc);
  await emit('ns=4;s=T', 50);
  await emit('ns=4;s=T', 0, { good: false, statusCode: 'BadSensorFailure' });
  assert.deepEqual(writes[0].sample, { numberValue: 50 });
  assert.deepEqual(writes[1].sample, {});
  assert.equal(writes[1].quality, 'BadSensorFailure');
  assert.deepEqual(acquisitionProgram(doc, config), original);
});

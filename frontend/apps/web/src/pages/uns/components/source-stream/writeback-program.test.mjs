import assert from 'node:assert/strict';
import test from 'node:test';
import {
  opcdaResourceIsItem,
  opcdaResourceItemId,
  opcdaValueKind,
  opcdaWriteValueType,
  resolveProtocolAdapter,
} from './protocol-adapters.ts';
import {
  buildManualFieldbusTarget,
  buildWritebackAcquisition,
  fieldbusCandidateFromTagRow,
  initialWritebackSpec,
  normalizeS7Area,
  prepareWritebackInput,
  savedWriteback,
  targetFromCandidate,
  validateWritebackValue,
  writebackProgram,
  writebackReady,
} from './writeback-program.ts';

function runCompiledProgram(code, sourceImpl) {
  let handler;
  let used;
  const api = {
    sources: {
      use(arg) {
        used = arg;
        return sourceImpl;
      },
    },
    stream: {
      onRequest(_meta, fn) {
        handler = fn;
      },
    },
  };
  const fn = new Function('module', code);
  const mod = { exports: null };
  fn(mod);
  mod.exports(api);
  return { used, handler };
}

const baseDoc = { name: 'Writeback Demo', description: '', script: '', timeoutMs: 5000 };

test('protocol adapters expose correct capabilities across existing and new fieldbus protocols', () => {
  const opcua = resolveProtocolAdapter({
    id: 1,
    name: 'UA',
    protocol: 'opcua',
    configRevision: 1,
    document: { role: 'client' },
    resources: [],
  });
  assert.equal(opcua.capabilities.writeback, true);
  assert.equal(opcua.capabilities.supportsLiveReadback, true);
  assert.equal(opcua.capabilities.supportsBrowse, true);
  assert.deepEqual(opcua.availableIntents({ id: 1 }), ['collect', 'writeback', 'workflow']);

  const opcdaSource = {
    id: 8,
    name: 'DA',
    protocol: 'opcda',
    configRevision: 1,
    document: {
      role: 'client',
      opcda: {
        clsid: 'D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001',
        itemIds: ['Plant.Reactor1.Temperature', 'Plant.Reactor1.Pressure'],
        writableItemIds: ['Plant.Reactor1.Temperature'],
      },
    },
    resources: [
      {
        id: 'opcda:Plant.Reactor1.Temperature',
        name: 'Plant.Reactor1.Temperature',
        models: ['publish', 'request-reply', 'subscribe'],
        metadata: { itemId: 'Plant.Reactor1.Temperature', writable: true, dataType: 'Double' },
      },
    ],
  };
  const opcda = resolveProtocolAdapter(opcdaSource);
  assert.equal(opcda.capabilities.collectionStyle, 'tag-table-wizard');
  assert.equal(opcda.capabilities.writeback, true);
  assert.equal(opcda.capabilities.supportsLiveReadback, true);
  assert.equal(opcda.capabilities.supportsBrowse, true);
  assert.deepEqual(opcda.availableIntents(opcdaSource), ['collect', 'writeback', 'workflow']);
  assert.deepEqual(
    opcda.listWritableCandidates(opcdaSource).map((item) => [item.resourceRef, item.valueKind, item.defaultValue]),
    [['opcda:Plant.Reactor1.Temperature', 'number', 0]]
  );

  const s7Source = {
    id: 2,
    name: 'S7',
    protocol: 's7',
    configRevision: 1,
    document: {
      s7: {
        rack: 0,
        slot: 1,
        points: [
          { id: 'sp', area: 'db', dbNumber: 1, start: 0, size: 4, dataType: 'float32', writable: true, unit: 'C' },
          { id: 'pv', area: 'db', dbNumber: 1, start: 4, size: 4, dataType: 'float32', writable: false },
        ],
      },
    },
    resources: [],
  };
  const s7 = resolveProtocolAdapter(s7Source);
  assert.equal(s7.capabilities.writebackTransport, 'fieldbus-point');
  assert.equal(s7.capabilities.supportsLiveReadback, true);
  const s7Candidates = s7.listWritableCandidates(s7Source);
  assert.equal(s7Candidates.length, 1);
  assert.equal(s7Candidates[0].resourceRef, 's7:sp');
  assert.equal(s7Candidates[0].valueKind, 'number');

  const knxSource = {
    id: 3,
    name: 'KNX',
    protocol: 'knxnet-ip',
    configRevision: 1,
    document: { knx: { points: [{ id: 'lamp', groupAddress: '1/2/3', dpt: '1.001', writable: true }] } },
    resources: [],
  };
  assert.equal(resolveProtocolAdapter(knxSource).listWritableCandidates(knxSource)[0].valueKind, 'boolean');

  const bacnetSource = {
    id: 4,
    name: 'BACnet',
    protocol: 'bacnet-ip',
    configRevision: 1,
    document: { bacnet: { points: [{ id: 'damper', objectType: 1, instance: 1, property: 85, writable: true }] } },
    resources: [],
  };
  assert.equal(
    resolveProtocolAdapter(bacnetSource).listWritableCandidates(bacnetSource)[0].resourceRef,
    'bacnet:damper'
  );

  const fileRead = resolveProtocolAdapter({
    id: 5,
    name: 'Files',
    protocol: 'file-read',
    configRevision: 1,
    document: {},
    resources: [],
  });
  assert.equal(fileRead.capabilities.writeback, false);
  assert.equal(fileRead.capabilities.collectionStyle, 'workflow');
  assert.deepEqual(fileRead.availableIntents({ id: 5 }), ['workflow']);

  const sqlAdapter = resolveProtocolAdapter({
    id: 6,
    name: 'MySQL',
    protocol: 'edge-sql',
    configRevision: 1,
    document: {},
    resources: [],
  });
  assert.equal(sqlAdapter.capabilities.collectionStyle, 'workflow');
  assert.deepEqual(sqlAdapter.availableIntents({ id: 6 }), ['workflow']);

  const httpAdapter = resolveProtocolAdapter({
    id: 7,
    name: 'MES API',
    protocol: 'http-api',
    configRevision: 1,
    document: { role: 'client' },
    resources: [],
  });
  assert.equal(httpAdapter.capabilities.collectionStyle, 'workflow');
  assert.deepEqual(httpAdapter.availableIntents({ id: 7 }), ['workflow', 'writeback']);
});

test('OPC UA writeback program compiles, previews, writes, verifies readback, enforces bounds, and rolls back', async () => {
  const source = {
    id: 10,
    name: 'UA',
    protocol: 'opcua',
    configRevision: 2,
    document: { role: 'client' },
    resources: [],
  };
  const spec = initialWritebackSpec(source);
  spec.targets = [
    {
      id: 'setpoint',
      label: 'TempSetpoint',
      resourceRef: 'opcua:ns=2;s=Tank.Setpoint',
      valueKind: 'number',
      defaultValue: 55.5,
      allowOverride: true,
      min: 0,
      max: 100,
    },
  ];
  assert.equal(writebackReady(spec), true);
  const doc = writebackProgram(baseDoc, spec);
  assert.deepEqual(savedWriteback(doc), spec);

  let deviceVal = 40;
  const writes = [];
  const { used, handler } = runCompiledProgram(doc.script, {
    async read() {
      return { value: deviceVal, statusCode: 'Good' };
    },
    async write(ref, payload) {
      writes.push({ ref, payload });
      deviceVal = payload.value;
      return { receipt: 'operation-accepted', statusCode: 'Good' };
    },
  });
  assert.equal(used, 'device');
  assert.deepEqual(doc.sources, [
    { alias: 'device', sourceId: '10', configRevision: 2, resources: ['opcua:ns=2;s=Tank.Setpoint'] },
  ]);

  // Preview reads without writing
  const preview = await handler({ input: { mode: 'preview' } });
  assert.equal(preview.supported, true);
  assert.equal(preview.snapshot.setpoint.value, 40);
  assert.equal(writes.length, 0);

  // Execute with override writes and verifies readback
  const execRes = await handler({ input: { mode: 'execute', reason: 'Batch start', values: { setpoint: 72.5 } } });
  assert.equal(execRes.ok, true);
  assert.equal(execRes.results[0].before, 40);
  assert.equal(execRes.results[0].target, 72.5);
  assert.equal(execRes.results[0].after, 72.5);
  assert.equal(execRes.results[0].verified, true);
  assert.equal(deviceVal, 72.5);

  // Out-of-range value rejected before touching device
  await assert.rejects(() => handler({ input: { mode: 'execute', values: { setpoint: 150 } } }), /exceeds max/);
  assert.equal(writes.length, 1);

  // Rollback restores previous value
  const rbRes = await handler({ input: { mode: 'rollback', values: { setpoint: 40 } } });
  assert.equal(rbRes.ok, true);
  assert.equal(deviceVal, 40);
});

test('multi-target writeback program supports single-tag execution via targetIds without touching other targets', async () => {
  const source = {
    id: 10,
    name: 'UA',
    protocol: 'opcua',
    configRevision: 2,
    document: { role: 'client' },
    resources: [],
  };
  const spec = initialWritebackSpec(source);
  spec.targets = [
    {
      id: 'setpoint',
      label: 'Setpoint',
      resourceRef: 'opcua:ns=1;s=Line2.Control.Setpoint',
      valueKind: 'number',
      defaultValue: 60,
      allowOverride: true,
      min: 0,
      max: 100,
    },
    {
      id: 'valve',
      label: 'ValveOpen',
      resourceRef: 'opcua:ns=1;s=Line2.Control.ValveOpen',
      valueKind: 'boolean',
      defaultValue: false,
      allowOverride: true,
    },
  ];
  const doc = writebackProgram(baseDoc, spec);
  const state = {
    'opcua:ns=1;s=Line2.Control.Setpoint': 50,
    'opcua:ns=1;s=Line2.Control.ValveOpen': true,
  };
  const writtenRefs = [];
  const { handler } = runCompiledProgram(doc.script, {
    async read(ref) {
      return { value: state[ref], statusCode: 'Good' };
    },
    async write(ref, payload) {
      writtenRefs.push(ref);
      state[ref] = payload.value;
      return { receipt: 'ok', statusCode: 'Good' };
    },
  });

  // Preview only setpoint
  const preview = await handler({ input: { mode: 'preview', targetIds: ['setpoint'] } });
  assert.deepEqual(Object.keys(preview.snapshot), ['setpoint']);
  assert.equal(preview.snapshot.setpoint.value, 50);

  // Execute only setpoint — valve must remain untouched
  const res = await handler({
    input: { mode: 'execute', targetIds: ['setpoint'], values: { setpoint: 77.5 } },
  });
  assert.equal(res.ok, true);
  assert.equal(res.succeeded, 1);
  assert.deepEqual(writtenRefs, ['opcua:ns=1;s=Line2.Control.Setpoint']);
  assert.equal(state['opcua:ns=1;s=Line2.Control.Setpoint'], 77.5);
  assert.equal(state['opcua:ns=1;s=Line2.Control.ValveOpen'], true);
});

test('form and JSON selections are bounded by the checked targets and the published script', () => {
  const form = { mode: 'execute', targetIds: ['A'], values: { A: 77 } };
  const json = { mode: 'execute', values: { A: 77 } };
  for (const input of [form, json]) {
    assert.deepEqual(prepareWritebackInput(input, ['A'], 2, true).payload, form);
    assert.equal(prepareWritebackInput(input, ['A'], 2, false).issue, 'Writeback.republishForSelection');
  }
  for (const input of [
    {},
    { targetIds: [] },
    { targetIds: null },
    { targetIds: 'A' },
    { targetIds: ['A', 'A'] },
    { targetIds: ['A', 'B'] },
    { targetIds: ['unknown'] },
    { values: { B: 7 } },
    { targetIds: ['A'], values: { A: 77, B: 0 } },
  ]) {
    assert.equal(prepareWritebackInput(input, ['A'], 2, true).issue, 'Writeback.invalidSelection');
  }
  const both = { targetIds: ['A', 'B'], values: { A: 1, B: 2 } };
  assert.deepEqual(prepareWritebackInput(both, both.targetIds, 2, false).payload, both);
  assert.equal(prepareWritebackInput(both, both.targetIds, undefined, false).issue, 'Writeback.republishForSelection');
});

test('Modbus, MQTT, and HTTP writeback programs invoke protocol-native SDK calls', async () => {
  // Modbus TCP
  const modbusSource = {
    id: 20,
    name: 'Modbus',
    protocol: 'modbus-tcp',
    configRevision: 1,
    document: {
      modbus: {
        unitId: 1,
        ranges: [{ id: 'hr0', table: 'holding-register', address: 0, quantity: 2, writable: true }],
      },
    },
    resources: [],
  };
  const modbusSpec = initialWritebackSpec(modbusSource);
  const candidates = resolveProtocolAdapter(modbusSource).listWritableCandidates(modbusSource);
  modbusSpec.targets = [targetFromCandidate(candidates[0], new Set())];
  modbusSpec.targets[0].defaultValue = [10, 20];
  assert.equal(validateWritebackValue(modbusSpec.targets[0], [10, 20]), undefined);
  assert.equal(validateWritebackValue(modbusSpec.targets[0], [10]), 'invalidArrayLength');
  const modbusDoc = writebackProgram(baseDoc, modbusSpec);
  const modbusCalls = [];
  const modbusRun = runCompiledProgram(modbusDoc.script, {
    async read() {
      return { values: [1, 2] };
    },
    async write(ref, payload) {
      modbusCalls.push({ ref, payload });
      return { receipt: 'operation-accepted' };
    },
  });
  await modbusRun.handler({ input: { mode: 'execute' } });
  assert.deepEqual(modbusCalls[0], { ref: 'modbus:hr0', payload: { values: [10, 20] } });

  // MQTT
  const mqttSource = {
    id: 30,
    name: 'MQTT',
    protocol: 'mqtt',
    configRevision: 1,
    document: { role: 'client' },
    resources: [],
  };
  const mqttSpec = initialWritebackSpec(mqttSource);
  mqttSpec.targets = [
    {
      id: 'cmd',
      label: 'Line Command',
      resourceRef: 'mqtt:factory/line1/cmd',
      valueKind: 'json',
      defaultValue: { run: true },
      allowOverride: true,
    },
  ];
  const mqttDoc = writebackProgram(baseDoc, mqttSpec);
  const mqttCalls = [];
  const mqttRun = runCompiledProgram(mqttDoc.script, {
    async publish(ref, payload) {
      mqttCalls.push({ ref, payload });
      return { receipt: 'published' };
    },
  });
  await mqttRun.handler({ input: { mode: 'execute', values: { cmd: { run: false } } } });
  assert.deepEqual(mqttCalls[0], { ref: 'mqtt:factory/line1/cmd', payload: { run: false } });

  // HTTP Client
  const httpSource = {
    id: 40,
    name: 'MES',
    protocol: 'http-api',
    configRevision: 1,
    document: { role: 'client' },
    resources: [],
  };
  const httpSpec = initialWritebackSpec(httpSource);
  httpSpec.targets[0].httpPath = '/api/orders/start';
  httpSpec.targets[0].defaultValue = { orderId: 'ORD-1' };
  const httpDoc = writebackProgram(baseDoc, httpSpec);
  const httpCalls = [];
  const httpRun = runCompiledProgram(httpDoc.script, {
    async request(opts) {
      httpCalls.push(opts);
      return { status: 200 };
    },
  });
  assert.equal(httpRun.used, 'device');
  assert.deepEqual(httpDoc.sources, [{ alias: 'device', sourceId: '40', configRevision: 1 }]);
  await httpRun.handler({ input: { mode: 'execute' } });
  assert.deepEqual(httpCalls[0], { method: 'POST', path: '/api/orders/start', json: { orderId: 'ORD-1' } });
});

test('MQTT Broker (role=server) supports both tag-table collect and mqtt-publish writeback', () => {
  const broker = {
    id: 50,
    name: 'Local Broker',
    protocol: 'mqtt',
    configRevision: 1,
    document: { role: 'server' },
    resources: [],
  };
  const adapter = resolveProtocolAdapter(broker);
  assert.equal(adapter.id, 'mqtt');
  assert.equal(adapter.capabilities.collectionStyle, 'tag-table-wizard');
  assert.equal(adapter.capabilities.writeback, true);
  assert.equal(adapter.capabilities.writebackTransport, 'mqtt-publish');
  assert.deepEqual(adapter.availableIntents(broker), ['collect', 'writeback', 'workflow']);
  const spec = initialWritebackSpec(broker);
  assert.ok(spec);
  assert.equal(spec.transport, 'mqtt-publish');
});

test('connection-only fieldbus Sources support importing writable collect tags and adding manual writeback targets with merged acquisition', () => {
  const s7Source = {
    id: 60,
    name: 'S7 ConnOnly',
    protocol: 's7',
    configRevision: 1,
    document: { s7: { rack: 0, slot: 1 } },
    resources: [],
  };
  const adapter = resolveProtocolAdapter(s7Source);
  assert.equal(adapter.capabilities.supportsManualTargetInput, true);
  assert.equal(adapter.listWritableCandidates(s7Source).length, 0);

  // 1. Imported writable tag from an existing S7 Collect Stream
  const importedCand = fieldbusCandidateFromTagRow(
    's7',
    {
      id: 'row-1',
      enabled: true,
      tagCode: 'setpoint',
      name: 'Temp Setpoint',
      resourceRef: 's7:setpoint',
      dataType: 'number',
      s7Area: 'db',
      s7DbNumber: 1,
      s7Start: 4,
      s7Size: 4,
      s7DataType: 'float32',
      unit: '°C',
      writable: true,
    },
    'Siemens S7 · Collect'
  );
  assert.ok(importedCand);
  assert.equal(importedCand.resourceRef, 's7:setpoint');
  assert.equal(importedCand.sourceStreamName, 'Siemens S7 · Collect');
  assert.deepEqual(importedCand.pointAcquisition, {
    id: 'setpoint',
    area: 'db',
    dbNumber: 1,
    start: 4,
    size: 4,
    dataType: 'float32',
    writable: true,
    unit: '°C',
  });

  // 2. Manually added S7 target
  const existing = new Set();
  const t1 = targetFromCandidate(importedCand, existing);
  existing.add(t1.id);
  const t2 = buildManualFieldbusTarget(
    's7',
    { pointId: 'valve', label: 'Valve Cmd', s7Area: 'q', s7Start: 2, s7DataType: 'bool' },
    existing
  );
  assert.ok(t2);
  assert.equal(t2.valueKind, 'boolean');
  assert.equal(t2.resourceRef, 's7:valve');
  assert.equal(t2.pointAcquisition.area, 'output');

  const spec = initialWritebackSpec(s7Source);
  spec.targets = [t1, t2];
  assert.equal(writebackReady(spec), true);

  const acq = buildWritebackAcquisition(spec);
  assert.equal(acq.points.length, 2);
  assert.equal(acq.points[0].id, 'setpoint');
  assert.equal(acq.points[1].id, 'valve');

  const doc = writebackProgram(baseDoc, spec);
  assert.deepEqual(doc.sources[0].resources, ['s7:setpoint', 's7:valve']);
  assert.equal(doc.sources[0].acquisition.points.length, 2);

  // 3. Modbus manual range target merges under acquisition.ranges
  const mbTarget = buildManualFieldbusTarget(
    'modbus-tcp',
    { pointId: 'hr_ctrl', modbusTable: 'holding-register', modbusAddress: 100, modbusQuantity: 2, modbusUnitId: 5 },
    new Set()
  );
  assert.ok(mbTarget);
  assert.equal(mbTarget.valueKind, 'uint16-array');
  const mbSpec = initialWritebackSpec({
    id: 61,
    name: 'MB',
    protocol: 'modbus-tcp',
    configRevision: 1,
    document: { modbus: { unitId: 1 } },
    resources: [],
  });
  mbSpec.targets = [mbTarget];
  const mbDoc = writebackProgram(baseDoc, mbSpec);
  assert.deepEqual(mbDoc.sources[0].acquisition, {
    ranges: [{ id: 'hr_ctrl', table: 'holding-register', address: 100, quantity: 2, unitId: 5, writable: true }],
  });

  // 4. KNX & BACnet manual targets
  const knxTarget = buildManualFieldbusTarget(
    'knxnet-ip',
    { pointId: 'light1', knxGroupAddress: '1/2/3', knxDpt: '1.001' },
    new Set()
  );
  assert.ok(knxTarget);
  assert.equal(knxTarget.valueKind, 'boolean');
  const bacTarget = buildManualFieldbusTarget(
    'bacnet-ip',
    { pointId: 'ao1', bacnetObjectType: 1, bacnetInstance: 7, bacnetProperty: 85, unit: '%' },
    new Set()
  );
  assert.ok(bacTarget);
  assert.equal(bacTarget.resourceRef, 'bacnet:ao1');
  assert.equal(bacTarget.valueKind, 'number');
});

test('S7 writeback areas use the runtime db/merker/input/output enum and normalize legacy m/i/q values', () => {
  assert.equal(normalizeS7Area('db'), 'db');
  assert.equal(normalizeS7Area('merker'), 'merker');
  assert.equal(normalizeS7Area('input'), 'input');
  assert.equal(normalizeS7Area('output'), 'output');
  assert.equal(normalizeS7Area('m'), 'merker');
  assert.equal(normalizeS7Area('i'), 'input');
  assert.equal(normalizeS7Area('q'), 'output');
  assert.equal(normalizeS7Area('MERKER'), 'merker');
  assert.equal(normalizeS7Area(undefined), 'db');

  // Imported collect-tag rows may still carry legacy areas.
  const imported = fieldbusCandidateFromTagRow('s7', {
    id: 'row-m',
    enabled: true,
    tagCode: 'spare',
    name: 'Spare',
    resourceRef: 's7:spare',
    dataType: 'integer',
    s7Area: 'm',
    s7Start: 4,
    s7Size: 2,
    s7DataType: 'int16',
    writable: true,
  });
  assert.equal(imported.pointAcquisition.area, 'merker');
  assert.equal(imported.detail, 'M.4 (int16)');

  // Stored specs are normalized on load and again when acquisition is compiled.
  const legacySpec = {
    version: 1,
    sourceId: 70,
    revision: 1,
    protocol: 's7',
    transport: 'fieldbus-point',
    entryId: 'writeback',
    verifyReadback: true,
    requireConfirm: true,
    requireReason: false,
    targets: [
      {
        id: 'valve',
        label: 'Valve',
        resourceRef: 's7:valve',
        valueKind: 'boolean',
        defaultValue: false,
        allowOverride: true,
        pointAcquisition: { id: 'valve', area: 'q', start: 2, size: 1, dataType: 'bool', writable: true },
      },
    ],
    acquisition: { points: [{ id: 'valve', area: 'm', start: 2, size: 1, dataType: 'bool', writable: true }] },
  };
  const loaded = savedWriteback({ ...baseDoc, extensions: { writeback: legacySpec } });
  assert.equal(loaded.targets[0].pointAcquisition.area, 'output');
  assert.equal(loaded.acquisition.points[0].area, 'merker');

  assert.equal(buildWritebackAcquisition(legacySpec).points[0].area, 'output');
  const legacyDoc = writebackProgram(baseDoc, loaded);
  assert.equal(legacyDoc.sources[0].acquisition.points[0].area, 'output');
  assert.equal(savedWriteback(legacyDoc).targets[0].pointAcquisition.area, 'output');
});

test('legacy KNX DPT 16.001 passes through writeback targets without migration', () => {
  const candidate = fieldbusCandidateFromTagRow('knxnet-ip', {
    id: 'row-16',
    enabled: true,
    tagCode: 'command',
    name: 'Command',
    resourceRef: 'knx:command',
    dataType: 'string',
    knxGroupAddress: '1/0/2',
    knxDpt: '16.001',
    writable: true,
  });
  assert.ok(candidate);
  assert.equal(candidate.pointAcquisition.dpt, '16.001');
  assert.equal(candidate.valueKind, 'string');

  const target = buildManualFieldbusTarget(
    'knxnet-ip',
    { pointId: 'command', knxGroupAddress: '1/0/2', knxDpt: '16.001' },
    new Set()
  );
  assert.ok(target);
  assert.equal(target.pointAcquisition.dpt, '16.001');
});

test('OPC DA item selection is independent of browsing and does not grant write access', () => {
  const metadata = { browsable: true, isItem: true, itemId: 'Plant', writable: false };
  assert.equal(opcdaResourceIsItem({ metadata }), true);
  assert.equal(opcdaResourceIsItem({ metadata: { browsable: true, isItem: false } }), false);
  assert.equal(opcdaResourceIsItem({ metadata: { browsable: false, isItem: true } }), true);
  assert.equal(opcdaResourceIsItem({ metadata: { browsable: false, isItem: false } }), false);
  assert.equal(opcdaResourceIsItem({ metadata: { browsable: true } }), false);
  assert.equal(opcdaResourceIsItem({ metadata: { browsable: false } }), true);
  const source = {
    protocol: 'opcda',
    document: { opcda: { itemIds: ['Plant'] } },
    resources: [{ id: 'opcda:Plant', metadata }],
  };
  assert.deepEqual(resolveProtocolAdapter(source).listWritableCandidates(source), []);
});

test('OPC DA writeback keeps Boolean and String types and executes typed JSON overrides', async () => {
  assert.equal(
    opcdaResourceItemId({ id: 'opcda:Bucket Brigade.Boolean', metadata: { itemId: 'Bucket Brigade.Boolean' } }),
    'Bucket Brigade.Boolean'
  );
  assert.equal(
    opcdaResourceItemId({ id: 'opcda:opcda:Vendor.Point', metadata: { itemId: 'opcda:Vendor.Point' } }),
    'opcda:Vendor.Point'
  );
  assert.equal(opcdaResourceItemId({ id: 'opcda:opcda:Vendor.Point', metadata: {} }), 'opcda:Vendor.Point');
  assert.equal(opcdaValueKind('Boolean'), 'boolean');
  assert.equal(opcdaValueKind('String'), 'string');
  assert.equal(opcdaValueKind('Int32'), 'integer');
  assert.equal(opcdaValueKind('UInt32'), 'integer');
  assert.equal(opcdaValueKind('Double'), 'number');
  assert.equal(opcdaValueKind(undefined), 'number');
  assert.equal(opcdaWriteValueType('Boolean'), 'bool');
  assert.equal(opcdaWriteValueType('String'), 'string');
  assert.equal(opcdaWriteValueType('Int32'), 'i4');
  assert.equal(opcdaWriteValueType('UInt8'), 'ui1');
  assert.equal(opcdaWriteValueType('UInt16'), 'ui2');
  assert.equal(opcdaWriteValueType('UInt32'), 'ui4');
  assert.equal(opcdaWriteValueType('UInt64'), 'ui8');
  assert.equal(opcdaWriteValueType('Float'), 'r4');
  assert.equal(opcdaWriteValueType('Double'), 'r8');
  assert.equal(opcdaWriteValueType('number'), undefined);

  const source = {
    id: 80,
    name: 'DA Whitelist',
    protocol: 'opcda',
    configRevision: 3,
    document: {
      role: 'client',
      opcda: {
        clsid: 'D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001',
        itemIds: ['Bucket Brigade.Int4', 'Bucket Brigade.Boolean', 'Bucket Brigade.String', 'Bucket Brigade.Real8'],
        writableItemIds: [
          'Bucket Brigade.Int4',
          'Bucket Brigade.Boolean',
          'Bucket Brigade.String',
          'Bucket Brigade.Real8',
        ],
      },
    },
    resources: [
      {
        id: 'opcda:Bucket Brigade.Boolean',
        name: 'Bucket Brigade.Boolean',
        models: ['publish', 'request-reply', 'subscribe'],
        metadata: { itemId: 'Bucket Brigade.Boolean', writable: true, dataType: 'Boolean' },
      },
      {
        id: 'opcda:Bucket Brigade.String',
        name: 'Bucket Brigade.String',
        models: ['publish', 'request-reply', 'subscribe'],
        metadata: { itemId: 'Bucket Brigade.String', writable: true, dataType: 'String' },
      },
      {
        id: 'opcda:Bucket Brigade.Int4',
        name: 'Bucket Brigade.Int4',
        models: ['publish', 'request-reply', 'subscribe'],
        metadata: { itemId: 'Bucket Brigade.Int4', writable: true, dataType: 'Int32' },
      },
      {
        id: 'opcda:Bucket Brigade.Real8',
        name: 'Bucket Brigade.Real8',
        models: ['publish', 'request-reply', 'subscribe'],
        metadata: { itemId: 'Bucket Brigade.Real8', writable: true, dataType: 'Double' },
      },
    ],
  };
  const adapter = resolveProtocolAdapter(source);
  const candidates = adapter.listWritableCandidates(source);
  assert.deepEqual(
    candidates.map((item) => [item.resourceRef, item.valueKind, item.defaultValue]),
    [
      ['opcda:Bucket Brigade.Int4', 'integer', 0],
      ['opcda:Bucket Brigade.Boolean', 'boolean', false],
      ['opcda:Bucket Brigade.String', 'string', ''],
      ['opcda:Bucket Brigade.Real8', 'number', 0],
    ]
  );
  const spec = initialWritebackSpec(source);
  spec.targets = [candidates[1], candidates[2], candidates[3]].map((candidate) =>
    targetFromCandidate(candidate, new Set())
  );
  assert.equal(writebackReady(spec), true);
  const doc = writebackProgram(baseDoc, spec);
  const state = {
    'opcda:Bucket Brigade.Boolean': false,
    'opcda:Bucket Brigade.String': '',
    'opcda:Bucket Brigade.Real8': 0,
  };
  const writes = [];
  const { handler } = runCompiledProgram(doc.script, {
    async read(ref) {
      return { value: state[ref], statusCode: 'good', hresult: 0 };
    },
    async write(ref, payload) {
      writes.push({ ref, payload });
      state[ref] = payload.value;
      return { receipt: 'operation-accepted', statusCode: 'Good' };
    },
  });
  const boolResult = await handler({
    input: { mode: 'execute', targetIds: ['Bucket_Brigade_Boolean'], values: { Bucket_Brigade_Boolean: true } },
  });
  assert.equal(boolResult.ok, true);
  assert.equal(boolResult.results[0].verified, true);
  assert.equal(state['opcda:Bucket Brigade.Boolean'], true);
  assert.deepEqual(writes.at(-1).payload, { value: true, valueType: 'bool' });
  const stringResult = await handler({
    input: {
      mode: 'execute',
      targetIds: ['Bucket_Brigade_String'],
      values: { Bucket_Brigade_String: 'hello-opcda' },
    },
  });
  assert.equal(stringResult.ok, true);
  assert.equal(stringResult.results[0].verified, true);
  assert.equal(state['opcda:Bucket Brigade.String'], 'hello-opcda');
  assert.deepEqual(writes.at(-1).payload, { value: 'hello-opcda', valueType: 'string' });
  const doubleResult = await handler({
    input: {
      mode: 'execute',
      targetIds: ['Bucket_Brigade_Real8'],
      values: { Bucket_Brigade_Real8: 42 },
    },
  });
  assert.equal(doubleResult.ok, true);
  assert.equal(doubleResult.results[0].verified, true);
  assert.deepEqual(writes.at(-1).payload, { value: 42, valueType: 'r8' });
});

test('OPC DA writeback preserves legitimate opcda-prefixed raw item IDs and compares Float readback at float32 precision', async () => {
  const source = {
    id: 81,
    name: 'DA prefix and float',
    protocol: 'opcda',
    configRevision: 4,
    document: {
      role: 'client',
      opcda: {
        clsid: 'D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001',
        itemIds: ['opcda:Vendor.UInt32', 'Bucket Brigade.Real4'],
        writableItemIds: ['opcda:Vendor.UInt32', 'Bucket Brigade.Real4'],
      },
    },
    resources: [
      {
        id: 'opcda:opcda:Vendor.UInt32',
        name: 'opcda:Vendor.UInt32',
        models: ['publish', 'request-reply', 'subscribe'],
        metadata: { itemId: 'opcda:Vendor.UInt32', writable: true, dataType: 'UInt32' },
      },
      {
        id: 'opcda:Bucket Brigade.Real4',
        name: 'Bucket Brigade.Real4',
        models: ['publish', 'request-reply', 'subscribe'],
        metadata: { itemId: 'Bucket Brigade.Real4', writable: true, dataType: 'Float' },
      },
    ],
  };
  const adapter = resolveProtocolAdapter(source);
  const candidates = adapter.listWritableCandidates(source);
  assert.deepEqual(
    candidates.map((item) => [item.resourceRef, item.valueKind, item.dataType]),
    [
      ['opcda:opcda:Vendor.UInt32', 'integer', 'UInt32'],
      ['opcda:Bucket Brigade.Real4', 'number', 'Float'],
    ]
  );
  const spec = initialWritebackSpec(source);
  spec.targets = candidates.map((candidate) => targetFromCandidate(candidate, new Set()));
  const doc = writebackProgram(baseDoc, spec);
  const writes = [];
  const { handler } = runCompiledProgram(doc.script, {
    async read(ref) {
      return ref === 'opcda:Bucket Brigade.Real4'
        ? { value: 0.12345679, statusCode: 'good', hresult: 0 }
        : { value: 3000000000, statusCode: 'good', hresult: 0 };
    },
    async write(ref, payload) {
      writes.push({ ref, payload });
      return { receipt: 'operation-accepted', statusCode: 'Good' };
    },
  });
  const uintResult = await handler({
    input: { mode: 'execute', targetIds: ['Vendor_UInt32'], values: { Vendor_UInt32: 3000000000 } },
  });
  assert.equal(uintResult.ok, true);
  assert.equal(uintResult.results[0].verified, true);
  assert.deepEqual(writes.at(-1), {
    ref: 'opcda:opcda:Vendor.UInt32',
    payload: { value: 3000000000, valueType: 'ui4' },
  });
  const floatResult = await handler({
    input: { mode: 'execute', targetIds: ['Bucket_Brigade_Real4'], values: { Bucket_Brigade_Real4: 0.123456789 } },
  });
  assert.equal(floatResult.ok, true);
  assert.equal(floatResult.results[0].verified, true);
  assert.deepEqual(writes.at(-1), {
    ref: 'opcda:Bucket Brigade.Real4',
    payload: { value: 0.123456789, valueType: 'r4' },
  });
});

test('ADS writeback uses only connection targets, preserving typed readback and collection isolation', async () => {
  const source = {
    id: '25',
    configRevision: 2,
    protocol: 'ads',
    document: { industrial: { writePoints: [{ id: 'speed', address: 'symbol:.speed', dataType: 'REAL', count: 4 }] } },
    resources: [{ id: 'ads:symbol:.other', metadata: { writable: true } }],
  };
  const adapter = resolveProtocolAdapter(source);
  const candidates = adapter.listWritableCandidates(source);
  assert.deepEqual(
    candidates.map((c) => c.resourceRef),
    ['ads:write:speed']
  );
  const spec = initialWritebackSpec(source);
  spec.targets = candidates.map((c) => targetFromCandidate(c, new Set()));
  const doc = writebackProgram(baseDoc, spec);
  assert.equal(doc.sources[0].acquisition, undefined);
  const writes = [];
  const { handler } = runCompiledProgram(doc.script, {
    async read() {
      return { value: Math.fround(0.123456789) };
    },
    async write(ref, payload) {
      writes.push({ ref, payload });
      return { receipt: 'operation-accepted' };
    },
  });
  const result = await handler({ input: { mode: 'execute', targetIds: ['speed'], values: { speed: 0.123456789 } } });
  assert.equal(result.results[0].verified, true);
  assert.deepEqual(writes, [{ ref: 'ads:write:speed', payload: { value: 0.123456789 } }]);
});

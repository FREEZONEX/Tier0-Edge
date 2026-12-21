import test from 'node:test';
import assert from 'node:assert/strict';
import { MAX_STREAM_SCRIPT_BYTES, acquisitionLimit } from './program-limits.ts';
import {
  applyPlannedTagTableIds,
  compileTagTableAcquisition,
  compileTagTableScript,
  defaultTagRow,
  deriveAutoTagCode,
  exportTagTableCsv,
  flattenJsonFields,
  hasAdvancedTagSettings,
  initialTagTableSpec,
  isWildcardMqttTopic,
  parseTagTableCsv,
  savedTagTable,
  tagPointOutput,
  tagTriggerIssue,
  tagTableIssues,
  tagTableProgram,
  tagTableReady,
} from './tag-table-acquisition.ts';

function runCompiledScript(script, events) {
  const writes = [];
  let messageHandler = null;
  let registered = null;
  const api = {
    sources: {
      use(alias) {
        return { alias };
      },
    },
    uns: {
      use(cfg) {
        return {
          async write(payload) {
            writes.push({ cfg, payload });
          },
        };
      },
    },
    stream: {
      onMessage(opts, handler) {
        registered = opts;
        messageHandler = handler;
      },
    },
  };
  const fn = new Function('module', 'exports', `${script}\nreturn module.exports;`);
  const mod = { exports: null };
  fn(mod, mod.exports);
  mod.exports(api);
  return {
    registered,
    async dispatchAll() {
      for (const ev of events) {
        await messageHandler(ev);
      }
      return writes;
    },
  };
}

test('OPC DA Stream preserves value, quality, and source timestamp', async () => {
  const source = {
    id: 42,
    configRevision: 1,
    protocol: 'opcda',
    document: {
      opcda: { clsid: 'D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001', itemIds: ['Random.Int4'], pollIntervalMs: 2000 },
    },
  };
  const spec = initialTagTableSpec(source, 'da-output');
  assert.equal(spec.tags[0].resourceRef, 'opcda:Random.Int4');
  assert.equal(spec.tags[0].writable, false);
  assert.deepEqual(compileTagTableAcquisition(spec), { pollIntervalMs: 2000 });
  assert.deepEqual(tagTableIssues(spec), []);
  const events = [
    {
      resourceRef: 'opcda:Random.Int4',
      receivedAt: 1700000009999,
      input: { value: 42, qualityWord: 192, hresult: 0, statusCode: 'good', sampleTime: 1700000000000 },
    },
    {
      resourceRef: 'opcda:Random.Int4',
      receivedAt: 1700000019999,
      input: { value: 43, qualityWord: 64, hresult: 0, statusCode: 'uncertain', sampleTime: 1700000010000 },
    },
    {
      resourceRef: 'opcda:Random.Int4',
      receivedAt: 1700000029999,
      input: { value: 44, qualityWord: 0, hresult: -1, statusCode: 'bad', sampleTime: 1700000020000 },
    },
  ];
  const writes = await runCompiledScript(compileTagTableScript(spec), events).dispatchAll();
  assert.deepEqual(
    writes.map(({ payload }) => [payload.sample.value, payload.quality, payload.time]),
    [
      [42, 'Good', 1700000000000],
      [43, 'Uncertain', 1700000010000],
      [44, 'Bad', 1700000020000],
    ]
  );
  assert.deepEqual(
    writes.map(({ payload }) => [payload.sample.qualityWord, payload.sample.hresult]),
    [
      [192, 0],
      [64, 0],
      [0, -1],
    ]
  );
  const invalid = { ...spec, tags: [{ ...spec.tags[0], fromSourceResource: false }] };
  assert.ok(tagTableIssues(invalid).includes('missingResource'));
});

test('OPC DA tag table uses discovered resource data types for Boolean and String samples', async () => {
  const source = {
    id: 43,
    configRevision: 2,
    protocol: 'opcda',
    document: {
      opcda: {
        clsid: 'D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001',
        itemIds: ['Bucket Brigade.Boolean', 'Bucket Brigade.String', 'Bucket Brigade.Int4'],
        pollIntervalMs: 1000,
      },
    },
    resources: [
      { id: 'opcda:Bucket Brigade.Boolean', metadata: { itemId: 'Bucket Brigade.Boolean', dataType: 'Boolean' } },
      { id: 'opcda:Bucket Brigade.String', metadata: { itemId: 'Bucket Brigade.String', dataType: 'String' } },
      { id: 'opcda:Bucket Brigade.Int4', metadata: { itemId: 'Bucket Brigade.Int4', dataType: 'Int32' } },
    ],
  };
  const spec = initialTagTableSpec(source, 'da-typed');
  assert.deepEqual(
    spec.tags.map((tag) => [tag.resourceRef, tag.dataType]),
    [
      ['opcda:Bucket Brigade.Boolean', 'boolean'],
      ['opcda:Bucket Brigade.String', 'string'],
      ['opcda:Bucket Brigade.Int4', 'integer'],
    ]
  );
  const events = [
    {
      resourceRef: 'opcda:Bucket Brigade.Boolean',
      receivedAt: 1700000000000,
      input: { value: true, qualityWord: 192, hresult: 0, statusCode: 'good', sampleTime: 1700000000000 },
    },
    {
      resourceRef: 'opcda:Bucket Brigade.String',
      receivedAt: 1700000000000,
      input: { value: 'hello-opcda', qualityWord: 192, hresult: 0, statusCode: 'good', sampleTime: 1700000000000 },
    },
    {
      resourceRef: 'opcda:Bucket Brigade.Int4',
      receivedAt: 1700000000000,
      input: { value: 4321, qualityWord: 192, hresult: 0, statusCode: 'good', sampleTime: 1700000000000 },
    },
  ];
  const writes = await runCompiledScript(compileTagTableScript(spec), events).dispatchAll();
  assert.deepEqual(
    writes.map(({ payload }) => payload.sample.value),
    [true, 'hello-opcda', 4321]
  );

  const prefixedSource = {
    id: 44,
    configRevision: 2,
    protocol: 'opcda',
    document: {
      opcda: {
        clsid: 'D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001',
        itemIds: ['opcda:Vendor.Point'],
        pollIntervalMs: 1000,
      },
    },
    resources: [
      {
        id: 'opcda:opcda:Vendor.Point',
        metadata: { itemId: 'opcda:Vendor.Point', dataType: 'UInt32' },
      },
    ],
  };
  const prefixed = initialTagTableSpec(prefixedSource, 'da-prefixed');
  assert.deepEqual(
    prefixed.tags.map((tag) => [tag.resourceRef, tag.name, tag.dataType]),
    [['opcda:opcda:Vendor.Point', 'opcda:Vendor.Point', 'integer']]
  );
});

test('SNMP Stream binds declared OIDs and preserves a full-width Counter64', async () => {
  const source = {
    id: 41,
    configRevision: 2,
    protocol: 'snmp',
    document: {
      snmp: {
        authProtocol: 'sha256',
        pollIntervalMs: 250,
        points: [{ id: 'octets', oid: '.1.3.6.1.2.1.31.1.1.1.6.1' }],
      },
    },
  };
  const spec = initialTagTableSpec(source, 'snmp-output');
  assert.equal(spec.tags[0].resourceRef, 'snmp:octets');
  assert.equal(spec.tags[0].writable, false);
  assert.deepEqual(compileTagTableAcquisition(spec), { pollIntervalMs: 250 });
  assert.deepEqual(tagTableIssues(spec), []);
  const counter = '18446744073709551615';
  const script = runCompiledScript(compileTagTableScript(spec), [{ resourceRef: 'snmp:octets', input: counter }]);
  const [write] = await script.dispatchAll();
  assert.equal(write.payload.sample.value, counter);
  const invalid = { ...spec, tags: [{ ...spec.tags[0], fromSourceResource: false }] };
  assert.ok(tagTableIssues(invalid).includes('missingResource'));
});

test('connection-only S7 Source seeds starter tag and compiles Stream-owned acquisition.points', async () => {
  const source = {
    id: 40,
    configRevision: 1,
    protocol: 's7',
    document: { name: 'S7 PLC', protocol: 's7', endpoint: 's7://10.0.0.10:102', s7: { rack: 0, slot: 1 } },
  };
  const spec = initialTagTableSpec(source, 'col-s7-1');
  assert.equal(spec.tags.length, 1);
  spec.tags = [
    {
      id: 't1',
      enabled: true,
      tagCode: 'temp',
      name: 'Boiler Temp',
      resourceRef: 's7:temp',
      s7Area: 'db',
      s7DbNumber: 1,
      s7Start: 0,
      s7Size: 4,
      s7DataType: 'float32',
      dataType: 'number',
      scale: 0.1,
      offset: 0,
      unit: '°C',
      writable: false,
    },
    {
      id: 't2',
      enabled: true,
      tagCode: 'setpoint',
      name: 'Temp Setpoint',
      resourceRef: 's7:setpoint',
      s7Area: 'db',
      s7DbNumber: 1,
      s7Start: 4,
      s7Size: 4,
      s7DataType: 'float32',
      dataType: 'number',
      scale: 1,
      offset: 0,
      unit: '°C',
      writable: true,
    },
  ];
  assert.equal(tagTableReady(spec), true);

  const acq = compileTagTableAcquisition(spec);
  assert.equal(acq.pollIntervalMs, 1000);
  assert.equal(acq.points.length, 2);
  assert.deepEqual(acq.points[0], {
    id: 'temp',
    area: 'db',
    dbNumber: 1,
    start: 0,
    size: 4,
    dataType: 'float32',
    unit: '°C',
  });
  assert.equal(acq.points[1].writable, true);

  const doc = tagTableProgram({ name: 'S7 Collect', timeoutMs: 5000, script: '' }, spec);
  assert.deepEqual(doc.sources[0].resources, ['s7:temp', 's7:setpoint']);
  assert.equal(doc.sources[0].acquisition.points.length, 2);
  assert.equal(savedTagTable(doc)?.tags.length, 2);

  const runner = runCompiledScript(doc.script, [
    { resourceRef: 's7:temp', input: { value: 235 }, receivedAt: 1700000001000 },
  ]);
  const writes = await runner.dispatchAll();
  assert.equal(writes.length, 1);
  assert.equal(writes[0].payload.recordId, 'temp');
  assert.equal(writes[0].payload.sample.value, 23.5);
  assert.equal(writes[0].payload.record.address, 'DB1.0 (float32)');
});

test('connection-only Modbus TCP compiles Stream-owned acquisition.ranges and scales values', async () => {
  const source = {
    id: 41,
    configRevision: 2,
    protocol: 'modbus-tcp',
    document: { name: 'PLC-1', protocol: 'modbus-tcp', endpoint: 'tcp://10.0.0.11:502', modbus: { unitId: 1 } },
  };
  const spec = initialTagTableSpec(source, 'col-mb-1');
  spec.tags[0].tagCode = 'pressure';
  spec.tags[0].modbusAddress = 10;
  spec.tags[0].modbusQuantity = 1;
  spec.tags[0].scale = 0.01;
  spec.tags[0].offset = 1.5;
  spec.tags[0].unit = 'bar';
  spec.tags[0].writable = true;

  const doc = tagTableProgram({ name: 'Modbus Collect', timeoutMs: 5000, script: '' }, spec);
  assert.deepEqual(doc.sources[0].resources, ['modbus:pressure']);
  assert.deepEqual(doc.sources[0].acquisition.ranges, [
    { id: 'pressure', table: 'holding-register', address: 10, quantity: 1, writable: true },
  ]);

  const runner = runCompiledScript(doc.script, [
    { resourceRef: 'modbus:pressure', input: [250], receivedAt: 1700000002000 },
  ]);
  const writes = await runner.dispatchAll();
  assert.equal(writes.length, 1);
  assert.equal(writes[0].payload.sample.value, 4);
  assert.equal(writes[0].payload.record.unit, 'bar');
});

test('MQTT Tag Table extracts nested JSONPath and supports wildcard topic matching', async () => {
  const source = {
    id: 42,
    configRevision: 1,
    protocol: 'mqtt',
    document: { name: 'Broker', protocol: 'mqtt', endpoint: 'mqtt://127.0.0.1:1883', mqtt: { clientId: 'c1', qos: 1 } },
  };
  const spec = initialTagTableSpec(source, 'col-mqtt-1');
  spec.tags = [
    {
      id: 'm1',
      enabled: true,
      tagCode: 'temp',
      name: 'Temp',
      resourceRef: 'mqtt:factory/line1/+',
      dataType: 'number',
      jsonPath: 'metrics.temp',
      scale: 1,
      offset: 0,
      unit: '°C',
    },
  ];
  const script = compileTagTableScript(spec);
  const runner = runCompiledScript(script, [
    { resourceRef: 'mqtt:factory/line1/plc9', input: { metrics: { temp: 62.4 } }, receivedAt: 1700000003000 },
  ]);
  const writes = await runner.dispatchAll();
  assert.equal(writes.length, 1);
  assert.equal(writes[0].payload.recordId, 'temp_plc9');
  assert.equal(writes[0].payload.sample.value, 62.4);
});

test('S7 process image CSV preserves mapped fieldbus offsets and rejects unknown addresses', () => {
  const csv =
    'in1,Input,I.12:uint16,integer,,1,0,,false\nout1,Output,Q.24:byte,integer,,1,0,,false\nflag,Flag,M.8:byte,integer,,1,0,,false';
  const tags = parseTagTableCsv(csv, 's7');
  assert.equal(tags.length, 3);
  const imported = parseTagTableCsv(exportTagTableCsv(tags, 's7'), 's7');
  const acquisition = compileTagTableAcquisition({ protocol: 's7', tags: imported });
  assert.deepEqual(
    acquisition.points.map((p) => [p.area, p.start, p.size, p.writable]),
    [
      ['input', 12, 2, undefined],
      ['output', 24, 1, undefined],
      ['merker', 8, 1, undefined],
    ]
  );
  for (const bad of ['X.1:byte', 'I.1:bad', 'I.1:byte:extra', '']) {
    assert.deepEqual(parseTagTableCsv(csv + '\nerr,Bad,' + bad, 's7'), []);
  }
});

test('CSV export and import round-trips protocol address specs and validates KNX/S7 addresses', () => {
  const importedS7 = parseTagTableCsv(
    'tagCode,name,addressSpec,dataType,jsonPath,scale,offset,unit,writable\nboiler_temp,Boiler Temp,DB2.8:float32,number,,0.1,0,°C,false\nsp,Setpoint,MERKER.4:int16,integer,,1,0,°C,true',
    's7'
  );
  assert.equal(importedS7.length, 2);
  assert.equal(importedS7[0].s7Area, 'db');
  assert.equal(importedS7[0].s7DbNumber, 2);
  assert.equal(importedS7[0].s7Start, 8);
  assert.equal(importedS7[1].s7Area, 'merker');
  assert.equal(importedS7[1].writable, true);

  const csv = exportTagTableCsv(importedS7, 's7');
  assert.match(csv, /DB2\.8:float32/);
  assert.match(csv, /M\.4:int16/);

  const badKnx = {
    version: 1,
    sourceId: 1,
    revision: 1,
    protocol: 'knxnet-ip',
    targetCollectionId: 'col-1',
    tags: [
      {
        id: 'k1',
        enabled: true,
        tagCode: 'lamp',
        name: 'Lamp',
        resourceRef: 'knx:lamp',
        knxGroupAddress: 'invalid',
        knxDpt: '1.001',
        dataType: 'boolean',
      },
    ],
  };
  assert.ok(tagTableIssues(badKnx).includes('invalidAddress'));
});

test('KNX supported DPT main type produces no tag table issue', () => {
  const spec = {
    version: 1,
    sourceId: 1,
    revision: 1,
    protocol: 'knxnet-ip',
    targetCollectionId: 'col-1',
    tags: [
      {
        id: 'k1',
        enabled: true,
        tagCode: 'lamp',
        name: 'Lamp',
        resourceRef: 'knx:lamp',
        knxGroupAddress: '1/2/3',
        knxDpt: '9.001',
        dataType: 'number',
      },
    ],
  };
  assert.deepEqual(tagTableIssues(spec), []);
});

test('KNX unsupported DPT main type produces the dptUnsupported issue', () => {
  const spec = {
    version: 1,
    sourceId: 1,
    revision: 1,
    protocol: 'knxnet-ip',
    targetCollectionId: 'col-1',
    tags: [
      {
        id: 'k1',
        enabled: true,
        tagCode: 'lamp',
        name: 'Lamp',
        resourceRef: 'knx:lamp',
        knxGroupAddress: '1/2/3',
        knxDpt: '16.001',
        dataType: 'string',
      },
    ],
  };
  const issues = tagTableIssues(spec);
  assert.ok(issues.includes('dptUnsupported'));
  assert.ok(!issues.includes('invalidAddress'));
});

test('Modbus register encoding decodes int16, float32-be (ABCD), and float32-le (CDAB) and routes groups to separate UNS tables', async () => {
  const source = {
    id: 42,
    configRevision: 1,
    protocol: 'modbus-tcp',
    document: { name: 'PLC-2', protocol: 'modbus-tcp', endpoint: 'tcp://10.0.0.12:502', modbus: { unitId: 1 } },
  };
  const spec = initialTagTableSpec(source, 'col-default');
  spec.tags = [
    {
      id: 'm1',
      enabled: true,
      tagCode: 'signed_temp',
      name: 'Signed Temp',
      group: 'Line1',
      targetCollectionId: 'col-line1',
      resourceRef: 'modbus:signed_temp',
      modbusTable: 'holding-register',
      modbusAddress: 0,
      modbusQuantity: 1,
      modbusEncoding: 'int16',
      dataType: 'integer',
      scale: 1,
      offset: 0,
    },
    {
      id: 'm2',
      enabled: true,
      tagCode: 'flow_be',
      name: 'Flow BE',
      group: 'Line2',
      targetCollectionId: 'col-line2',
      resourceRef: 'modbus:flow_be',
      modbusTable: 'holding-register',
      modbusAddress: 10,
      modbusQuantity: 1, // should auto-expand to 2 registers in acquisition
      modbusEncoding: 'float32-be',
      dataType: 'number',
      scale: 1,
      offset: 0,
    },
    {
      id: 'm3',
      enabled: true,
      tagCode: 'flow_le',
      name: 'Flow LE',
      resourceRef: 'modbus:flow_le',
      modbusTable: 'holding-register',
      modbusAddress: 20,
      modbusQuantity: 2,
      modbusEncoding: 'float32-le',
      dataType: 'number',
      scale: 1,
      offset: 0,
    },
  ];

  const acq = compileTagTableAcquisition(spec);
  assert.equal(acq.ranges[1].quantity, 2);

  // IEEE-754 float32 for 12.5 is 0x41480000 -> BE words [0x4148, 0x0000], LE word-swap [0x0000, 0x4148]
  const doc = tagTableProgram({ name: 'Modbus Encoded', timeoutMs: 5000, script: '' }, spec);
  const runner = runCompiledScript(doc.script, [
    { resourceRef: 'modbus:signed_temp', input: [0xffff], receivedAt: 1700000010000 }, // -1 in int16
    { resourceRef: 'modbus:flow_be', input: [0x4148, 0x0000], receivedAt: 1700000010001 },
    { resourceRef: 'modbus:flow_le', input: [0x0000, 0x4148], receivedAt: 1700000010002 },
  ]);
  const writes = await runner.dispatchAll();
  assert.equal(writes.length, 3);
  assert.equal(writes[0].cfg.collectionId, 'col-line1');
  assert.equal(writes[0].payload.sample.value, -1);
  assert.equal(writes[1].cfg.collectionId, 'col-line2');
  assert.equal(writes[1].payload.sample.value, 12.5);
  assert.equal(writes[2].cfg.collectionId, 'col-default');
  assert.equal(writes[2].payload.sample.value, 12.5);
});

test('standard time-series collectors keep only static point attributes on the Record', async () => {
  for (const protocol of ['mqtt', 'modbus-tcp', 's7', 'knxnet-ip', 'bacnet-ip']) {
    const spec = initialTagTableSpec({ id: 11, configRevision: 1, protocol, document: {} }, 'points');
    for (const multiTarget of [false, true]) {
      const tag = spec.tags[0];
      Object.assign(tag, {
        dataType: 'number',
        jsonPath: 'value',
        targetCollectionId: multiTarget ? 'line2' : 'points',
      });
      const current = tagTableProgram({ name: 'Collect', script: '' }, spec);
      const ref = current.sources[0].resources[0].replace('+', 'unit1').replace('#', 'unit1');
      const events = [1, 2].map((value) => ({ resourceRef: ref, input: { value }, receivedAt: 10 + value }));
      const outputs = await runCompiledScript(current.script, events).dispatchAll();
      assert.equal(outputs.length, 2, protocol);
      assert.deepEqual(
        outputs.map((item) => item.cfg.collectionId),
        Array(2).fill(tag.targetCollectionId)
      );
      const [a, b] = outputs.map((item) => item.payload);
      assert.deepEqual(a.record, b.record);
      assert.ok(a.record.name);
      assert.ok(!('current' in a.record) && !('quality' in a.record));
      assert.deepEqual(a.unset, ['current', 'quality']);
      assert.deepEqual([a.sample, b.sample, a.time, b.time, b.quality], [{ value: 1 }, { value: 2 }, 11, 12, 'Good']);

      const prior = current.script
        .replace('        sampleSchema,', '        current: sample,\n        quality: "Good",\n        sampleSchema,')
        .replace(', unset: ["current","quality"]', '');
      assert.deepEqual(savedTagTable({ ...current, script: prior }), spec);
      assert.equal(savedTagTable({ ...current, script: prior + '\n// custom logic' }), undefined);
      assert.equal(savedTagTable({ ...current, sources: [] }), undefined);
    }
  }
});

test('deriveAutoTagCode derives clean unique Record IDs from ASCII names, MQTT topics/jsonPath, and preserves valid IDs for non-ASCII names', () => {
  assert.equal(
    deriveAutoTagCode('modbus-tcp', { name: 'Boiler Temp', resourceRef: 'modbus:tag_1', tagCode: 'tag_1' }, new Set()),
    'Boiler_Temp'
  );
  assert.equal(
    deriveAutoTagCode(
      'modbus-tcp',
      { name: 'Boiler Temp', resourceRef: 'modbus:tag_2', tagCode: 'tag_2' },
      new Set(['Boiler_Temp'])
    ),
    'Boiler_Temp_2'
  );
  assert.equal(
    deriveAutoTagCode(
      'mqtt',
      { name: '锅炉温度', resourceRef: 'mqtt:factory/line1/plc1', jsonPath: 'metrics.temp', tagCode: 'tag_1' },
      new Set()
    ),
    'plc1_temp'
  );
  assert.equal(
    deriveAutoTagCode('s7', { name: '锅炉温度', resourceRef: 's7:tag_1', tagCode: 'tag_1' }, new Set()),
    'tag_1'
  );
  assert.equal(
    hasAdvancedTagSettings([
      { id: '1', enabled: true, tagCode: 'a', name: 'A', resourceRef: 's7:a', dataType: 'number', scale: 1, offset: 0 },
    ]),
    false
  );
  assert.equal(
    hasAdvancedTagSettings([
      {
        id: '1',
        enabled: true,
        tagCode: 'a',
        name: 'A',
        resourceRef: 's7:a',
        dataType: 'number',
        scale: 0.1,
        offset: 0,
      },
    ]),
    true
  );
  assert.equal(
    hasAdvancedTagSettings([
      { id: '1', enabled: true, tagCode: 'a', name: 'A', group: 'Line1', resourceRef: 's7:a', dataType: 'number' },
    ]),
    true
  );
});

test('MQTT multi-level wildcard auto-creates distinct points and expands nested multi-value JSON in sample mode', async () => {
  assert.equal(isWildcardMqttTopic('mqtt:factory/line1/#'), true);
  assert.equal(isWildcardMqttTopic('factory/line1/plc1'), false);

  const flat = flattenJsonFields('{"metrics":{"temp":64.2,"rpm":1200},"status":"ok","active":true}');
  assert.deepEqual(
    flat.map((f) => [f.jsonPath, f.dataType]),
    [
      ['$.metrics.temp', 'number'],
      ['$.metrics.rpm', 'integer'],
      ['$.status', 'string'],
      ['$.active', 'boolean'],
    ]
  );

  const source = {
    id: 43,
    configRevision: 1,
    protocol: 'mqtt',
    document: { name: 'Broker', protocol: 'mqtt', endpoint: 'mqtt://127.0.0.1:1883', mqtt: { clientId: 'c2', qos: 1 } },
  };
  const spec = initialTagTableSpec(source, 'col-ts-single');
  spec.storageMode = 'sample';
  spec.tags = [
    {
      id: 'w1',
      enabled: true,
      tagCode: 'factory',
      name: 'Factory',
      resourceRef: 'mqtt:factory/#',
      dataType: 'number',
      jsonPath: '',
    },
  ];
  const doc = tagTableProgram({ name: 'Factory Wildcard', timeoutMs: 5000, script: '' }, spec);
  assert.deepEqual(savedTagTable(doc), spec);

  const runner = runCompiledScript(doc.script, [
    {
      resourceRef: 'mqtt:factory/line1/plc1',
      input: { metrics: { temp: 64.2, rpm: 1200 }, status: 'ok' },
      receivedAt: 1700000100000,
    },
    {
      resourceRef: 'mqtt:factory/line2/plc1',
      input: { metrics: { temp: 58.0 } },
      receivedAt: 1700000100001,
    },
  ]);
  const writes = await runner.dispatchAll();
  assert.equal(writes.length, 4);
  assert.deepEqual(
    writes.map((w) => [w.cfg.collectionId, w.payload.recordId, w.payload.sample.value]),
    [
      ['col-ts-single', 'factory_line1_plc1_metrics.temp', 64.2],
      ['col-ts-single', 'factory_line1_plc1_metrics.rpm', 1200],
      ['col-ts-single', 'factory_line1_plc1_status', 'ok'],
      ['col-ts-single', 'factory_line2_plc1_metrics.temp', 58],
    ]
  );
});

test('MQTT record storageMode splits structured JSON records across one UNS table per topic and binds planned tables', async () => {
  const source = {
    id: 44,
    configRevision: 1,
    protocol: 'mqtt',
    document: { name: 'Broker', protocol: 'mqtt', endpoint: 'mqtt://127.0.0.1:1883', mqtt: { clientId: 'c3', qos: 1 } },
  };
  const draftSpec = initialTagTableSpec(source, '');
  draftSpec.storageMode = 'record';
  draftSpec.recordIdField = 'deviceId';
  draftSpec.tags = [
    {
      id: 't1',
      enabled: true,
      tagCode: 'cnc01',
      name: 'CNC 01',
      resourceRef: 'mqtt:factory/line1/cnc01',
      dataType: 'number',
    },
    {
      id: 't2',
      enabled: true,
      tagCode: 'cnc02',
      name: 'CNC 02',
      resourceRef: 'mqtt:factory/line1/cnc02',
      dataType: 'number',
    },
  ];
  assert.equal(tagTableReady(draftSpec, false), false);
  assert.equal(tagTableReady(draftSpec, true), true);

  const slots = [
    {
      slotKey: 'topic:mqtt:factory/line1/cnc01',
      name: 'cnc01',
      parentId: '',
      mode: 'record',
      resourceRefs: ['mqtt:factory/line1/cnc01'],
    },
    {
      slotKey: 'topic:mqtt:factory/line1/cnc02',
      name: 'cnc02',
      parentId: '',
      mode: 'record',
      resourceRefs: ['mqtt:factory/line1/cnc02'],
    },
  ];
  const resolved = applyPlannedTagTableIds(
    draftSpec,
    { 'topic:mqtt:factory/line1/cnc01': 'col-cnc01', 'topic:mqtt:factory/line1/cnc02': 'col-cnc02' },
    slots
  );
  assert.equal(tagTableReady(resolved, false), true);

  const doc = tagTableProgram({ name: 'CNC Records', timeoutMs: 5000, script: '' }, resolved);
  assert.deepEqual(savedTagTable(doc), resolved);

  const runner = runCompiledScript(doc.script, [
    {
      resourceRef: 'mqtt:factory/line1/cnc01',
      input: { deviceId: 'CNC-01', temp: 64.2, pressure: 4.8 },
      receivedAt: 100,
    },
    {
      resourceRef: 'mqtt:factory/line1/cnc02',
      input: { deviceId: 'CNC-02', temp: 61.5, pressure: 4.5 },
      receivedAt: 101,
    },
  ]);
  const writes = await runner.dispatchAll();
  assert.equal(writes.length, 2);
  assert.equal(writes[0].cfg.collectionId, 'col-cnc01');
  assert.equal(writes[0].payload.recordId, 'CNC-01');
  assert.deepEqual(writes[0].payload.record, { deviceId: 'CNC-01', temp: 64.2, pressure: 4.8 });
  assert.equal(writes[1].cfg.collectionId, 'col-cnc02');
  assert.equal(writes[1].payload.recordId, 'CNC-02');
  assert.deepEqual(writes[1].payload.record, { deviceId: 'CNC-02', temp: 61.5, pressure: 4.5 });
});

test('the built-in broker starts a collection without an example topic', () => {
  const spec = initialTagTableSpec({
    id: 7,
    configRevision: 1,
    protocol: 'mqtt',
    builtin: 'local-mqtt-broker',
    document: { mqtt: { qos: 1 } },
  });
  assert.deepEqual(spec.tags, []);
});

test('industrial triggers work without a target and derive engineering tags for a connection-only Source', () => {
  for (const protocol of ['modbus-tcp', 's7', 'bacnet-ip']) {
    const spec = initialTagTableSpec({ id: 11, configRevision: 1, protocol, document: {} });
    assert.equal(tagTriggerIssue(spec), undefined);
    assert.equal(tagTableReady(spec), false);
    spec.tags.push({ ...spec.tags[0], enabled: false, tagCode: 'disabled' });
    const output = tagPointOutput(spec);
    assert.deepEqual(output.policy, { mode: 'every' });
    assert.equal(output.tags.length, 1);
    assert.equal(output.tags[0].tagCode, spec.tags[0].tagCode);
    assert.equal(output.tags[0].targetCollectionId, undefined);
    const acquired = compileTagTableAcquisition(spec);
    assert.equal((acquired.ranges ?? acquired.points).length, 1);
  }
});

test('industrial collectors consume engineering values once and persist the source timestamp and quality', async () => {
  for (const protocol of ['modbus-tcp', 's7', 'bacnet-ip']) {
    const spec = initialTagTableSpec({ id: 11, configRevision: 1, protocol, document: {} }, 'points');
    const tag = spec.tags[0];
    Object.assign(tag, { dataType: 'number', scale: 0.5, offset: 10 });
    const base = { name: 'Collect', script: '' };
    const original = tagTableProgram(base, spec);
    const pointOutput = {
      policy: { mode: 'change', deadband: 'absolute', threshold: 0.5 },
      overrides: { [tag.tagCode]: { mode: 'window', aggregation: 'avg', windowMs: 1000 } },
    };
    const configured = { ...spec, pointOutput };
    assert.equal(tagTableReady(configured), true, protocol);
    const doc = tagTableProgram(original, configured);
    assert.deepEqual(doc.sources, original.sources);
    assert.equal(doc.extensions.tagTable.pointOutput, undefined);
    assert.equal(doc.extensions.pointOutput.tags[0].scale, 0.5);
    assert.equal(doc.extensions.pointOutput.tags[0].offset, 10);
    assert.deepEqual(savedTagTable(doc), configured);
    assert.deepEqual(tagTableProgram(doc, spec), original);
    const resourceRef = doc.sources[0].resources[0];
    const events = [14, null, 0].map((value, index) => ({
      resourceRef,
      receivedAt: index + 30,
      input: {
        recordId: tag.tagCode,
        value,
        sampleTime: index + 10,
        quality: value === null ? 'bad' : 'good',
        statusCode: value === null ? 'Bad' : 'Good',
      },
    }));
    const writes = await runCompiledScript(doc.script, events).dispatchAll();
    assert.deepEqual(
      writes.map(({ payload: p }) => [p.recordId, p.sample, p.quality, p.time]),
      [
        [tag.tagCode, { value: 14 }, 'Good', 10],
        [tag.tagCode, {}, 'Bad', 11],
        [tag.tagCode, { value: 0 }, 'Good', 12],
      ]
    );
  }
});

test('shared Modbus ranges route each emitted point to its own target and ignore unrelated events', async () => {
  const source = {
    id: 11,
    configRevision: 1,
    protocol: 'modbus-tcp',
    document: { modbus: { ranges: [{ id: 'pair', table: 'holding-register', address: 0, quantity: 2 }] } },
  };
  const spec = initialTagTableSpec(source, 'a');
  spec.tags[1].targetCollectionId = 'b';
  spec.pointOutput = { policy: { mode: 'change' } };
  const doc = tagTableProgram({}, spec);
  const events = ['pair_0', 'pair_1', 'unknown'].map((recordId, index) => ({
    resourceRef: 'modbus:pair',
    input: { recordId, value: index, sampleTime: 1, quality: 'good', statusCode: 'Good' },
  }));
  const writes = await runCompiledScript(doc.script, events).dispatchAll();
  assert.deepEqual(
    writes.map(({ cfg, payload }) => [cfg.collectionId, payload.recordId, payload.sample.value]),
    [
      ['a', 'pair_0', 0],
      ['b', 'pair_1', 1],
    ]
  );
});

test('record output uses the configured per-point target and ignores bad readings', async () => {
  const spec = initialTagTableSpec({ id: 11, configRevision: 1, protocol: 's7', document: {} });
  spec.storageMode = 'record';
  spec.tags[0].targetCollectionId = 'single';
  spec.pointOutput = { policy: { mode: 'change' } };
  const doc = tagTableProgram({}, spec);
  const recordId = spec.tags[0].tagCode;
  const resourceRef = doc.sources[0].resources[0];
  const events = [
    { resourceRef, input: { recordId, value: 10, quality: 'good', statusCode: 'Good' } },
    { resourceRef, input: { recordId, value: null, quality: 'bad', statusCode: 'BadNoData' } },
  ];
  const writes = await runCompiledScript(doc.script, events).dispatchAll();
  assert.equal(writes.length, 1);
  assert.equal(writes[0].cfg.collectionId, 'single');
  assert.deepEqual(writes[0].payload, { recordId, mode: 'upsert', record: { value: 10 } });
});

test('1000 industrial tags with Chinese names fit, reopen and write engineering values with or without output policies', async () => {
  for (const protocol of ['modbus-tcp', 's7', 'bacnet-ip']) {
    const spec = initialTagTableSpec({ id: 11, configRevision: 1, protocol, document: {} }, 'points');
    spec.tags = Array.from({ length: 1000 }, (_, i) => ({
      ...defaultTagRow(protocol, i + 1, new Set()),
      name: '车间温度测点' + (i + 1),
      unit: '℃',
      writable: true,
      scale: 0.5,
      offset: 2,
    }));
    for (const filtered of [false, true]) {
      if (filtered) spec.pointOutput = { policy: { mode: 'change', deadband: 'absolute', threshold: 0.5 } };
      const doc = tagTableProgram({ name: '采集', script: '' }, spec);
      assert.ok(Buffer.byteLength(doc.script) <= MAX_STREAM_SCRIPT_BYTES, protocol);
      assert.equal(acquisitionLimit(doc), undefined, protocol);
      const saved = JSON.parse(JSON.stringify(doc));
      assert.deepEqual(savedTagTable(saved), spec);
      const resources = doc.sources[0].resources;
      const events = [0, 999].map((i) => ({
        resourceRef: resources[i],
        receivedAt: 9,
        input: filtered
          ? { recordId: spec.tags[i].tagCode, quality: 'good', statusCode: 'Good', value: 8, sampleTime: 3 }
          : protocol === 'modbus-tcp'
            ? [8]
            : 8,
      }));
      const runner = runCompiledScript(doc.script, events);
      assert.deepEqual(runner.registered.resourceRefs, resources);
      const writes = await runner.dispatchAll();
      assert.equal(writes.length, 2);
      for (const [i, { payload }] of writes.entries()) {
        const tag = spec.tags[i ? 999 : 0];
        assert.equal(payload.recordId, tag.tagCode);
        assert.equal(payload.record.name, tag.name);
        assert.equal(payload.record.address, tag.address);
        assert.equal(payload.record.nodeId, events[i].resourceRef);
        assert.equal(payload.record.unit, tag.unit);
        assert.equal(payload.record.writable, tag.writable);
        assert.equal(payload.sample.value, filtered ? 8 : 6);
        assert.equal(payload.time, filtered ? 3 : 9);
      }
    }
  }
});

test('compact Modbus tables preserve all points sharing a range and route them to the correct targets', async () => {
  const ranges = Array.from({ length: 500 }, (_, i) => ({
    id: 'pair_' + i,
    table: 'holding-register',
    address: i * 2,
    quantity: 2,
  }));
  const source = { id: 11, configRevision: 1, protocol: 'modbus-tcp', document: { modbus: { ranges } } };
  const spec = initialTagTableSpec(source, 'a');
  spec.tags[1].targetCollectionId = 'b';
  for (const filtered of [false, true]) {
    if (filtered) spec.pointOutput = { policy: { mode: 'change' } };
    const doc = tagTableProgram({}, spec);
    assert.equal(acquisitionLimit(doc), undefined);
    const resourceRef = 'modbus:pair_0';
    const events = filtered
      ? ['pair_0_0', 'pair_0_1', 'pair_1_0'].map((recordId, index) => ({
          resourceRef,
          input: { recordId, value: index, sampleTime: 1, quality: 'good', statusCode: 'Good' },
        }))
      : [{ resourceRef, input: [0, 1] }];
    const runner = runCompiledScript(doc.script, events);
    assert.deepEqual(runner.registered.resourceRefs, doc.sources[0].resources);
    assert.equal(runner.registered.resourceRefs.length, ranges.length);
    const writes = await runner.dispatchAll();
    assert.deepEqual(
      writes.map(({ cfg, payload }) => [cfg.collectionId, payload.recordId, payload.sample.value]),
      [
        ['a', 'pair_0_0', 0],
        ['b', 'pair_0_1', 1],
      ]
    );
  }
});

test('tag table size checks cover distinct resources, UTF-8 script bytes and escaped document bytes', () => {
  const limit = 'Acquisition.pointSizeLimit';
  const resources = Array.from({ length: 1001 }, (_, i) => 's7:point_' + i);
  assert.equal(acquisitionLimit({ script: '', sources: [{ resources }] }), limit);
  assert.equal(acquisitionLimit({ script: '泵'.repeat(44000) }), limit);
  assert.equal(acquisitionLimit({ script: '', extensions: { note: '<'.repeat(180000) } }), limit);
});

test('Modbus CSV preserves engineering settings and rejects a whole import on invalid fields', () => {
  const line = 'press,"压力, ""A""",holding-register:10:3,number,,2,-1,bar,false,一组,false,7,float32-le,1';
  const tags = parseTagTableCsv(line, 'modbus-tcp');
  assert.equal(tags.length, 1);
  const [tag] = parseTagTableCsv('\uFEFF' + exportTagTableCsv(tags, 'modbus-tcp'), 'modbus-tcp');
  assert.deepEqual(
    [tag.name, tag.group, tag.enabled, tag.modbusUnitId, tag.modbusEncoding, tag.elementIndex, tag.offset],
    ['压力, "A"', '一组', false, 7, 'float32-le', 1, -1]
  );
  assert.equal(parseTagTableCsv('a\tA\tcoil:0:1\tboolean', 'modbus-tcp').length, 1);
  for (const [bad, field] of [
    ['other,B,holding-register:bad:1', 'addressSpec'],
    ['other,B,holding-register:65535:2', 'addressSpec'],
    ['other,B,coil:1:1,number,,abc', 'scale'],
    [line.replace(',7,', ',248,'), 'modbusUnitId'],
    [line.replace(':10:3', ':10:2'), 'elementIndex'],
  ]) {
    let error;
    assert.deepEqual(
      parseTagTableCsv(line + '\n' + bad, 'modbus-tcp', [], (i, f) => {
        error = [i, f];
      }),
      []
    );
    assert.deepEqual(error, [2, field]);
  }
});

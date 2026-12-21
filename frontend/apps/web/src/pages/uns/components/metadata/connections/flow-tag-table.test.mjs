import test from 'node:test';
import assert from 'node:assert/strict';
import { exportFlowTagsCsv, extractFlowTags, tagDataMode } from './flow-tag-table.ts';
import { workflowRecordBindings } from '../../source-stream/program-workflow.ts';
import {
  classifyQualityTone,
  applyLatestTagSamples,
  opcuaRecordId,
  extractTopicLiveValue,
  formatTagPrimaryLabel,
  formatTagValue,
  matchCollectionRecordsToTags,
  matchWritebackSnapshotToTags,
  resolveTagDiagnostic,
  tagDiagnosticFilterBucket,
} from './flow-tag-values.ts';

test('a workflow can resolve a fixed Record even when its target also supports Samples', () => {
  const piRef = 'vendor:pi-web-api:value';
  const qcRefs = ['qc2000:archive:T_JYD', 'qc2000:archive:T_JYD_MX', 'qc2000:archive:T_YHB'];
  const recordBindings = workflowRecordBindings({
    extensions: {
      tier0Workflow: {
        version: 1,
        trigger: { id: 'trigger', kind: 'interval', intervalMs: 60000 },
        actions: [
          {
            id: 'read',
            kind: 'source',
            operation: 'read',
            method: 'GET',
            path: '/',
            source: { id: '10', name: 'PI', resource: piRef },
          },
          {
            id: 'write',
            kind: 'write',
            mode: 'upsert',
            target: 'collection:pi',
            recordId: { kind: 'text', value: 'A-LTH-01.State' },
            record: { kind: 'field', step: 'read', path: '' },
            fields: [{ key: 'payload', value: { kind: 'field', step: 'read', path: 'data' } }],
          },
        ],
      },
    },
  });
  const rows = extractFlowTags({
    sources: [
      { id: 10, name: 'PI', protocol: 'http-api' },
      { id: 11, name: 'QC2000', protocol: 'file-read' },
    ],
    resources: [
      { id: 'pi', kind: 'collection', name: 'PI snapshot', hasSamples: true },
      { id: 'qc', kind: 'collection', name: 'QC archive', hasSamples: false },
      { id: 'samples', kind: 'collection', name: 'Samples', hasSamples: true },
    ],
    streams: [
      {
        id: 1,
        name: 'PI',
        activeVersion: 1,
        status: 'enabled',
        recordBindings,
        active: {
          sources: [{ id: '10', resources: [piRef] }],
          topics: [{ access: 'write', collectionId: 'pi' }],
        },
      },
      {
        id: 2,
        name: 'QC',
        activeVersion: 1,
        status: 'enabled',
        active: {
          sources: [{ id: '11', resources: qcRefs }],
          topics: [{ access: 'write', collectionId: 'qc' }],
        },
      },
      {
        id: 3,
        name: 'Sampling PI',
        activeVersion: 1,
        status: 'enabled',
        recordBindings,
        active: {
          sources: [{ id: '10', resources: [piRef] }],
          topics: [
            { access: 'read', collectionId: 'pi' },
            { access: 'write', collectionId: 'samples' },
          ],
        },
      },
    ],
  });
  const pi = rows.find((row) => row.streamId === 1);
  assert.equal(pi.sampled, false);
  assert.equal(pi.recordId, 'A-LTH-01.State');
  assert.equal(pi.recordField, 'payload');
  const payload = { Value: { Name: 'RUN' } };
  const value = matchCollectionRecordsToTags([pi], 'pi', [
    { id: piRef, data: { current: 'unrelated' } },
    { id: 'A-LTH-01.State', data: { payload } },
  ]);
  assert.deepEqual(value[pi.key].value, payload);
  for (const archive of rows.filter((row) => row.streamId === 2)) {
    assert.equal(tagDataMode(archive), 'records');
    assert.equal(archive.targetCollectionId, 'qc');
    assert.equal(archive.recordId, undefined);
  }
  const sampled = rows.find((row) => row.streamId === 3);
  assert.equal(sampled.sampled, true);
  assert.equal(sampled.targetCollectionId, 'samples');
  assert.equal(sampled.recordId, undefined);
});

test('a manifest with no unique output or unavailable metadata does not enable data queries', () => {
  const resources = [
    { id: 'records', kind: 'collection', hasSamples: false },
    { id: 'samples', kind: 'collection', hasSamples: true },
  ];
  const sources = [{ id: 9, name: 'Custom source', protocol: 'edge-sql' }];
  const cases = [
    { topics: [{ access: 'read', collectionId: 'records' }] },
    { topics: [{ collectionId: 'records' }, { collectionId: 'samples' }] },
    { topics: [{ collectionId: 'records' }, { collectionId: 'cloud', location: 'cloud' }] },
    { topics: [{ collectionId: 'unavailable' }] },
    {
      topics: [{ topicId: 'view' }],
      collectionFlow: { sourceIds: ['9'], collectionIds: ['records'] },
      mode: 'records',
    },
  ];
  for (const { topics, collectionFlow, mode } of cases) {
    const [row] = extractFlowTags({
      sources,
      resources,
      streams: [
        {
          id: 1,
          activeVersion: 1,
          collectionFlow,
          active: { sources: [{ id: '9', resources: ['sql:readings'] }], topics },
        },
      ],
    });
    assert.equal(tagDataMode(row), mode);
  }
});

test('tag table routing honors both the output mode and the target schema for any protocol', () => {
  const sources = [{ id: 9, name: 'Device', protocol: 's7' }];
  for (const [storageMode, hasSamples, expected] of [
    ['record', true, 'records'],
    ['sample', true, 'samples'],
    ['sample', false, 'records'],
    ['record', undefined, undefined],
  ]) {
    const [row] = extractFlowTags({
      sources,
      resources: [{ id: 'target', kind: 'collection', hasSamples }],
      streams: [
        {
          id: 1,
          activeVersion: 1,
          extensions: {
            tagTable: {
              version: 1,
              sourceId: 9,
              protocol: 's7',
              storageMode,
              targetCollectionId: 'target',
              tags: [{ id: 'reading', tagCode: 'reading', resourceRef: 's7:reading', enabled: true }],
            },
          },
        },
      ],
    });
    assert.equal(tagDataMode(row), expected);
  }
});

test('extractFlowTags unifies multi-protocol tag tables, writeback targets, generic streams, and live MQTT topics', () => {
  const data = {
    sources: [
      { id: 10, name: 'QA S7 PLC', protocol: 's7', health: 'healthy', role: 'client', category: 'industrial' },
      { id: 11, name: 'QA OPC UA', protocol: 'opcua', health: 'healthy', role: 'client', category: 'industrial' },
      { id: 12, name: 'Plant Broker', protocol: 'mqtt', health: 'healthy', role: 'server', category: 'industrial' },
    ],
    resources: [
      { id: 'col-1', kind: 'collection', name: 'QA S7 Stream Tags' },
      { id: 'col-2', kind: 'collection', name: 'Line1 Telemetry' },
    ],
    streams: [
      {
        id: 101,
        name: 'S7 Tag Table Stream',
        status: 'draft',
        activeVersion: 0,
        editable: true,
        draft: {
          sources: [{ id: '10', resources: ['s7:temp', 's7:setpoint'] }],
          topics: [{ collectionId: 'col-1', access: 'write' }],
          entries: [],
        },
        extensions: {
          tagTable: {
            version: 1,
            sourceId: 10,
            revision: 1,
            protocol: 's7',
            pollIntervalMs: 1000,
            targetCollectionId: 'col-1',
            tags: [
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
              {
                id: 't3',
                enabled: false,
                tagCode: 'disabled_tag',
                name: 'Disabled',
                resourceRef: 's7:disabled_tag',
                dataType: 'number',
              },
            ],
          },
        },
      },
      {
        id: 102,
        name: 'OPC UA Valve Writeback',
        status: 'enabled',
        activeVersion: 1,
        editable: true,
        active: {
          sources: [{ id: '11', resources: ['opcua:ns=2;s=Tank.ValveOpen'] }],
          topics: [],
          entries: [],
        },
        extensions: {
          writeback: {
            version: 1,
            sourceId: 11,
            revision: 1,
            protocol: 'opcua',
            transport: 'opcua-node',
            entryId: 'writeback',
            verifyReadback: true,
            requireConfirm: true,
            requireReason: false,
            targets: [
              {
                id: 'valve_open',
                resourceRef: 'opcua:ns=2;s=Tank.ValveOpen',
                label: 'ValveOpen',
                valueKind: 'boolean',
                defaultValue: true,
                allowOverride: true,
              },
            ],
          },
        },
      },
    ],
  };

  const rows = extractFlowTags(data, [
    { path: 'factory/line1/plc1/temp', payload: '{"v":24.6}', sourceId: '12', sourceName: 'Plant Broker' },
  ]);

  assert.equal(rows.length, 4);
  assert.equal(rows[0].tagCode, 'temp');
  assert.equal(rows[0].address, 'DB1.0 (float32)');
  assert.equal(rows[0].scale, 0.1);
  assert.equal(rows[0].streamState, 'draft');
  assert.equal(rows[0].targetTableName, 'QA S7 Stream Tags');

  assert.equal(rows[1].tagCode, 'setpoint');
  assert.equal(rows[1].writable, true);
  assert.equal(rows[1].pointAcquisition.points[0].id, 'setpoint');
  assert.equal(rows[1].pointAcquisition.points[0].dbNumber, 1);

  assert.equal(rows[2].direction, 'writeback');
  assert.equal(rows[2].protocol, 'opcua');
  assert.equal(rows[2].writable, true);
  assert.equal(rows[2].streamState, 'active');
  assert.equal(rows[2].writebackStreamId, 102);

  assert.equal(rows[3].direction, 'topic');
  assert.equal(rows[3].protocol, 'mqtt');
  assert.equal(rows[3].latestPayload, '{"v":24.6}');

  const csv = exportFlowTagsCsv(rows);
  assert.match(csv, /Boiler Temp,s7,QA S7 PLC,DB1\.0 \(float32\)/);
  assert.match(csv, /factory\/line1\/plc1\/temp/);
});

test('flow-tag-values matches UNS collection records, writeback preview snapshots, and MQTT topics', () => {
  const rows = [
    {
      key: 'stream:1:tag:temp',
      tagCode: 'temp',
      name: 'Boiler Temp',
      protocol: 's7',
      sourceId: 10,
      sourceName: 'QA S7',
      resourceRef: 's7:temp',
      address: 'DB1.0 (float32)',
      dataType: 'number',
      unit: '°C',
      writable: false,
      direction: 'collect',
      streamId: 1,
      streamState: 'active',
      targetCollectionId: 'col-1',
    },
    {
      key: 'stream:2:opcua:ns=1;s=Line1.Temperature',
      tagCode: 'ns=1;s=Line1.Temperature',
      name: 'Temperature',
      protocol: 'opcua',
      sourceId: 11,
      sourceName: 'QA OPC UA',
      resourceRef: 'opcua:ns=1;s=Line1.Temperature',
      address: 'ns=1;s=Line1.Temperature',
      dataType: 'number',
      writable: false,
      direction: 'collect',
      streamId: 2,
      streamState: 'active',
      targetCollectionId: 'col-1',
    },
    {
      key: 'stream:3:writeback:Setpoint',
      tagCode: 'Setpoint',
      name: 'Setpoint',
      protocol: 'opcua',
      sourceId: 11,
      sourceName: 'QA OPC UA',
      resourceRef: 'opcua:ns=1;s=Line2.Control.Setpoint',
      address: 'ns=1;s=Line2.Control.Setpoint',
      dataType: 'number',
      unit: '°C',
      writable: true,
      direction: 'writeback',
      streamId: 3,
      streamState: 'active',
      writebackStreamId: 3,
    },
    {
      key: 'mqtt-topic:12:factory/line1/temp',
      tagCode: 'temp',
      name: 'factory/line1/temp',
      protocol: 'mqtt',
      sourceId: 12,
      sourceName: 'Broker',
      resourceRef: 'mqtt:factory/line1/temp',
      address: 'factory/line1/temp',
      dataType: 'json',
      writable: true,
      direction: 'topic',
      streamState: 'live',
      latestPayload: '{"value":24.65}',
    },
  ];

  const fromRecords = matchCollectionRecordsToTags(rows, 'col-1', [
    {
      id: 'temp',
      updatedAt: 1700000000000,
      data: { current: { value: 78.25 }, quality: 'Good', unit: '°C' },
    },
    {
      id: 'line1-temp-rec',
      sourceTime: 1700000005000,
      data: { nodeId: 'ns=1;s=Line1.Temperature', current: { value: 41.2 }, quality: 'BadSensorFailure' },
    },
  ]);

  assert.equal(fromRecords['stream:1:tag:temp'].value, 78.25);
  assert.equal(fromRecords['stream:1:tag:temp'].tone, 'good');
  assert.equal(fromRecords['stream:2:opcua:ns=1;s=Line1.Temperature'].value, 41.2);
  assert.equal(fromRecords['stream:2:opcua:ns=1;s=Line1.Temperature'].tone, 'bad');

  const fromPreview = matchWritebackSnapshotToTags(
    rows,
    3,
    new Map([['Setpoint', 'opcua:ns=1;s=Line2.Control.Setpoint']]),
    { Setpoint: { ok: true, value: 68.5, statusCode: 'Good' } },
    1700000010000
  );
  assert.equal(fromPreview['stream:3:writeback:Setpoint'].value, 68.5);
  assert.equal(fromPreview['stream:3:writeback:Setpoint'].tone, 'good');

  const topicVal = extractTopicLiveValue(rows[3]);
  assert.deepEqual(topicVal.value, { value: 24.65 });
  assert.equal(topicVal.source, 'topic');

  assert.equal(classifyQualityTone('Good'), 'good');
  assert.equal(classifyQualityTone('BadNotConnected'), 'bad');
  assert.equal(classifyQualityTone('UncertainLastUsableValue'), 'uncertain');
  assert.equal(formatTagValue(68.5000001), '68.5');
  assert.equal(formatTagValue(true), 'true');
  assert.equal(formatTagValue(undefined), '—');

  const csvWithValues = exportFlowTagsCsv(rows, { ...fromRecords, ...fromPreview });
  assert.match(csvWithValues, /,78\.25,Good,/);
  assert.match(csvWithValues, /,68\.5,Good,/);

  assert.deepEqual(formatTagPrimaryLabel({ tagCode: 'temp', name: 'Boiler Temp' }), {
    primary: 'Boiler Temp',
    secondaryCode: 'temp',
  });
  assert.deepEqual(formatTagPrimaryLabel({ tagCode: 'ns=1;s=Line1.Temperature', name: 'ns=1;s=Line1.Temperature' }), {
    primary: 'Line1.Temperature',
  });
});

test('matches Edge point values against the Edge Collection while keeping the Center replica link', () => {
  const local = {
    key: 'local-temp',
    tagCode: 'temp',
    resourceRef: 'mqtt:iot/sensor-a/telemetry',
    address: 'iot/sensor-a/telemetry',
    targetCollectionId: 'local-collection',
  };
  const edge = {
    ...local,
    key: 'edge-temp',
    targetCollectionId: 'center-replica',
    edgeCollectionId: 'edge-collection',
    sampled: true,
  };
  const records = [{ id: 'temp', data: { value: 23 } }];
  const tags = [local, edge];

  const centerValues = matchCollectionRecordsToTags(tags, 'center-replica', records);
  assert.deepEqual(Object.keys(centerValues), [edge.key]);
  assert.equal(centerValues[edge.key].recordId, 'temp');

  const localValues = matchCollectionRecordsToTags(tags, 'local-collection', records);
  assert.deepEqual(Object.keys(localValues), [local.key]);
  assert.equal(localValues[local.key].value, 23);

  const edgeValues = matchCollectionRecordsToTags(tags, 'edge-collection', records);
  assert.deepEqual(Object.keys(edgeValues), [edge.key]);
  assert.equal(edgeValues[edge.key].recordId, 'temp');
  applyLatestTagSamples(edgeValues, [{ recordId: 'temp', sample: { time: 25, data: { value: 24 }, quality: 'Good' } }]);
  assert.equal(edgeValues[edge.key].value, 24);
  assert.equal(edge.targetCollectionId, 'center-replica');
});

test('时序点位只展示最近 Sample，显式 Record 字段保留原值', async () => {
  const base = {
    key: 'point',
    tagCode: 'temp',
    resourceRef: 's7:temp',
    address: 'T',
    targetCollectionId: 'line',
    sampled: true,
  };
  const record = {
    id: 'temp',
    updatedAt: 10,
    data: { unit: '°C', current: { value: 99 }, quality: 'Good', business: 3 },
  };
  const rows = matchCollectionRecordsToTags(
    [base, { ...base, key: 'manual', sampled: false, recordField: 'business' }],
    'line',
    [record]
  );
  assert.equal(rows.manual.value, 3);
  assert.equal(rows.point.recordId, 'temp');
  assert.equal(rows.point.value, undefined);
  assert.equal(rows.point.updatedAt, undefined);
  assert.equal(rows.point.source, 'sample');
  applyLatestTagSamples(rows, [
    { recordId: 'temp', sample: { time: 25, data: { value: false }, quality: 'GoodLocalOverride' } },
  ]);
  assert.equal(rows.point.value, false);
  assert.equal(rows.point.unit, '°C');
  assert.equal(rows.point.updatedAt, 25);
  assert.equal(rows.point.quality, 'GoodLocalOverride');
  applyLatestTagSamples(rows, [{ recordId: 'temp', sample: { time: 32, data: {}, quality: 'BadNoCommunication' } }]);
  assert.equal(rows.point.value, undefined);
  assert.equal(rows.point.tone, 'bad');
  assert.equal(rows.point.updatedAt, 32);
  assert.equal(rows.manual.value, 3);
  const stable = await opcuaRecordId(7, '["urn:test","s=Temp"]');
  assert.equal(stable, '4eecb735bccb45028842b883a6aca7035650c9971a486472a99853c1c3b7404c');
});

test('keeps the complete root of a long MQTT object or array for inspection', () => {
  const data = { sources: [], resources: [], streams: [] };
  const nested = { value: [{ padding: '温'.repeat(5000) }, { tail: false }], meta: { quality: null } };
  for (const expected of [nested, [nested, []]]) {
    const payload = JSON.stringify(expected);
    const [row] = extractFlowTags(data, [{ path: 'qa/json', sourceId: '1', payload }]);
    assert.equal(row.latestPayload, payload);
    assert.deepEqual(extractTopicLiveValue(row).value, expected);
  }
});

test('resolveTagDiagnostic surfaces engineer root causes in priority order', () => {
  const baseRow = {
    direction: 'collect',
    streamState: 'active',
    sourceName: 'Line1 PLC',
    sourceHealth: 'healthy',
  };

  const badQual = resolveTagDiagnostic(baseRow, {
    value: undefined,
    tone: 'bad',
    quality: 'BadNodeIdUnknown',
    error: 'Node not found on server',
    source: 'preview',
  });
  assert.equal(badQual.code, 'bad-quality');
  assert.equal(badQual.tone, 'bad');
  assert.equal(badQual.detail, 'BadNodeIdUnknown · Node not found on server');
  assert.equal(badQual.action, 'source');

  const offline = resolveTagDiagnostic({
    ...baseRow,
    sourceHealth: 'unhealthy',
    sourceHealthMessage: 'dial tcp 10.0.0.12:102: connection refused',
  });
  assert.equal(offline.code, 'source-unhealthy');
  assert.equal(offline.tone, 'bad');
  assert.equal(offline.detail, 'dial tcp 10.0.0.12:102: connection refused');
  assert.equal(offline.action, 'source');

  const disabled = resolveTagDiagnostic({
    ...baseRow,
    streamState: 'disabled',
    sourceHealth: 'unhealthy',
    sourceHealthMessage: 'connection refused',
  });
  assert.equal(disabled.code, 'stream-disabled');
  assert.equal(disabled.tone, 'muted');
  assert.equal(disabled.action, 'stream');
  assert.equal(tagDiagnosticFilterBucket(disabled), 'disabled');

  const draft = resolveTagDiagnostic({
    ...baseRow,
    streamState: 'draft',
    sourceHealth: 'unhealthy',
  });
  assert.equal(draft.code, 'draft');
  assert.equal(tagDiagnosticFilterBucket(draft), 'draft');

  const uncertain = resolveTagDiagnostic(baseRow, {
    value: 185.6,
    tone: 'uncertain',
    quality: 'uncertain',
    updatedAt: 1700000001000,
    source: 'sample',
  });
  assert.equal(uncertain.code, 'uncertain');
  assert.equal(uncertain.detail, undefined);
  assert.equal(uncertain.updatedAt, 1700000001000);
  assert.equal(tagDiagnosticFilterBucket(uncertain), 'warning');

  const healthy = resolveTagDiagnostic(baseRow, {
    value: 42.5,
    tone: 'good',
    quality: 'Good',
    updatedAt: 1700000000000,
    source: 'sample',
  });
  assert.equal(healthy.code, 'good');
  assert.equal(healthy.tone, 'good');
  assert.equal(healthy.updatedAt, 1700000000000);
  assert.equal(tagDiagnosticFilterBucket(healthy), 'healthy');
  assert.equal(tagDiagnosticFilterBucket(offline), 'issue');
});

test('OPC UA non-good sample replaces the last value and retains the per-point reason', () => {
  const row = { direction: 'collect', streamState: 'enabled', sourceHealth: 'healthy' };
  const values = { point: { source: 'sample', recordId: 'p', value: 32, tone: 'good' } };
  for (const [code, tone] of [
    ['BadSensorFailure', 'bad'],
    ['UncertainSensorNotAccurate', 'warn'],
    ['VendorQuality', 'warn'],
    ['GoodClamped', 'good'],
  ]) {
    applyLatestTagSamples(values, [
      { recordId: 'p', sample: { data: tone === 'good' ? { numberValue: 12 } : {}, quality: code, time: 42 } },
    ]);
    const reason = resolveTagDiagnostic(row, values.point);
    assert.equal(reason.detail, code);
    assert.equal(reason.tone, tone);
    assert.equal(values.point.value, tone === 'good' ? 12 : undefined);
  }
});

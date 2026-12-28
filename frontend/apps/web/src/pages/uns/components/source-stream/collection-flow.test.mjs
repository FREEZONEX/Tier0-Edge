import test from 'node:test';
import { readFileSync } from 'node:fs';
import { resolveProtocolAdapter } from './protocol-adapters.ts';
import assert from 'node:assert/strict';
import {
  applyColumnMappings,
  applyDetectedMapping,
  buildColumnMappings,
  buildPlannedSchemaFromMappings,
  buildWritePreview,
  canLiveFetchCollection,
  collectionStepReady,
  collectionWriteAction,
  defaultSamplePayload,
  detectCollectionMapping,
  missingRequiredTargetColumns,
  readInfluxQueryText,
  suggestTargetColumnName,
  updateInfluxQueryAction,
  webhookCurlExample,
  webhookPreviewUrl,
  withCollectionTarget,
} from './collection-flow.ts';
import { initialCollectionWorkflow } from './workflow-initial.ts';
import {
  compileWorkflow,
  newWorkflow,
  newWorkflowAction,
  readWorkflow,
  withWorkflow,
  workflowIssues,
  workflowThrough,
} from './program-workflow.ts';

function makeSource(overrides) {
  return {
    id: 42,
    name: 'Test Source',
    protocol: 'http-api',
    revision: 1,
    configRevision: 1,
    health: 'healthy',
    healthMessage: '',
    resources: [],
    document: {
      name: 'Test Source',
      description: '',
      protocol: 'http-api',
      role: 'client',
      endpoint: 'https://api.example.com',
      runtimeLocation: 'local',
      http: { authentication: 'none' },
    },
    lastDataAt: 0,
    checkedAt: 0,
    createdAt: 0,
    updatedAt: 0,
    ...overrides,
  };
}

test('SQL steps on the same connection bind independent statements to the Stream revision', () => {
  const source = makeSource({ protocol: 'edge-sql', document: { endpoint: 'postgresql://db:5432/plant', sql: {} } });
  const document = initialCollectionWorkflow(source);
  const workflow = readWorkflow(document);
  const read = workflow.actions[0];
  const step = (id, statement) => ({ ...read, id, source: { ...read.source, resource: 'sql:' + id, statement } });
  workflow.actions = [step('first', 'SELECT 1 AS value'), step('second', 'SELECT 2 AS value')];
  const saved = withWorkflow(document, workflow);
  assert.deepEqual(saved.sourceBindings, [
    {
      sourceId: String(source.id),
      configRevision: 1,
      acquisition: { queries: { first: 'SELECT 1 AS value', second: 'SELECT 2 AS value' } },
    },
  ]);
  const firstOnly = withWorkflow(saved, workflowThrough(readWorkflow(saved), 'first'));
  assert.deepEqual(firstOnly.sourceBindings[0].acquisition.queries, { first: 'SELECT 1 AS value' });
  assert.deepEqual(source.document.sql, {});
});

test('HTTP Client GET supports live fetch, auto-detects list & identity, and applies mapping cleanly', () => {
  const source = makeSource();
  const doc = { ...initialCollectionWorkflow(source), name: 'Orders Sync' };
  const workflow = readWorkflow(doc);
  assert.ok(workflow);
  assert.equal(canLiveFetchCollection(source, workflow), true);
  assert.equal(collectionStepReady(doc, workflow, 0), true);
  assert.equal(collectionStepReady(doc, workflow, 1), false, 'target UNS collection not selected yet');

  const detected = detectCollectionMapping({
    status: 'ok',
    data: {
      orders: [
        { orderId: 'ORD-1', qty: 12, status: 'open' },
        { orderId: 'ORD-2', qty: 8, status: 'done' },
      ],
    },
  });
  assert.ok(detected);
  assert.equal(detected.mode, 'list');
  assert.equal(detected.recordPath, 'data.orders');
  assert.equal(detected.identityPath, 'orderId');
  assert.equal(detected.recordCount, 2);

  const mapped = applyDetectedMapping(workflow, detected);
  const writeStep = mapped.actions.find((a) => a.kind === 'write');
  assert.equal(writeStep?.each?.records.kind, 'field');
  assert.equal(writeStep?.each?.records.path, 'data.orders');
  assert.equal(writeStep?.each?.identityPath, 'orderId');

  // Once a target UNS collection is picked, Step 1 becomes ready.
  const readyWorkflow = {
    ...mapped,
    actions: mapped.actions.map((a) => (a.kind === 'write' ? { ...a, target: 'collection:orders_table' } : a)),
  };
  assert.equal(collectionStepReady(doc, readyWorkflow, 1), true);

  // POST disables live fetch (safe GET/HEAD guardrail).
  const postWorkflow = {
    ...mapped,
    actions: mapped.actions.map((a) => (a.kind === 'source' ? { ...a, method: 'POST' } : a)),
  };
  assert.equal(canLiveFetchCollection(source, postWorkflow), false);
});

test('Edge SQL PostgreSQL supports live fetch while SQL Server falls back to sample JSON', () => {
  const pgSource = makeSource({
    protocol: 'edge-sql',
    resources: [{ id: 'sql:orders', name: 'orders', models: ['request-reply'] }],
    document: {
      name: 'PG DB',
      description: '',
      protocol: 'edge-sql',
      endpoint: 'postgresql://db.local:5432/mes',
      runtimeLocation: 'local',
      sql: { queries: { orders: 'SELECT id, qty FROM orders' } },
    },
  });
  const pgDoc = { ...initialCollectionWorkflow(pgSource), name: 'PG Orders' };
  const pgWf = readWorkflow(pgDoc);
  assert.ok(pgWf);
  const withRes = {
    ...pgWf,
    actions: pgWf.actions.map((a) =>
      a.kind === 'source' ? { ...a, source: { id: '42', name: 'PG DB', resource: 'sql:orders' } } : a
    ),
  };
  assert.equal(canLiveFetchCollection(pgSource, withRes), true);

  const mssqlSource = makeSource({
    protocol: 'edge-sql',
    document: {
      name: 'MSSQL DB',
      description: '',
      protocol: 'edge-sql',
      endpoint: 'sqlserver://db.local:1433/mes',
      runtimeLocation: 'local',
      sql: { queries: { orders: 'SELECT id FROM orders' } },
    },
  });
  assert.equal(canLiveFetchCollection(mssqlSource, withRes), false);
});

test('HTTP Server webhook URL preview and USB HID / File Read initial defaults work out of the box', () => {
  const webhookSource = makeSource({
    protocol: 'http-api',
    httpServer: { port: 9100, state: 'listening', url: 'http://127.0.0.1:9100/hooks/' },
    document: {
      name: 'MES Webhook',
      description: '',
      protocol: 'http-api',
      role: 'server',
      endpoint: 'http://managed',
      runtimeLocation: 'local',
      http: { authentication: 'bearer', anonymous: false, port: 9100 },
    },
  });
  assert.equal(webhookPreviewUrl(webhookSource, '/events/order'), 'http://127.0.0.1:9100/hooks/events/order');
  assert.equal(webhookPreviewUrl(webhookSource, 'events/order'), 'http://127.0.0.1:9100/hooks/events/order');

  const hidSource = makeSource({
    protocol: 'usb-hid',
    document: {
      name: 'Barcode Scanner',
      description: '',
      protocol: 'usb-hid',
      endpoint: 'usb-hid://dev-1',
      runtimeLocation: 'local',
    },
  });
  const hidDoc = { ...initialCollectionWorkflow(hidSource), name: 'Scanner Input' };
  const hidWf = readWorkflow(hidDoc);
  assert.ok(hidWf);
  const hidWrite = hidWf.actions.find((a) => a.kind === 'write');
  assert.equal(hidWrite?.recordId.kind, 'field');
  assert.equal(hidWrite?.recordId.path, 'text');
  assert.equal(collectionStepReady(hidDoc, hidWf, 0), true);

  const fileSource = makeSource({
    protocol: 'file-read',
    document: {
      name: 'QC Files',
      description: '',
      protocol: 'file-read',
      endpoint: 'https://files.example.com',
      runtimeLocation: 'local',
      file: { resources: [{ id: 'f1', path: 'qc.csv' }] },
    },
  });
  const fileDoc = { ...initialCollectionWorkflow(fileSource), name: 'QC Import' };
  const fileWf = readWorkflow(fileDoc);
  const fileWrite = fileWf?.actions.find((a) => a.kind === 'write');
  assert.equal(fileWrite?.each?.identityPath, 'businessKey');
  assert.doesNotThrow(() => JSON.parse(defaultSamplePayload(fileSource)));
  assert.doesNotThrow(() => JSON.parse(defaultSamplePayload(hidSource)));
});

test('InfluxDB excludes generic HTTP writeback and pre-fills query endpoint; OPC UA Server pre-selects declared server node', async () => {
  const { resolveProtocolAdapter } = await import('./protocol-adapters.ts');
  const influx18 = makeSource({
    name: 'QA InfluxDB',
    document: {
      name: 'QA InfluxDB',
      description: '',
      protocol: 'http-api',
      role: 'client',
      endpoint: 'http://127.0.0.1:8086',
      runtimeLocation: 'local',
      http: { authentication: 'none' },
      extensions: { influxdb18: { database: 'factory_metrics' } },
    },
  });
  assert.equal(resolveProtocolAdapter(influx18).capabilities.writeback, false);
  const influxWf = readWorkflow(initialCollectionWorkflow(influx18));
  const influxRead = influxWf?.actions.find((a) => a.kind === 'source');
  assert.equal(influxRead?.method, 'GET');
  assert.equal(influxRead?.path, '/query');
  assert.deepEqual(influxRead?.query?.[0], { key: 'db', value: 'factory_metrics' });
  assert.equal(readInfluxQueryText(influx18, influxRead), 'SELECT * FROM /.*/ LIMIT 20');
  const updatedInflux = updateInfluxQueryAction(influx18, influxRead, 'SELECT temp FROM cnc LIMIT 5');
  assert.equal(readInfluxQueryText(influx18, updatedInflux), 'SELECT temp FROM cnc LIMIT 5');
  assert.ok(
    webhookCurlExample(makeSource({ protocol: 'http-api', document: { role: 'server' } }), 'POST', '/ingress').includes(
      'curl -X POST'
    )
  );

  const opcuaServer = makeSource({
    name: 'QA OPC UA Server',
    protocol: 'opcua',
    document: {
      name: 'QA OPC UA Server',
      description: '',
      protocol: 'opcua',
      role: 'server',
      endpoint: 'opc.tcp://managed',
      runtimeLocation: 'local',
      opcua: {
        securityMode: 'None',
        securityPolicy: 'None',
        serverNodes: [
          {
            id: 'line_setpoint',
            name: 'LineSetpoint',
            nodeClass: 'Variable',
            dataType: 'Double',
            direction: 'bidirectional',
          },
        ],
      },
    },
  });
  const serverDoc = { ...initialCollectionWorkflow(opcuaServer), name: 'Server Watch' };
  const serverWf = readWorkflow(serverDoc);
  assert.equal(serverWf?.trigger.kind, 'source-event');
  assert.equal(serverWf?.trigger.source?.resource, 'opcua:line_setpoint');
  assert.equal(collectionStepReady(serverDoc, serverWf, 0), true);
});

test('Auto-create UNS table mode validates Step 2 without a pre-existing target and binds created collection ID', () => {
  const source = makeSource();
  const doc = { ...initialCollectionWorkflow(source), name: 'Auto Create Orders' };
  const workflow = readWorkflow(doc);
  assert.ok(workflow);
  assert.equal(collectionStepReady(doc, workflow, 1, false), false, 'requires existing table when not auto-creating');
  assert.equal(collectionStepReady(doc, workflow, 1, true), true, 'ready when auto-create table is planned');

  const missingKey = {
    ...workflow,
    actions: workflow.actions.map((a) =>
      a.kind === 'write' ? { ...a, recordId: { kind: 'field', step: 'read', path: '' }, each: undefined } : a
    ),
  };
  assert.equal(collectionStepReady(doc, missingKey, 1, true), false, 'still requires non-empty primary key');

  const bound = withCollectionTarget(workflow, 'col-auto-1');
  const writeStep = bound.actions.find((a) => a.kind === 'write');
  assert.equal(writeStep?.target, 'collection:col-auto-1');
  assert.equal(collectionStepReady(doc, bound, 1, false), true);
});

test('Nested payload detection, column renaming, fieldMap compilation, schema building, and write preview work end-to-end', async () => {
  const source = makeSource();
  const doc = { ...initialCollectionWorkflow(source), name: 'Telemetry Map' };
  const baseWf = withCollectionTarget(readWorkflow(doc), 'col-telemetry');
  const payload = {
    meta: { host: 'gw-1' },
    items: [
      { id: 101, machine_code: 'CNC-01', metrics: { temp: 64.2, pressure: 4.8 }, raw: { debug: true } },
      { id: 102, machine_code: 'CNC-02', metrics: { temp: 61.5, pressure: 4.5 }, raw: { debug: false } },
    ],
  };

  const detected = detectCollectionMapping(payload);
  assert.ok(detected);
  assert.equal(detected.recordPath, 'items');
  assert.ok(detected.nestedFieldInfos.some((item) => item.key === 'metrics.temp'));

  const mappedWf = applyDetectedMapping(baseWf, detected);
  const initialRows = buildColumnMappings(detected, collectionWriteAction(mappedWf));
  assert.equal(initialRows.length, 4);

  // Rename machine_code -> machineCode, exclude raw, and add nested metrics.temp -> temperature
  const editedRows = [
    ...initialRows.map((row) =>
      row.sourcePath === 'machine_code'
        ? { ...row, targetKey: 'machineCode' }
        : row.sourcePath === 'raw' || row.sourcePath === 'metrics'
          ? { ...row, included: false }
          : row
    ),
    {
      sourcePath: 'metrics.temp',
      targetKey: suggestTargetColumnName('metrics.temp'),
      type: 'number',
      sampleValue: 64.2,
      included: true,
      nested: true,
    },
  ];

  const updatedWf = applyColumnMappings(mappedWf, detected, editedRows);
  assert.deepEqual(workflowIssues(updatedWf), []);
  const writeStep = collectionWriteAction(updatedWf);
  assert.deepEqual(writeStep?.each?.fieldMap, [
    { key: 'id', path: 'id' },
    { key: 'machineCode', path: 'machine_code' },
    { key: 'metrics_temp', path: 'metrics.temp' },
  ]);

  // Round-trip persistence through withWorkflow / readWorkflow
  const compiledDoc = withWorkflow(doc, updatedWf);
  const reloadedWf = readWorkflow(compiledDoc);
  assert.ok(reloadedWf);
  assert.deepEqual(collectionWriteAction(reloadedWf)?.each?.fieldMap, writeStep?.each?.fieldMap);

  // Execute compiled script in-process to verify fieldMap runtime extraction
  const writes = [];
  let timerHandler;
  const mod = { exports: null };
  new Function('module', compiledDoc.script)(mod);
  mod.exports({
    sources: {
      use: () => ({
        request: async () => ({ status: 200, data: payload }),
      }),
    },
    uns: {
      use: () => ({
        write: async (item) => writes.push(item),
      }),
    },
    stream: {
      onTimer: (_cfg, fn) => {
        timerHandler = fn;
      },
    },
  });
  await timerHandler({ input: {}, dryRun: false });
  assert.equal(writes.length, 2);
  assert.equal(writes[0].recordId, '101');
  assert.deepEqual({ ...writes[0].record }, { id: 101, machineCode: 'CNC-01', metrics_temp: 64.2 });

  // Planned schema reflects renames, exclusions, and integer format
  const schema = buildPlannedSchemaFromMappings(editedRows);
  assert.deepEqual(schema?.properties, {
    id: { type: 'number', format: 'int32' },
    machineCode: { type: 'string' },
    metrics_temp: { type: 'number' },
  });

  // Missing required columns check for existing table
  assert.deepEqual(
    missingRequiredTargetColumns(editedRows, { type: 'object', required: ['id', 'line_id'], properties: {} }),
    ['line_id']
  );

  // Write preview matches runtime output
  const preview = buildWritePreview(detected.records[0], editedRows, 'id');
  assert.equal(preview?.missingIdentity, false);
  assert.equal(preview?.recordId, '101');
  assert.deepEqual(preview?.record, { id: 101, machineCode: 'CNC-01', metrics_temp: 64.2 });
});

test('all acquisition protocols expose the workflow with a Sample-only output', () => {
  const contract = JSON.parse(
    readFileSync(
      new URL(
        '../../../../../../../../backend/http/contracts/uns-v2/shared/source-stream-effective.json',
        import.meta.url
      )
    )
  );
  for (const protocol of contract.schemas.SourceDefinition.properties.protocol.enum) {
    const source = makeSource({ protocol, document: { protocol, role: 'client' } });
    assert.ok(resolveProtocolAdapter(source).availableIntents(source).includes('workflow'), protocol);
  }
});

test('Sample-only workflow preserves the existing identity in single and batch writes', async () => {
  const workflow = newWorkflow();
  const action = newWorkflowAction('write', 'output', 'trigger');
  Object.assign(action, { target: 'collection:telemetry', mode: 'sample' });
  workflow.actions.push(action);
  assert.ok(workflowIssues(workflow).some((issue) => issue.code === 'recordId'));
  action.recordId = { kind: 'text', value: 'conveyor' };
  action.fields = [{ key: 'belt_speed', value: { kind: 'field', step: 'trigger', path: 'speed' } }];
  action.time = { kind: 'json', value: '1234' };
  action.quality = { kind: 'text', value: 'good' };
  const document = withWorkflow({ name: 'Acquisition' }, workflow);
  assert.deepEqual(readWorkflow(document), workflow);
  const outputs = [];
  const run = async (input) => {
    const compiled = { exports: undefined };
    Function('module', compileWorkflow(workflow))(compiled);
    let handler;
    compiled.exports({
      uns: { use: () => ({ write: (value) => outputs.push(JSON.parse(JSON.stringify(value))) }) },
      stream: {
        onRequest: (_, callback) => {
          handler = callback;
        },
      },
    });
    await handler({ input });
  };
  await run({ speed: 45 });
  assert.deepEqual(outputs.pop(), { recordId: 'conveyor', sample: { belt_speed: 45 }, time: 1234, quality: 'good' });
  action.each = {
    records: { kind: 'field', step: 'trigger', path: '' },
    identityPath: 'id',
    fieldMap: [{ key: 'belt_speed', path: 'speed' }],
  };
  await run([
    { id: 'a', speed: 40 },
    { id: 'b', speed: 42 },
  ]);
  assert.deepEqual(outputs, [
    { recordId: 'a', sample: { belt_speed: 40 } },
    { recordId: 'b', sample: { belt_speed: 42 } },
  ]);
});

test('RTSP binds read-only camera events before discovery and writes only frame metadata', async () => {
  const source = makeSource({ protocol: 'rtsp', document: { protocol: 'rtsp', role: 'client' } });
  assert.deepEqual(resolveProtocolAdapter(source).availableIntents(source), ['workflow']);
  const workflow = readWorkflow(initialCollectionWorkflow(source, 'collection:frames'));
  assert.deepEqual(workflowIssues(workflow), []);
  assert.equal(workflow.trigger.kind, 'source-event');
  const outputs = [];
  let handler;
  const compiled = {};
  Function('module', compileWorkflow(workflow))(compiled);
  compiled.exports({
    sources: {
      use: (grant) => {
        assert.deepEqual(grant.resources, ['camera:events']);
        return grant;
      },
    },
    uns: { use: () => ({ write: (row) => outputs.push(row) }) },
    stream: {
      onMessage: (registration, callback) => {
        assert.deepEqual(registration.resourceRefs, ['camera:events']);
        assert.ok(!('qos' in registration));
        handler = callback;
      },
    },
  });
  for (const state of ['disconnected', 'recovered']) await handler({ input: { kind: 'status', state } });
  assert.deepEqual(outputs, []);
  const frame = {
    kind: 'frame',
    frameId: 'gate-1',
    captureMs: 1712345678000,
    mediaRef: 'camera:gate-1',
    width: 640,
    height: 480,
    bytes: 12345,
    reason: 'first',
  };
  await handler({ input: frame });
  assert.deepEqual(outputs, [{ recordId: frame.frameId, record: frame, mode: 'upsert' }]);
});

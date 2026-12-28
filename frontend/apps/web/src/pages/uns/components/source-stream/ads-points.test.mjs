import { test } from 'node:test';
import assert from 'node:assert/strict';
import { adsCandidate, adsTemplate, parseAdsCSV, exportAdsCsv, mergeAdsPoints } from './ads-points.ts';
import {
  adsTag,
  parseTagTableCsv,
  tagTableProgram,
  savedTagTable,
  tagTableIssues,
  initialTagTableSpec,
} from './tag-table-acquisition.ts';
import { resolveProtocolAdapter } from './protocol-adapters.ts';

test('ADS points are scoped to Stream acquisition and never seeded from the connection', () => {
  const source = {
    protocol: 'ads',
    id: '25',
    configRevision: 3,
    document: { industrial: { points: [{ id: 'legacy' }] } },
    resources: [],
  };
  const spec = initialTagTableSpec(source, 'collection-id');
  assert.equal(spec.tags.length, 0);
  assert.equal(resolveProtocolAdapter(source).capabilities.writeback, false);
  const points = parseAdsCSV(adsTemplate);
  spec.tags = points.map(adsTag);
  assert.deepEqual(tagTableIssues(spec), []);
  const doc = tagTableProgram({}, spec);
  assert.equal(doc.extensions.pointOutput.policy.mode, 'every');
  assert.equal(savedTagTable(doc).pointOutput.policy.mode, 'every');
  const legacy = tagTableProgram({}, { ...spec, pointOutput: undefined });
  assert.equal(savedTagTable(legacy).pointOutput, undefined);
  assert.deepEqual(doc.sources[0].resources, ['ads:temperature', 'ads:speed']);
  assert.deepEqual(doc.sources[0].acquisition, { pollIntervalMs: 1000, points });
  spec.tags[0].enabled = false;
  assert.deepEqual(tagTableProgram({}, spec).sources[0].acquisition.points, [points[1]]);
  spec.tags[1].writable = true;
  assert.ok(tagTableIssues(spec).length);
});
test('ADS symbols require known PLC types and exact width', () => {
  const item = { name: 'MAIN.alarm', metadata: { origin: 'symbol', dataType: 'BOOL', count: 1 } };
  assert.deepEqual(adsCandidate(item), { id: 'MAIN.alarm', address: 'symbol:MAIN.alarm', count: 1, dataType: 'BOOL' });
  for (const dataType of ['INT', 'ST_Recipe', ''])
    assert.equal(adsCandidate({ ...item, metadata: { ...item.metadata, dataType } }), undefined);
});
test('ADS CSV import is atomic, handles quoted names and rejects writes and oversized batches', () => {
  const csv = 'id,address,dataType,count\na,"symbol:MAIN.data[2,3]",UINT,2\nb,0x4020:8,STRING,81';
  const points = parseAdsCSV(csv);
  assert.deepEqual(parseAdsCSV(exportAdsCsv(points)), points);
  assert.throws(() => mergeAdsPoints(points, [points[0]]));
  assert.equal(points.length, 2);
  for (const bad of [
    csv.replace('UINT', 'UDINT'),
    csv.replace('count', 'writable'),
    csv.replace('0x4020:8', '0x4020:-1'),
    csv.replace('UINT', 'Hex'),
    csv.replace('b,', 'a,'),
  ])
    assert.throws(() => parseAdsCSV(bad));
  const rows = Array.from({ length: 513 }, (_, i) => 'p' + i + ',0x4020:' + i + ',BOOL');
  const parse = (n) => parseAdsCSV(['id,address,dataType', ...rows.slice(0, n)].join('\n'));
  assert.equal(parse(512).length, 512);
  assert.throws(() => parse(513));
});

test('ADS notification settings and encoded array members survive save and CSV', () => {
  const points = parseAdsCSV(
    'id,address,dataType,count\na,"symbol:MAIN.parts[-2,1].name",WSTRING,82\nb,symbol:MAIN.msg,STRING_LATIN1,41'
  );
  assert.deepEqual(parseAdsCSV(exportAdsCsv(points)), points);
  const spec = initialTagTableSpec({ protocol: 'ads', id: '25', configRevision: 1, resources: [] }, 'table');
  spec.adsMethod = 'subscribe';
  spec.tags = points.map(adsTag);
  assert.deepEqual(
    spec.tags.map((t) => t.dataType),
    ['string', 'string']
  );
  assert.deepEqual(tagTableIssues(spec), []);
  const doc = tagTableProgram({}, spec);
  assert.deepEqual(doc.sources[0].acquisition, { pollIntervalMs: 1000, method: 'subscribe', points });
  assert.equal(savedTagTable(doc).adsMethod, 'subscribe');
  assert.throws(() => parseAdsCSV('id,address,dataType,count\na,symbol:MAIN.a,WSTRING,3'));
  assert.ok(tagTableIssues({ ...spec, pollIntervalMs: 60001 }).length);
});

test('engineering CSV preserves settings without changing ADS wire points', () => {
  const p = { id: 'p512', address: 'symbol:MAIN.p512', dataType: 'DINT', count: 4 };
  const engineering = { name: '电机,转速', group: '装配线', unit: 'rpm', enabled: false, scale: 2, offset: -10 };
  const [row] = parseAdsCSV(exportAdsCsv([{ ...p, engineering }]));
  assert.deepEqual(row.engineering, engineering);
  assert.equal(adsTag(row).enabled, false);
  assert.throws(() => parseAdsCSV(exportAdsCsv([p, p])), { row: 3, field: 'id', message: 'duplicate' });
  assert.throws(() => parseAdsCSV(exportAdsCsv([{ ...p, count: 2 }])), { row: 2, field: 'dataType / count' });
});

test('single row workflow matches the shared tag create template and preserves explicit mapping', async () => {
  const { compileWorkflow, newWorkflow, matchesWorkflow } = await import('./program-workflow.ts');
  const { readFileSync } = await import('node:fs');
  const tags = initialTagTableSpec({ protocol: 'ads', id: '25', configRevision: 1, resources: [] }, '');
  tags.adsMethod = 'subscribe';
  tags.tags = parseAdsCSV(adsTemplate).map(adsTag);
  const target = '27068444-d79e-49af-a332-6dbbadac0398';
  const step = {
    id: 'step-a',
    kind: 'write',
    target: 'collection:' + target,
    mode: 'create',
    recordId: { kind: 'text', value: '' },
    record: { kind: 'field', step: 'trigger', path: '' },
  };
  const flow = newWorkflow();
  Object.assign(flow.trigger, {
    kind: 'source-event',
    tags,
    source: { id: '25', name: 'PLC', resource: '', configRevision: 1 },
  });
  flow.actions = [step];
  const script = compileWorkflow(flow);
  const template = readFileSync(
    new URL(
      '../../../../../../../../backend/internal/domain/sourcestream/standard_collectors/tag_create.js.tmpl',
      import.meta.url
    ),
    'utf8'
  )
    .trimEnd()
    .replace('{{action}}', '"step-a"')
    .replace('{{resources}}', '["ads:temperature","ads:speed"]')
    .replace('{{source}}', '"25"')
    .replace('{{output}}', 'api.uns.use({"collectionId":"' + target + '","access":"write"})');
  assert.equal(script, template);
  assert.equal(matchesWorkflow({ script }, flow), true);
  assert.equal(matchesWorkflow({ script: script + '\n' }, flow), false);
  for (const [protocol, address, prefix] of [
    ['modbus-tcp', 'holding-register:0:1', 'modbus'],
    ['s7', 'DB1.0:float32', 's7'],
    ['knxnet-ip', '1/2/3:1.001', 'knx'],
    ['bacnet-ip', '0:1:85', 'bacnet'],
  ]) {
    const points = initialTagTableSpec({ protocol, id: '25', configRevision: 1, resources: [] }, '');
    points.tags = parseTagTableCsv('temperature,Temperature,' + address, protocol);
    flow.trigger.tags = points;
    const compiled = compileWorkflow(flow);
    assert.equal(compiled, template.replace('["ads:temperature","ads:speed"]', '["' + prefix + ':temperature"]'));
    assert.equal(matchesWorkflow({ script: compiled }, flow), true);
  }
  flow.trigger.tags = tags;
  step.fields = [{ key: 'temperature', value: { kind: 'field', step: 'trigger', path: 'value' } }];
  assert.match(compileWorkflow(flow), /const workflow =/);
});

test('TwinCAT 2 global variables keep their leading dot in the address and have usable point IDs', () => {
  const candidate = adsCandidate({ name: '.DB3[1]', metadata: { origin: 'symbol', dataType: 'INT', count: 2 } });
  assert.equal(candidate.address, 'symbol:.DB3[1]');
  assert.deepEqual(mergeAdsPoints([], [candidate]), [candidate]);
  const csv = 'id,address,dataType,count\nx,symbol:.DB3[3],DINT,4';
  assert.equal(parseAdsCSV(csv)[0].address, 'symbol:.DB3[3]');
  for (const bad of ['..DB3', '.DB3.', '.DB3..a']) assert.throws(() => parseAdsCSV(csv.replace('.DB3[3]', bad)));
});

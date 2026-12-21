import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  describePoints,
  exportPointEntries,
  mergePointEntries,
  opcuaNodeIdTooLong,
  opcuaPointLimit,
  parseManualNodeIds,
  parsePointEntries,
  pointImportTemplateCsv,
} from './opcua-points.ts';

function point(nodeId, namespaceUri, name, type) {
  return { ref: 'opcua:' + nodeId, key: JSON.stringify([namespaceUri, nodeId.replace(/^ns=\d+;/, '')]), name, type };
}

const temperature = point('ns=2;s=Temperature', 'urn:line-a', 'Temperature', 'number');
const pump = point('ns=3;i=72', 'urn:line-b', 'Running', 'boolean');

test('legacy CSV and JSON resolve only against the selected Source and retain selections from other directories', () => {
  const entries = parsePointEntries(
    '\uFEFFnodeId,alias\r\nns=2;s=Temperature,炉温\r\nns=2;s=Temperature,炉温2\r\nns=9;i=1,未知'
  );
  assert.deepEqual(parsePointEntries('nodeId,alias,samplingInterval\nns=2;i=9'), [{ nodeId: 'ns=2;i=9' }]);
  const result = mergePointEntries(entries, [temperature], [pump]);
  assert.deepEqual(result, { points: [pump, { ...temperature, alias: '炉温2' }], rejected: ['ns=9;i=1'], matched: 1 });
  assert.deepEqual(parsePointEntries(JSON.stringify({ items: [pump.ref, { topic: temperature.ref, alias: 'T' }] })), [
    { nodeId: 'ns=3;i=72' },
    { nodeId: 'ns=2;s=Temperature', alias: 'T' },
  ]);
});

test('both export formats round-trip aliases and stable identities after namespace indices change', () => {
  const selected = [{ ...temperature, alias: 'Line "1",\nTemp' }, pump];
  const moved = { ...temperature, ref: 'opcua:ns=12;s=Temperature' };
  const different = point('ns=2;s=Temperature', 'urn:other', 'Other', 'string');
  for (const format of ['csv', 'json']) {
    const entries = parsePointEntries(exportPointEntries(selected, format));
    assert.deepEqual(mergePointEntries(entries, [different, moved, pump], []), {
      points: [{ ...moved, alias: selected[0].alias }, pump],
      matched: 2,
      rejected: [],
    });
    assert.deepEqual(mergePointEntries(entries, [different], []).points, []);
  }
});

test('unknown or ineligible IDs cannot supply their own namespace, type, or name', () => {
  const input = parsePointEntries('[{"nodeId":"ns=7;i=9","dataType":"number","name":"forged"}]');
  assert.deepEqual(mergePointEntries(input, [], [pump]), { points: [pump], rejected: ['ns=7;i=9'], matched: 0 });
});

test('rejects broken and empty point files without selecting a partial row', () => {
  for (const input of [
    '',
    'device,alias\nns=2;i=1,x',
    'nodeId,nodeId\nx,y',
    'nodeId,alias\n"unfinished',
    'nodeId,alias\nns=2;i=1,a,b',
    '[]',
    '[{"nodeId":null}]',
    '[{"nodeId":"x","alias":{}}]',
  ]) {
    assert.throws(() => parsePointEntries(input), undefined, input);
  }
});

test('selection accepts large point sets and enforces UTF-8 script size and Go-encoded document bytes before save', () => {
  const doc = { name: 'test', description: '', script: 'x', timeoutMs: 1 };
  const manual = { mode: 'manual', policy: 'auto', points: Array(10000).fill(pump) };
  assert.equal(opcuaPointLimit(manual, doc), undefined);
  const resources = Array.from({ length: 10000 }, (_, i) => 'opcua:ns=2;s=Factory10000.Temperature_' + i);
  const large = { ...doc, extensions: { text: '泵'.repeat(400000) } };
  assert.equal(opcuaPointLimit(manual, { ...large, sources: [{ resources }] }), undefined);
  assert.equal(opcuaPointLimit(manual, large), 'Acquisition.pointSizeLimit');
  assert.equal(
    opcuaPointLimit({ ...manual, mode: 'rule', policy: 'confirm', root: 'i=85', namespaceUri: 'urn:plant' }, doc),
    undefined
  );
  assert.equal(opcuaPointLimit(manual, { ...doc, script: 'x'.repeat(128 * 1024) }), undefined);
  assert.equal(opcuaPointLimit(manual, { ...doc, script: '泵'.repeat(44000) }), 'Acquisition.pointSizeLimit');
  assert.equal(
    opcuaPointLimit(manual, { ...doc, extensions: { text: '<'.repeat(1400000) } }),
    'Acquisition.pointSizeLimit'
  );
  assert.equal(
    opcuaPointLimit({ ...manual, points: [{ ...pump, ref: 'opcua:' + 'x'.repeat(1024) }] }, doc),
    'Acquisition.pointIdLimit'
  );
});

test('direct reads split an unbrowsed import at the Source discovery limit and stop on unmount', async () => {
  const refs = Array.from({ length: 219 }, (_, i) => 'opcua:ns=3;i=' + i);
  const batches = [];
  const progress = [];
  const read = async (ids) => {
    batches.push(ids.length);
    return { list: ids.map((id) => ({ id })) };
  };
  assert.deepEqual(
    (
      await describePoints(
        refs,
        read,
        () => false,
        (count) => progress.push(count)
      )
    ).map((r) => r.id),
    refs
  );
  assert.deepEqual(batches, [100, 100, 19]);
  assert.deepEqual(progress, [100, 200, 219]);
  batches.length = 0;
  await describePoints(refs, read, () => batches.length > 0);
  assert.deepEqual(batches, [100]);
  const inZero = point('ns=0;i=4', 'urn:zero', 'Zero', 'integer');
  assert.deepEqual(mergePointEntries([{ nodeId: 'i=4' }], [inZero], []).points, [inZero]);
});

test('OPC UA fixed points count UTF-8 wire bytes independently of the resource prefix', () => {
  const nodeId = 'ns=1;s=' + '测'.repeat(338) + 'ab';
  assert.equal(Buffer.byteLength(nodeId), 1023);
  for (const [id, over] of [
    [nodeId, false],
    [nodeId + 'a', true],
    ['s=' + '😀'.repeat(256), true],
  ]) {
    assert.equal(opcuaNodeIdTooLong(id), over);
    assert.equal(
      opcuaPointLimit({ mode: 'manual', points: [{ ...pump, ref: 'opcua:' + id }] }, { script: '', timeoutMs: 1000 }),
      over ? 'Acquisition.pointIdLimit' : undefined
    );
  }
});

test('manual batch input splits newlines and commas, strips opcua prefix, and CSV template parses cleanly', () => {
  assert.deepEqual(parseManualNodeIds('opcua:ns=2;s=Temp, ns=2;s=Pressure\r\nns=2;s=Temp，\n  ns=3;i=10  '), [
    { nodeId: 'ns=2;s=Temp' },
    { nodeId: 'ns=2;s=Pressure' },
    { nodeId: 'ns=3;i=10' },
  ]);
  assert.deepEqual(parseManualNodeIds('  , \n '), []);
  const template = parsePointEntries(pointImportTemplateCsv());
  assert.equal(template.length, 2);
  assert.equal(template[0].nodeId, 'ns=2;s=Temperature');
});

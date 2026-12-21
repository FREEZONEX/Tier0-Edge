import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import { acquisitionProgram, acquisitionReady, initialAcquisition, savedAcquisition } from './opcua-collection.ts';
import {
  describePoints,
  exportPointEntries,
  mergePointEntries,
  opcuaPointLimit,
  parsePointEntries,
} from './opcua-points.ts';

const uri = 'urn:现场:WinCC:Production:Data';
const folder = [{ id: 'ns=3;s=模拟量', name: '模拟量', namespaceUri: uri }];
const points = Array.from({ length: 10000 }, (_, i) => {
  const id = `s=Z/HOLAMANOVA_OPC::线路_三车间.设备_流量计组.工艺参数.模拟量采样.ANALOG_SIGNALS_PT3_2_PV_${i}`;
  return {
    ref: 'opcua:ns=3;' + id,
    key: JSON.stringify([uri, id]),
    type: 'number',
    name: '传感器' + i,
    alias: '流量测量_' + i,
    path: folder,
  };
});
const manual = {
  ...initialAcquisition,
  method: 'poll',
  samplingMs: 1000,
  sourceId: 9,
  revision: 1,
  mode: 'manual',
  storage: 'recordTable',
  target: 'history',
  points,
};

test('10k industrial NodeIds round-trip through fixed/approved Stream authoring with per-point aliases', async () => {
  const entries = parsePointEntries(exportPointEntries(points, 'csv'));
  const verified = await describePoints(
    entries.map((x) => 'opcua:' + x.nodeId),
    async (refs) => {
      assert.ok(refs.length <= 100);
      return { list: refs };
    },
    () => false
  );
  assert.equal(verified.length, points.length);
  assert.deepEqual(mergePointEntries(entries, points, []).points, points);

  for (const form of [
    manual,
    { ...manual, mode: 'rule', type: 'declared', policy: 'confirm', root: 'ns=3;s=模拟量', namespaceUri: uri },
  ]) {
    assert.ok(acquisitionReady(form));
    const doc = acquisitionProgram({ name: 'Acquisition', description: '', timeoutMs: 1000 }, form);
    assert.equal(opcuaPointLimit(form, doc), undefined);
    if (form.mode === 'manual') {
      const nativeTemplate = readFileSync(
        new URL(
          '../../../../../../../../backend/internal/domain/sourcestream/opcua_fixed_record_program.js.tmpl',
          import.meta.url
        ),
        'utf8'
      );
      assert.equal(
        doc.script,
        nativeTemplate.trimEnd().replaceAll('\r\n', '\n').replace('{{collectionId}}', JSON.stringify(form.target))
      );
    }
    assert.ok(Buffer.byteLength(doc.script) < 2048);
    assert.ok(!doc.script.includes('ANALOG_SIGNALS'));
    assert.equal(doc.extensions.opcuaCollection.pointFolders.length, 1);
    assert.equal(doc.extensions.opcuaPointOptions.points[points.at(-1).key].name, points.at(-1).alias);
    assert.deepEqual(savedAcquisition(JSON.parse(JSON.stringify(doc))), form);
  }
});

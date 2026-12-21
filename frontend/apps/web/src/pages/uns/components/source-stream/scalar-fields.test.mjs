import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  defaultTagRow,
  initialTagTableSpec,
  tagTableIssues,
  tagTableProgram,
  parseTagTableCsv,
  exportTagTableCsv,
} from './tag-table-acquisition.ts';

import { monitorFieldIssues } from './monitor-fields.ts';
import { scalarType, validScalar } from './scalar-fields.ts';
import { sourceInsertionModes } from './program-document.ts';

for (const [protocol, address, type] of [
  ['profinet-io', '0:2:int16', 'integer'],
  ['profinet-io', '3:7:float32', 'number'],
  ['profibus-dp', '1:bit0', 'boolean'],
  ['io-link', '1:0:bit7', 'boolean'],
  ['io-link', '8:28:float32', 'number'],
  ['keyence-iv2', 'tool:01:status', 'string'],
  ['keyence-iv2', 'tool:16:raw', 'integer'],
]) {
  test(protocol + ' stores ' + address + ' only on the Stream and round trips CSV', () => {
    const source = {
      id: '7',
      configRevision: 1,
      protocol,
      document: { industrial: {} },
      resources: [{ id: protocol + ':old', models: ['publish'] }],
    };
    assert.deepEqual(sourceInsertionModes(source, protocol + ':old'), []);
    const spec = initialTagTableSpec(source, 'collection-id');
    assert.deepEqual(spec.tags, []);
    const row = defaultTagRow(protocol, 1, new Set());
    row.address = address;
    row.dataType = scalarType(protocol, address);
    assert.equal(row.dataType, type);
    spec.tags = parseTagTableCsv(exportTagTableCsv([row], protocol), protocol);
    assert.deepEqual(tagTableIssues(spec), []);
    const binding = tagTableProgram({}, spec).sources[0];
    assert.deepEqual(binding.resources, [protocol + ':' + row.tagCode]);
    assert.deepEqual(binding.acquisition, { pollIntervalMs: 1000, points: [{ id: row.tagCode, address, count: 1 }] });
    spec.tags[0].writable = true;
    assert.ok(tagTableIssues(spec).length);
  });
}
test('passive monitors require local endpoints and distinct stations', () => {
  const pn = {
    protocol: 'profinet-io',
    endpoint: 'profinet-io://local/eth1',
    industrial: {
      deviceMac: '02:00:00:00:00:01',
      controllerMac: '02:00:00:00:00:02',
      frameIdentifier: 32768,
      inputBytes: 40,
    },
  };
  const dp = {
    protocol: 'profibus-dp',
    endpoint: 'profibus-dp://local/dp0',
    industrial: { masterAddress: 2, slaveAddress: 3, baudRate: 187500, inputBytes: 2 },
  };
  for (const doc of [pn, dp]) {
    assert.deepEqual(monitorFieldIssues(doc), {});
    assert.ok(monitorFieldIssues({ ...doc, endpoint: doc.endpoint + '/..' }).endpoint);
  }
  assert.ok(monitorFieldIssues({ ...pn, industrial: { ...pn.industrial, frameIdentifier: 65535 } }).frameIdentifier);
  assert.ok(monitorFieldIssues({ ...dp, industrial: { ...dp.industrial, slaveAddress: 2 } }).slaveAddress);
  for (const a of ['0:1:uint16', '0:1440:uint8', '0:uint16']) assert.equal(validScalar('profinet-io', 'p', a), false);
  for (const a of ['0:1:uint16', '243:uint16', '0:bit8']) assert.equal(validScalar('profibus-dp', 'p', a), false);
});

test('reject writes, unknown tools and out-of-range fields', () => {
  for (const address of ['T2', 'PW', 'tool:17:raw', 'result\rT2'])
    assert.equal(validScalar('keyence-iv2', 'p', address), false);
  for (const address of ['0:0:uint8', '1:31:uint16', '256:0:int8', '1:2:bit8'])
    assert.equal(validScalar('io-link', 'p', address), false);
});

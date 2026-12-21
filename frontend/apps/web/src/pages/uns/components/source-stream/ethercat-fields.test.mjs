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
import { ethercatFieldIssues, validSdo } from './ethercat-fields.ts';
import { sourceInsertionModes } from './program-document.ts';

const document = {
  protocol: 'ethercat',
  endpoint: 'ethercat://local/0',
  industrial: {},
};

test('EtherCAT accepts only a local IgH master number', () => {
  assert.deepEqual(ethercatFieldIssues(document), {});
  assert.deepEqual(ethercatFieldIssues({ ...document, endpoint: 'ethercat://local/255' }), {});
  for (const endpoint of [
    'tcp://device:502',
    'ethercat://remote/0',
    'ethercat://local/00',
    'ethercat://local/256',
    'ethercat://local/0/',
    'ethercat://local/0?master=1',
  ]) {
    assert.equal(ethercatFieldIssues({ ...document, endpoint }).endpoint, 'validation.ethercatMaster');
  }
});

test('SDO addresses validate only in the Stream', () => {
  for (const good of ['65534:0xFFFF:255:int64', '0:0x0001:0:float32']) assert.ok(validSdo('deviceType', good));
  for (const bad of ['65535:0x1000:0:uint32', '0:0x0000:0:bool', '0:0x1000:256:bool', '0:0x1000:0:string'])
    assert.ok(!validSdo('deviceType', bad));
  for (const bad of ['', ' ', '-name', 'a:b', 'a'.repeat(65)]) assert.ok(!validSdo(bad, '0:0x1000:0:uint32'));
});

test('only a Stream binds SDOs, including imported rows', () => {
  const source = {
    id: '7',
    configRevision: 1,
    protocol: 'ethercat',
    document: { ...document, industrial: { points: [{ id: 'old' }] } },
    resources: [{ id: 'ethercat:old', models: ['publish'] }],
  };
  assert.deepEqual(sourceInsertionModes(source, 'ethercat:old'), []);
  const spec = initialTagTableSpec(source, 'collection-id');
  assert.deepEqual(spec.tags, []);
  const tag = defaultTagRow('ethercat', 1, new Set());
  spec.tags = [tag];
  assert.ok(tagTableIssues(spec).length);
  tag.address = '0:0x1000:0:uint32';
  const csv = exportTagTableCsv(spec.tags, 'ethercat');
  spec.tags = parseTagTableCsv(csv, 'ethercat');
  assert.deepEqual(tagTableIssues(spec), []);
  const doc = tagTableProgram({}, spec);
  assert.deepEqual(doc.sources[0].resources, ['ethercat:' + tag.tagCode]);
  assert.deepEqual(doc.sources[0].acquisition, {
    pollIntervalMs: 1000,
    points: [{ id: tag.tagCode, address: tag.address, count: 1 }],
  });
  spec.tags.push(tag);
  assert.ok(tagTableIssues(spec).includes('duplicateTagCode'));
  spec.tags = Array.from({ length: 129 }, (_, i) => ({ ...tag, tagCode: 'tag' + i }));
  assert.ok(tagTableIssues(spec).length);
});

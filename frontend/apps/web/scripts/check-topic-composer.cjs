const assert = require('node:assert/strict');
const { test } = require('node:test');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const ts = require('typescript');
const limits = { exports: {} };
vm.runInNewContext(
  ts.transpileModule(fs.readFileSync(path.join(__dirname, '../src/utils/limits.ts'), 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS },
  }).outputText,
  { module: limits, exports: limits.exports }
);
const model = { exports: {} };
vm.runInNewContext(
  ts.transpileModule(
    fs.readFileSync(path.join(__dirname, '../src/pages/uns/components/metadata/topic-composer-model.ts'), 'utf8'),
    { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } }
  ).outputText,
  { module: model, exports: model.exports, require: () => limits.exports }
);
const field = { name: 'temperature', kind: 'sample', fieldPath: 'temp' };
const { topicDocument, topicNameTooLong } = model.exports;

test('Topic names use the backend Unicode character limit, not UTF-16 code units', () => {
  const limit = limits.exports.MAX_LENGTHS.name;
  for (const character of ['A', '中', '😀']) {
    assert.equal(topicNameTooLong(character.repeat(limit)), false);
    assert.equal(topicNameTooLong(character.repeat(limit + 1)), true);
  }
  assert.equal(topicNameTooLong('客😀' + 'A'.repeat(limit - 2)), false);
  assert.equal(topicNameTooLong('客😀' + 'A'.repeat(limit - 1)), true);
  assert.equal(topicNameTooLong('  ' + '😀'.repeat(limit) + '  '), false);
});
test('entire collection remains a live collection reference, even with a previous field selection', () => {
  const document = topicDocument({
    mode: 'records',
    name: ' Machines ',
    parentId: 'factory',
    collectionId: 'machines',
    fields: [field],
  });
  assert.deepEqual(JSON.parse(JSON.stringify(document)), {
    name: 'Machines',
    parentId: 'factory',
    viewMode: 'records',
    collectionId: 'machines',
  });
});
test('column references need only a table and its schema, even without rows', async () => {
  const { availableColumns, fieldsValid, columnReader, projectCollection } = model.exports;
  const data = {
    name: 'pumps',
    recordSchema: {
      type: 'object',
      properties: {
        hidden: { type: 'string' },
        'pump.name': { type: 'string' },
        sensor: { type: 'object', properties: { active: { type: 'boolean' } } },
      },
    },
    sampleSchema: { type: 'object', properties: { temp: { type: 'number', unit: '°C' } } },
  };
  const cols = availableColumns(data);
  const selected = [cols[1], cols[3], field];
  assert.equal(fieldsValid(selected), true);
  assert.equal(fieldsValid([field, field]), false);
  const doc = topicDocument({ mode: 'fields', name: 'Temperatures', collectionId: 'machines', fields: selected });
  assert.equal(doc.viewMode, 'records');
  assert.equal(doc.collectionId, 'machines');
  assert.equal(doc.fields, undefined);
  assert.equal(JSON.stringify(doc).includes('recordId'), false);
  assert.equal(doc.columns[0].fieldPath, 'pump\\.name');
  const view = projectCollection({ data }, doc.columns);
  assert.deepEqual(Object.keys(view.data.recordSchema.properties), ['pump.name', 'active', 'temperature']);
  assert.equal(view.data.recordSchema.properties.temperature.unit, '°C');
  const rows = [];
  const read = columnReader(
    {
      records: async () => ({ list: rows, total: rows.length, page: 1 }),
      latestSamples: async (_, ids) => {
        assert.deepEqual(ids, ['a', 'b']);
        return [
          { recordId: 'b', sample: null },
          { recordId: 'a', sample: { data: { temp: 0 }, time: 20 } },
        ];
      },
    },
    doc.columns
  );
  assert.equal((await read('machines', {})).total, 0);
  rows.push(
    { id: 'a', updatedAt: 10, data: { 'pump.name': 'first', sensor: { active: false }, hidden: 'skip' } },
    { id: 'b', updatedAt: 15, data: { 'pump.name': 'next' } }
  );
  const page = await read('machines', {});
  assert.equal(page.total, 2);
  assert.deepEqual(JSON.parse(JSON.stringify(page.list[0].data)), {
    'pump.name': 'first',
    active: false,
    temperature: 0,
  });
  assert.equal(page.list[1].data.temperature, undefined);
  assert.equal(page.list[1].data['pump.name'], 'next');
});

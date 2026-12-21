import assert from 'node:assert/strict';
import test from 'node:test';
import {
  applySchemaRows,
  changeFieldType,
  inferSchemaFromObject,
  parseEditorSchema,
  schemaFieldType,
  schemaRows,
  schemaTypeOptions,
} from './schema-field-model.ts';

test('声明格式往返与旧字段兼容', () => {
  for (const [kind, type, format] of [
    ['int', 'integer', 'int32'],
    ['float', 'number', 'float'],
    ['double', 'number', 'double'],
    ['datetime', 'string', 'date-time'],
  ]) {
    const field = changeFieldType({ type: 'boolean', unit: 'ms', title: 'T' }, kind);
    assert.deepEqual(field, { type, format, title: 'T', unit: 'ms' });
    assert.equal(schemaFieldType(field), kind);
    assert.deepEqual(changeFieldType(field, 'string'), { type: 'string', title: 'T', unit: 'ms' });
  }
  assert.deepEqual(schemaTypeOptions('string'), [
    'string',
    'datetime',
    'int',
    'float',
    'double',
    'boolean',
    'object',
    'array',
  ]);
  for (const legacy of ['integer', 'null']) {
    assert.equal(schemaTypeOptions(legacy)[0], legacy);
    assert.equal(schemaFieldType({ type: legacy }), legacy);
  }
});

test('未声明格式的 number 显示为 double，保留原声明直至显式更换类型', () => {
  const field = { type: 'number', unit: 'Pa', minimum: 0 };
  const displayed = schemaFieldType(field);
  assert.equal(displayed, 'double');
  assert.equal(changeFieldType(field, displayed), field);
  const historical = { ...field, format: 'legacy' };
  assert.equal(schemaFieldType(historical), 'double');
  assert.equal(changeFieldType(historical, 'double'), historical);
  assert.deepEqual(schemaTypeOptions('number'), schemaTypeOptions('double'));
  assert.ok(!schemaTypeOptions('number').includes('number'));
  const single = changeFieldType(field, 'float');
  assert.deepEqual(single, { ...field, format: 'float' });
  assert.equal(schemaFieldType(single), 'float');
  assert.deepEqual(changeFieldType(single, 'double'), { ...field, format: 'double' });
});

test('字段属性、复杂枚举和数组结构保留，仅更新修改的字段', () => {
  const base = {
    type: 'object',
    additionalProperties: false,
    required: ['list', 'pressure'],
    properties: {
      pressure: { type: 'number', minimum: -0.25, maximum: 100, enum: [0.5, 1.2], title: 'P' },
      list: {
        type: 'array',
        items: { type: 'object', properties: { v: { type: 'string' } } },
        enum: [[{ v: 'one,two' }]],
      },
    },
  };
  assert.deepEqual(applySchemaRows(base, schemaRows(base)), { schema: base });
  const rows = schemaRows(base);
  rows[0] = { ...rows[0], name: 'metric', field: { ...rows[0].field, unit: 'Pa' } };
  const { schema } = applySchemaRows(base, rows);
  assert.deepEqual(schema.properties.metric, { ...base.properties.pressure, unit: 'Pa' });
  assert.deepEqual(schema.properties.list, base.properties.list);
  assert.deepEqual(schema.required, ['list', 'metric']);
  const spacedKey = { type: 'object', properties: { ' pressure ': { type: 'number' } }, required: [' pressure '] };
  assert.deepEqual(applySchemaRows(spacedKey, schemaRows(spacedKey)), { schema: spacedKey });
  assert.deepEqual(changeFieldType(base.properties.list, 'string'), { type: 'string' });
});

test('空名、重名、无效范围和枚举阻止提交且不会覆盖有效的兄弟字段', () => {
  const base = { type: 'object', properties: { n: { type: 'integer', format: 'int32' } } };
  const [row] = schemaRows(base);
  assert.equal(applySchemaRows(base, [{ ...row, name: ' ' }]).error, 'UnsMeta.fieldNameEmpty');
  assert.equal(applySchemaRows(base, [row, { ...row, name: ' n ' }]).error, 'UnsMeta.fieldNameDup');
  assert.equal(
    applySchemaRows(base, [{ ...row, field: { ...row.field, minimum: 1, maximum: 0 } }]).error,
    'UnsMeta.fieldRangeInvalid'
  );
  assert.equal(applySchemaRows(base, [{ ...row, enumText: 'not numeric' }]).error, 'UnsMeta.invalidSchema');
  assert.deepEqual(applySchemaRows(base, [{ ...row, enumText: '0, 2' }]).schema.properties.n.enum, [0, 2]);
});

test('样本字段声明符合服务端格式，JSON 草稿拒绝不完整结构', () => {
  assert.deepEqual(
    inferSchemaFromObject({ id: 17, pct: 0.5, ts: '2026-11-09', points: [1, 2.3], tags: [], o: { a: 1 } }).properties,
    {
      id: { type: 'integer', format: 'int32' },
      pct: { type: 'number', format: 'double' },
      ts: { type: 'string' },
      points: { type: 'array', items: { type: 'number', format: 'double' } },
      tags: { type: 'array', items: { type: 'string' } },
      o: { type: 'object' },
    }
  );
  assert.throws(() => inferSchemaFromObject({ xs: ['value', 2] }));
  assert.equal(parseEditorSchema('{"type":"object","properties":{"a":null}}'), undefined);
  assert.equal(parseEditorSchema('{'), undefined);
});

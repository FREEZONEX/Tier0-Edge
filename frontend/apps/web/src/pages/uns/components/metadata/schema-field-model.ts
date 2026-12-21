import type { MetaSchema } from '@/apis/core-api/uns-metadata';

const formats = {
  datetime: { type: 'string', format: 'date-time' },
  int: { type: 'integer', format: 'int32' },
  float: { type: 'number', format: 'float' },
  double: { type: 'number', format: 'double' },
} as const satisfies Record<string, MetaSchema>;
const fieldTypes = ['string', 'datetime', 'int', 'float', 'double', 'boolean', 'object', 'array'] as const;
const isObject = (value: unknown): value is Record<string, unknown> =>
  value !== null && typeof value === 'object' && !Array.isArray(value);

export function schemaFieldType(field: Pick<MetaSchema, 'type' | 'format'>): string {
  const formatted = Object.entries(formats).find(([, f]) => f.type === field.type && f.format === field.format);
  return formatted?.[0] ?? (field.type === 'number' ? 'double' : field.type);
}

export function schemaTypeOptions(current = ''): string[] {
  return ['integer', 'null'].includes(current) ? [current, ...fieldTypes] : [...fieldTypes];
}

export function changeFieldType(field: MetaSchema, choice: string): MetaSchema {
  if (choice === schemaFieldType(field)) return field;
  const declaration = Object.hasOwn(formats, choice) ? formats[choice as keyof typeof formats] : { type: choice };
  const next: MetaSchema = { ...field, ...declaration };
  if (!('format' in declaration)) delete next.format;
  if (next.type !== 'object') {
    delete next.properties;
    delete next.additionalProperties;
    delete next.required;
  }
  if (next.type !== 'array') delete next.items;
  else next.items ??= { type: 'string' };
  if (next.type !== 'number' && next.type !== 'integer') {
    delete next.minimum;
    delete next.maximum;
  }
  if (next.type !== field.type && field.enum) {
    const compatible = field.enum.filter((value) => {
      if (next.type === 'integer') return Number.isInteger(value);
      if (next.type === 'array') return Array.isArray(value);
      if (next.type === 'object') return isObject(value);
      return typeof value === next.type;
    });
    if (compatible.length) next.enum = compatible;
    else delete next.enum;
  }
  return next;
}

export interface SchemaFieldRow {
  originalName?: string;
  name: string;
  field: MetaSchema;
  required: boolean;
  enumText?: string;
}

export function schemaRows(schema: MetaSchema): SchemaFieldRow[] {
  return Object.entries(schema.properties ?? {}).map(([name, field]) => ({
    originalName: name,
    name,
    field,
    required: schema.required?.includes(name) ?? false,
  }));
}

export function enumText(values?: unknown[]) {
  if (!values?.length) return '';
  // 枚举值内若含逗号、空白、嵌套对象等，保留 JSON 边界。
  return values.every(
    (v) =>
      typeof v === 'number' ||
      typeof v === 'boolean' ||
      (typeof v === 'string' && v.length > 0 && v === v.trim() && !/[,[\]\n]/.test(v))
  )
    ? values.join(', ')
    : JSON.stringify(values);
}

function parseEnum(text: string, type: string): unknown[] | undefined {
  if (!text.trim()) return undefined;
  if (text.trimStart().startsWith('[')) {
    const values: unknown = JSON.parse(text);
    if (Array.isArray(values)) return values;
    throw new Error('enum');
  }
  const values = text
    .split(',')
    .map((part) => part.trim())
    .filter(Boolean);
  if (type === 'number' || type === 'integer') {
    const numbers = values.map(Number);
    if (numbers.every(type === 'number' ? Number.isFinite : Number.isInteger)) return numbers;
    throw new Error('enum');
  }
  if (type === 'boolean') {
    if (values.every((v) => v === 'true' || v === 'false')) return values.map((v) => v === 'true');
    throw new Error('enum');
  }
  return values;
}

export function applySchemaRows(
  base: MetaSchema,
  rows: SchemaFieldRow[]
): { schema: MetaSchema } | { error: string; name?: string } {
  const names = new Set<string>();
  const properties: [string, MetaSchema][] = [];
  const renamed = new Map<string, string>();
  const required: string[] = [];
  for (const row of rows) {
    const name = row.name === row.originalName ? row.name : row.name.trim();
    if (!name) return { error: 'UnsMeta.fieldNameEmpty' };
    if (names.has(name)) return { error: 'UnsMeta.fieldNameDup', name };
    names.add(name);
    let field = row.field;
    if (field.minimum !== undefined && field.maximum !== undefined && field.minimum > field.maximum)
      return { error: 'UnsMeta.fieldRangeInvalid', name };
    if (row.enumText !== undefined) {
      try {
        field = { ...field, enum: parseEnum(row.enumText, field.type) };
        if (!field.enum?.length) delete field.enum;
      } catch {
        return { error: 'UnsMeta.invalidSchema', name };
      }
    }
    properties.push([name, field]);
    if (row.required) {
      required.push(name);
      if (row.originalName !== undefined) renamed.set(row.originalName, name);
    }
  }
  // 保持已有 required 顺序，改名时原位替换，新增必填字段追加在末尾。
  const originalOrder = (base.required || []).flatMap((name) => (renamed.has(name) ? [renamed.get(name)!] : []));
  const schema = { ...base, properties: Object.fromEntries(properties) };
  if (required.length || base.required) schema.required = [...new Set([...originalOrder, ...required])];
  return { schema };
}

export function parseEditorSchema(text: string): MetaSchema | undefined {
  try {
    const schema = JSON.parse(text);
    if (
      !isObject(schema) ||
      schema.type !== 'object' ||
      (schema.required !== undefined &&
        (!Array.isArray(schema.required) || !schema.required.every((key) => typeof key === 'string'))) ||
      (schema.properties !== undefined &&
        (!isObject(schema.properties) ||
          !Object.values(schema.properties).every(
            (field) =>
              isObject(field) &&
              typeof field.type === 'string' &&
              (field.enum === undefined || Array.isArray(field.enum))
          )))
    )
      return undefined;
    return schema as unknown as MetaSchema;
  } catch {
    return undefined;
  }
}

/** 云端只推断顶层字段；企业版的数组必须额外声明可接收样本的 items。 */
export function inferSchemaFromObject(sample: unknown): MetaSchema {
  const infer = (values: unknown[]): MetaSchema => {
    if (!values.length) return { type: 'string' };
    if (values.every((v) => typeof v === 'number'))
      return values.every(Number.isInteger) ? formats.int : formats.double;
    if (values.every(Array.isArray)) return { type: 'array', items: infer(values.flat()) };
    if (values.every(isObject)) return { type: 'object' };
    if (values.every((v) => typeof v === 'boolean')) return { type: 'boolean' };
    if (values.every((v) => typeof v === 'string')) return { type: 'string' };
    if (values.every((v) => v === null)) return { type: 'null' };
    // 无联合类型，混合数组不能生成能表示原样本的字段声明。
    throw new Error('Unsupported mixed array');
  };
  if (!isObject(sample)) throw new Error('Expected a sample object');
  return { type: 'object', properties: Object.fromEntries(Object.entries(sample).map(([k, v]) => [k, infer([v])])) };
}

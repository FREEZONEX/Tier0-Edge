import type { MetaDocument, MetaSchema, TopicColumn, UnsMetadata, metadataApi } from '@/apis/core-api/uns-metadata';
import { MAX_LENGTHS } from '@/utils/limits';

export const TOPIC_FIELD_LIMIT = 128;
export const topicNameTooLong = (name: string) => Array.from(name.trim()).length > MAX_LENGTHS.name;

export function topicDocument({
  mode,
  name,
  parentId,
  collectionId,
  fields,
  description,
}: {
  mode: 'records' | 'fields';
  name: string;
  description?: string;
  parentId?: string;
  collectionId: string;
  fields: TopicColumn[];
}): MetaDocument {
  return {
    name: name.trim(),
    description: description?.trim() || undefined,
    parentId: parentId || undefined,
    viewMode: 'records',
    collectionId,
    columns: mode === 'fields' ? fields : undefined,
  };
}

export const bindingKey = (field: TopicColumn) => field.kind + ':' + field.fieldPath;

// 与 UNS 的字段路径规则一致，属性名中的句点和反斜杠须转义。
function parts(path: string) {
  return (path.match(/(?:\\.|[^.\\])+/g) ?? []).map((part) => part.replace(/\\([.\\])/g, '$1'));
}

export function availableColumns(data: MetaDocument) {
  const result: TopicColumn[] = [];
  function visit(kind: TopicColumn['kind'], schema?: MetaSchema, prefix = '') {
    for (const [name, field] of Object.entries(schema?.properties ?? {})) {
      if (!prefix && kind === 'record' && data.sampleSchemaMode === 'record' && name === 'sampleSchema') continue;
      const fieldPath = prefix + name.replace(/[.\\]/g, '\\$&');
      result.push({ name, kind, fieldPath });
      if (field.type === 'object') visit(kind, field, fieldPath + '.');
    }
  }
  visit('record', data.recordSchema);
  visit('sample', data.sampleSchema);
  return result;
}

export function bindingSchema(field: TopicColumn, data: MetaDocument): MetaSchema | undefined {
  let schema = field.kind === 'sample' ? data.sampleSchema : data.recordSchema;
  for (const part of parts(field.fieldPath)) schema = schema?.properties?.[part];
  return schema;
}

export function fieldsValid(fields: TopicColumn[]) {
  return (
    fields.length > 0 &&
    fields.length <= TOPIC_FIELD_LIMIT &&
    new Set(fields.map((field) => field.name)).size === fields.length &&
    fields.every(
      ({ name }) =>
        name.trim() === name &&
        !!name &&
        !name.startsWith('$') &&
        !['__proto__', 'constructor', 'prototype'].includes(name) &&
        !/\p{Cc}/u.test(name) &&
        !topicNameTooLong(name)
    )
  );
}

export function projectCollection(collection: UnsMetadata, columns: TopicColumn[]): UnsMetadata {
  const required: string[] = [];
  const properties = Object.fromEntries(
    columns.map((column) => {
      const schema = bindingSchema(column, collection.data);
      if (column.kind === 'record') {
        let parent = collection.data.recordSchema;
        const mandatory = parts(column.fieldPath).every((part) => {
          const present = parent?.required?.includes(part);
          parent = parent?.properties?.[part];
          return present;
        });
        if (mandatory) required.push(column.name);
      }
      return [column.name, { ...schema, type: schema?.type ?? 'null', title: column.name }];
    })
  );
  return {
    ...collection,
    data: {
      name: collection.data.name,
      recordSchema: { type: 'object', properties, required: required.length ? required : undefined },
    },
  };
}

type ReadApi = Pick<typeof metadataApi, 'records' | 'latestSamples'>;
export function columnReader(api: ReadApi, columns: TopicColumn[]): typeof metadataApi.records {
  const fields = columns.map((c) => ({ ...c, parts: parts(c.fieldPath) }));
  return async (id, params, signal) => {
    const page = await api.records(id, params, signal);
    const latest =
      page.list.length && fields.some((c) => c.kind === 'sample')
        ? await api.latestSamples(
            id,
            page.list.map((row) => row.id),
            signal
          )
        : [];
    const samples = new Map(latest.map((item) => [item.recordId, item.sample]));
    return {
      ...page,
      list: page.list.map((row) => {
        const sample = samples.get(row.id);
        const entries = fields.map((field) => {
          let value: unknown = field.kind === 'record' ? row.data : sample?.data;
          for (const part of field.parts) {
            if (!value || typeof value !== 'object' || !Object.hasOwn(value, part)) return [field.name, undefined];
            value = (value as Record<string, unknown>)[part];
          }
          return [field.name, value];
        });
        return { ...row, data: Object.fromEntries(entries), updatedAt: Math.max(row.updatedAt, sample?.time ?? 0) };
      }),
    };
  };
}

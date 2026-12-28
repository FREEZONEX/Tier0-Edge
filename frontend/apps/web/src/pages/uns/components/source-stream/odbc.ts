import type { SourceDocument } from '@/apis/core-api/source-stream';

type Sql = NonNullable<SourceDocument['sql']>;
export const validOdbcEndpoint = (value: string) => /^odbc:\/\/[A-Za-z0-9_][A-Za-z0-9_.-]{0,31}$/.test(value);
export const isOdbc = (doc: SourceDocument) => doc?.protocol === 'edge-sql' && doc.endpoint?.startsWith('odbc://');
export const isOdbcWriter = (doc: SourceDocument) =>
  isOdbc(doc) &&
  [doc.sql?.insertTargets, doc.sql?.updateTargets, doc.sql?.procedures].some((m) => Object.keys(m ?? {}).length > 0);

export const sqlIdentifier = /^[A-Za-z_][A-Za-z0-9_]{0,62}$/;
export type OdbcTarget = {
  kind: 'insert' | 'update' | 'call';
  name: string;
  object: string;
  fields: string;
  keys: string;
};

export function odbcTargets(sql: Sql = {}): OdbcTarget[] {
  return [
    ...Object.entries(sql.insertTargets ?? {}).map(([name, target]): OdbcTarget => ({
      kind: 'insert',
      name,
      object: target.table,
      fields: target.columns.join(', '),
      keys: '',
    })),
    ...Object.entries(sql.updateTargets ?? {}).map(([name, target]): OdbcTarget => ({
      kind: 'update',
      name,
      object: target.table,
      fields: target.columns.join(', '),
      keys: target.keys.join(', '),
    })),
    ...Object.entries(sql.procedures ?? {}).map(([name, target]): OdbcTarget => ({
      kind: 'call',
      name,
      object: target.procedure,
      fields: (target.parameters ?? []).join(', '),
      keys: '',
    })),
  ];
}

export const splitNames = (values: string) => (values.trim() ? values.split(',').map((value) => value.trim()) : []);

export function validOdbcTargets(rows: OdbcTarget[]) {
  const seen = new Set<string>();
  return (
    rows.length > 0 &&
    rows.length <= 64 &&
    rows.every((row) => {
      const ref = row.kind + ':' + row.name;
      if (!sqlIdentifier.test(row.name) || seen.has(ref)) return false;
      seen.add(ref);
      const parts = row.object.split('.');
      if (parts.length > 2 || !parts.every((s) => sqlIdentifier.test(s))) return false;
      const fields = splitNames(row.fields);
      const keys = row.kind === 'update' ? splitNames(row.keys) : [];
      if ((!fields.length && row.kind !== 'call') || (row.kind === 'update' && !keys.length)) return false;
      const all = [...fields, ...keys];
      return (
        all.length <= 64 &&
        all.every((s) => sqlIdentifier.test(s)) &&
        new Set(all.map((s) => s.toUpperCase())).size === all.length
      );
    })
  );
}

// 只提交当前用途的配置，读连接不能携带写操作。
export function odbcSql(sql: Sql, writes: OdbcTarget[] | undefined, reads: [string, string][]): Sql {
  const next: Sql = { queryTimeoutMs: sql.queryTimeoutMs };
  if (writes === undefined) {
    if (reads.length) next.queries = Object.fromEntries(reads);
    return next;
  }
  for (const { kind, name, object, fields, keys } of writes) {
    const columns = splitNames(fields);
    if (kind === 'insert') (next.insertTargets ??= Object.create(null))[name] = { table: object, columns };
    if (kind === 'update')
      (next.updateTargets ??= Object.create(null))[name] = { table: object, columns, keys: splitNames(keys) };
    if (kind === 'call') (next.procedures ??= Object.create(null))[name] = { procedure: object, parameters: columns };
  }
  return next;
}

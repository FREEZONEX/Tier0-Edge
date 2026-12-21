import { acquisitionLimit } from './program-limits.ts';
import type { NativeResource, ProgramDocument } from '@/apis/core-api/source-stream';
import type { AcquisitionForm, Point } from './opcua-collection';

export interface PointEntry {
  nodeId: string;
  alias?: string;
  namespaceUri?: string;
}

export function csvRows(text: string, delimiter = ','): string[][] {
  const rows: string[][] = [];
  let row: string[] = [];
  let cell = '';
  let quoted = false;
  let closed = false;
  for (let i = 0; i <= text.length; i++) {
    const ch = text[i];
    if (quoted) {
      if (ch === undefined) throw Object.assign(new Error('csv'), { row: rows.length + 1 });
      if (ch !== '"') cell += ch;
      else if (text[i + 1] === '"') {
        cell += '"';
        i++;
      } else {
        quoted = false;
        closed = true;
      }
    } else if (ch === delimiter || ch === '\n' || ch === '\r' || ch === undefined) {
      row.push(cell);
      if (ch !== delimiter) {
        if (row.some((v) => v.trim()) && !row[0].trimStart().startsWith('#')) rows.push(row);
        row = [];
        if (ch === '\r' && text[i + 1] === '\n') i++;
      }
      closed = false;
      cell = '';
    } else if (ch === '"') {
      if (cell.length || closed) throw Object.assign(new Error('csv'), { row: rows.length + 1 });
      quoted = true;
    } else if (closed) {
      if (ch.trim()) throw Object.assign(new Error('csv'), { row: rows.length + 1 });
    } else cell += ch;
  }
  return rows;
}

export function parsePointEntries(input: string): PointEntry[] {
  const text = input.replace(/^\uFEFF/, '').trim();
  let values: unknown[];
  if (text.startsWith('[') || text.startsWith('{')) {
    const parsed = JSON.parse(text);
    values = Array.isArray(parsed) ? parsed : Array.isArray(parsed.items) ? parsed.items : [parsed];
  } else {
    const [header, ...lines] = csvRows(text);
    const fields = header?.map((v) => v.trim());
    if (!fields?.includes('nodeId') || new Set(fields).size !== fields.length) throw new Error('header');
    values = lines.map((line) => {
      if (line.length > fields.length) throw new Error('row');
      return Object.fromEntries(fields.map((key, i) => [key, line[i] ?? '']));
    });
  }
  if (!values.length) throw new Error('empty');
  return values.map((value) => {
    const row = typeof value === 'string' ? { nodeId: value } : value;
    if (!row || typeof row !== 'object') throw new Error('row');
    const nodeId = 'nodeId' in row ? row.nodeId : 'topic' in row ? row.topic : undefined;
    if (typeof nodeId !== 'string' || !nodeId.trim()) throw new Error('nodeId');
    const alias = 'alias' in row ? row.alias : undefined;
    const namespaceUri = 'namespaceUri' in row ? row.namespaceUri : undefined;
    if (alias !== undefined && typeof alias !== 'string') throw new Error('alias');
    if (namespaceUri !== undefined && typeof namespaceUri !== 'string') throw new Error('namespaceUri');
    return {
      nodeId: nodeId.trim().replace(/^opcua:/, ''),
      ...(alias && { alias }),
      ...(namespaceUri && { namespaceUri }),
    };
  });
}

export function exportPointEntries(points: Point[], format: 'csv' | 'json') {
  const entries = points.map((point) => {
    const nodeId = point.ref.slice('opcua:'.length);
    const [namespaceUri] = JSON.parse(point.key) as [string, string];
    return { nodeId, namespaceUri, alias: point.alias ?? '' };
  });
  if (format === 'json') return JSON.stringify(entries, null, 2);
  const csv = (value: string) => '"' + value.replace(/"/g, '""') + '"';
  return [
    'nodeId,namespaceUri,alias',
    ...entries.map(({ nodeId, namespaceUri, alias }) => [nodeId, namespaceUri, alias].map(csv).join(',')),
  ].join('\r\n');
}

export function pointImportTemplateCsv() {
  return ['nodeId,namespaceUri,alias', '"ns=2;s=Temperature","","Temperature"', '"ns=2;s=Pressure","","Pressure"'].join(
    '\r\n'
  );
}

/** Parse one or more manually pasted NodeIds separated by newlines or commas. */
export function parseManualNodeIds(input: string): PointEntry[] {
  const seen = new Set<string>();
  const entries: PointEntry[] = [];
  for (const part of input.split(/[\r\n,，]+/)) {
    const nodeId = part.trim().replace(/^opcua:/, '');
    if (!nodeId || seen.has(nodeId)) continue;
    seen.add(nodeId);
    entries.push({ nodeId });
  }
  return entries;
}

// Namespace zero is optional in the UA NodeId string syntax.
export const pointNodeId = (id: string) => id.replace(/^ns=0;/, '');

const utf8 = new TextEncoder();
export const opcuaNodeIdTooLong = (nodeId: string) => utf8.encode(nodeId).byteLength > 1023;

export async function describePoints(
  refs: string[],
  discover: (refs: string[]) => Promise<{ list: NativeResource[] }>,
  unmounted: () => boolean,
  onProgress?: (done: number) => void
) {
  const rows: NativeResource[] = [];
  for (let i = 0; i < refs.length && !unmounted(); i += 100) {
    const page = await discover(refs.slice(i, i + 100));
    rows.push(...page.list);
    if (!unmounted()) onProgress?.(Math.min(i + 100, refs.length));
  }
  return rows;
}

export function mergePointEntries(entries: PointEntry[], known: Point[], selected: Point[]) {
  const byId = new Map(known.map((p) => [pointNodeId(p.ref.slice('opcua:'.length)), p]));
  const byKey = new Map(known.map((p) => [p.key, p]));
  const result = new Map(selected.map((p) => [p.key, p]));
  const rejected = new Set<string>();
  const matched = new Set<string>();
  for (const entry of entries) {
    const key = JSON.stringify([entry.namespaceUri, entry.nodeId.replace(/^ns=\d+;/, '')]);
    const point = entry.namespaceUri ? byKey.get(key) : byId.get(pointNodeId(entry.nodeId));
    if (!point) {
      rejected.add(entry.nodeId);
      continue;
    }
    const alias = entry.alias ?? result.get(point.key)?.alias;
    result.set(point.key, alias ? { ...point, alias } : point);
    matched.add(point.key);
  }
  return { points: [...result.values()], rejected: [...rejected], matched: matched.size };
}

// Mirrors the native Stream document, Source binding and OPC UA watch limits.
export function opcuaPointLimit(form: AcquisitionForm, doc: ProgramDocument): string | undefined {
  const bytes = (value: string) => utf8.encode(value).byteLength;
  if (
    form.mode === 'rule'
      ? opcuaNodeIdTooLong(form.root) || bytes(form.namespaceUri) > 2048
      : form.points.some(({ ref }) => opcuaNodeIdTooLong(ref.slice('opcua:'.length)))
  )
    return 'Acquisition.pointIdLimit';
  return acquisitionLimit(doc);
}

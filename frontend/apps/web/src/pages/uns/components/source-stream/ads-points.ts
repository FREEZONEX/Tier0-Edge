import type { NativeResource } from '@/apis/core-api/source-stream';
import { csvRows } from './opcua-points.ts';

export type AdsPoint = {
  engineering?: { name?: string; group?: string; unit?: string; scale?: number; offset?: number; enabled?: boolean };
  id: string;
  address: string;
  count: number;
  dataType: string;
};
export const adsPointLimit = 512;
const widths: Record<string, number> = {
  BOOL: 1,
  SINT: 1,
  BYTE: 1,
  USINT: 1,
  INT: 2,
  WORD: 2,
  UINT: 2,
  DINT: 4,
  DWORD: 4,
  UDINT: 4,
  REAL: 4,
  LINT: 8,
  LWORD: 8,
  ULINT: 8,
  LREAL: 8,
};
export const adsStrings: Record<string, string> = {
  STRING: 'STRING (UTF-8)',
  STRING_LATIN1: 'STRING (Latin-1)',
  WSTRING: 'WSTRING (UCS-2)',
};
export const adsTypes = [...Object.keys(widths), ...Object.keys(adsStrings)];
export function validAdsWidth(kind: string, n: number) {
  if (!Number.isInteger(n) || n < 1 || n > 1024) return false;
  if (kind === 'WSTRING') return n % 2 === 0;
  return kind === 'STRING' || kind === 'STRING_LATIN1' || adsWidth(kind) === n;
}
export function adsValueType(type: string) {
  if (type === 'BOOL') return 'boolean';
  if (type === 'REAL' || type === 'LREAL') return 'number';
  if (['LINT', 'ULINT', 'LWORD', ...Object.keys(adsStrings)].includes(type)) return 'string';
  return 'integer';
}
export function adsWidth(kind?: string) {
  return kind && Object.hasOwn(widths, kind) ? widths[kind] : undefined;
}
const symbol = /^[A-Za-z_][A-Za-z0-9_]*(\[-?\d+(,-?\d+)*\])*(\.[A-Za-z_][A-Za-z0-9_]*(\[-?\d+(,-?\d+)*\])*)*$/;
export function validAddress(address: string) {
  if (address.length > 256) return false;
  if (address.startsWith('symbol:')) return symbol.test(address.slice(7));
  const parts = address.split(':');
  return parts.length === 2 && parts.every((x) => /^(0|[1-9]\d*|0[xX][\da-fA-F]+)$/.test(x) && Number(x) <= 0xffffffff);
}
function defaultId(name: string) {
  return name
    .replace(/[^A-Za-z0-9_.-]/g, '_')
    .replace(/^_/, 'p_')
    .slice(0, 128);
}
export function adsCandidate(item: NativeResource): AdsPoint | undefined {
  const kind = item.metadata?.dataType;
  const count = Number(item.metadata?.count);
  if (
    !kind ||
    typeof kind !== 'string' ||
    item.metadata?.origin !== 'symbol' ||
    !validAddress('symbol:' + item.name) ||
    !validAdsWidth(kind, count)
  )
    return;
  return { id: defaultId(item.name), address: 'symbol:' + item.name, dataType: kind, count };
}
export function mergeAdsPoints(points: AdsPoint[], added: AdsPoint[]) {
  if (!added.length || points.length + added.length > adsPointLimit) throw new Error('limit');
  const ids = new Set(points.map((p) => p.id));
  const addresses = new Set(points.map((p) => p.address));
  for (const [i, p] of added.entries()) {
    if (ids.has(p.id) || addresses.has(p.address))
      throw new AdsCsvError(i + 2, ids.has(p.id) ? 'id' : 'address', 'duplicate');
    if (!/^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/.test(p.id) || !validAddress(p.address))
      throw new AdsCsvError(i + 2, !validAddress(p.address) ? 'address' : 'id');
    ids.add(p.id);
    addresses.add(p.address);
  }
  return [...points, ...added];
}
export const adsTemplate =
  'id,address,dataType,count\ntemperature,symbol:MAIN.temperature,REAL,4\nspeed,0x4020:0,INT,2\n';
export class AdsCsvError extends Error {
  row: number;
  field: string;
  constructor(row: number, field: string, reason = 'invalid') {
    super(reason);
    this.row = row;
    this.field = field;
  }
}
const engineering = ['name', 'group', 'unit', 'scale', 'offset', 'enabled'] as const;
export function parseAdsCSV(text: string) {
  const [header, ...rows] = csvRows(text.replace(/^\uFEFF/, ''));
  const keys = header?.map((v) => v.trim().toLowerCase());
  if (rows.length > adsPointLimit) throw new Error('limit');
  if (
    !keys?.includes('address') ||
    !keys.includes('id') ||
    !keys.includes('datatype') ||
    new Set(keys).size !== keys.length ||
    keys.some((k) => !['address', 'id', 'datatype', 'count', ...engineering].includes(k)) ||
    !rows.length
  )
    throw new AdsCsvError(1, 'id,address,dataType,count');
  const points = rows.map((row, i) => {
    if (row.length !== keys.length) throw new AdsCsvError(i + 2, 'CSV');
    const get = (k: string) => row[keys.indexOf(k)]?.trim() || '';
    const dataType = get('datatype').toUpperCase();
    const count = get('count') ? Number(get('count')) : adsWidth(dataType);
    if (!count || !validAdsWidth(dataType, count)) throw new AdsCsvError(i + 2, 'dataType / count');
    const point: AdsPoint = { id: get('id'), address: get('address'), count, dataType };
    const fields: NonNullable<AdsPoint['engineering']> = {};
    for (const key of engineering) {
      const v = get(key);
      if (!v) continue;
      if (key === 'enabled') {
        if (!/^(true|false|1|0)$/i.test(v)) throw new AdsCsvError(i + 2, key);
        fields.enabled = /^(true|1)$/i.test(v);
      } else if (key === 'scale' || key === 'offset') {
        if (!Number.isFinite(Number(v)) || (key === 'scale' && Number(v) === 0)) throw new AdsCsvError(i + 2, key);
        fields[key] = Number(v);
      } else fields[key] = v.replace(/^'(?=['=+@-])/, '');
    }
    if (Object.keys(fields).length) point.engineering = fields;
    return point;
  });
  return mergeAdsPoints([], points);
}
export function exportAdsCsv(points: AdsPoint[]) {
  const quote = (v: string) => '"' + v.replace(/^(['=+@-])/, "'$1").replaceAll('"', '""') + '"';
  const fields = points.some((p) => p.engineering) ? engineering : [];
  return [
    ['id', 'address', 'dataType', 'count', ...fields].join(','),
    ...points.map((p) =>
      [
        quote(p.id),
        quote(p.address),
        p.dataType,
        p.count,
        ...fields.map((k) => {
          const v = p.engineering?.[k];
          return typeof v === 'string' ? quote(v) : v;
        }),
      ].join(',')
    ),
  ].join('\n');
}

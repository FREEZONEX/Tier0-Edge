import { csvRows } from './opcua-points.ts';
import { scalarLimit, scalarProtocol, streamPointsOnly, validScalar, scalarType } from './scalar-fields.ts';
import { type RuntimeInt64, hasRuntimeID } from '../../../../apis/core-api/runtime-int64.ts';
import { adsPointLimit, adsValueType, validAdsWidth, validAddress, type AdsPoint } from './ads-points.ts';
import { isEqual } from 'lodash-es';
import { opcdaResourceItemId, opcdaValueKind } from './protocol-adapters.ts';
import type { ProgramDocument, Protocol, Source, SourceDocument } from '@/apis/core-api/source-stream';
import { MAX_STREAM_SCRIPT_BYTES } from './program-limits.ts';
import { pointOutputIssue, readPointOutput, supportsTagOutput, type PointOutput } from './point-output.ts';
import type { MetaSchema } from '@/apis/core-api/uns-metadata';

type ModbusRange = NonNullable<NonNullable<SourceDocument['modbus']>['ranges']>[number];
type S7Point = NonNullable<NonNullable<SourceDocument['s7']>['points']>[number];
type KNXPoint = NonNullable<NonNullable<SourceDocument['knx']>['points']>[number];
type BACnetPoint = NonNullable<NonNullable<SourceDocument['bacnet']>['points']>[number];

export type TagDataType = 'number' | 'integer' | 'boolean' | 'string';
export type ModbusTableType = ModbusRange['table'];
export type ModbusEncoding =
  'uint16' | 'int16' | 'uint32-be' | 'uint32-le' | 'int32-be' | 'int32-le' | 'float32-be' | 'float32-le';
export type S7AreaType = S7Point['area'];
export type S7WireType = S7Point['dataType'];

export const MODBUS_ENCODING_META: Record<ModbusEncoding, { label: string; registers: 1 | 2; dataType: TagDataType }> =
  {
    uint16: { label: 'uint16', registers: 1, dataType: 'integer' },
    int16: { label: 'int16', registers: 1, dataType: 'integer' },
    'uint32-be': { label: 'uint32 (ABCD)', registers: 2, dataType: 'integer' },
    'uint32-le': { label: 'uint32 (CDAB)', registers: 2, dataType: 'integer' },
    'int32-be': { label: 'int32 (ABCD)', registers: 2, dataType: 'integer' },
    'int32-le': { label: 'int32 (CDAB)', registers: 2, dataType: 'integer' },
    'float32-be': { label: 'float32 (ABCD)', registers: 2, dataType: 'number' },
    'float32-le': { label: 'float32 (CDAB)', registers: 2, dataType: 'number' },
  };

export type TagTableRow = {
  id: string;
  enabled: boolean;
  tagCode: string;
  name: string;
  resourceRef: string;
  address?: string;
  dataType: TagDataType;
  /** True when the point is pinned on a legacy Source instead of owned by this Stream. */
  fromSourceResource?: boolean;
  /** Optional logical group (e.g. Line1 / StationA) for routing tags to separate UNS tables. */
  group?: string;
  /** Optional per-tag target UNS collection override (falls back to spec.targetCollectionId). */
  targetCollectionId?: string;
  adsType?: string;
  adsCount?: number;
  // Modbus TCP point fields
  modbusTable?: ModbusTableType;
  modbusAddress?: number;
  modbusQuantity?: number;
  modbusUnitId?: number;
  modbusEncoding?: ModbusEncoding;
  elementIndex?: number;
  // Siemens S7 point fields
  s7Area?: S7AreaType;
  s7DbNumber?: number;
  s7Start?: number;
  s7Size?: number;
  s7DataType?: S7WireType;
  // KNXnet/IP point fields
  knxGroupAddress?: string;
  knxDpt?: string;
  // BACnet/IP point fields
  bacnetObjectType?: number;
  bacnetInstance?: number;
  bacnetProperty?: number;
  // MQTT point fields
  jsonPath?: string;
  // Engineering scaling & metadata
  scale?: number;
  offset?: number;
  unit?: string;
  writable?: boolean;
};

export type TagStorageMode = 'sample' | 'record';

export type PlannedTagTable = {
  slotKey: string;
  name: string;
  parentId: string;
  mode: TagStorageMode;
  recordSchema?: MetaSchema;
  /** For per-topic Record mode: resourceRefs (e.g. 'mqtt:factory/line1/plc1') bound to this created table. */
  resourceRefs?: string[];
};

export type FlattenedJsonField = {
  jsonPath: string;
  fieldName: string;
  dataType: TagDataType;
  sampleValue: unknown;
};

export type TagTableSpec = {
  pointOutput?: PointOutput;
  version: 1;
  sourceId: RuntimeInt64;
  revision: RuntimeInt64;
  protocol: Protocol;
  adsMethod?: 'poll' | 'subscribe';
  pollIntervalMs?: number;
  qos?: 0 | 1 | 2;
  /** 'sample' (default): time-series points in one UNS table (or group-routed tables).
   *  'record': structured JSON records split per topic into separate UNS tables. */
  storageMode?: TagStorageMode;
  /** Optional JSON field path used as Record ID in 'record' mode (blank = topic/wildcard segment). */
  recordIdField?: string;
  targetCollectionId: string;
  tags: TagTableRow[];
};

const TAG_CODE_RE = /^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$/;
const KNX_GROUP_RE = /^([0-9]{1,2})\/([0-9]{1,2})\/([0-9]{1,3})$/;
const KNX_DPT_RE = /^[0-9]{1,3}\.[0-9]{3}$/;
const KNX_SUPPORTED_DPT_PRIMARIES = new Set([1, 5, 9, 12, 13, 14]);
const S7_AREA_CODES: Record<S7AreaType, string> = { db: 'DB', merker: 'M', input: 'I', output: 'Q' };
const S7_CSV_AREAS = new Map<string, S7AreaType>();
for (const area of ['merker', 'input', 'output'] as const) {
  S7_CSV_AREAS.set(S7_AREA_CODES[area], area);
  S7_CSV_AREAS.set(area.toUpperCase(), area);
}

function knxPrimaryDPT(dpt?: string): number {
  return Number(String(dpt ?? '').split('.')[0]);
}

export const S7_WIRE_WIDTHS: Record<S7WireType, number> = {
  bool: 1,
  byte: 1,
  int16: 2,
  uint16: 2,
  int32: 4,
  uint32: 4,
  float32: 4,
  float64: 8,
  string: 16,
};

export const BACNET_OBJECT_LABELS: Record<number, string> = {
  0: 'AI',
  1: 'AO',
  2: 'AV',
  3: 'BI',
  4: 'BO',
  5: 'BV',
};

export function sanitizeTagCode(raw: string, existing: Set<string>): string {
  const cleaned = raw
    .replace(/^(modbus|s7|knx|bacnet|snmp|mqtt|opcda):/i, '')
    .replace(/[^A-Za-z0-9_.:-]+/g, '_')
    .replace(/^[^A-Za-z0-9]+/, '')
    .slice(0, 64);
  const base = cleaned || 'tag';
  if (!existing.has(base)) {
    existing.add(base);
    return base;
  }
  let idx = 2;
  while (existing.has(`${base}_${idx}`)) idx++;
  const next = `${base}_${idx}`;
  existing.add(next);
  return next;
}

export function deriveAutoTagCode(
  protocol: Protocol,
  row: Pick<TagTableRow, 'name' | 'resourceRef' | 'jsonPath' | 'tagCode'>,
  existingCodes: Set<string>
): string {
  const taken = new Set(existingCodes);
  const trimmedName = (row.name || '').trim();
  if (/[A-Za-z0-9]/.test(trimmedName)) {
    return sanitizeTagCode(trimmedName, taken);
  }
  if (protocol === 'mqtt') {
    const topic = (row.resourceRef || '')
      .replace(/^mqtt:/, '')
      .split('/')
      .filter((seg) => seg && seg !== '+' && seg !== '#')
      .pop();
    const field = (row.jsonPath || '')
      .replace(/^\$\.?/, '')
      .split('.')
      .filter(Boolean)
      .pop();
    const combined = [topic, field].filter(Boolean).join('_');
    if (combined && /[A-Za-z0-9]/.test(combined)) {
      return sanitizeTagCode(combined, taken);
    }
  }
  if (row.tagCode && TAG_CODE_RE.test(row.tagCode) && !taken.has(row.tagCode)) {
    return row.tagCode;
  }
  return sanitizeTagCode('tag', taken);
}

export function isWildcardMqttTopic(refOrTopic: string): boolean {
  const topic = refOrTopic.replace(/^mqtt:/, '');
  return topic.includes('+') || topic.includes('#');
}

export function flattenJsonFields(payload: unknown, maxDepth = 4, maxFields = 48): FlattenedJsonField[] {
  let parsed: unknown = payload;
  if (typeof payload === 'string') {
    const raw = payload.trim();
    if (!raw.startsWith('{')) return [];
    try {
      parsed = JSON.parse(raw);
    } catch {
      return [];
    }
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return [];
  const fields: FlattenedJsonField[] = [];
  const walk = (obj: Record<string, unknown>, prefix: string, depth: number) => {
    for (const [key, val] of Object.entries(obj)) {
      if (fields.length >= maxFields) return;
      if (!/^[A-Za-z0-9_.-]+$/.test(key)) continue;
      const path = prefix ? `${prefix}.${key}` : key;
      if (typeof val === 'boolean') {
        fields.push({ jsonPath: `$.${path}`, fieldName: path, dataType: 'boolean', sampleValue: val });
      } else if (typeof val === 'number' && Number.isFinite(val)) {
        fields.push({
          jsonPath: `$.${path}`,
          fieldName: path,
          dataType: Number.isInteger(val) ? 'integer' : 'number',
          sampleValue: val,
        });
      } else if (typeof val === 'string') {
        fields.push({ jsonPath: `$.${path}`, fieldName: path, dataType: 'string', sampleValue: val });
      } else if (val && typeof val === 'object' && !Array.isArray(val) && depth < maxDepth) {
        walk(val as Record<string, unknown>, path, depth + 1);
      }
    }
  };
  walk(parsed as Record<string, unknown>, '', 0);
  return fields;
}

export function applyPlannedTagTableIds(
  spec: TagTableSpec,
  createdBySlot: Record<string, string>,
  slots: PlannedTagTable[]
): TagTableSpec {
  const refToId = new Map<string, string>();
  for (const slot of slots) {
    const id = createdBySlot[slot.slotKey];
    if (!id) continue;
    for (const ref of slot.resourceRefs ?? []) {
      refToId.set(ref, id);
    }
  }
  const defaultId =
    createdBySlot.default || spec.targetCollectionId || Object.values(createdBySlot).find(Boolean) || '';
  return {
    ...spec,
    targetCollectionId: defaultId,
    tags: spec.tags.map((tag) => {
      const ref = effectiveTagResourceRef(spec.protocol, tag);
      const assigned = refToId.get(ref);
      return assigned ? { ...tag, targetCollectionId: assigned } : tag;
    }),
  };
}

export function hasAdvancedTagSettings(tags: TagTableRow[]): boolean {
  return tags.some(
    (tag) =>
      !tag.enabled ||
      Boolean(tag.group?.trim()) ||
      (tag.scale !== undefined && tag.scale !== 1) ||
      (tag.offset !== undefined && tag.offset !== 0)
  );
}

export function normalizeS7Type(dataType: string): TagDataType {
  if (dataType === 'bool') return 'boolean';
  if (dataType === 'string') return 'string';
  if (['byte', 'int16', 'uint16', 'int32', 'uint32'].includes(dataType)) return 'integer';
  return 'number';
}

export function normalizeKnxType(dpt: string): TagDataType {
  const primary = Number(String(dpt || '').split('.')[0]);
  if (primary === 1) return 'boolean';
  if (primary === 16) return 'string';
  if (primary === 5 || primary === 12 || primary === 13) return 'integer';
  return 'number';
}

export function protocolPrefix(protocol: Protocol): string {
  if (protocol === 'modbus-tcp') return 'modbus:';
  if (protocol === 'knxnet-ip') return 'knx:';
  if (protocol === 'bacnet-ip') return 'bacnet:';
  return `${protocol}:`;
}

export function effectiveTagResourceRef(protocol: Protocol, tag: TagTableRow): string {
  if (protocol === 'mqtt') {
    const raw = tag.resourceRef.trim();
    if (!raw) return '';
    return raw.startsWith('mqtt:') ? raw : `mqtt:${raw}`;
  }
  if (protocol === 'snmp' || protocol === 'opcda') return tag.fromSourceResource ? tag.resourceRef.trim() : '';
  if (tag.fromSourceResource && tag.resourceRef.trim()) {
    return tag.resourceRef.trim();
  }
  const code = tag.tagCode.trim();
  return code ? `${protocolPrefix(protocol)}${code}` : '';
}

export function adsTag(p: AdsPoint): TagTableRow {
  return {
    id: 'ads-' + p.id,
    ...p.engineering,
    enabled: p.engineering?.enabled ?? true,
    tagCode: p.id,
    name: p.engineering?.name || p.id,
    resourceRef: 'ads:' + p.id,
    address: p.address,
    adsType: p.dataType,
    adsCount: p.count,
    dataType: adsValueType(p.dataType),
  };
}
export function adsPoint(tag: TagTableRow): AdsPoint {
  return { id: tag.tagCode, address: tag.address ?? '', dataType: tag.adsType ?? '', count: tag.adsCount ?? 0 };
}
export function formatTagAddress(protocol: Protocol, tag: TagTableRow): string {
  if (protocol === 'ads' || scalarProtocol(protocol)) return tag.address ?? '';
  if (protocol === 'modbus-tcp') {
    const table = tag.modbusTable ?? 'holding-register';
    const addr = (tag.modbusAddress ?? 0) + (tag.elementIndex ?? 0);
    const enc = tag.modbusEncoding && tag.modbusEncoding !== 'uint16' ? ` (${tag.modbusEncoding})` : '';
    return `${table} @${addr}${enc}`;
  }
  if (protocol === 's7') {
    const area = tag.s7Area ?? 'db';
    const start = tag.s7Start ?? 0;
    const dt = tag.s7DataType ?? 'float32';
    const areaCode = S7_AREA_CODES[area] ?? area.toUpperCase();
    const head = area === 'db' ? `DB${tag.s7DbNumber ?? 1}.${start}` : `${areaCode}.${start}`;
    return `${head} (${dt})`;
  }
  if (protocol === 'knxnet-ip') {
    return `${tag.knxGroupAddress ?? ''} (DPT ${tag.knxDpt ?? '9.001'})`;
  }
  if (protocol === 'bacnet-ip') {
    const objLabel = BACNET_OBJECT_LABELS[tag.bacnetObjectType ?? 0] ?? `obj:${tag.bacnetObjectType ?? 0}`;
    return `${objLabel}#${tag.bacnetInstance ?? 0}.prop:${tag.bacnetProperty ?? 85}`;
  }
  if (protocol === 'snmp' || protocol === 'opcda') return tag.address ?? '';
  return effectiveTagResourceRef(protocol, tag).replace(/^mqtt:/, '');
}

export function defaultTagRow(protocol: Protocol, index: number, existingCodes: Set<string>): TagTableRow {
  const tagCode = sanitizeTagCode(`tag_${index}`, existingCodes);
  const id = `tag-${index}-${tagCode}`;
  if (scalarProtocol(protocol))
    return {
      id,
      enabled: true,
      tagCode,
      name: tagCode,
      resourceRef: protocol + ':' + tagCode,
      address: '',
      dataType: 'integer',
    };
  if (protocol === 'ads') return adsTag({ id: tagCode, address: '', dataType: 'REAL', count: 4 });
  if (protocol === 'modbus-tcp') {
    const row: TagTableRow = {
      id,
      enabled: true,
      tagCode,
      name: tagCode,
      resourceRef: `modbus:${tagCode}`,
      modbusTable: 'holding-register',
      modbusAddress: Math.max(0, index - 1),
      modbusQuantity: 1,
      elementIndex: 0,
      dataType: 'number',
      scale: 1,
      offset: 0,
      writable: false,
    };
    row.address = formatTagAddress(protocol, row);
    return row;
  }
  if (protocol === 's7') {
    const row: TagTableRow = {
      id,
      enabled: true,
      tagCode,
      name: tagCode,
      resourceRef: `s7:${tagCode}`,
      s7Area: 'db',
      s7DbNumber: 1,
      s7Start: Math.max(0, (index - 1) * 4),
      s7Size: 4,
      s7DataType: 'float32',
      dataType: 'number',
      scale: 1,
      offset: 0,
      writable: false,
    };
    row.address = formatTagAddress(protocol, row);
    return row;
  }
  if (protocol === 'knxnet-ip') {
    const row: TagTableRow = {
      id,
      enabled: true,
      tagCode,
      name: tagCode,
      resourceRef: `knx:${tagCode}`,
      knxGroupAddress: `1/0/${Math.min(255, index)}`,
      knxDpt: '9.001',
      dataType: 'number',
      scale: 1,
      offset: 0,
      writable: false,
    };
    row.address = formatTagAddress(protocol, row);
    return row;
  }
  if (protocol === 'bacnet-ip') {
    const row: TagTableRow = {
      id,
      enabled: true,
      tagCode,
      name: tagCode,
      resourceRef: `bacnet:${tagCode}`,
      bacnetObjectType: 0,
      bacnetInstance: index,
      bacnetProperty: 85,
      dataType: 'number',
      scale: 1,
      offset: 0,
      writable: false,
    };
    row.address = formatTagAddress(protocol, row);
    return row;
  }
  const topic = `factory/line1/${tagCode}`;
  return {
    id,
    enabled: true,
    tagCode,
    name: tagCode,
    resourceRef: `mqtt:${topic}`,
    address: topic,
    dataType: 'number',
    jsonPath: '',
    scale: 1,
    offset: 0,
    writable: true,
  };
}

export function seedTagsFromSource(source: Source): TagTableRow[] {
  const existing = new Set<string>();
  const rows: TagTableRow[] = [];

  if (source.protocol === 'modbus-tcp') {
    const ranges = source.document?.modbus?.ranges ?? [];
    for (const r of ranges) {
      const isCoil = r.table === 'coil' || r.table === 'discrete-input';
      const canWrite = r.writable !== false && (r.table === 'holding-register' || r.table === 'coil');
      const count = Math.min(Math.max(1, r.quantity || 1), 32);
      for (let idx = 0; idx < count; idx++) {
        const suffix = count > 1 ? `_${idx}` : '';
        const code = sanitizeTagCode(`${r.id}${suffix}`, existing);
        rows.push({
          id: `modbus-${r.id}-${idx}`,
          enabled: true,
          tagCode: code,
          name: count > 1 ? `${r.id}[${idx}]` : r.id,
          resourceRef: `modbus:${r.id}`,
          fromSourceResource: true,
          modbusTable: r.table,
          modbusAddress: r.address,
          modbusQuantity: r.quantity,
          ...(r.unitId !== undefined ? { modbusUnitId: r.unitId } : {}),
          address: `${r.table} @${r.address + idx}`,
          dataType: isCoil ? 'boolean' : 'number',
          elementIndex: idx,
          scale: 1,
          offset: 0,
          writable: canWrite,
        });
      }
    }
    return rows;
  }

  if (source.protocol === 's7') {
    for (const p of source.document?.s7?.points ?? []) {
      const code = sanitizeTagCode(p.id, existing);
      const addr = p.area === 'db' ? `DB${p.dbNumber ?? 0}.${p.start}` : `${p.area.toUpperCase()}.${p.start}`;
      rows.push({
        id: `s7-${p.id}`,
        enabled: true,
        tagCode: code,
        name: p.id,
        resourceRef: `s7:${p.id}`,
        fromSourceResource: true,
        s7Area: p.area,
        s7DbNumber: p.dbNumber,
        s7Start: p.start,
        s7Size: p.size,
        s7DataType: p.dataType,
        address: `${addr} (${p.dataType})`,
        dataType: normalizeS7Type(p.dataType),
        scale: 1,
        offset: 0,
        unit: p.unit,
        writable: Boolean(p.writable),
      });
    }
    return rows;
  }

  if (source.protocol === 'knxnet-ip') {
    for (const p of source.document?.knx?.points ?? []) {
      const code = sanitizeTagCode(p.id, existing);
      rows.push({
        id: `knx-${p.id}`,
        enabled: true,
        tagCode: code,
        name: p.id,
        resourceRef: `knx:${p.id}`,
        fromSourceResource: true,
        knxGroupAddress: p.groupAddress,
        knxDpt: p.dpt,
        address: `${p.groupAddress} (DPT ${p.dpt})`,
        dataType: normalizeKnxType(p.dpt),
        scale: 1,
        offset: 0,
        unit: p.unit,
        writable: Boolean(p.writable),
      });
    }
    return rows;
  }

  if (source.protocol === 'opcda') {
    const resourceTypes = new Map<string, string>();
    for (const resource of source.resources ?? []) {
      const itemId = opcdaResourceItemId(resource);
      const dataType = resource.metadata?.dataType;
      if (itemId && typeof dataType === 'string' && dataType) resourceTypes.set(itemId, dataType);
    }
    return (source.document?.opcda?.itemIds ?? []).map((item) => {
      const kind = opcdaValueKind(resourceTypes.get(item));
      const dataType: TagDataType = kind === 'boolean' || kind === 'string' || kind === 'integer' ? kind : 'number';
      return {
        id: `opcda-${item}`,
        enabled: true,
        tagCode: sanitizeTagCode(item, existing),
        name: item,
        resourceRef: `opcda:${item}`,
        fromSourceResource: true,
        address: item,
        dataType,
        scale: 1,
        offset: 0,
        writable: false,
      };
    });
  }
  if (source.protocol === 'snmp') {
    return (source.document?.snmp?.points ?? []).map((point) => ({
      id: `snmp-${point.id}`,
      enabled: true,
      tagCode: sanitizeTagCode(point.id, existing),
      name: point.id,
      resourceRef: `snmp:${point.id}`,
      fromSourceResource: true,
      address: point.oid,
      dataType: 'string',
      scale: 1,
      offset: 0,
      unit: point.unit,
      writable: false,
    }));
  }
  if (source.protocol === 'bacnet-ip') {
    for (const p of source.document?.bacnet?.points ?? []) {
      const code = sanitizeTagCode(p.id, existing);
      rows.push({
        id: `bacnet-${p.id}`,
        enabled: true,
        tagCode: code,
        name: p.id,
        resourceRef: `bacnet:${p.id}`,
        fromSourceResource: true,
        bacnetObjectType: p.objectType,
        bacnetInstance: p.instance,
        bacnetProperty: p.property,
        address: `${BACNET_OBJECT_LABELS[p.objectType] ?? `obj:${p.objectType}`}#${p.instance}.prop:${p.property}`,
        dataType: 'number',
        scale: 1,
        offset: 0,
        unit: p.unit,
        writable: Boolean(p.writable),
      });
    }
    return rows;
  }

  if (source.protocol === 'mqtt') {
    const topics = new Set<string>(source.document?.mqtt?.topicFilters ?? []);
    for (const res of source.resources ?? []) {
      if (res.models.includes('publish') && res.id.startsWith('mqtt:')) {
        topics.add(res.id.slice('mqtt:'.length));
      }
    }
    for (const topic of topics) {
      if (!topic.trim()) continue;
      const lastSeg = topic.split('/').filter(Boolean).pop() || 'mqtt_tag';
      const code = sanitizeTagCode(lastSeg.replace(/[+#]/g, 'tag'), existing);
      rows.push({
        id: `mqtt-${code}`,
        enabled: true,
        tagCode: code,
        name: topic,
        resourceRef: `mqtt:${topic}`,
        address: topic,
        dataType: 'number',
        jsonPath: '',
        scale: 1,
        offset: 0,
        writable: !topic.includes('+') && !topic.includes('#'),
      });
    }
    return rows;
  }

  return rows;
}

export function initialTagTableSpec(source: Source, targetCollectionId = ''): TagTableSpec {
  const pollIntervalMs =
    source.protocol === 'opcda'
      ? (source.document?.opcda?.pollIntervalMs ?? 1000)
      : source.protocol === 'modbus-tcp'
        ? (source.document?.modbus?.pollIntervalMs ?? 1000)
        : source.protocol === 's7'
          ? (source.document?.s7?.pollIntervalMs ?? 1000)
          : source.protocol === 'knxnet-ip'
            ? (source.document?.knx?.pollIntervalMs ?? 1000)
            : source.protocol === 'bacnet-ip'
              ? (source.document?.bacnet?.pollIntervalMs ?? 1000)
              : source.protocol === 'snmp'
                ? source.document?.snmp?.pollIntervalMs || 1000
                : undefined;
  const qos = source.protocol === 'mqtt' ? ((source.document?.mqtt?.qos ?? 1) as 0 | 1 | 2) : undefined;
  const streamPoints = streamPointsOnly(source.protocol);
  const seeded = streamPoints ? [] : seedTagsFromSource(source);
  const tags =
    seeded.length > 0 || streamPoints || source.protocol === 'snmp' || source.protocol === 'opcda' || source.builtin
      ? seeded
      : [defaultTagRow(source.protocol, 1, new Set())];
  return {
    version: 1,
    sourceId: source.id,
    revision: source.configRevision,
    protocol: source.protocol,
    ...(source.protocol === 'ads' ? { pointOutput: { policy: { mode: 'every' as const } } } : {}),
    ...(streamPoints ? { pollIntervalMs: 1000 } : pollIntervalMs !== undefined ? { pollIntervalMs } : {}),
    ...(qos !== undefined ? { qos } : {}),
    targetCollectionId,
    tags,
  };
}

export function enabledTags(spec: TagTableSpec): TagTableRow[] {
  return spec.tags.filter((tag) => tag.enabled);
}

function validateProtocolRow(protocol: Protocol, tag: TagTableRow): boolean {
  if (protocol === 'opcda')
    return Boolean(tag.fromSourceResource && tag.resourceRef.startsWith('opcda:') && !tag.writable);
  if (scalarProtocol(protocol))
    return (
      !tag.fromSourceResource &&
      !tag.writable &&
      !tag.jsonPath &&
      validScalar(protocol, tag.tagCode, tag.address ?? '') &&
      scalarType(protocol, tag.address ?? '') === tag.dataType
    );
  if (protocol === 'ads') {
    const { address, count, dataType, id } = adsPoint(tag);
    return (
      !tag.fromSourceResource &&
      !tag.writable &&
      /^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/.test(id) &&
      validAddress(address) &&
      adsValueType(dataType) === tag.dataType &&
      validAdsWidth(dataType, count)
    );
  }
  if (protocol === 'snmp')
    return Boolean(tag.fromSourceResource && tag.resourceRef.startsWith('snmp:') && !tag.writable);
  if (protocol === 'modbus-tcp') {
    const table = tag.modbusTable;
    const addr = tag.modbusAddress ?? 0;
    const qty = tag.modbusQuantity ?? 1;
    if (!table || !['holding-register', 'input-register', 'coil', 'discrete-input'].includes(table)) return false;
    const maxQty = table === 'coil' || table === 'discrete-input' ? 2000 : 125;
    if (!Number.isInteger(addr) || addr < 0 || addr > 65535) return false;
    if (!Number.isInteger(qty) || qty < 1 || qty > maxQty || addr + qty > 65536) return false;
    return true;
  }
  if (protocol === 's7') {
    const area = tag.s7Area ?? 'db';
    const dt = tag.s7DataType ?? 'float32';
    const start = tag.s7Start ?? 0;
    const width = S7_WIRE_WIDTHS[dt] ?? 4;
    const size = tag.s7Size ?? width;
    if (!['db', 'merker', 'input', 'output'].includes(area)) return false;
    if (
      area === 'db' &&
      (!Number.isInteger(tag.s7DbNumber) || (tag.s7DbNumber ?? 0) < 1 || (tag.s7DbNumber ?? 0) > 65535)
    )
      return false;
    if (!Number.isInteger(start) || start < 0 || start > 65535) return false;
    if (!Number.isInteger(size) || size < 1 || start + size > 65536) return false;
    if (dt === 'string') return size <= 256;
    return size >= width && size % width === 0;
  }
  if (protocol === 'knxnet-ip') {
    return KNX_GROUP_RE.test(tag.knxGroupAddress ?? '') && KNX_DPT_RE.test(tag.knxDpt ?? '');
  }
  if (protocol === 'bacnet-ip') {
    const objType = tag.bacnetObjectType ?? 0;
    const inst = tag.bacnetInstance ?? 0;
    const prop = tag.bacnetProperty ?? 85;
    return (
      Number.isInteger(objType) &&
      objType >= 0 &&
      objType <= 1023 &&
      Number.isInteger(inst) &&
      inst >= 0 &&
      inst <= 4194302 &&
      Number.isInteger(prop) &&
      prop >= 1 &&
      prop <= 255
    );
  }
  if (protocol === 'mqtt') {
    const topic = effectiveTagResourceRef(protocol, tag).replace(/^mqtt:/, '');
    return topic.length > 0 && !/\s/.test(topic);
  }
  return true;
}

export function tagTableIssues(spec?: TagTableSpec): string[] {
  if (!spec) return ['missing'];
  const active = enabledTags(spec);
  if (active.length === 0) return ['noTags'];
  if (scalarProtocol(spec.protocol) && active.length > scalarLimit) return ['invalidAddress'];
  if (spec.protocol === 'ads' && active.length > adsPointLimit) return ['invalidAddress'];
  const issues: string[] = [];
  const seenCodes = new Set<string>();
  for (const tag of active) {
    if (!TAG_CODE_RE.test(tag.tagCode)) issues.push('invalidTagCode');
    else if (seenCodes.has(tag.tagCode)) issues.push('duplicateTagCode');
    seenCodes.add(tag.tagCode);
    const ref = effectiveTagResourceRef(spec.protocol, tag);
    if (!ref) issues.push('missingResource');
    if (!validateProtocolRow(spec.protocol, tag)) issues.push('invalidAddress');
    if (
      spec.protocol === 'knxnet-ip' &&
      KNX_DPT_RE.test(tag.knxDpt ?? '') &&
      !KNX_SUPPORTED_DPT_PRIMARIES.has(knxPrimaryDPT(tag.knxDpt))
    ) {
      issues.push('dptUnsupported');
    }
    if (tag.scale !== undefined && (!Number.isFinite(tag.scale) || tag.scale === 0)) issues.push('invalidScale');
    if (tag.offset !== undefined && !Number.isFinite(tag.offset)) issues.push('invalidOffset');
  }
  if (
    spec.pollIntervalMs !== undefined &&
    (spec.pollIntervalMs < (spec.protocol === 'opcda' ? 1000 : 100) ||
      spec.pollIntervalMs > (spec.adsMethod === 'subscribe' ? 60000 : 3600000))
  ) {
    issues.push('invalidPollInterval');
  }
  return [...new Set(issues)];
}

export function tagOutputPoints(spec: TagTableSpec) {
  return enabledTags(spec).map((tag) => ({
    key: tag.tagCode,
    label: tag.name && tag.name !== tag.tagCode ? tag.name + ' · ' + tag.tagCode : tag.tagCode,
    address: formatTagAddress(spec.protocol, tag),
    group: tag.group,
    type: tag.dataType,
    unit: tag.unit,
  }));
}

export function tagTriggerIssue(spec: TagTableSpec) {
  const issue = tagTableIssues(spec)[0];
  if (issue) return issue;
  if (!spec.pointOutput) return;
  if (!supportsTagOutput(spec.protocol)) return 'invalidPolicy';
  return pointOutputIssue(spec.pointOutput, tagOutputPoints(spec));
}

export function tagTableReady(spec?: TagTableSpec, hasPlannedTables = false): boolean {
  if (!spec || !hasRuntimeID(spec.sourceId) || !hasRuntimeID(spec.revision) || tagTriggerIssue(spec)) return false;
  if (hasPlannedTables) return true;
  if (spec.storageMode === 'record') {
    return enabledTags(spec).every((tag) => Boolean(tag.targetCollectionId?.trim() || spec.targetCollectionId.trim()));
  }
  return !!spec.targetCollectionId.trim();
}

export function isTagTableSpec(value: unknown): value is TagTableSpec {
  if (!value || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  return (
    v.version === 1 &&
    hasRuntimeID(v.sourceId) &&
    hasRuntimeID(v.revision) &&
    typeof v.protocol === 'string' &&
    typeof v.targetCollectionId === 'string' &&
    Array.isArray(v.tags)
  );
}

export function savedTagTable(document?: ProgramDocument): TagTableSpec | undefined {
  const raw = (document?.extensions as Record<string, unknown> | undefined)?.tagTable;
  if (!document || !isTagTableSpec(raw)) return;
  try {
    const spec = { ...raw, ...readPointOutput(document) };
    const compiled = tagTableProgram(document, spec);
    if (!isEqual(document.extensions?.pointOutput, compiled.extensions?.pointOutput)) return;
    if (!isEqual(document.sources, compiled.sources)) return;
    if (document.script === compiled.script) return spec;
    // Reopen an older wizard script only if its source bindings and script still match.
    const previous = compiled.script
      .replace('        sampleSchema,', '        current: sample,\n        quality: "Good",\n        sampleSchema,')
      .replace(', unset: ["current","quality"]', '');
    if (document.script === previous) return spec;
  } catch {
    return;
  }
}

export function uniqueTagResources(spec: TagTableSpec): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const tag of enabledTags(spec)) {
    const ref = effectiveTagResourceRef(spec.protocol, tag);
    if (!ref || seen.has(ref)) continue;
    seen.add(ref);
    out.push(ref);
  }
  return out;
}

export function compileTagTableAcquisition(spec: TagTableSpec): Record<string, unknown> {
  const active = enabledTags(spec);
  const acquisition: Record<string, unknown> = {};
  if (spec.protocol === 'mqtt') {
    if (spec.qos !== undefined) acquisition.qos = spec.qos;
    return acquisition;
  }
  if (spec.pollIntervalMs !== undefined) {
    acquisition.pollIntervalMs = spec.pollIntervalMs;
  }
  if (scalarProtocol(spec.protocol))
    return { ...acquisition, points: active.map((tag) => ({ id: tag.tagCode, address: tag.address, count: 1 })) };
  if (spec.protocol === 'ads')
    return { ...acquisition, ...(spec.adsMethod ? { method: spec.adsMethod } : {}), points: active.map(adsPoint) };
  const hasStreamOwned = active.some((tag) => !tag.fromSourceResource);
  if (!hasStreamOwned) {
    return acquisition;
  }
  if (spec.protocol === 'modbus-tcp') {
    const seen = new Set<string>();
    const ranges: ModbusRange[] = [];
    for (const tag of active) {
      const ref = effectiveTagResourceRef(spec.protocol, tag);
      const id = ref.replace(/^modbus:/, '');
      if (!id || seen.has(id)) continue;
      seen.add(id);
      const table = tag.modbusTable ?? 'holding-register';
      const minRegisters =
        (table === 'holding-register' || table === 'input-register') && tag.modbusEncoding
          ? MODBUS_ENCODING_META[tag.modbusEncoding].registers
          : 1;
      const quantity = Math.max(tag.modbusQuantity ?? 1, minRegisters);
      const canWrite = Boolean(tag.writable) && (table === 'holding-register' || table === 'coil');
      ranges.push({
        id,
        table,
        address: tag.modbusAddress ?? 0,
        quantity,
        ...(tag.modbusUnitId !== undefined ? { unitId: tag.modbusUnitId } : {}),
        ...(canWrite ? { writable: true } : {}),
      });
    }
    if (ranges.length > 0) acquisition.ranges = ranges;
  } else if (spec.protocol === 's7') {
    const seen = new Set<string>();
    const points: S7Point[] = [];
    for (const tag of active) {
      const ref = effectiveTagResourceRef(spec.protocol, tag);
      const id = ref.replace(/^s7:/, '');
      if (!id || seen.has(id)) continue;
      seen.add(id);
      const area = tag.s7Area ?? 'db';
      const dataType = tag.s7DataType ?? 'float32';
      const size = tag.s7Size ?? S7_WIRE_WIDTHS[dataType] ?? 4;
      points.push({
        id,
        area,
        ...(area === 'db' ? { dbNumber: tag.s7DbNumber ?? 1 } : {}),
        start: tag.s7Start ?? 0,
        size,
        dataType,
        ...(tag.writable ? { writable: true } : {}),
        ...(tag.unit?.trim() ? { unit: tag.unit.trim() } : {}),
      });
    }
    if (points.length > 0) acquisition.points = points;
  } else if (spec.protocol === 'knxnet-ip') {
    const seen = new Set<string>();
    const points: KNXPoint[] = [];
    for (const tag of active) {
      const ref = effectiveTagResourceRef(spec.protocol, tag);
      const id = ref.replace(/^knx:/, '');
      if (!id || seen.has(id)) continue;
      seen.add(id);
      points.push({
        id,
        groupAddress: (tag.knxGroupAddress ?? '1/0/1').trim(),
        dpt: (tag.knxDpt ?? '9.001').trim(),
        ...(tag.writable ? { writable: true } : {}),
        ...(tag.unit?.trim() ? { unit: tag.unit.trim() } : {}),
      });
    }
    if (points.length > 0) acquisition.points = points;
  } else if (spec.protocol === 'bacnet-ip') {
    const seen = new Set<string>();
    const points: BACnetPoint[] = [];
    for (const tag of active) {
      const ref = effectiveTagResourceRef(spec.protocol, tag);
      const id = ref.replace(/^bacnet:/, '');
      if (!id || seen.has(id)) continue;
      seen.add(id);
      points.push({
        id,
        objectType: tag.bacnetObjectType ?? 0,
        instance: tag.bacnetInstance ?? 0,
        property: tag.bacnetProperty ?? 85,
        ...(tag.writable ? { writable: true } : {}),
        ...(tag.unit?.trim() ? { unit: tag.unit.trim() } : {}),
      });
    }
    if (points.length > 0) acquisition.points = points;
  }
  return acquisition;
}

function tagSettings(spec: TagTableSpec, output: boolean) {
  const active = enabledTags(spec);
  const resources = uniqueTagResources(spec);
  const storageMode: TagStorageMode = spec.storageMode === 'record' ? 'record' : 'sample';
  const targetIds = [
    ...new Set(
      [spec.targetCollectionId, ...active.map((tag) => tag.targetCollectionId || spec.targetCollectionId)].filter(
        Boolean
      )
    ),
  ];
  const multiTarget = targetIds.length > 1;
  const compiledTags = active.map((tag) => {
    const ref = effectiveTagResourceRef(spec.protocol, tag);
    return {
      tagCode: tag.tagCode,
      name: tag.name || tag.tagCode,
      resourceRef: ref,
      address: formatTagAddress(spec.protocol, tag),
      dataType: tag.dataType,
      ...((!output || spec.protocol === 'modbus-tcp') && typeof tag.elementIndex === 'number'
        ? { elementIndex: tag.elementIndex }
        : {}),
      ...((!output || spec.protocol === 'modbus-tcp') && tag.modbusEncoding && tag.modbusEncoding !== 'uint16'
        ? { modbusEncoding: tag.modbusEncoding }
        : {}),
      ...(!output && tag.jsonPath?.trim() ? { jsonPath: tag.jsonPath.trim() } : {}),
      ...(typeof tag.scale === 'number' && tag.scale !== 1 ? { scale: tag.scale } : {}),
      ...(typeof tag.offset === 'number' && tag.offset !== 0 ? { offset: tag.offset } : {}),
      ...(tag.unit?.trim() ? { unit: tag.unit.trim() } : {}),
      ...(tag.writable ? { writable: true } : {}),
      ...(multiTarget ? { targetCollectionId: tag.targetCollectionId || spec.targetCollectionId } : {}),
    };
  });

  return { resources, storageMode, targetIds, multiTarget, compiledTags };
}

export function tagPointOutput(spec: TagTableSpec) {
  const { compiledTags } = tagSettings(spec, true);
  return { ...(spec.pointOutput ?? { policy: { mode: 'every' as const } }), tags: compiledTags };
}

const utf8 = new TextEncoder();
type TagSettings = ReturnType<typeof tagSettings>;

// 大点表按采集资源分组，每行只保留值。列名仅在解包函数中出现一次。
// 同一 Modbus 区间可对应多个点，不能按 resourceRef 覆盖前一个点。
function compactTagRows({ compiledTags }: TagSettings, output: boolean) {
  const fields = [
    'tagCode',
    'name',
    'address',
    'dataType',
    'unit',
    'writable',
    'targetCollectionId',
    ...(!output ? (['elementIndex', 'modbusEncoding', 'scale', 'offset', 'jsonPath'] as const) : []),
  ] as const;
  const columns = fields.filter((field) => compiledTags.some((tag) => tag[field] !== undefined));
  const rows: Record<string, unknown[][]> = Object.create(null);
  for (const tag of compiledTags) {
    (rows[tag.resourceRef] ??= []).push(columns.map((field) => tag[field]));
  }
  const properties = columns.map((field, i) => `${field}: row[${i}]`);
  return [
    `const TAGS = ${JSON.stringify(rows)};`,
    `function unpackTag(resourceRef, row) { return {resourceRef, ${properties.join(', ')}}; }`,
  ];
}

export function compileTagTableScript(spec: TagTableSpec, compact = false): string {
  const settings = tagSettings(spec, !!spec.pointOutput);
  const script = buildTagTableScript(spec, settings);
  // 小点表保持已有标准模板及其后端批处理优化，通配符订阅仍沿用原匹配逻辑。
  if (!supportsTagOutput(spec.protocol) || (!compact && utf8.encode(script).length <= MAX_STREAM_SCRIPT_BYTES))
    return script;
  return buildTagTableScript(spec, settings, compactTagRows(settings, !!spec.pointOutput));
}

function buildTagTableScript(spec: TagTableSpec, settings: TagSettings, compact?: string[]): string {
  const { resources, storageMode, targetIds, multiTarget, compiledTags } = settings;
  const target = spec.pointOutput ? (targetIds[0] ?? '') : spec.targetCollectionId;
  const registration = [
    'module.exports = api => {',
    '  const source = api.sources.use("tags");',
    ...(multiTarget
      ? [
          '  const outputs = {',
          ...targetIds.map(
            (cid) =>
              `    ${JSON.stringify(cid)}: api.uns.use(${JSON.stringify({ collectionId: cid, access: 'write' })}),`
          ),
          '  };',
        ]
      : [`  const output = api.uns.use(${JSON.stringify({ collectionId: target, access: 'write' })});`]),
    `  api.stream.onMessage({ id: "collect", source, resourceRefs: ${compact ? 'Object.keys(TAGS)' : JSON.stringify(resources)}${spec.protocol === 'mqtt' && spec.qos !== undefined ? `, qos: ${spec.qos}` : ''} }, async ctx => {`,
  ];
  if (spec.pointOutput) {
    // This input has already been decoded, scaled and filtered by the Stream's acquisition handler.
    return [
      ...(compact ?? [
        'const TAGS = ' + JSON.stringify(Object.fromEntries(compiledTags.map((tag) => [tag.tagCode, tag]))) + ';',
      ]),
      ...registration,
      '    const point = ctx.input;',
      '    const recordId = point.recordId;',
      ...(compact
        ? [
            '    const row = TAGS[ctx.resourceRef]?.find((item) => item[0] === recordId);',
            '    const tag = row && unpackTag(ctx.resourceRef, row);',
          ]
        : ['    const tag = TAGS[recordId];']),
      '    if (!tag || tag.tagCode !== recordId || tag.resourceRef !== ctx.resourceRef) return;',
      ...(multiTarget ? ['    const output = outputs[tag.targetCollectionId];'] : []),
      '    const good = point.quality === "good" && point.statusCode === "Good";',
      ...(storageMode === 'record'
        ? ['    if (good) await output.write({ recordId, mode: "upsert", record: { value: point.value } });']
        : [
            '    const sampleSchema = { type: "object", properties: { value: { type: tag.dataType } } };',
            '    const record = { name: tag.name, nodeId: tag.resourceRef, address: tag.address, dataType: tag.dataType, unit: tag.unit || "", writable: Boolean(tag.writable), sampleSchema };',
            '    const sample = good ? { value: point.value } : {};',
            '    await output.write({ recordId, mode: "upsert", record, unset: ["current","quality"], sample, time: point.sampleTime, quality: good ? "Good" : "Bad" });',
          ]),
      '  });',
      '};',
    ].join('\n');
  }
  const tagLoop = compact
    ? ['    for (const row of TAGS[ref] || []) {', '      const tag = unpackTag(ref, row);']
    : ['    for (const tag of TAGS) {', '      if (!matchesResource(tag.resourceRef, ref)) continue;'];
  const helperLines = [
    '// Managed by Tier0 multi-protocol Tag Table acquisition editor.',
    `const PROTOCOL = ${JSON.stringify(spec.protocol)};`,
    ...(compact ?? [`const TAGS = ${JSON.stringify(compiledTags, null, 2)};`]),
    '',
    'function readPath(obj, path) {',
    '  if (!path) return obj;',
    '  let cur = obj;',
    '  for (const seg of path.replace(/^\\$\\.?/, "").split(".").filter(Boolean)) {',
    '    if (cur === null || cur === undefined || typeof cur !== "object") return undefined;',
    '    if (!Object.prototype.hasOwnProperty.call(cur, seg)) return undefined;',
    '    cur = cur[seg];',
    '  }',
    '  return cur;',
    '}',
    '',
    'function matchesResource(pattern, actual) {',
    '  if (pattern === actual) return true;',
    '  if (PROTOCOL !== "mqtt" || !pattern.startsWith("mqtt:") || !actual.startsWith("mqtt:")) return false;',
    '  const pParts = pattern.slice(5).split("/");',
    '  const aParts = actual.slice(5).split("/");',
    '  for (let i = 0; i < pParts.length; i++) {',
    '    if (pParts[i] === "#") return true;',
    '    if (i >= aParts.length) return false;',
    '    if (pParts[i] !== "+" && pParts[i] !== aParts[i]) return false;',
    '  }',
    '  return pParts.length === aParts.length;',
    '}',
    '',
    'function wildcardRelativeSegments(pattern, actual) {',
    '  if (PROTOCOL !== "mqtt" || (!pattern.includes("+") && !pattern.includes("#"))) return [];',
    '  const pParts = pattern.slice(5).split("/");',
    '  const aParts = actual.slice(5).split("/");',
    '  const captured = [];',
    '  for (let i = 0; i < pParts.length; i++) {',
    '    if (pParts[i] === "#") {',
    '      for (let j = i; j < aParts.length; j++) if (aParts[j]) captured.push(aParts[j]);',
    '      break;',
    '    }',
    '    if (pParts[i] === "+" && i < aParts.length && aParts[i]) captured.push(aParts[i]);',
    '  }',
    '  return captured;',
    '}',
    '',
    'function flattenScalars(obj, prefix, depth, out) {',
    '  if (!obj || typeof obj !== "object" || Array.isArray(obj) || depth > 4) return;',
    '  for (const key of Object.keys(obj)) {',
    '    if (out.length >= 64) return;',
    '    const val = obj[key];',
    '    const path = prefix ? `${prefix}.${key}` : key;',
    '    if (typeof val === "boolean") out.push({ path, value: val, type: "boolean" });',
    '    else if (typeof val === "number" && Number.isFinite(val)) out.push({ path, value: val, type: Number.isInteger(val) ? "integer" : "number" });',
    '    else if (typeof val === "string") out.push({ path, value: val, type: "string" });',
    '    else if (val && typeof val === "object" && !Array.isArray(val)) flattenScalars(val, path, depth + 1, out);',
    '  }',
    '}',
  ];

  if (storageMode === 'record') {
    const recordIdField = (spec.recordIdField ?? '').trim();
    const lines = [
      ...helperLines,
      `const RECORD_ID_FIELD = ${JSON.stringify(recordIdField)};`,
      '',
      ...registration,
      '    const ref = ctx.resourceRef || "";',
      '    const payload = ctx.input;',
      ...tagLoop,
      '      const raw = tag.jsonPath ? readPath(payload, tag.jsonPath) : payload;',
      '      if (raw === null || raw === undefined) continue;',
      '      const record = raw && typeof raw === "object" && !Array.isArray(raw) ? raw : { value: raw };',
      '      const segs = wildcardRelativeSegments(tag.resourceRef, ref);',
      '      const fromField = RECORD_ID_FIELD ? readPath(record, RECORD_ID_FIELD) : undefined;',
      '      const rawId = fromField !== undefined && fromField !== null && String(fromField).trim() ? String(fromField).trim() : (segs.length ? segs.join("_") : (tag.tagCode || "latest"));',
      '      const recordId = rawId.replace(/[^A-Za-z0-9_.:-]+/g, "_").replace(/^[^A-Za-z0-9]+/, "").slice(0, 128) || "latest";',
      multiTarget
        ? '      const targetOutput = outputs[tag.targetCollectionId]; if (!targetOutput) continue; await targetOutput.write({ recordId, mode: "upsert", record });'
        : '      await output.write({ recordId, mode: "upsert", record });',
      '    }',
      '  });',
      '};',
    ];
    return lines.join('\n');
  }

  const lines = [
    ...helperLines,
    '',
    'function decodeModbusRegisters(encoding, regs, idx) {',
    '  const w0 = Number(regs[idx]) & 0xffff;',
    '  if (encoding === "int16") return (w0 << 16) >> 16;',
    '  if (regs.length <= idx + 1) return undefined;',
    '  const w1 = Number(regs[idx + 1]) & 0xffff;',
    '  const hi = encoding.endsWith("-le") ? w1 : w0;',
    '  const lo = encoding.endsWith("-le") ? w0 : w1;',
    '  const buf = new ArrayBuffer(4);',
    '  const view = new DataView(buf);',
    '  view.setUint16(0, hi, false);',
    '  view.setUint16(2, lo, false);',
    '  if (encoding.startsWith("float32")) return view.getFloat32(0, false);',
    '  if (encoding.startsWith("int32")) return view.getInt32(0, false);',
    '  return view.getUint32(0, false);',
    '}',
    '',
    'function extractRawValue(tag, payload) {',
    ...(spec.protocol === 'opcda'
      ? ['  return payload && typeof payload === "object" ? payload.value : undefined;']
      : []),
    '  if (tag.jsonPath) return readPath(payload, tag.jsonPath);',
    '  const regs = Array.isArray(payload) ? payload : payload && typeof payload === "object" && Array.isArray(payload.values) ? payload.values : null;',
    '  if (regs) {',
    '    const idx = typeof tag.elementIndex === "number" ? tag.elementIndex : 0;',
    '    if (tag.modbusEncoding) return decodeModbusRegisters(tag.modbusEncoding, regs, idx);',
    '    return regs[idx];',
    '  }',
    '  if (payload && typeof payload === "object" && !Array.isArray(payload) && Object.keys(payload).length === 1 && Object.prototype.hasOwnProperty.call(payload, "value")) {',
    '    return payload.value;',
    '  }',
    '  return payload;',
    '}',
    '',
    'function coerceAndScale(tag, raw) {',
    '  if (raw === null || raw === undefined) return undefined;',
    '  if (tag.dataType === "boolean") {',
    '    if (typeof raw === "boolean") return raw;',
    '    if (raw === 1 || raw === "true" || raw === "1") return true;',
    '    if (raw === 0 || raw === "false" || raw === "0") return false;',
    '    return undefined;',
    '  }',
    '  if (tag.dataType === "string") return String(raw);',
    ...(spec.protocol === 'snmp' ? ['  if (typeof raw === "string") return undefined;'] : []),
    '  const num = typeof raw === "number" ? raw : Number(raw);',
    '  if (!Number.isFinite(num)) return undefined;',
    '  const scaled = num * (tag.scale ?? 1) + (tag.offset ?? 0);',
    '  if (tag.dataType === "integer") return Math.round(scaled);',
    '  return scaled;',
    '}',
    '',
    ...registration,
    '    const ref = ctx.resourceRef || "";',
    '    const payload = ctx.input;',
    ...(spec.protocol === 'opcda'
      ? [
          '    const ts = payload && typeof payload.sampleTime === "number" && payload.sampleTime > 0 ? payload.sampleTime : (typeof ctx.receivedAt === "number" && ctx.receivedAt > 0 ? ctx.receivedAt : Date.now());',
          '    const quality = payload && payload.statusCode === "good" ? "Good" : payload && payload.statusCode === "uncertain" ? "Uncertain" : "Bad";',
        ]
      : ['    const ts = typeof ctx.receivedAt === "number" && ctx.receivedAt > 0 ? ctx.receivedAt : Date.now();']),
    ...tagLoop,
    '      const segs = wildcardRelativeSegments(tag.resourceRef, ref);',
    '      const suffix = segs.join("_");',
    '      const baseId = suffix ? `${tag.tagCode}_${suffix}`.replace(/[^A-Za-z0-9_.:-]+/g, "_").slice(0, 128) : tag.tagCode;',
    '      const baseName = segs.length ? `${tag.name} (${segs.join("/")})` : tag.name;',
    '      const raw = extractRawValue(tag, payload);',
    '      if (!tag.jsonPath && raw && typeof raw === "object" && !Array.isArray(raw)) {',
    '        const expanded = [];',
    '        flattenScalars(raw, "", 0, expanded);',
    '        for (const item of expanded) {',
    '          const fieldSlug = item.path.replace(/[^A-Za-z0-9_.:-]+/g, "_");',
    '          const recordId = `${baseId}_${fieldSlug}`.slice(0, 128);',
    '          const sampleSchema = { type: "object", properties: { value: { type: item.type } } };',
    '          const record = { name: `${baseName}.${item.path}`, nodeId: `${ref}#${item.path}`, address: `${tag.address} (${item.path})`, dataType: item.type, unit: tag.unit || "", writable: Boolean(tag.writable), sampleSchema };',
    multiTarget
      ? `          const targetOutput = outputs[tag.targetCollectionId]; if (!targetOutput) continue; await targetOutput.write({ recordId, mode: "upsert", record, unset: ["current","quality"], sample: { value: item.value }, time: ts, quality: ${spec.protocol === 'opcda' ? 'quality' : '"Good"'} });`
      : `          await output.write({ recordId, mode: "upsert", record, unset: ["current","quality"], sample: { value: item.value }, time: ts, quality: ${spec.protocol === 'opcda' ? 'quality' : '"Good"'} });`,
    '        }',
    '        continue;',
    '      }',
    '      const value = coerceAndScale(tag, raw);',
    '      if (value === undefined) continue;',
    '      const recordId = baseId;',
    ...(spec.protocol === 'opcda'
      ? [
          '      const sampleSchema = { type: "object", properties: { value: { type: tag.dataType }, qualityWord: { type: "integer" }, hresult: { type: "integer" } } };',
          '      const sample = { value, qualityWord: payload.qualityWord, hresult: payload.hresult };',
        ]
      : [
          '      const sampleSchema = { type: "object", properties: { value: { type: tag.dataType } } };',
          '      const sample = { value };',
        ]),
    '      const record = {',
    '        name: baseName,',
    '        nodeId: ref,',
    '        address: tag.address,',
    '        dataType: tag.dataType,',
    '        unit: tag.unit || "",',
    '        writable: Boolean(tag.writable),',
    '        sampleSchema,',
    '      };',
    multiTarget
      ? `      const targetOutput = outputs[tag.targetCollectionId]; if (!targetOutput) continue; await targetOutput.write({ recordId, mode: "upsert", record, unset: ["current","quality"], sample, time: ts, quality: ${spec.protocol === 'opcda' ? 'quality' : '"Good"'} });`
      : `      await output.write({ recordId, mode: "upsert", record, unset: ["current","quality"], sample, time: ts, quality: ${spec.protocol === 'opcda' ? 'quality' : '"Good"'} });`,
    '    }',
    '  });',
    '};',
  ];
  return lines.join('\n');
}

export function tagTableProgram(base: ProgramDocument, spec: TagTableSpec, compact = false): ProgramDocument {
  const resources = uniqueTagResources(spec);
  const acquisition = compileTagTableAcquisition(spec);
  const existingExtensions =
    base.extensions && typeof base.extensions === 'object' ? { ...(base.extensions as Record<string, unknown>) } : {};
  const { pointOutput, ...settings } = spec;
  delete existingExtensions.pointOutput;
  delete existingExtensions.acquisition;
  delete existingExtensions.workflow;
  delete existingExtensions.writeback;
  return {
    ...base,
    timeoutMs: Math.max(base.timeoutMs || 5000, 5000),
    script: compileTagTableScript(spec, compact),
    sources: [
      {
        alias: 'tags',
        sourceId: String(spec.sourceId),
        configRevision: spec.revision,
        resources,
        ...(Object.keys(acquisition).length > 0 ? { acquisition } : {}),
      },
    ],
    extensions: {
      ...existingExtensions,
      tagTable: settings,
      ...(pointOutput && { pointOutput: tagPointOutput(spec) }),
    },
  };
}

export const TAG_TABLE_CSV_HEADER =
  'tagCode,name,addressSpec,dataType,jsonPath,scale,offset,unit,writable,group,enabled,modbusUnitId,modbusEncoding,elementIndex';

function encodeAddressSpec(protocol: Protocol, tag: TagTableRow): string {
  if (scalarProtocol(protocol)) return tag.address ?? '';
  if (protocol === 'modbus-tcp') {
    return `${tag.modbusTable ?? 'holding-register'}:${tag.modbusAddress ?? 0}:${tag.modbusQuantity ?? 1}`;
  }
  if (protocol === 's7') {
    const area = tag.s7Area ?? 'db';
    const areaCode = S7_AREA_CODES[area] ?? area.toUpperCase();
    const head = area === 'db' ? `DB${tag.s7DbNumber ?? 1}.${tag.s7Start ?? 0}` : `${areaCode}.${tag.s7Start ?? 0}`;
    return `${head}:${tag.s7DataType ?? 'float32'}`;
  }
  if (protocol === 'knxnet-ip') {
    return `${tag.knxGroupAddress ?? '1/0/1'}:${tag.knxDpt ?? '9.001'}`;
  }
  if (protocol === 'bacnet-ip') {
    return `${tag.bacnetObjectType ?? 0}:${tag.bacnetInstance ?? 0}:${tag.bacnetProperty ?? 85}`;
  }
  return effectiveTagResourceRef(protocol, tag).replace(/^mqtt:/, '');
}

export function exportTagTableCsv(tags: TagTableRow[], protocol: Protocol = 'mqtt'): string {
  const escape = (v: unknown) => {
    const s = typeof v === 'string' ? v.replace(/^(['=+@-])/, "'$1") : String(v ?? '');
    return /[",\n\r]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
  };
  const rows = tags.map((t) =>
    [
      t.tagCode,
      t.name,
      encodeAddressSpec(protocol, t),
      t.dataType,
      t.jsonPath ?? '',
      t.scale ?? 1,
      t.offset ?? 0,
      t.unit ?? '',
      t.writable ? 'true' : 'false',
      t.group,
      t.enabled,
      t.modbusUnitId,
      t.modbusEncoding,
      t.elementIndex,
    ]
      .map(escape)
      .join(',')
  );
  return [TAG_TABLE_CSV_HEADER, ...rows].join('\n');
}

export function parseTagTableCsv(
  text: string,
  protocol: Protocol,
  existingTags: TagTableRow[] = [],
  onError?: (row: number, field: string) => void
): TagTableRow[] {
  const input = text.replace(/^\uFEFF/, '');
  let lines: string[][];
  try {
    lines = csvRows(input, /^[^\t,\r\n]*\t/.test(input) ? '\t' : ',');
  } catch (error) {
    onError?.(error instanceof Error && 'row' in error && typeof error.row === 'number' ? error.row : 1, 'CSV');
    return [];
  }
  if (!lines.length) return [];
  const start = lines[0][0].trim().toLowerCase() === 'tagcode' ? 1 : 0;
  const seen = new Set(existingTags.map((t) => t.tagCode));
  const out: TagTableRow[] = [];
  for (let i = start; i < lines.length; i++) {
    const invalid = (field = 'addressSpec'): TagTableRow[] => {
      onError?.(i + 1, field);
      return [];
    };
    const cols = lines[i].map((c) => c.trim().replace(/^'(?=['=+@-])/, ''));
    const rawCode = cols[0];
    const addrSpec = cols[2];
    if (!rawCode) return invalid('tagCode');
    if (!addrSpec) return invalid();
    const tagCode = sanitizeTagCode(rawCode, seen);
    const rawType = (cols[3] || 'number').toLowerCase();
    if (!['number', 'integer', 'boolean', 'string'].includes(rawType)) return invalid('dataType');
    const dataType = rawType as TagDataType;
    const jsonPath = cols[4] || undefined;
    const scale = Number(cols[5] || 1);
    const offset = Number(cols[6] || 0);
    if (!Number.isFinite(scale) || scale === 0) return invalid('scale');
    if (!Number.isFinite(offset)) return invalid('offset');
    const unit = cols[7] || undefined;
    if (cols[8] && !/^(true|false|1|0)$/i.test(cols[8])) return invalid('writable');
    if (cols[10] && !/^(true|false|1|0)$/i.test(cols[10])) return invalid('enabled');
    const writable = /^(true|1)$/i.test(cols[8]);

    const row: TagTableRow = {
      id: `csv-${i}-${tagCode}`,
      enabled: !/^(false|0)$/i.test(cols[10]),
      ...(cols[9] ? { group: cols[9] } : {}),
      tagCode,
      name: cols[1] || tagCode,
      resourceRef: `${protocolPrefix(protocol)}${tagCode}`,
      dataType,
      ...(jsonPath ? { jsonPath } : {}),
      scale,
      offset,
      ...(unit ? { unit } : {}),
      writable,
    };

    if (scalarProtocol(protocol)) {
      row.address = addrSpec;
      row.dataType = scalarType(protocol, addrSpec);
    } else if (protocol === 'modbus-tcp') {
      if (!/^(holding-register|input-register|coil|discrete-input):\d+(:\d+)?$/.test(addrSpec)) return invalid();
      const [table, addr, qty] = addrSpec.split(':');
      row.modbusTable = table as ModbusTableType;
      row.modbusAddress = Number(addr);
      row.modbusQuantity = Number(qty ?? 1);
      if (cols[11]) {
        const unitId = Number(cols[11]);
        if (!Number.isInteger(unitId) || unitId < 1 || unitId > 247) return invalid('modbusUnitId');
        row.modbusUnitId = unitId;
      }
      if (cols[12]) {
        if (!Object.hasOwn(MODBUS_ENCODING_META, cols[12]) || table === 'coil' || table === 'discrete-input')
          return invalid('modbusEncoding');
        row.modbusEncoding = cols[12] as ModbusEncoding;
      }
      row.elementIndex = Number(cols[13] || 0);
      const width = row.modbusEncoding ? MODBUS_ENCODING_META[row.modbusEncoding].registers : 1;
      if (!Number.isInteger(row.elementIndex) || row.elementIndex < 0 || row.elementIndex + width > row.modbusQuantity)
        return invalid('elementIndex');
    } else if (protocol === 's7') {
      const [loc, wireTypeRaw, extra] = addrSpec.split(':');
      if (extra !== undefined || !Object.hasOwn(S7_WIRE_WIDTHS, wireTypeRaw)) return invalid();
      const wireType = wireTypeRaw as S7WireType;
      const dbMatch = /^DB(\d+)\.(\d+)$/i.exec(loc || '');
      const areaMatch = /^([A-Z]+)\.(\d+)$/i.exec(loc);
      const csvArea = areaMatch && S7_CSV_AREAS.get(areaMatch[1].toUpperCase());
      if (dbMatch) {
        row.s7Area = 'db';
        row.s7DbNumber = Number(dbMatch[1]);
        row.s7Start = Number(dbMatch[2]);
      } else if (areaMatch && csvArea) {
        row.s7Area = csvArea;
        row.s7Start = Number(areaMatch[2]);
      } else {
        return invalid();
      }
      row.s7DataType = wireType;
      row.s7Size = S7_WIRE_WIDTHS[wireType];
      row.dataType = normalizeS7Type(wireType);
    } else if (protocol === 'knxnet-ip') {
      if (addrSpec.split(':').length !== 2) return invalid();
      const [groupAddress, dpt] = addrSpec.split(':');
      row.knxGroupAddress = groupAddress;
      row.knxDpt = dpt;
      row.dataType = normalizeKnxType(row.knxDpt);
    } else if (protocol === 'bacnet-ip') {
      if (!/^\d+:\d+:\d+$/.test(addrSpec)) return invalid();
      [row.bacnetObjectType, row.bacnetInstance, row.bacnetProperty] = addrSpec.split(':').map(Number);
    } else if (protocol === 'mqtt') {
      const topic = addrSpec.replace(/^mqtt:/, '');
      row.resourceRef = `mqtt:${topic}`;
      row.writable = !topic.includes('+') && !topic.includes('#');
    }
    if (!validateProtocolRow(protocol, row)) return invalid();
    row.address = formatTagAddress(protocol, row);
    out.push(row);
  }
  return out;
}

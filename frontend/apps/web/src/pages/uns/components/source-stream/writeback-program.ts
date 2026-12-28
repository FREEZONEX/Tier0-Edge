import { type RuntimeInt64, hasRuntimeID } from '../../../../apis/core-api/runtime-int64.ts';
import type { ProgramDocument, Protocol, Source } from '@/apis/core-api/source-stream';
import {
  defaultValueForKind,
  opcdaWriteValueType,
  protocolSupportsLiveReadback,
  resolveProtocolAdapter,
  type WritebackCandidate,
  type WritebackTransport,
  type WritebackValueKind,
} from './protocol-adapters.ts';
import {
  BACNET_OBJECT_LABELS,
  S7_WIRE_WIDTHS,
  type ModbusTableType,
  type S7AreaType,
  type S7WireType,
  type TagTableRow,
} from './tag-table-acquisition.ts';

export type WritebackHttpMethod = 'POST' | 'PUT' | 'PATCH' | 'DELETE';

export type WritebackTarget = {
  id: string;
  label: string;
  resourceRef: string;
  valueKind: WritebackValueKind;
  defaultValue: unknown;
  allowOverride: boolean;
  dataType?: string;
  unit?: string;
  min?: number;
  max?: number;
  allowedValues?: (string | number | boolean)[];
  quantity?: number;
  httpMethod?: WritebackHttpMethod;
  httpPath?: string;
  /** Stream-owned protocol range/point descriptor for connection-only fieldbus Sources. */
  pointAcquisition?: Record<string, unknown>;
};

export type WritebackSpec = {
  version: 1;
  sourceId: RuntimeInt64;
  revision: RuntimeInt64;
  protocol: Protocol;
  transport: WritebackTransport;
  entryId: string;
  verifyReadback: boolean;
  requireConfirm: boolean;
  requireReason: boolean;
  targets: WritebackTarget[];
  /** Optional Stream-owned protocol points/ranges for connection-only fieldbus Sources. */
  acquisition?: Record<string, unknown>;
};

export type WritebackValidationIssue =
  | 'required'
  | 'invalidNumber'
  | 'invalidInteger'
  | 'invalidBoolean'
  | 'invalidString'
  | 'invalidArrayLength'
  | 'invalidUint16'
  | 'belowMin'
  | 'aboveMax'
  | 'notAllowed';

const S7_AREA_VALUES = new Set(['db', 'merker', 'input', 'output']);
const S7_AREA_ALIASES: Record<string, S7AreaType> = { m: 'merker', i: 'input', q: 'output' };
const S7_AREA_CODES: Record<string, string> = { db: 'DB', merker: 'M', input: 'I', output: 'Q' };

/** Maps legacy m/i/q S7 areas to the db/merker/input/output enum the runtime accepts. */
export function normalizeS7Area(area: unknown): S7AreaType {
  const value = String(area ?? '')
    .trim()
    .toLowerCase();
  if (S7_AREA_VALUES.has(value)) return value as S7AreaType;
  return S7_AREA_ALIASES[value] ?? 'db';
}

/** Rewrites legacy S7 area values inside a stored pointAcquisition/acquisition tree. */
function normalizeS7Acquisition<T>(value: T): T {
  if (Array.isArray(value)) return value.map(normalizeS7Acquisition) as T;
  if (!value || typeof value !== 'object') return value;
  const record = value as Record<string, unknown>;
  return {
    ...record,
    ...(typeof record.area === 'string' ? { area: normalizeS7Area(record.area) } : {}),
    ...(Array.isArray(record.points) ? { points: record.points.map(normalizeS7Acquisition) } : {}),
    ...(Array.isArray(record.ranges) ? { ranges: record.ranges.map(normalizeS7Acquisition) } : {}),
  } as T;
}

export function sanitizeTargetId(raw: string, existing: Set<string>): string {
  const cleaned = raw
    .replace(/^(opcua|opcda|modbus|s7|knx|bacnet|mqtt|http):/i, '')
    .replace(/[^a-zA-Z0-9_]+/g, '_')
    .replace(/^_+|_+$/g, '')
    .slice(0, 40);
  const base = cleaned || 'target';
  if (!existing.has(base)) return base;
  let n = 2;
  while (existing.has(`${base}_${n}`)) n++;
  return `${base}_${n}`;
}

export function targetFromCandidate(candidate: WritebackCandidate, existing: Set<string>): WritebackTarget {
  const id = sanitizeTargetId(candidate.label || candidate.resourceRef, existing);
  return {
    id,
    label: candidate.label || candidate.resourceRef,
    resourceRef: candidate.resourceRef,
    valueKind: candidate.valueKind,
    defaultValue: candidate.defaultValue,
    allowOverride: true,
    dataType: candidate.dataType,
    unit: candidate.unit,
    quantity: candidate.quantity,
    ...(candidate.pointAcquisition ? { pointAcquisition: candidate.pointAcquisition } : {}),
  };
}

function s7WritebackValueKind(wireType: string): WritebackValueKind {
  switch (wireType) {
    case 'bool':
      return 'boolean';
    case 'byte':
    case 'int16':
    case 'uint16':
    case 'int32':
    case 'uint32':
      return 'integer';
    case 'string':
      return 'string';
    default:
      return 'number';
  }
}

function knxWritebackValueKind(dpt: string): WritebackValueKind {
  const primary = Number(String(dpt || '').split('.')[0]);
  if (primary === 1) return 'boolean';
  if (primary === 5 || primary === 12 || primary === 13) return 'integer';
  if (primary === 16) return 'string';
  return 'number';
}

export type ManualFieldbusTargetDraft = {
  pointId: string;
  label?: string;
  unit?: string;
  // Modbus TCP
  modbusTable?: ModbusTableType;
  modbusAddress?: number;
  modbusQuantity?: number;
  modbusUnitId?: number;
  // Siemens S7
  s7Area?: S7AreaType;
  s7DbNumber?: number;
  s7Start?: number;
  s7DataType?: S7WireType;
  // KNXnet/IP
  knxGroupAddress?: string;
  knxDpt?: string;
  // BACnet/IP
  bacnetObjectType?: number;
  bacnetInstance?: number;
  bacnetProperty?: number;
};

const KNX_GROUP_ADDR_RE = /^([0-9]{1,2})\/([0-9]{1,2})\/([0-9]{1,3})$/;
const KNX_DPT_VAL_RE = /^[0-9]{1,3}\.[0-9]{3}$/;

/** Converts a writable TagTableRow from a Collect Stream into a selectable WritebackCandidate. */
export function fieldbusCandidateFromTagRow(
  protocol: Protocol,
  tag: TagTableRow,
  streamName?: string
): WritebackCandidate | undefined {
  if (!tag.enabled || !tag.writable) return undefined;
  const bareId = (tag.resourceRef || tag.tagCode).replace(/^(modbus|s7|knx|bacnet):/i, '').trim();
  if (!bareId) return undefined;

  if (protocol === 'modbus-tcp') {
    const table = tag.modbusTable ?? 'holding-register';
    if (table !== 'holding-register' && table !== 'coil') return undefined;
    const quantity = Math.max(1, tag.modbusQuantity ?? 1);
    const maxQty = table === 'coil' ? 1968 : 123;
    if (quantity > maxQty) return undefined;
    const valueKind: WritebackValueKind = table === 'coil' ? 'boolean-array' : 'uint16-array';
    const address = tag.modbusAddress ?? 0;
    const rangeDef: Record<string, unknown> = {
      id: bareId,
      table,
      address,
      quantity,
      ...(tag.modbusUnitId !== undefined ? { unitId: tag.modbusUnitId } : {}),
      writable: true,
    };
    return {
      resourceRef: `modbus:${bareId}`,
      label: tag.name || bareId,
      valueKind,
      defaultValue: defaultValueForKind(valueKind, quantity),
      dataType: `${table}[${quantity}]`,
      unit: tag.unit,
      quantity,
      detail: `${table} @${address} (len ${quantity})`,
      ...(!tag.fromSourceResource ? { pointAcquisition: rangeDef } : {}),
      ...(streamName ? { sourceStreamName: streamName } : {}),
    };
  }

  if (protocol === 's7') {
    const area = normalizeS7Area(tag.s7Area);
    const dataType = tag.s7DataType ?? 'float32';
    const start = tag.s7Start ?? 0;
    const size = tag.s7Size ?? S7_WIRE_WIDTHS[dataType] ?? 4;
    const dbNumber = tag.s7DbNumber ?? 1;
    const valueKind = s7WritebackValueKind(dataType);
    const areaDesc = area === 'db' ? `DB${dbNumber}.${start}` : `${S7_AREA_CODES[area] ?? area.toUpperCase()}.${start}`;
    const pointDef: Record<string, unknown> = {
      id: bareId,
      area,
      ...(area === 'db' ? { dbNumber } : {}),
      start,
      size,
      dataType,
      writable: true,
      ...(tag.unit ? { unit: tag.unit } : {}),
    };
    return {
      resourceRef: `s7:${bareId}`,
      label: tag.name || bareId,
      valueKind,
      defaultValue: defaultValueForKind(valueKind),
      dataType,
      unit: tag.unit,
      detail: `${areaDesc} (${dataType})`,
      ...(!tag.fromSourceResource ? { pointAcquisition: pointDef } : {}),
      ...(streamName ? { sourceStreamName: streamName } : {}),
    };
  }

  if (protocol === 'knxnet-ip') {
    const groupAddress = (tag.knxGroupAddress || '').trim();
    const dpt = (tag.knxDpt || '1.001').trim();
    if (!KNX_GROUP_ADDR_RE.test(groupAddress) || !KNX_DPT_VAL_RE.test(dpt)) return undefined;
    const valueKind = knxWritebackValueKind(dpt);
    const pointDef: Record<string, unknown> = {
      id: bareId,
      groupAddress,
      dpt,
      writable: true,
      ...(tag.unit ? { unit: tag.unit } : {}),
    };
    return {
      resourceRef: `knx:${bareId}`,
      label: tag.name || bareId,
      valueKind,
      defaultValue: defaultValueForKind(valueKind),
      dataType: `DPT ${dpt}`,
      unit: tag.unit,
      detail: `${groupAddress} (DPT ${dpt})`,
      ...(!tag.fromSourceResource ? { pointAcquisition: pointDef } : {}),
      ...(streamName ? { sourceStreamName: streamName } : {}),
    };
  }

  if (protocol === 'bacnet-ip') {
    const objectType = tag.bacnetObjectType ?? 1;
    const instance = tag.bacnetInstance ?? 0;
    const property = tag.bacnetProperty ?? 85;
    const valueKind: WritebackValueKind = objectType === 4 || objectType === 5 ? 'boolean' : 'number';
    const objLabel = BACNET_OBJECT_LABELS[objectType] ?? `obj:${objectType}`;
    const pointDef: Record<string, unknown> = {
      id: bareId,
      objectType,
      instance,
      property,
      writable: true,
      ...(tag.unit ? { unit: tag.unit } : {}),
    };
    return {
      resourceRef: `bacnet:${bareId}`,
      label: tag.name || bareId,
      valueKind,
      defaultValue: defaultValueForKind(valueKind),
      dataType: `${objLabel}#${instance}`,
      unit: tag.unit,
      detail: `${objLabel}#${instance}.prop:${property}`,
      ...(!tag.fromSourceResource ? { pointAcquisition: pointDef } : {}),
      ...(streamName ? { sourceStreamName: streamName } : {}),
    };
  }

  return undefined;
}

/** Builds a WritebackTarget with Stream-owned pointAcquisition from manual fieldbus inputs. */
export function buildManualFieldbusTarget(
  protocol: Protocol,
  draft: ManualFieldbusTargetDraft,
  existingIds: Set<string>
): WritebackTarget | undefined {
  const cleanId = sanitizeTargetId(draft.pointId.trim(), existingIds);
  if (!draft.pointId.trim()) return undefined;
  const label = draft.label?.trim() || cleanId;
  const unit = draft.unit?.trim() || undefined;

  if (protocol === 'modbus-tcp') {
    const table = draft.modbusTable === 'coil' ? 'coil' : 'holding-register';
    const address = Math.max(0, Math.min(65535, Math.floor(draft.modbusAddress ?? 0)));
    const maxQty = table === 'coil' ? 1968 : 123;
    const quantity = Math.max(1, Math.min(maxQty, Math.floor(draft.modbusQuantity ?? 1)));
    const valueKind: WritebackValueKind = table === 'coil' ? 'boolean-array' : 'uint16-array';
    return {
      id: cleanId,
      label,
      resourceRef: `modbus:${cleanId}`,
      valueKind,
      defaultValue: defaultValueForKind(valueKind, quantity),
      allowOverride: true,
      dataType: `${table}[${quantity}]`,
      unit,
      quantity,
      pointAcquisition: {
        id: cleanId,
        table,
        address,
        quantity,
        ...(typeof draft.modbusUnitId === 'number' ? { unitId: draft.modbusUnitId } : {}),
        writable: true,
      },
    };
  }

  if (protocol === 's7') {
    const area = normalizeS7Area(draft.s7Area);
    const dataType: S7WireType = draft.s7DataType ?? 'float32';
    const start = Math.max(0, Math.min(65535, Math.floor(draft.s7Start ?? 0)));
    const dbNumber = Math.max(1, Math.min(65535, Math.floor(draft.s7DbNumber ?? 1)));
    const size = S7_WIRE_WIDTHS[dataType] ?? 4;
    const valueKind = s7WritebackValueKind(dataType);
    return {
      id: cleanId,
      label,
      resourceRef: `s7:${cleanId}`,
      valueKind,
      defaultValue: defaultValueForKind(valueKind),
      allowOverride: true,
      dataType,
      unit,
      pointAcquisition: {
        id: cleanId,
        area,
        ...(area === 'db' ? { dbNumber } : {}),
        start,
        size,
        dataType,
        writable: true,
        ...(unit ? { unit } : {}),
      },
    };
  }

  if (protocol === 'knxnet-ip') {
    const groupAddress = (draft.knxGroupAddress ?? '').trim();
    const dpt = (draft.knxDpt ?? '1.001').trim();
    if (!KNX_GROUP_ADDR_RE.test(groupAddress) || !KNX_DPT_VAL_RE.test(dpt)) return undefined;
    const valueKind = knxWritebackValueKind(dpt);
    return {
      id: cleanId,
      label,
      resourceRef: `knx:${cleanId}`,
      valueKind,
      defaultValue: defaultValueForKind(valueKind),
      allowOverride: true,
      dataType: `DPT ${dpt}`,
      unit,
      pointAcquisition: {
        id: cleanId,
        groupAddress,
        dpt,
        writable: true,
        ...(unit ? { unit } : {}),
      },
    };
  }

  if (protocol === 'bacnet-ip') {
    const objectType = draft.bacnetObjectType ?? 1;
    const instance = Math.max(0, Math.min(4194302, Math.floor(draft.bacnetInstance ?? 0)));
    const property = Math.max(1, Math.min(255, Math.floor(draft.bacnetProperty ?? 85)));
    const valueKind: WritebackValueKind = objectType === 4 || objectType === 5 ? 'boolean' : 'number';
    const objLabel = BACNET_OBJECT_LABELS[objectType] ?? `obj:${objectType}`;
    return {
      id: cleanId,
      label,
      resourceRef: `bacnet:${cleanId}`,
      valueKind,
      defaultValue: defaultValueForKind(valueKind),
      allowOverride: true,
      dataType: `${objLabel}#${instance}`,
      unit,
      pointAcquisition: {
        id: cleanId,
        objectType,
        instance,
        property,
        writable: true,
        ...(unit ? { unit } : {}),
      },
    };
  }

  return undefined;
}

/** Merges Stream-owned pointAcquisition across all selected targets (with legacy spec.acquisition fallback). */
export function buildWritebackAcquisition(spec: WritebackSpec): Record<string, unknown> | undefined {
  if (spec.protocol === 'modbus-tcp') {
    const byId = new Map<string, Record<string, unknown>>();
    for (const target of spec.targets) {
      const pa = target.pointAcquisition;
      if (!pa) continue;
      const list = Array.isArray(pa.ranges) ? (pa.ranges as Record<string, unknown>[]) : [pa];
      for (const item of list) {
        if (item && typeof item.id === 'string') byId.set(item.id, item);
      }
    }
    if (byId.size > 0) return { ranges: [...byId.values()] };
  } else if (spec.protocol === 's7' || spec.protocol === 'knxnet-ip' || spec.protocol === 'bacnet-ip') {
    const byId = new Map<string, Record<string, unknown>>();
    for (const target of spec.targets) {
      const pa = target.pointAcquisition;
      if (!pa) continue;
      const list = Array.isArray(pa.points) ? (pa.points as Record<string, unknown>[]) : [pa];
      for (const item of list) {
        if (item && typeof item.id === 'string') byId.set(item.id, normalizeS7Acquisition(item));
      }
    }
    if (byId.size > 0) return { points: [...byId.values()] };
  }
  return spec.acquisition && Object.keys(spec.acquisition).length > 0 ? spec.acquisition : undefined;
}

export function initialWritebackSpec(source: Source): WritebackSpec | undefined {
  const adapter = resolveProtocolAdapter(source);
  if (!adapter.capabilities.writeback || !adapter.capabilities.writebackTransport) return undefined;
  const transport = adapter.capabilities.writebackTransport;
  const targets: WritebackTarget[] = [];
  if (transport === 'http-request') {
    targets.push({
      id: 'command',
      label: 'Command',
      resourceRef: 'http:POST:/',
      valueKind: 'json',
      defaultValue: {},
      allowOverride: true,
      httpMethod: 'POST',
      httpPath: '/',
    });
  }
  return {
    version: 1,
    sourceId: source.id,
    revision: source.configRevision,
    protocol: source.protocol,
    transport,
    entryId: 'writeback',
    verifyReadback: adapter.capabilities.supportsLiveReadback,
    requireConfirm: true,
    requireReason: false,
    targets,
  };
}

export function validateWritebackValue(target: WritebackTarget, value: unknown): WritebackValidationIssue | undefined {
  if (value === undefined) return 'required';
  switch (target.valueKind) {
    case 'boolean':
      if (typeof value !== 'boolean') return 'invalidBoolean';
      break;
    case 'integer':
      if (typeof value !== 'number' || !Number.isFinite(value) || !Number.isInteger(value)) return 'invalidInteger';
      if (typeof target.min === 'number' && value < target.min) return 'belowMin';
      if (typeof target.max === 'number' && value > target.max) return 'aboveMax';
      break;
    case 'number':
      if (typeof value !== 'number' || !Number.isFinite(value)) return 'invalidNumber';
      if (typeof target.min === 'number' && value < target.min) return 'belowMin';
      if (typeof target.max === 'number' && value > target.max) return 'aboveMax';
      break;
    case 'string':
      if (typeof value !== 'string') return 'invalidString';
      break;
    case 'uint16-array': {
      if (!Array.isArray(value)) return 'invalidArrayLength';
      if (typeof target.quantity === 'number' && value.length !== target.quantity) return 'invalidArrayLength';
      for (const item of value) {
        if (typeof item !== 'number' || !Number.isInteger(item) || item < 0 || item > 65535) return 'invalidUint16';
        if (typeof target.min === 'number' && item < target.min) return 'belowMin';
        if (typeof target.max === 'number' && item > target.max) return 'aboveMax';
      }
      break;
    }
    case 'boolean-array': {
      if (!Array.isArray(value)) return 'invalidArrayLength';
      if (typeof target.quantity === 'number' && value.length !== target.quantity) return 'invalidArrayLength';
      for (const item of value) {
        if (typeof item !== 'boolean') return 'invalidBoolean';
      }
      break;
    }
    case 'json':
    default:
      break;
  }
  if (target.allowedValues && target.allowedValues.length > 0) {
    if (!target.allowedValues.some((allowed) => allowed === value)) return 'notAllowed';
  }
  return undefined;
}

export function writebackTargetReady(spec: WritebackSpec, target: WritebackTarget): boolean {
  if (!target.id.trim() || !target.label.trim()) return false;
  if (spec.transport === 'http-request') {
    if (!target.httpMethod || !['POST', 'PUT', 'PATCH', 'DELETE'].includes(target.httpMethod)) return false;
    if (!target.httpPath || !target.httpPath.startsWith('/')) return false;
  } else {
    if (!target.resourceRef.trim()) return false;
    if (spec.transport === 'mqtt-publish') {
      const topic = target.resourceRef.replace(/^mqtt:/, '');
      if (!topic || topic.includes('+') || topic.includes('#')) return false;
    }
  }
  if (typeof target.min === 'number' && typeof target.max === 'number' && target.min > target.max) return false;
  return validateWritebackValue(target, target.defaultValue) === undefined;
}

export function writebackReady(spec?: WritebackSpec): boolean {
  if (
    !spec ||
    !hasRuntimeID(spec.sourceId) ||
    !hasRuntimeID(spec.revision) ||
    !spec.entryId.trim() ||
    spec.targets.length === 0
  )
    return false;
  const ids = new Set<string>();
  for (const target of spec.targets) {
    if (ids.has(target.id) || !writebackTargetReady(spec, target)) return false;
    ids.add(target.id);
  }
  return true;
}

function isWritebackSpec(value: unknown): value is WritebackSpec {
  if (!value || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  return (
    v.version === 1 &&
    hasRuntimeID(v.sourceId) &&
    hasRuntimeID(v.revision) &&
    typeof v.protocol === 'string' &&
    typeof v.transport === 'string' &&
    typeof v.entryId === 'string' &&
    Array.isArray(v.targets)
  );
}

export function savedWriteback(document?: ProgramDocument): WritebackSpec | undefined {
  const raw = (document?.extensions as Record<string, unknown> | undefined)?.writeback;
  if (!isWritebackSpec(raw)) return undefined;
  if (raw.protocol !== 's7') return raw;
  return {
    ...raw,
    targets: raw.targets.map((target) => ({
      ...target,
      ...(target.pointAcquisition ? { pointAcquisition: normalizeS7Acquisition(target.pointAcquisition) } : {}),
    })),
    ...(raw.acquisition ? { acquisition: normalizeS7Acquisition(raw.acquisition) } : {}),
  };
}

/** Normalize both execution UIs before invoking a published writeback program. */
export function prepareWritebackInput(
  input: unknown,
  selectedIds: string[],
  targetCount: number | undefined,
  supportsSelection: boolean
) {
  const invalid = { issue: 'Writeback.invalidSelection', payload: undefined } as const;
  if (!input || typeof input !== 'object' || Array.isArray(input)) return invalid;
  const request = input as Record<string, unknown>;
  if (
    request.mode !== undefined &&
    request.mode !== 'execute' &&
    request.mode !== 'rollback' &&
    request.mode !== 'preview'
  )
    return invalid;
  const values = request.values === undefined ? {} : request.values;
  if (!values || typeof values !== 'object' || Array.isArray(values)) return invalid;
  const keys = Object.keys(values);
  const ids = request.targetIds === undefined ? keys : request.targetIds;
  if (!Array.isArray(ids) || !ids.length) return invalid;
  const allowed = new Set(selectedIds);
  if (ids.some((id) => typeof id !== 'string' || !allowed.has(id))) return invalid;
  const targets = new Set<string>(ids);
  if (targets.size !== ids.length || keys.some((key) => !targets.has(key))) return invalid;
  if (targetCount === undefined || (targets.size < targetCount && !supportsSelection))
    return { issue: 'Writeback.republishForSelection' } as const;
  return { payload: { ...request, targetIds: [...targets], values } };
}

function uniqueResources(spec: WritebackSpec): string[] {
  if (spec.transport === 'http-request') return [];
  const seen = new Set<string>();
  const out: string[] = [];
  for (const target of spec.targets) {
    const ref = target.resourceRef.trim();
    if (!ref || seen.has(ref)) continue;
    seen.add(ref);
    out.push(ref);
  }
  return out;
}

export function compileWritebackScript(spec: WritebackSpec): string {
  const supportsReadback = protocolSupportsLiveReadback(spec.protocol);
  const runtimeTargets = spec.targets.map((t) => {
    const valueType =
      spec.protocol === 'ads' && t.dataType === 'REAL'
        ? 'r4'
        : spec.protocol === 'opcda'
          ? opcdaWriteValueType(t.dataType)
          : undefined;
    return {
      id: t.id,
      label: t.label,
      resourceRef: t.resourceRef,
      valueKind: t.valueKind,
      defaultValue: t.defaultValue,
      allowOverride: t.allowOverride,
      ...(valueType ? { valueType } : {}),
      ...(typeof t.min === 'number' ? { min: t.min } : {}),
      ...(typeof t.max === 'number' ? { max: t.max } : {}),
      ...(t.allowedValues && t.allowedValues.length > 0 ? { allowedValues: t.allowedValues } : {}),
      ...(typeof t.quantity === 'number' ? { quantity: t.quantity } : {}),
      ...(t.httpMethod ? { httpMethod: t.httpMethod } : {}),
      ...(t.httpPath ? { httpPath: t.httpPath } : {}),
    };
  });

  const lines = [
    '// Managed by Tier0 multi-protocol controlled writeback editor.',
    `const TRANSPORT = ${JSON.stringify(spec.transport)};`,
    `const PROTOCOL = ${JSON.stringify(spec.protocol)};`,
    `const SUPPORTS_READBACK = ${JSON.stringify(supportsReadback)};`,
    `const VERIFY_READBACK = ${JSON.stringify(supportsReadback && spec.verifyReadback)};`,
    `const TARGETS = ${JSON.stringify(runtimeTargets, null, 2)};`,
    '',
    'function extractReadValue(response) {',
    '  if (response && typeof response === "object" && !Array.isArray(response)) {',
    '    if (Object.prototype.hasOwnProperty.call(response, "value")) return response.value;',
    '    if (Object.prototype.hasOwnProperty.call(response, "values")) return response.values;',
    '  }',
    '  return response;',
    '}',
    '',
    'function validateValue(target, value) {',
    '  if (value === undefined) return "Missing value for " + target.label;',
    '  if (target.valueKind === "boolean" && typeof value !== "boolean") return target.label + " requires a boolean";',
    '  if (target.valueKind === "integer") {',
    '    if (typeof value !== "number" || !Number.isFinite(value) || !Number.isInteger(value)) return target.label + " requires an integer";',
    '    if (typeof target.min === "number" && value < target.min) return target.label + " is below min " + target.min;',
    '    if (typeof target.max === "number" && value > target.max) return target.label + " exceeds max " + target.max;',
    '  }',
    '  if (target.valueKind === "number") {',
    '    if (typeof value !== "number" || !Number.isFinite(value)) return target.label + " requires a finite number";',
    '    if (typeof target.min === "number" && value < target.min) return target.label + " is below min " + target.min;',
    '    if (typeof target.max === "number" && value > target.max) return target.label + " exceeds max " + target.max;',
    '  }',
    '  if (target.valueKind === "string" && typeof value !== "string") return target.label + " requires a string";',
    '  if (target.valueKind === "uint16-array") {',
    '    if (!Array.isArray(value) || (typeof target.quantity === "number" && value.length !== target.quantity)) return target.label + " length mismatch";',
    '    for (let i = 0; i < value.length; i++) {',
    '      const v = value[i];',
    '      if (typeof v !== "number" || !Number.isInteger(v) || v < 0 || v > 65535) return target.label + "[" + i + "] must be uint16";',
    '      if (typeof target.min === "number" && v < target.min) return target.label + "[" + i + "] is below min " + target.min;',
    '      if (typeof target.max === "number" && v > target.max) return target.label + "[" + i + "] exceeds max " + target.max;',
    '    }',
    '  }',
    '  if (target.valueKind === "boolean-array") {',
    '    if (!Array.isArray(value) || (typeof target.quantity === "number" && value.length !== target.quantity)) return target.label + " length mismatch";',
    '    for (let i = 0; i < value.length; i++) {',
    '      if (typeof value[i] !== "boolean") return target.label + "[" + i + "] must be boolean";',
    '    }',
    '  }',
    '  if (Array.isArray(target.allowedValues) && target.allowedValues.length > 0 && !target.allowedValues.includes(value)) {',
    '    return target.label + " is not in allowedValues";',
    '  }',
    '  return null;',
    '}',
    '',
    'module.exports = api => {',
    '  const source = api.sources.use("device");',
    `  api.stream.onRequest({ id: ${JSON.stringify(spec.entryId)} }, async ctx => {`,
    '    const input = ctx && ctx.input && typeof ctx.input === "object" ? ctx.input : {};',
    '    const mode = input.mode === "preview" || input.mode === "rollback" ? input.mode : "execute";',
    '    const reason = typeof input.reason === "string" ? input.reason : "";',
    '    const overrides = input.values && typeof input.values === "object" ? input.values : {};',
    '    const selectedIds = Array.isArray(input.targetIds) && input.targetIds.length > 0 ? new Set(input.targetIds.map(String)) : null;',
    '    if (mode === "preview") {',
    '      const snapshot = {};',
    '      if (!SUPPORTS_READBACK) return { mode, protocol: PROTOCOL, supported: false, snapshot };',
    '      for (const target of TARGETS) {',
    '        if (selectedIds && !selectedIds.has(target.id)) continue;',
    '        try {',
    '          const raw = await source.read(target.resourceRef);',
    '          snapshot[target.id] = {',
    '            ok: true,',
    '            value: extractReadValue(raw),',
    '            statusCode: raw && typeof raw === "object" ? raw.statusCode : undefined,',
    '          };',
    '        } catch (err) {',
    '          snapshot[target.id] = { ok: false, error: err && err.message ? err.message : String(err) };',
    '        }',
    '      }',
    '      return { mode, protocol: PROTOCOL, supported: true, snapshot };',
    '    }',
    '    const planned = [];',
    '    for (const target of TARGETS) {',
    '      if (selectedIds && !selectedIds.has(target.id)) continue;',
    '      const hasOverride = Object.prototype.hasOwnProperty.call(overrides, target.id);',
    '      if (mode === "rollback" && !hasOverride) continue;',
    '      const value = mode === "rollback" ? overrides[target.id] : (target.allowOverride && hasOverride ? overrides[target.id] : target.defaultValue);',
    '      const issue = validateValue(target, value);',
    '      if (issue) throw new Error(issue);',
    '      planned.push({ target, value });',
    '    }',
    '    if (planned.length === 0) throw new Error("No writeback targets selected");',
    '    const results = [];',
    '    let succeeded = 0;',
    '    let failed = 0;',
    '    for (const item of planned) {',
    '      const { target, value } = item;',
    '      let before;',
    '      if (SUPPORTS_READBACK) {',
    '        try { before = extractReadValue(await source.read(target.resourceRef)); } catch (_) {}',
    '      }',
    '      try {',
    '        let rawReceipt;',
    '        if (TRANSPORT === "modbus-range") {',
    '          rawReceipt = await source.write(target.resourceRef, { values: value });',
    '        } else if (TRANSPORT === "mqtt-publish") {',
    '          rawReceipt = await source.publish(target.resourceRef, value);',
    '        } else if (TRANSPORT === "http-request") {',
    '          rawReceipt = await source.request({ method: target.httpMethod || "POST", path: target.httpPath || "/", json: value });',
    ...(spec.transport === 'sql-target'
      ? [
          '        } else if (TRANSPORT === "sql-target") {',
          '          rawReceipt = await source.write(target.resourceRef, value);',
        ]
      : []),
    '        } else if (PROTOCOL === "opcda" && target.valueType) {',
    '          rawReceipt = await source.write(target.resourceRef, { value, valueType: target.valueType });',
    '        } else {',
    '          rawReceipt = await source.write(target.resourceRef, { value });',
    '        }',
    spec.transport === 'sql-target' ? '        let after = rawReceipt && rawReceipt.readback;' : '        let after;',
    '        let verified;',
    '        if (VERIFY_READBACK) {',
    '          try {',
    '            after = extractReadValue(await source.read(target.resourceRef));',
    '            verified = target.valueType === "r4" && typeof after === "number" && typeof value === "number"',
    '              ? Math.fround(after) === Math.fround(value)',
    '              : JSON.stringify(after) === JSON.stringify(value);',
    '          } catch (_) {}',
    '        }',
    '        succeeded++;',
    '        results.push({',
    '          id: target.id,',
    '          label: target.label,',
    '          resourceRef: target.resourceRef,',
    '          before,',
    '          target: value,',
    '          after,',
    '          verified,',
    '          ok: true,',
    '          statusCode: rawReceipt && typeof rawReceipt === "object" ? (rawReceipt.statusCode || rawReceipt.status) : undefined,',
    '          receipt: rawReceipt && typeof rawReceipt === "object" ? rawReceipt.receipt : undefined,',
    ...(spec.transport === 'sql-target'
      ? [
          '          operation: rawReceipt && rawReceipt.operation, rowsAffected: rawReceipt && rawReceipt.rowsAffected,',
        ]
      : []),
    '        });',
    '      } catch (err) {',
    ...(spec.transport === 'sql-target'
      ? ['        throw err;']
      : [
          '        failed++;',
          '        results.push({',
          '          id: target.id,',
          '          label: target.label,',
          '          resourceRef: target.resourceRef,',
          '          before,',
          '          target: value,',
          '          ok: false,',
          '          error: err && err.message ? err.message : String(err),',
          '        });',
        ]),
    '      }',
    '    }',
    '    return { mode, protocol: PROTOCOL, reason, ok: failed === 0, succeeded, failed, results };',
    '  });',
    '};',
  ];
  return lines.join('\n');
}

export function writebackProgram(base: ProgramDocument, spec: WritebackSpec): ProgramDocument {
  const resources = uniqueResources(spec);
  const effectiveAcquisition = buildWritebackAcquisition(spec);
  const existingExtensions =
    base.extensions && typeof base.extensions === 'object' ? { ...(base.extensions as Record<string, unknown>) } : {};
  delete existingExtensions.acquisition;
  delete existingExtensions.workflow;
  return {
    ...base,
    timeoutMs: Math.max(base.timeoutMs || 5000, 5000),
    script: compileWritebackScript(spec),
    sources: [
      {
        alias: 'device',
        sourceId: String(spec.sourceId),
        configRevision: spec.revision,
        ...(resources.length > 0 ? { resources } : {}),
        ...(effectiveAcquisition ? { acquisition: effectiveAcquisition } : {}),
      },
    ],
    extensions: {
      ...existingExtensions,
      writeback: spec,
    },
  };
}

export function makeDefaultValuesMap(spec: WritebackSpec): Record<string, unknown> {
  const values: Record<string, unknown> = {};
  for (const target of spec.targets) {
    values[target.id] =
      target.defaultValue !== undefined ? target.defaultValue : defaultValueForKind(target.valueKind, target.quantity);
  }
  return values;
}

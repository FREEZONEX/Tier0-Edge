import type { NativeResource, Protocol, Source } from '@/apis/core-api/source-stream';
import { isOdbc, isOdbcWriter, odbcTargets, splitNames } from './odbc.ts';
import { adsValueType } from './ads-points.ts';
import { influxDestination } from './source-types.ts';

export type StreamIntent = 'collect' | 'writeback' | 'workflow';

export type WritebackTransport =
  'opcua-variable' | 'modbus-range' | 'fieldbus-point' | 'mqtt-publish' | 'http-request' | 'sql-target';

export type WritebackValueKind =
  'number' | 'integer' | 'boolean' | 'string' | 'uint16-array' | 'boolean-array' | 'json';

export type WritebackCandidate = {
  resourceRef: string;
  label: string;
  valueKind: WritebackValueKind;
  defaultValue: unknown;
  dataType?: string;
  unit?: string;
  quantity?: number;
  detail?: string;
  /** Optional Stream-owned protocol range/point definition for connection-only fieldbus Sources. */
  pointAcquisition?: Record<string, unknown>;
  /** Optional originating collect Stream name when imported from a Tag Table Stream. */
  sourceStreamName?: string;
};

export type ProtocolAdapterId =
  | 'opcua'
  | 'opcda'
  | 'modbus-tcp'
  | 'ads'
  | 'ethercat'
  | 'io-link'
  | 'keyence-iv2'
  | 'profinet-io'
  | 'profibus-dp'
  | 's7'
  | 'knxnet-ip'
  | 'bacnet-ip'
  | 'snmp'
  | 'mqtt'
  | 'odbc'
  | 'http-client'
  | 'readonly';

export type StreamProtocolCapabilities = {
  collectionStyle: 'opcua-point-wizard' | 'tag-table-wizard' | 'workflow';
  writeback: boolean;
  writebackTransport?: WritebackTransport;
  supportsLiveReadback: boolean;
  supportsBrowse: boolean;
  supportsManualTargetInput: boolean;
};

export interface StreamProtocolAdapter {
  id: ProtocolAdapterId;
  matches: (source: Source) => boolean;
  capabilities: StreamProtocolCapabilities;
  availableIntents: (source: Source) => StreamIntent[];
  listWritableCandidates: (source: Source) => WritebackCandidate[];
}

export function opcuaValueKind(dataType?: string, valueRank?: number): WritebackValueKind {
  const normalized = String(dataType ?? '')
    .replace(/^ns=0;/, '')
    .trim();
  if (typeof valueRank === 'number' && valueRank >= 1) return 'json';
  switch (normalized) {
    case 'i=1':
    case 'Boolean':
      return 'boolean';
    case 'i=2':
    case 'i=3':
    case 'i=4':
    case 'i=5':
    case 'i=6':
    case 'i=7':
    case 'SByte':
    case 'Byte':
    case 'Int16':
    case 'UInt16':
    case 'Int32':
    case 'UInt32':
      return 'integer';
    case 'i=10':
    case 'i=11':
    case 'Float':
    case 'Double':
      return 'number';
    case 'i=12':
    case 'i=13':
    case 'String':
    case 'DateTime':
      return 'string';
    default:
      return 'number';
  }
}

export function defaultValueForKind(kind: WritebackValueKind, quantity = 1): unknown {
  switch (kind) {
    case 'boolean':
      return false;
    case 'integer':
    case 'number':
      return 0;
    case 'string':
      return '';
    case 'uint16-array':
      return Array.from({ length: Math.max(1, quantity) }, () => 0);
    case 'boolean-array':
      return Array.from({ length: Math.max(1, quantity) }, () => false);
    case 'json':
    default:
      return {};
  }
}

export function opcdaResourceItemId(resource: Pick<NativeResource, 'id' | 'metadata'>): string {
  const metadata = resource.metadata?.itemId;
  if (typeof metadata === 'string' && metadata) return metadata;
  return resource.id.startsWith('opcda:') ? resource.id.slice('opcda:'.length) : resource.id;
}

export function opcdaResourceIsItem({ metadata }: Pick<NativeResource, 'metadata'>): boolean {
  // 兼容只返回 browsable 的节点。新版同一 ItemID 可同时是分支和点位。
  return metadata?.isItem === true || (metadata?.isItem === undefined && !metadata?.browsable);
}

/** Maps OPC DA data type metadata names to writeback form kinds. */
export function opcdaValueKind(dataType?: string): WritebackValueKind {
  const normalized = String(dataType ?? '')
    .trim()
    .toLowerCase();
  if (['bool', 'boolean', 'vt_bool'].includes(normalized)) return 'boolean';
  if (['string', 'bstr', 'vt_bstr', 'date', 'datetime', 'filetime'].includes(normalized)) return 'string';
  if (
    [
      'byte',
      'sbyte',
      'short',
      'ushort',
      'word',
      'dword',
      'int',
      'uint',
      'int8',
      'uint8',
      'int16',
      'uint16',
      'int32',
      'uint32',
      'int64',
      'uint64',
      'integer',
    ].includes(normalized)
  )
    return 'integer';
  if (['float', 'double', 'real', 'real4', 'real8', 'single', 'number', 'decimal', 'currency'].includes(normalized))
    return 'number';
  return 'number';
}

/** Maps OPC DA data type metadata to the target's runtime VARIANT type hint. */
export function opcdaWriteValueType(dataType?: string): string | undefined {
  const normalized = String(dataType ?? '')
    .trim()
    .toLowerCase();
  if (['bool', 'boolean', 'vt_bool'].includes(normalized)) return 'bool';
  if (['string', 'bstr', 'vt_bstr', 'date', 'datetime', 'filetime'].includes(normalized)) return 'string';
  if (['byte', 'uint8', 'ui1'].includes(normalized)) return 'ui1';
  if (['ushort', 'word', 'uint16', 'ui2'].includes(normalized)) return 'ui2';
  if (['uint', 'uint32', 'dword', 'ui4'].includes(normalized)) return 'ui4';
  if (['uint64', 'ui8'].includes(normalized)) return 'ui8';
  if (['sbyte', 'short', 'int', 'int8', 'int16', 'int32', 'int64', 'integer'].includes(normalized)) return 'i4';
  if (['float', 'real', 'real4', 'single'].includes(normalized)) return 'r4';
  if (['double', 'real8', 'decimal', 'currency'].includes(normalized)) return 'r8';
  return undefined;
}

function s7ValueKind(dataType: string): WritebackValueKind {
  switch (dataType) {
    case 'bool':
      return 'boolean';
    case 'byte':
    case 'int16':
    case 'uint16':
    case 'int32':
    case 'uint32':
      return 'integer';
    case 'float32':
    case 'float64':
      return 'number';
    case 'string':
      return 'string';
    default:
      return 'number';
  }
}

function knxValueKind(dpt: string): WritebackValueKind {
  const primary = Number(String(dpt || '').split('.')[0]);
  if (primary === 1) return 'boolean';
  if (primary === 5 || primary === 12 || primary === 13) return 'integer';
  if (primary === 16) return 'string';
  return 'number';
}

export function isWritableOpcuaResource(resource: NativeResource): boolean {
  const m = resource.metadata;
  if (!m) return false;
  const nodeClass = Number(m.nodeClass);
  if (nodeClass !== 2) return false;
  return resource.models.includes('subscribe');
}

export function opcuaCandidateFromResource(resource: NativeResource): WritebackCandidate {
  const m = resource.metadata ?? {};
  const dataType = typeof m.dataType === 'string' ? m.dataType : undefined;
  const valueRank = typeof m.valueRank === 'number' ? m.valueRank : undefined;
  const valueKind = opcuaValueKind(dataType, valueRank);
  const nodeId = typeof m.nodeId === 'string' ? m.nodeId : resource.id.replace(/^opcua:/, '');
  const unit = typeof m.engineeringUnit === 'string' ? m.engineeringUnit : undefined;
  return {
    resourceRef: resource.id.startsWith('opcua:') ? resource.id : `opcua:${nodeId}`,
    label: resource.name || nodeId,
    valueKind,
    defaultValue: defaultValueForKind(valueKind),
    dataType: dataType?.replace(/^ns=0;/, ''),
    unit,
    detail: nodeId,
  };
}

const opcuaClientAdapter: StreamProtocolAdapter = {
  id: 'opcua',
  matches: (source) => source.protocol === 'opcua' && source.document?.role !== 'server',
  capabilities: {
    collectionStyle: 'opcua-point-wizard',
    writeback: true,
    writebackTransport: 'opcua-variable',
    supportsLiveReadback: true,
    supportsBrowse: true,
    supportsManualTargetInput: true,
  },
  availableIntents: () => ['collect', 'writeback', 'workflow'],
  listWritableCandidates: (source) =>
    (source.resources ?? []).filter(isWritableOpcuaResource).map(opcuaCandidateFromResource),
};

const modbusTcpAdapter: StreamProtocolAdapter = {
  id: 'modbus-tcp',
  matches: (source) => source.protocol === 'modbus-tcp',
  capabilities: {
    collectionStyle: 'tag-table-wizard',
    writeback: true,
    writebackTransport: 'modbus-range',
    supportsLiveReadback: true,
    supportsBrowse: false,
    supportsManualTargetInput: true,
  },
  availableIntents: () => ['collect', 'writeback', 'workflow'],
  listWritableCandidates: (source) => {
    const ranges = source.document?.modbus?.ranges ?? [];
    const results: WritebackCandidate[] = [];
    for (const r of ranges) {
      const canWrite =
        r.writable !== false &&
        ((r.table === 'holding-register' && r.quantity <= 123) || (r.table === 'coil' && r.quantity <= 1968));
      if (!canWrite) continue;
      const valueKind: WritebackValueKind = r.table === 'coil' ? 'boolean-array' : 'uint16-array';
      results.push({
        resourceRef: `modbus:${r.id}`,
        label: r.id,
        valueKind,
        defaultValue: defaultValueForKind(valueKind, r.quantity),
        dataType: `${r.table}[${r.quantity}]`,
        quantity: r.quantity,
        detail: `${r.table} @${r.address} (len ${r.quantity})`,
      });
    }
    return results;
  },
};

const s7Adapter: StreamProtocolAdapter = {
  id: 's7',
  matches: (source) => source.protocol === 's7',
  capabilities: {
    collectionStyle: 'tag-table-wizard',
    writeback: true,
    writebackTransport: 'fieldbus-point',
    supportsLiveReadback: true,
    supportsBrowse: false,
    supportsManualTargetInput: true,
  },
  availableIntents: () => ['collect', 'writeback', 'workflow'],
  listWritableCandidates: (source) =>
    (source.document?.s7?.points ?? [])
      .filter((point) => point.writable)
      .map((point) => {
        const valueKind = s7ValueKind(point.dataType);
        const areaDesc =
          point.area === 'db' ? `DB${point.dbNumber ?? 0}.${point.start}` : `${point.area}.${point.start}`;
        return {
          resourceRef: `s7:${point.id}`,
          label: point.id,
          valueKind,
          defaultValue: defaultValueForKind(valueKind),
          dataType: point.dataType,
          unit: point.unit,
          detail: `${areaDesc} (${point.dataType})`,
        };
      }),
};

const knxAdapter: StreamProtocolAdapter = {
  id: 'knxnet-ip',
  matches: (source) => source.protocol === 'knxnet-ip',
  capabilities: {
    collectionStyle: 'tag-table-wizard',
    writeback: true,
    writebackTransport: 'fieldbus-point',
    supportsLiveReadback: true,
    supportsBrowse: false,
    supportsManualTargetInput: true,
  },
  availableIntents: () => ['collect', 'writeback', 'workflow'],
  listWritableCandidates: (source) =>
    (source.document?.knx?.points ?? [])
      .filter((point) => point.writable)
      .map((point) => {
        const valueKind = knxValueKind(point.dpt);
        return {
          resourceRef: `knx:${point.id}`,
          label: point.id,
          valueKind,
          defaultValue: defaultValueForKind(valueKind),
          dataType: `DPT ${point.dpt}`,
          unit: point.unit,
          detail: `${point.groupAddress} (DPT ${point.dpt})`,
        };
      }),
};

const bacnetAdapter: StreamProtocolAdapter = {
  id: 'bacnet-ip',
  matches: (source) => source.protocol === 'bacnet-ip',
  capabilities: {
    collectionStyle: 'tag-table-wizard',
    writeback: true,
    writebackTransport: 'fieldbus-point',
    supportsLiveReadback: true,
    supportsBrowse: false,
    supportsManualTargetInput: true,
  },
  availableIntents: () => ['collect', 'writeback', 'workflow'],
  listWritableCandidates: (source) =>
    (source.document?.bacnet?.points ?? [])
      .filter((point) => point.writable)
      .map((point) => ({
        resourceRef: `bacnet:${point.id}`,
        label: point.id,
        valueKind: 'number',
        defaultValue: 0,
        dataType: `obj:${point.objectType}#${point.instance}`,
        unit: point.unit,
        detail: `type=${point.objectType} inst=${point.instance} prop=${point.property}`,
      })),
};

const readOnlyTagCollection: Pick<
  StreamProtocolAdapter,
  'capabilities' | 'availableIntents' | 'listWritableCandidates'
> = {
  capabilities: {
    collectionStyle: 'tag-table-wizard',
    writeback: false,
    supportsLiveReadback: false,
    supportsBrowse: false,
    supportsManualTargetInput: false,
  },
  availableIntents: () => ['collect', 'workflow'],
  listWritableCandidates: () => [],
};

const mqttAdapter: StreamProtocolAdapter = {
  id: 'mqtt',
  matches: (source) => source.protocol === 'mqtt',
  capabilities: {
    collectionStyle: 'tag-table-wizard',
    writeback: true,
    writebackTransport: 'mqtt-publish',
    supportsLiveReadback: false,
    supportsBrowse: false,
    supportsManualTargetInput: true,
  },
  availableIntents: () => ['collect', 'writeback', 'workflow'],
  listWritableCandidates: (source) => {
    // A newly saved Source can open a Stream before discovery has populated resources.
    const topics = new Set<string>(source.document?.mqtt?.publishTopics ?? []);
    for (const res of source.resources ?? []) {
      if (res.models?.includes('subscribe') && res.id.startsWith('mqtt:')) {
        topics.add(res.id.slice('mqtt:'.length));
      }
    }
    const results: WritebackCandidate[] = [];
    for (const topic of topics) {
      if (!topic || topic.includes('+') || topic.includes('#')) continue;
      results.push({
        resourceRef: `mqtt:${topic}`,
        label: topic,
        valueKind: 'json',
        defaultValue: {},
        dataType: 'JSON',
        detail: topic,
      });
    }
    return results;
  },
};

const httpClientAdapter: StreamProtocolAdapter = {
  id: 'http-client',
  matches: (source) =>
    (source.protocol === 'http-api' || source.protocol === 'oauth2') &&
    source.document?.role !== 'server' &&
    !influxDestination(source.document),
  capabilities: {
    collectionStyle: 'workflow',
    writeback: true,
    writebackTransport: 'http-request',
    supportsLiveReadback: false,
    supportsBrowse: false,
    supportsManualTargetInput: true,
  },
  availableIntents: () => ['workflow', 'writeback'],
  listWritableCandidates: () => [],
};

const opcdaAdapter: StreamProtocolAdapter = {
  id: 'opcda',
  matches: (source) => source.protocol === 'opcda',
  capabilities: {
    collectionStyle: 'tag-table-wizard',
    writeback: true,
    writebackTransport: 'fieldbus-point',
    supportsLiveReadback: true,
    supportsBrowse: true,
    supportsManualTargetInput: false,
  },
  availableIntents: () => ['collect', 'writeback', 'workflow'],
  listWritableCandidates: (source) => {
    const declared = new Set(source.document?.opcda?.itemIds ?? []);
    const resources = new Map<string, NativeResource>();
    for (const resource of source.resources ?? []) {
      const itemId = opcdaResourceItemId(resource);
      if (itemId && !resources.has(itemId)) resources.set(itemId, resource);
    }
    const seen = new Set<string>();
    const results: WritebackCandidate[] = [];
    for (const item of source.document?.opcda?.writableItemIds ?? []) {
      if (!item || seen.has(item) || !declared.has(item)) continue;
      seen.add(item);
      const metadata = resources.get(item)?.metadata;
      const dataType = typeof metadata?.dataType === 'string' && metadata.dataType ? metadata.dataType : undefined;
      const valueKind = opcdaValueKind(dataType);
      results.push({
        resourceRef: `opcda:${item}`,
        label: item,
        valueKind,
        defaultValue: defaultValueForKind(valueKind),
        dataType: dataType ?? valueKind,
        detail: item,
      });
    }
    return results;
  },
};

const readOnlyAdapter: StreamProtocolAdapter = {
  id: 'readonly',
  matches: () => true,
  capabilities: {
    collectionStyle: 'workflow',
    writeback: false,
    supportsLiveReadback: false,
    supportsBrowse: false,
    supportsManualTargetInput: false,
  },
  availableIntents: () => ['workflow'],
  listWritableCandidates: () => [],
};

/** Ordered protocol capability registry. Future protocols register one adapter here. */
export const PROTOCOL_ADAPTERS: readonly StreamProtocolAdapter[] = [
  opcuaClientAdapter,
  opcdaAdapter,
  modbusTcpAdapter,
  {
    id: 'ads',
    matches: (source) => source.protocol === 'ads' && !!source.document?.industrial?.writePoints?.length,
    capabilities: { ...opcdaAdapter.capabilities },
    availableIntents: () => ['collect', 'writeback', 'workflow'],
    listWritableCandidates: (source) =>
      (source.document.industrial?.writePoints ?? []).map(({ id, address, dataType }) => {
        const valueKind = adsValueType(dataType);
        return {
          resourceRef: 'ads:write:' + id,
          label: id,
          valueKind,
          defaultValue: ['LINT', 'ULINT', 'LWORD'].includes(dataType) ? '0' : defaultValueForKind(valueKind),
          dataType,
          detail: address,
        };
      }),
  },
  {
    ...readOnlyTagCollection,
    id: 'ads',
    matches: (source) => source.protocol === 'ads',
    capabilities: { ...readOnlyTagCollection.capabilities, supportsBrowse: true },
  },
  ...(['ethercat', 'io-link', 'keyence-iv2', 'profinet-io', 'profibus-dp'] as const).map(
    (id): StreamProtocolAdapter => ({
      ...readOnlyTagCollection,
      id,
      matches: (source) => source.protocol === id,
    })
  ),
  s7Adapter,
  knxAdapter,
  bacnetAdapter,
  {
    ...readOnlyTagCollection,
    id: 'snmp',
    matches: (source) => source.protocol === 'snmp',
  },
  {
    ...readOnlyTagCollection,
    id: 'mqtt',
    matches: (source) => source.builtin === 'local-mqtt-broker',
  },
  mqttAdapter,
  {
    id: 'odbc',
    matches: (source) => isOdbcWriter(source.document),
    capabilities: { ...readOnlyAdapter.capabilities, writeback: true, writebackTransport: 'sql-target' },
    availableIntents: () => ['writeback', 'workflow'],
    listWritableCandidates: (source) =>
      odbcTargets(source.document.sql).map((target) => {
        const names = [...splitNames(target.keys), ...splitNames(target.fields)];
        const values = Object.fromEntries(names.map((name) => [name, null]));
        return {
          resourceRef: 'sql-' + target.kind + ':' + target.name,
          label: target.name,
          dataType: target.kind.toUpperCase(),
          valueKind: 'json',
          defaultValue: target.kind === 'call' ? { parameters: values } : { row: values },
          detail: target.object + ' (' + names.join(', ') + ')',
        };
      }),
  },
  {
    ...readOnlyAdapter,
    id: 'odbc',
    matches: (source) => isOdbc(source.document),
    availableIntents: () => ['collect', 'workflow'],
  },
  httpClientAdapter,
  readOnlyAdapter,
];

export function resolveProtocolAdapter(source?: Source): StreamProtocolAdapter {
  if (!source) return readOnlyAdapter;
  return PROTOCOL_ADAPTERS.find((adapter) => adapter.matches(source)) ?? readOnlyAdapter;
}

export function protocolSupportsLiveReadback(protocol: Protocol): boolean {
  return (
    protocol === 'opcua' ||
    protocol === 'opcda' ||
    protocol === 'ads' ||
    protocol === 'modbus-tcp' ||
    protocol === 's7' ||
    protocol === 'knxnet-ip' ||
    protocol === 'bacnet-ip'
  );
}

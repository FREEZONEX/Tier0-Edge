import { type RuntimeInt64, hasRuntimeID, positiveRuntimeInt64 } from '../../../../../apis/core-api/runtime-int64.ts';
import type {
  ConnectResource,
  ConnectSource,
  ConnectStream,
  ConnectWorkspaceData,
} from '@/apis/core-api/connect-workspace';
import type { TagTableRow, TagTableSpec } from '../../source-stream/tag-table-acquisition';
import type { AcquisitionForm } from '../../source-stream/opcua-collection';
import { pointDestinationKey } from '../../source-stream/opcua-table-groups.ts';
import type { WritebackSpec } from '../../source-stream/writeback-program';

const BACNET_OBJECTS: Record<number, string> = { 0: 'AI', 1: 'AO', 2: 'AV', 3: 'BI', 4: 'BO', 5: 'BV' };

function fallbackTagAddress(protocol: string, tag: TagTableRow): string {
  if (protocol === 'modbus-tcp') {
    const table = tag.modbusTable ?? 'holding-register';
    const addr = (tag.modbusAddress ?? 0) + (tag.elementIndex ?? 0);
    return `${table} @${addr}`;
  }
  if (protocol === 's7') {
    const area = tag.s7Area ?? 'db';
    const start = tag.s7Start ?? 0;
    const dt = tag.s7DataType ?? 'float32';
    const head = area === 'db' ? `DB${tag.s7DbNumber ?? 1}.${start}` : `${area.toUpperCase()}.${start}`;
    return `${head} (${dt})`;
  }
  if (protocol === 'knxnet-ip') {
    return `${tag.knxGroupAddress ?? ''} (DPT ${tag.knxDpt ?? '9.001'})`;
  }
  if (protocol === 'bacnet-ip') {
    const label = BACNET_OBJECTS[tag.bacnetObjectType ?? 0] ?? `obj:${tag.bacnetObjectType ?? 0}`;
    return `${label}#${tag.bacnetInstance ?? 0}.prop:${tag.bacnetProperty ?? 85}`;
  }
  return (tag.resourceRef || '').replace(/^mqtt:/, '');
}

export type FlowTagDirection = 'collect' | 'writeback' | 'topic';
export type FlowTagState = 'active' | 'draft' | 'issue' | 'disabled' | 'live';

export type FlowTagRow = {
  key: string;
  tagCode: string;
  name: string;
  protocol: string;
  sourceId?: RuntimeInt64;
  sourceName: string;
  sourceHealth?: ConnectSource['health'];
  sourceHealthMessage?: string;
  resourceRef: string;
  address: string;
  dataType: string;
  jsonPath?: string;
  scale?: number;
  offset?: number;
  unit?: string;
  writable: boolean;
  direction: FlowTagDirection;
  streamId?: RuntimeInt64;
  streamName?: string;
  streamState: FlowTagState;
  executionState?: ConnectStream['executionState'];
  /** Active Writeback Stream ID that can immediately execute controlled writes for this tag. */
  writebackStreamId?: RuntimeInt64;
  /** Optional Stream-owned point/range acquisition snippet for connection-only fieldbus writeback. */
  pointAcquisition?: Record<string, unknown>;
  targetCollectionId?: string;
  /** Original Collection on the Edge when the topology links to a Center replica. */
  edgeCollectionId?: string;
  targetTableName?: string;
  sampled?: boolean;
  recordId?: string;
  recordField?: string;
  opcuaPointKey?: string;
  latestPayload?: string;
};

export function tagDataMode(row: FlowTagRow) {
  if (!row.targetCollectionId || row.sampled === undefined) return;
  return row.sampled ? 'samples' : 'records';
}

function samplingCapability(collection?: ConnectResource, writesSamples = true) {
  return collection?.hasSamples === undefined ? undefined : collection.hasSamples && writesSamples;
}

export type LiveMqttTopicEntry = {
  path: string;
  payload: string;
  sourceId?: string;
  sourceName?: string;
};

function resolveStreamState(stream: ConnectStream): FlowTagState {
  if (!hasRuntimeID(stream.activeVersion)) return 'draft';
  switch (stream.executionState) {
    case 'source-watch-failed':
    case 'source-unhealthy':
    case 'needs-redeploy':
      return 'issue';
    case 'disabled':
    case 'source-disabled':
      return 'disabled';
    default:
      return stream.status === 'enabled' ? 'active' : 'disabled';
  }
}

function inferProtocol(resourceRef: string, source?: ConnectSource): string {
  if (source?.protocol) return source.protocol;
  if (resourceRef.startsWith('opcua:')) return 'opcua';
  if (resourceRef.startsWith('modbus:')) return 'modbus-tcp';
  if (resourceRef.startsWith('s7:')) return 's7';
  if (resourceRef.startsWith('knx:')) return 'knxnet-ip';
  if (resourceRef.startsWith('bacnet:')) return 'bacnet-ip';
  if (resourceRef.startsWith('snmp:')) return 'snmp';
  if (resourceRef.startsWith('mqtt:')) return 'mqtt';
  return 'unknown';
}

function stripProtocolPrefix(ref: string): string {
  return ref.replace(/^(opcua|modbus|s7|knx|bacnet|snmp|mqtt):/i, '');
}

const OPCUA_BUILTIN_TYPES: Record<string, string> = {
  'i=1': 'boolean',
  'i=2': 'int8',
  'i=3': 'uint8',
  'i=4': 'int16',
  'i=5': 'uint16',
  'i=6': 'int32',
  'i=7': 'uint32',
  'i=8': 'int64',
  'i=9': 'uint64',
  'i=10': 'float',
  'i=11': 'double',
  'i=12': 'string',
  'i=13': 'datetime',
};

function normalizeDisplayDataType(raw?: string, fallback = 'number'): string {
  const trimmed = (raw || '').trim();
  if (!trimmed) return fallback;
  return OPCUA_BUILTIN_TYPES[trimmed] ?? trimmed;
}

type OpcuaAcquisitionExt = {
  sourceId?: RuntimeInt64;
  targetCollectionId?: string;
  points?: {
    nodeId?: string;
    pointKey?: string;
    name?: string;
    alias?: string;
    recordId?: string;
    dataType?: string;
    targetCollectionId?: string;
  }[];
  folders?: { nodeId?: string; name?: string; targetCollectionId?: string }[];
};

const S7_WIDTHS: Record<string, number> = {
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

function singleTagAcquisition(protocol: string, tag: TagTableRow): Record<string, unknown> | undefined {
  if (tag.fromSourceResource) return undefined;
  const id = (tag.resourceRef || tag.tagCode).replace(/^(modbus|s7|knx|bacnet):/i, '');
  if (!id) return undefined;
  if (protocol === 'modbus-tcp') {
    const table = tag.modbusTable ?? 'holding-register';
    return {
      ranges: [
        {
          id,
          table,
          address: tag.modbusAddress ?? 0,
          quantity: tag.modbusQuantity ?? 1,
          ...(tag.modbusUnitId !== undefined ? { unitId: tag.modbusUnitId } : {}),
          writable: true,
        },
      ],
    };
  }
  if (protocol === 's7') {
    const area = tag.s7Area ?? 'db';
    const dataType = tag.s7DataType ?? 'float32';
    return {
      points: [
        {
          id,
          area,
          ...(area === 'db' ? { dbNumber: tag.s7DbNumber ?? 1 } : {}),
          start: tag.s7Start ?? 0,
          size: tag.s7Size ?? S7_WIDTHS[dataType] ?? 4,
          dataType,
          writable: true,
          ...(tag.unit ? { unit: tag.unit } : {}),
        },
      ],
    };
  }
  if (protocol === 'knxnet-ip') {
    return {
      points: [
        {
          id,
          groupAddress: tag.knxGroupAddress ?? '1/0/1',
          dpt: tag.knxDpt ?? '1.001',
          writable: true,
          ...(tag.unit ? { unit: tag.unit } : {}),
        },
      ],
    };
  }
  if (protocol === 'bacnet-ip') {
    return {
      points: [
        {
          id,
          objectType: tag.bacnetObjectType ?? 1,
          instance: tag.bacnetInstance ?? 0,
          property: tag.bacnetProperty ?? 85,
          writable: true,
          ...(tag.unit ? { unit: tag.unit } : {}),
        },
      ],
    };
  }
  return undefined;
}

export function extractFlowTags(
  data: Pick<ConnectWorkspaceData, 'sources' | 'streams' | 'resources'>,
  liveTopics: LiveMqttTopicEntry[] = []
): FlowTagRow[] {
  const sourceById = new Map<string, ConnectSource>(data.sources.map((s) => [String(s.id), s]));
  const collectionById = new Map<string, ConnectResource>(
    data.resources.filter((r) => r.kind === 'collection').map((r) => [r.id, r])
  );
  // Pre-index active Writeback Streams by (sourceId, resourceRef) so writable collect tags can invoke them directly.
  const activeWritebackByTarget = new Map<string, RuntimeInt64>();
  for (const stream of data.streams) {
    if (resolveStreamState(stream) !== 'active') continue;
    const wb = stream.extensions?.writeback as WritebackSpec | undefined;
    if (wb?.version === 1 && Array.isArray(wb.targets)) {
      for (const target of wb.targets) {
        if (target.resourceRef) {
          activeWritebackByTarget.set(`${wb.sourceId}::${target.resourceRef}`, stream.id);
        }
      }
    }
  }
  const rows: FlowTagRow[] = [];

  for (const stream of data.streams) {
    const state = resolveStreamState(stream);
    const manifest = hasRuntimeID(stream.activeVersion) ? stream.active : stream.draft;
    const outputs = manifest?.topics.filter((topic) => topic.access !== 'read') ?? [];
    const localOutputIds = new Set(
      stream.collectionFlow?.collectionIds ??
        outputs.filter((topic) => topic.location !== 'cloud').map((topic) => topic.collectionId)
    );
    // 通用 Stream 只有在目标唯一时才能直接浏览该表。
    const defaultTargetId =
      localOutputIds.size === 1 && !outputs.some((topic) => topic.location === 'cloud')
        ? localOutputIds.values().next().value
        : undefined;
    const ext = stream.extensions;

    // 1. Multi-Protocol Tag Table Streams
    const tagTable = ext?.tagTable as TagTableSpec | undefined;
    if (tagTable && tagTable.version === 1 && Array.isArray(tagTable.tags)) {
      const source = sourceById.get(String(tagTable.sourceId));
      const targetId = tagTable.targetCollectionId || defaultTargetId;
      for (const tag of tagTable.tags) {
        if (!tag.enabled) continue;
        const rowTargetId = tag.targetCollectionId || targetId;
        const rowTargetName = rowTargetId ? (collectionById.get(rowTargetId)?.name ?? rowTargetId) : undefined;
        const resolvedSourceId = source?.id ?? tagTable.sourceId;
        const matchedWritebackId = activeWritebackByTarget.get(`${resolvedSourceId}::${tag.resourceRef}`);
        const pointAcquisition = tag.writable ? singleTagAcquisition(tagTable.protocol, tag) : undefined;
        rows.push({
          key: `stream:${stream.id}:tag:${tag.id || tag.tagCode}`,
          tagCode: tag.tagCode,
          name: tag.name || tag.tagCode,
          protocol: tagTable.protocol || source?.protocol || 'unknown',
          sourceId: resolvedSourceId,
          sourceName: source?.name ?? `#${tagTable.sourceId}`,
          ...(source?.health ? { sourceHealth: source.health } : {}),
          ...(source?.healthMessage ? { sourceHealthMessage: source.healthMessage } : {}),
          resourceRef: tag.resourceRef,
          address: tag.address || fallbackTagAddress(tagTable.protocol, tag),
          dataType: tag.dataType || 'number',
          ...(tag.jsonPath ? { jsonPath: tag.jsonPath } : {}),
          ...(typeof tag.scale === 'number' && tag.scale !== 1 ? { scale: tag.scale } : {}),
          ...(typeof tag.offset === 'number' && tag.offset !== 0 ? { offset: tag.offset } : {}),
          ...(tag.unit ? { unit: tag.unit } : {}),
          writable: Boolean(tag.writable),
          direction: 'collect',
          streamId: stream.id,
          streamName: stream.name,
          streamState: state,
          ...(stream.executionState ? { executionState: stream.executionState } : {}),
          ...(matchedWritebackId ? { writebackStreamId: matchedWritebackId } : {}),
          ...(pointAcquisition ? { pointAcquisition } : {}),
          sampled: samplingCapability(
            rowTargetId ? collectionById.get(rowTargetId) : undefined,
            tagTable.storageMode !== 'record'
          ),
          targetCollectionId: rowTargetId,
          targetTableName: rowTargetName,
        });
      }
      continue;
    }

    // 2. Controlled Writeback Streams
    const writeback = ext?.writeback as WritebackSpec | undefined;
    if (writeback && writeback.version === 1 && Array.isArray(writeback.targets) && writeback.targets.length > 0) {
      const source = sourceById.get(String(writeback.sourceId));
      for (const target of writeback.targets) {
        const ref = target.resourceRef || (target.httpPath ? `${target.httpMethod || 'POST'} ${target.httpPath}` : '');
        const code = target.id || target.label || stripProtocolPrefix(ref);
        rows.push({
          key: `stream:${stream.id}:writeback:${target.id || ref}`,
          tagCode: code,
          name: target.label || stream.name,
          protocol: writeback.protocol || source?.protocol || inferProtocol(ref, source),
          sourceId: source?.id ?? writeback.sourceId,
          sourceName: source?.name ?? `#${writeback.sourceId}`,
          ...(source?.health ? { sourceHealth: source.health } : {}),
          ...(source?.healthMessage ? { sourceHealthMessage: source.healthMessage } : {}),
          resourceRef: ref,
          address: stripProtocolPrefix(ref),
          dataType: normalizeDisplayDataType(target.dataType || target.valueKind, 'number'),
          ...(target.unit ? { unit: target.unit } : {}),
          writable: true,
          direction: 'writeback',
          streamId: stream.id,
          streamName: stream.name,
          streamState: state,
          ...(stream.executionState ? { executionState: stream.executionState } : {}),
          ...(state === 'active' ? { writebackStreamId: stream.id } : {}),
        });
      }
      continue;
    }

    // 3. OPC UA Acquisition Streams
    const guided = ext?.opcuaCollection as AcquisitionForm | undefined;
    const acquisition: OpcuaAcquisitionExt | undefined =
      guided && Array.isArray(guided.points)
        ? {
            sourceId: guided.sourceId,
            targetCollectionId: guided.target,
            points: guided.points.map((p) => ({
              nodeId: p.ref,
              pointKey: p.key,
              name: p.name,
              alias: p.alias,
              dataType: p.type,
              targetCollectionId: guided.mapping?.targets?.[pointDestinationKey(p, guided.mapping)],
            })),
          }
        : (ext?.acquisition as OpcuaAcquisitionExt | undefined);
    if (acquisition && Array.isArray(acquisition.points) && acquisition.points.length > 0) {
      const firstSourceId = acquisition.sourceId ?? (manifest?.sources[0] ? Number(manifest.sources[0].id) : undefined);
      const source = firstSourceId !== undefined ? sourceById.get(String(firstSourceId)) : undefined;
      for (let i = 0; i < acquisition.points.length; i++) {
        const pt = acquisition.points[i];
        const nodeId = pt.nodeId || '';
        const targetId = pt.targetCollectionId || acquisition.targetCollectionId || defaultTargetId;
        const targetName = targetId ? (collectionById.get(targetId)?.name ?? targetId) : undefined;
        rows.push({
          key: `stream:${stream.id}:opcua:${nodeId || i}`,
          tagCode: pt.recordId || pt.alias || pt.name || nodeId || `point_${i + 1}`,
          name: pt.alias || pt.name || nodeId,
          protocol: source?.protocol || 'opcua',
          sourceId: source?.id ?? firstSourceId,
          sourceName: source?.name ?? (firstSourceId ? `#${firstSourceId}` : '-'),
          ...(source?.health ? { sourceHealth: source.health } : {}),
          ...(source?.healthMessage ? { sourceHealthMessage: source.healthMessage } : {}),
          resourceRef: nodeId.startsWith('opcua:') ? nodeId : `opcua:${nodeId}`,
          address: stripProtocolPrefix(nodeId),
          dataType: normalizeDisplayDataType(pt.dataType, 'number'),
          writable: false,
          direction: 'collect',
          streamId: stream.id,
          streamName: stream.name,
          streamState: state,
          ...(stream.executionState ? { executionState: stream.executionState } : {}),
          sampled: samplingCapability(
            targetId ? collectionById.get(targetId) : undefined,
            !guided || !!(guided.storage || guided.sample)
          ),
          opcuaPointKey: pt.pointKey,
          recordField: guided && !guided.storage && !guided.sample ? guided.field : undefined,
          targetCollectionId: targetId,
          targetTableName: targetName,
        });
      }
      continue;
    }

    // 4. Generic Program Streams (extract bound source resources from manifest)
    if (manifest?.sources?.length) {
      for (const srcRef of manifest.sources) {
        const source = sourceById.get(String(srcRef.id));
        const resources = srcRef.resources ?? [];
        for (const ref of resources) {
          const clean = stripProtocolPrefix(ref);
          const protocol = inferProtocol(ref, source);
          const bindings = stream.recordBindings?.filter(
            (binding) =>
              binding.sourceId === String(srcRef.id) &&
              binding.resourceRef === ref &&
              localOutputIds.has(binding.collectionId)
          );
          const binding = bindings?.length === 1 ? bindings[0] : undefined;
          const targetId = binding?.collectionId ?? defaultTargetId;
          const collection = targetId ? collectionById.get(targetId) : undefined;
          rows.push({
            key: `stream:${stream.id}:src:${srcRef.id}:res:${ref}`,
            tagCode: clean.split('/').filter(Boolean).pop() || clean,
            name: clean,
            protocol,
            sourceId: source?.id ?? Number(srcRef.id),
            sourceName: source?.name ?? `#${srcRef.id}`,
            ...(source?.health ? { sourceHealth: source.health } : {}),
            ...(source?.healthMessage ? { sourceHealthMessage: source.healthMessage } : {}),
            resourceRef: ref,
            address: clean,
            dataType: '-',
            writable: false,
            direction: 'collect',
            streamId: stream.id,
            streamName: stream.name,
            streamState: state,
            ...(stream.executionState ? { executionState: stream.executionState } : {}),
            sampled: samplingCapability(collection, binding?.sampled),
            targetCollectionId: targetId,
            targetTableName: collection?.name ?? targetId,
            recordId: binding?.recordId,
            recordField: binding?.recordField,
          });
        }
      }
    }
  }

  // 5. Live MQTT Broker Topics (unified as points so MQTT topics sit alongside protocol tags)
  for (const topic of liveTopics) {
    const cleanPath = topic.path.replace(/^\/+/, '');
    const seg = cleanPath.split('/').filter(Boolean).pop() || cleanPath || '/';
    rows.push({
      key: `mqtt-topic:${topic.sourceId ?? ''}:${topic.path}`,
      tagCode: seg,
      name: cleanPath || '/',
      protocol: 'mqtt',
      sourceId: positiveRuntimeInt64(topic.sourceId),
      sourceName: topic.sourceName || 'MQTT Broker',
      resourceRef: `mqtt:${cleanPath}`,
      address: cleanPath || '/',
      dataType: 'json',
      writable: !cleanPath.includes('+') && !cleanPath.includes('#'),
      direction: 'topic',
      streamState: 'live',
      latestPayload: topic.payload,
    });
  }

  return rows;
}

export function exportFlowTagsCsv(
  rows: FlowTagRow[],
  values?: Record<string, { value?: unknown; quality?: string; updatedAt?: number }>
): string {
  const header =
    'tagCode,name,protocol,source,address,dataType,scale,offset,unit,writable,direction,stream,targetTable,value,quality,updatedAt';
  const escape = (v: unknown) => {
    const s = v === undefined || v === null ? '' : String(v);
    return /[",\n\r]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
  };
  const body = rows.map((row) => {
    const live = values?.[row.key];
    const formattedVal =
      live?.value === undefined || live?.value === null
        ? ''
        : typeof live.value === 'object'
          ? JSON.stringify(live.value)
          : String(live.value);
    const updatedIso = live?.updatedAt ? new Date(live.updatedAt).toISOString() : '';
    return [
      row.tagCode,
      row.name,
      row.protocol,
      row.sourceName,
      row.address,
      row.dataType,
      row.scale ?? 1,
      row.offset ?? 0,
      row.unit ?? '',
      row.writable ? 'true' : 'false',
      row.direction,
      row.streamName ?? '',
      row.targetTableName ?? '',
      formattedVal,
      live?.quality ?? '',
      updatedIso,
    ]
      .map(escape)
      .join(',');
  });
  return [header, ...body].join('\n');
}

import type { AlarmPoint } from '@/apis/core-api/fleet-alarms';
import type { Stream, StreamSubscription, StreamSubscriptionPage } from '@/apis/core-api/source-stream';
import { isProgramDocument } from '../../../../apis/core-api/source-stream-program-codec.ts';
import { positiveRuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { pointDestinationKey } from './opcua-table-groups.ts';
import { pointPolicy, type OutputPolicy } from './point-output.ts';
import type { ProgramPreview } from './program-preview.ts';
import { workflowOpcuaOutputPoints } from './program-workflow.ts';
import { enabledTags, formatTagAddress } from './tag-table-acquisition.ts';

export type StreamPoint = {
  key: string;
  name: string;
  code?: string;
  address: string;
  type?: string;
  unit?: string;
  group?: string;
  description?: string;
  collectionId?: string;
  destination?: string;
  policy?: OutputPolicy;
  record?: AlarmPoint;
};

// A draft can target another Source. Only a unique, published discovery entry identifies a live list.
export function activeSubscription(stream?: Stream): (StreamSubscription & { polling: boolean }) | undefined {
  const activeVersion = positiveRuntimeInt64(stream?.activeVersion);
  const document = stream?.activeDocument ?? stream?.document;
  if (!activeVersion || !isProgramDocument(document)) return;
  const bindings = [
    ...(Array.isArray(document.sources) ? document.sources : []),
    ...(Array.isArray(document.sourceBindings) ? document.sourceBindings : []),
  ];
  let result;
  for (const entry of stream?.manifest?.entries ?? []) {
    if (entry.kind !== 'source-event' || !entry.id) continue;
    const binding = bindings.find((candidate) => {
      const rule = candidate?.acquisition?.discovery;
      if (!rule || typeof rule !== 'object' || !('root' in rule) || typeof rule.root !== 'string' || !rule.root)
        return false;
      const sameSource = entry.sourceId
        ? entry.sourceId === candidate.sourceId
        : entry.sourceAlias && 'alias' in candidate && candidate.alias === entry.sourceAlias;
      return sameSource && (!entry.resourceRefs?.length || entry.resourceRefs.includes('opcua:' + rule.root));
    });
    if (!binding) continue;
    if (result) return;
    result = { activeVersion, entryId: entry.id, polling: binding.acquisition?.method !== 'subscribe' };
  }
  return result;
}

export function fixedPointSubscription(stream: Stream, preview?: ProgramPreview): StreamSubscription | undefined {
  const activeVersion = positiveRuntimeInt64(stream.activeVersion);
  if (!activeVersion || !preview?.points || preview.points.discovery || !preview.points.refs.length) return;
  const { form, tags, supportsOutput } = preview.points;
  const trigger = preview.workflow.trigger;
  if (!supportsOutput || trigger.kind !== 'source-event') return;
  if (tags) {
    const document = stream.activeDocument;
    const output = isProgramDocument(document) ? document.extensions?.pointOutput : undefined;
    if (
      !output ||
      typeof output !== 'object' ||
      !('tags' in output) ||
      !Array.isArray(output.tags) ||
      !output.tags.length
    )
      return;
  }
  const sourceId = form?.sourceId ?? tags?.sourceId ?? trigger.source?.id;
  if (!sourceId) return;
  const entries = stream.manifest?.entries.filter(
    (entry) => entry.kind === 'source-event' && entry.sourceId === String(sourceId) && entry.id
  );
  if (entries?.length === 1) return { activeVersion, entryId: entries[0].id };
}

function uaPointKey(nodeId: string, namespaceUri?: string) {
  return JSON.stringify([namespaceUri || '', namespaceUri ? nodeId.replace(/^ns=\d+;/, '') : nodeId]);
}

export function subscriptionRow(point: StreamSubscriptionPage['list'][number]): StreamPoint {
  return {
    key: uaPointKey(point.nodeId, point.namespaceUri),
    name: point.name || point.nodeId,
    address: point.nodeId,
    group: point.namespaceUri,
    type: point.dataType,
    unit: point.unit,
  };
}

export function configuredPointCount(preview?: ProgramPreview) {
  if (!preview) return 0;
  if (preview.kind === 'writeback') return preview.writeback.targets.length;
  const { form, tags, refs } = preview.points;
  return form || tags || preview.workflow.trigger.opcua ? refs.length : 0;
}

function description(point: object) {
  return 'description' in point && typeof point.description === 'string' ? point.description.trim() : undefined;
}

// Build rows only when the tab is opened. Only trigger points belong here, never downstream MQTT resources.
export function configuredPoints(preview?: ProgramPreview): StreamPoint[] {
  if (!preview) return [];
  if (preview.kind === 'writeback') {
    return preview.writeback.targets.map((target) => ({
      key: target.id,
      code: target.id,
      name: target.label || target.id,
      address: target.resourceRef || target.httpPath || '',
      type: target.dataType || target.valueKind,
      unit: target.unit,
      description: description(target),
    }));
  }
  const { form, tags, output, supportsOutput, influx } = preview.points;
  const policy = (key: string): OutputPolicy | undefined =>
    output ? pointPolicy(output, key) : supportsOutput ? { mode: 'every' } : undefined;
  if (form) {
    const { mapping } = form;
    return form.points.map((point) => ({
      key: point.key,
      name: point.alias || point.name || point.ref.replace(/^opcua:/, ''),
      code: point.alias ? point.name : undefined,
      address: point.ref.replace(/^opcua:/, ''),
      group: point.path?.map((folder) => folder.name).join(' / '),
      type: point.dataType || point.type,
      unit: point.unit,
      description: description(point),
      collectionId: influx ? undefined : mapping ? mapping.targets[pointDestinationKey(point, mapping)] : form.target,
      destination: influx,
      policy: policy(point.key),
    }));
  }
  if (tags) {
    return enabledTags(tags).map((tag) => ({
      key: tag.tagCode,
      code: tag.tagCode,
      name: tag.name || tag.tagCode,
      address: formatTagAddress(tags.protocol, tag),
      type: tag.dataType,
      unit: tag.unit,
      group: tag.group,
      description: description(tag),
      policy: policy(tag.tagCode),
      collectionId: preview.workflow.trigger.collector ? tag.targetCollectionId || tags.targetCollectionId : undefined,
    }));
  }
  const { opcua } = preview.workflow.trigger;
  return opcua
    ? workflowOpcuaOutputPoints(opcua).map(({ key, label, type, unit }, index) => {
        const address = opcua.nodeIds[index];
        const ns = /^ns=(\d+);/.exec(address)?.[1] ?? '0';
        return {
          key: uaPointKey(address, opcua.namespaceUris?.[ns]),
          name: label,
          address,
          type,
          unit,
          policy: policy(key),
        };
      })
    : [];
}

export function pointSearch(rows: StreamPoint[], term: string) {
  if (!term.trim()) return rows;
  const terms = term.toLowerCase().trim().split(/\s+/);
  return rows.filter((row) => {
    const text = [row.name, row.code, row.description, row.address, row.group, row.unit].join(' ').toLowerCase();
    return terms.every((part) => text.includes(part));
  });
}

// OPC UA namespace indexes can change on reconnect. Match the URI whenever it is known.
// For tag tables the record ID is the tag code, even when multiple points share one address.
export function sampleRows(preview?: ProgramPreview) {
  const rows = configuredPoints(preview);
  const byKey = new Map(rows.map((row) => [row.key, row]));
  const points = preview?.points;
  const ua = !!(points?.form || preview?.workflow?.trigger.opcua);
  const byAddress = ua ? new Map(rows.map((row) => [row.address, row])) : undefined;
  return (record: AlarmPoint): StreamPoint => {
    const { data, collectionId, id } = record;
    const text = (value: unknown) => (typeof value === 'string' ? value.trim() : '');
    const address = (text(data.address) || text(data.nodeId)).replace(/^opcua:/, '');
    const key =
      ua && data.namespaceUri
        ? JSON.stringify([data.namespaceUri, (text(data.nodeId) || address).replace(/^ns=\d+;/, '')])
        : id;
    const match = ua && !data.namespaceUri ? byAddress?.get(address) : byKey.get(key);
    const configured = match?.collectionId && match.collectionId !== collectionId ? undefined : match;
    return {
      ...configured,
      key: JSON.stringify([collectionId, id]),
      record,
      collectionId,
      name: text(data.name) || text(data.displayName) || text(data.title) || configured?.name || address || id,
      address: address || configured?.address || '',
      type: configured?.type || text(data.dataType),
      unit: text(data.unit) || configured?.unit,
      description: description(data) || configured?.description,
      policy: configured?.policy ?? (points?.automatic ? (points.output?.policy ?? { mode: 'every' }) : undefined),
    };
  };
}

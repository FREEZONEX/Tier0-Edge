import { hasRuntimeID } from '../../../../apis/core-api/runtime-int64.ts';
import type {
  AnyStreamDocument,
  ProgramDocument,
  ProgramEntry,
  ProgramManifest,
  Stream,
} from '@/apis/core-api/source-stream';

function isProgramDoc(doc?: AnyStreamDocument): doc is ProgramDocument {
  return Boolean(doc && typeof doc === 'object' && typeof (doc as { script?: unknown }).script === 'string');
}

export interface StreamFlowSummary {
  text: string;
  tooltip: string;
}

export interface StreamAttentionBadge {
  tone: 'warning' | 'error' | 'info' | 'muted';
  labelKey: string;
}

function uniqueNonEmpty(values: Array<string | undefined>): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const raw of values) {
    const value = raw?.trim();
    if (!value || seen.has(value)) continue;
    seen.add(value);
    out.push(value);
  }
  return out;
}

function formatEndpointGroup(labels: string[]): string {
  if (!labels.length) return '';
  if (labels.length === 1) return labels[0];
  return `${labels[0]} +${labels.length - 1}`;
}

function activeProgramDocument(stream: Stream): ProgramDocument | undefined {
  if (hasRuntimeID(stream.activeVersion) && stream.activeDocument && isProgramDoc(stream.activeDocument)) {
    return stream.activeDocument;
  }
  return isProgramDoc(stream.document) ? stream.document : undefined;
}

function activeManifest(stream: Stream): ProgramManifest | undefined {
  if (hasRuntimeID(stream.activeVersion) && stream.manifest) return stream.manifest;
  return stream.draftManifest ?? stream.manifest;
}

function hasInfluxOutput(doc?: ProgramDocument): boolean {
  const ext = doc?.extensions as Record<string, unknown> | undefined;
  if (!ext) return false;
  const acq = ext.opcuaCollection as Record<string, unknown> | undefined;
  if (acq?.targetKind === 'influxdb' || acq?.influxSourceId) return true;
  const tagTable = ext.tagTable as Record<string, unknown> | undefined;
  if (tagTable?.destination === 'influxdb' || tagTable?.influxSourceId) return true;
  return false;
}

export function resolveStreamFlow(
  stream: Stream,
  sourceNames?: Record<string, string>,
  resourceNames?: Record<string, string>
): StreamFlowSummary | undefined {
  const manifest = activeManifest(stream);
  const doc = activeProgramDocument(stream);
  const workflow = (doc?.extensions as Record<string, unknown> | undefined)?.workflow as
    { connections?: Array<{ id?: string; name?: string }> } | undefined;
  const workflowConnections = workflow?.connections;
  const workflowSourceNameById = new Map<string, string>();
  if (sourceNames && Array.isArray(workflowConnections)) {
    for (const item of workflowConnections) {
      if (item?.id && item?.name) workflowSourceNameById.set(String(item.id), item.name);
    }
  }

  const rawSourceIds = uniqueNonEmpty([
    ...(manifest?.sources?.map((s) => String(s.id)) ?? []),
    ...(stream.collectionFlow?.sourceIds ?? []),
    ...(hasRuntimeID(stream.sourceId) ? [String(stream.sourceId)] : []),
  ]);
  const sourceLabels = uniqueNonEmpty(
    rawSourceIds.map((id) => sourceNames?.[id] || workflowSourceNameById.get(id) || `#${id}`)
  );

  const topics = manifest?.topics ?? [];
  const targetLabels = uniqueNonEmpty([
    ...(stream.collectionFlow?.collectionIds.map((id) => resourceNames?.[id] || id) ?? []),
    ...topics.map((topic) => {
      const id = topic.collectionId || topic.topicId;
      if (!id) return undefined;
      return resourceNames?.[id] || id;
    }),
    ...(hasInfluxOutput(doc) ? ['InfluxDB'] : []),
  ]);

  if (!sourceLabels.length && !targetLabels.length) return undefined;

  const isWriteback =
    Boolean((doc?.extensions as Record<string, unknown> | undefined)?.writeback) ||
    (topics.length > 0 &&
      sourceLabels.length > 0 &&
      topics.every((topic) => topic.access === 'read') &&
      !hasInfluxOutput(doc));

  if (sourceLabels.length > 0 && targetLabels.length > 0) {
    const left = isWriteback ? targetLabels : sourceLabels;
    const right = isWriteback ? sourceLabels : targetLabels;
    return {
      text: `${formatEndpointGroup(left)} → ${formatEndpointGroup(right)}`,
      tooltip: `${left.join(', ')} → ${right.join(', ')}`,
    };
  }

  const single = sourceLabels.length > 0 ? sourceLabels : targetLabels;
  return {
    text: formatEndpointGroup(single),
    tooltip: single.join(', '),
  };
}

export function streamCanRunEntry(stream: Stream | undefined, entry: ProgramEntry) {
  return entry.kind === 'request' || !!stream?.runOnceEntryIds?.includes(entry.id);
}

export function streamHasRunnableEntry(stream: Stream) {
  return !!stream.manifest?.entries.some((entry) => streamCanRunEntry(stream, entry));
}

export function streamHasSampleEntry(stream: Stream) {
  return !!stream.manifest?.entries.some((entry) => !streamCanRunEntry(stream, entry) && entry.kind !== 'interval');
}

export function streamVersionLabel(stream: Stream): string | undefined {
  if (stream.activeRelease && stream.activeRelease > 0) return `v${stream.activeRelease}`;
  return undefined;
}

export function streamAttentionState(stream: Stream): StreamAttentionBadge | undefined {
  if (stream.status === 'draft' || !hasRuntimeID(stream.activeVersion)) {
    return { tone: 'muted', labelKey: 'SourceStream.status.draft' };
  }
  if ((stream.pendingVersion && hasRuntimeID(stream.pendingVersion)) || stream.executionState === 'starting') {
    return { tone: 'info', labelKey: 'SourceStream.execution.starting' };
  }
  if (stream.status === 'enabled') {
    switch (stream.executionState) {
      case 'needs-redeploy':
        return { tone: 'warning', labelKey: 'SourceStream.execution.needs-redeploy' };
      case 'source-disabled':
        return { tone: 'warning', labelKey: 'SourceStream.execution.source-disabled' };
      case 'source-unhealthy':
        return { tone: 'error', labelKey: 'SourceStream.execution.source-unhealthy' };
      case 'source-watch-failed':
        return { tone: 'error', labelKey: 'SourceStream.execution.source-watch-failed' };
      default:
        return undefined;
    }
  }
  return undefined;
}

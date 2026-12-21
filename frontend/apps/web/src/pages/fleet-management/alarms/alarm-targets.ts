import { useEffect, useState } from 'react';
import type { AlarmBinding, AlarmKind, AlarmRule, AlarmScalar } from '@/apis/core-api/fleet-alarms';
import {
  type MetaKind,
  type UnsMetadata,
  type MetaDocument,
  type MetaSchema,
  metadataApi,
  type UnsRecord,
} from '@/apis/core-api/uns-metadata';
import { isProgramDocument, type ProgramEntry, type ProgramManifest, type Stream } from '@/apis/core-api/source-stream';
import { sampleSchemaForRecord } from '@/pages/uns/components/metadata/data-values';

export type AlarmMetadata = { find: (kind: MetaKind, id: string, signal?: AbortSignal) => Promise<UnsMetadata> };

export const MAX_STATE_TEXT_LENGTH = 128;

export type AlarmStateField = {
  type: 'boolean' | 'integer' | 'string';
  choices?: AlarmScalar[];
  minimum?: number;
  maximum?: number;
};

export function alarmStateFits(value: unknown, field: AlarmStateField): value is AlarmScalar {
  if (field.choices) return field.choices.some((choice) => choice === value);
  if (field.type === 'boolean') return typeof value === 'boolean';
  if (field.type === 'string') return typeof value === 'string' && [...value].length <= MAX_STATE_TEXT_LENGTH;
  return (
    typeof value === 'number' &&
    Number.isSafeInteger(value) &&
    value >= (field.minimum ?? -Infinity) &&
    value <= (field.maximum ?? Infinity)
  );
}

export function alarmStateField(schema: MetaSchema): AlarmStateField | undefined {
  const { type, minimum, maximum } = schema;
  if (type !== 'boolean' && type !== 'integer' && type !== 'string') return undefined;
  const field = { type, minimum, maximum } satisfies AlarmStateField;
  const choices =
    Array.isArray(schema.enum) && schema.enum.length
      ? schema.enum.filter((value) => alarmStateFits(value, field))
      : type === 'boolean'
        ? [true, false]
        : undefined;
  if (choices?.length === 0) return undefined;
  return { ...field, choices };
}

export const alarmRateUnit = (unit: string | undefined, second: string) => `${unit?.trim() || '1'}/${second}`;

export function alarmQualityInterval(stream: Stream, entry?: ProgramEntry) {
  if (entry?.kind === 'interval') return entry.intervalMs && entry.intervalMs > 0 ? entry.intervalMs : undefined;
  const document = stream.activeDocument;
  if (
    entry?.kind !== 'source-event' ||
    !entry.sourceId ||
    !entry.resourceRefs?.length ||
    !entry.resourceRefs.every((ref) => ref.startsWith('opcua:')) ||
    !document ||
    !isProgramDocument(document)
  ) {
    return undefined;
  }
  const binding = (document.sources ?? document.sourceBindings)?.find(
    (source) => source.sourceId === entry.sourceId && !('target' in source)
  );
  const samplingMs = binding?.acquisition?.samplingIntervalMs;
  if (
    binding?.acquisition?.method === 'poll' &&
    typeof samplingMs === 'number' &&
    Number.isInteger(samplingMs) &&
    samplingMs >= 100 &&
    samplingMs <= 60000
  ) {
    return samplingMs;
  }
  return undefined;
}

export const displayAlarmScalar = (value: AlarmScalar) => (value === '' ? '""' : String(value));

export const localAlarmMetadata: AlarmMetadata = {
  find: async (kind, id, signal) => {
    const metadata = await metadataApi.find(kind, id, false, signal);
    if (!metadata) throw new Error('Missing local metadata');
    return metadata;
  },
};

export function alarmRuleKey(kind: AlarmKind, binding: AlarmBinding): string {
  // The Edge adds the frozen Source resource to mapped Sample rules. The
  // editable point is still the Stream's Record or Sample field.
  const sample = Boolean(binding.streamId && binding.collectionId && binding.recordId);
  return JSON.stringify([
    kind,
    sample ? undefined : binding.sourceId,
    binding.streamId,
    binding.entryId,
    binding.collectionId,
    binding.recordId,
    binding.field,
    sample ? undefined : binding.resourceRef,
  ]);
}

export function defaultRule(kind: AlarmKind, binding: AlarmBinding, intervalMs?: number): AlarmRule {
  const base: AlarmRule = { id: '', revision: 0, kind, enabled: false, severity: 'warning', binding };
  if (kind === 'missing') {
    return {
      ...base,
      delayMs: Math.min(86_400_000, (intervalMs ?? 1000) * 3),
      expectedIntervalMs: intervalMs,
      graceMs: 10_000,
    };
  }
  if (kind === 'streamExecution' || kind === 'streamWrite') return { ...base, failCount: 3 };
  if (kind === 'flat' || kind === 'frequency') return { ...base, expectedIntervalMs: intervalMs };
  if (kind === 'threshold' || kind === 'state' || kind === 'rate' || kind === 'stale') return base;
  return { ...base, delayMs: kind === 'sourceWatch' ? 15_000 : 10_000, recoveryMs: 5_000 };
}

export function recordSampleSchema(collection: MetaDocument, record: Pick<UnsRecord, 'data'>) {
  const schema = sampleSchemaForRecord(collection, record);
  if (collection.sampleSchemaMode !== 'record' || !Object.hasOwn(record.data, 'sampleSchema')) {
    return { schema };
  }
  const declared = record.data.sampleSchema;
  const properties = schema?.properties;
  if (
    declared !== schema ||
    schema?.type !== 'object' ||
    (properties !== undefined &&
      (!properties ||
        typeof properties !== 'object' ||
        Array.isArray(properties) ||
        Object.entries(properties).some(
          ([name, value]) => name === '_id' || name === '_meta' || !value || typeof value.type !== 'string'
        )))
  ) {
    return { invalid: true as const };
  }
  return { schema };
}

export async function streamOutputCollections(manifest: ProgramManifest, metadata: AlarmMetadata, signal: AbortSignal) {
  const assignments = await Promise.all(
    (manifest.topics || [])
      .filter((topic) => topic.access !== 'read' && topic.location !== 'cloud' && topic.space !== 'legacy')
      .map(async (topic) => {
        if (topic.collectionId) return topic.collectionId;
        if (topic.topicId && (topic.space === 'metadata' || !/^\d+$/.test(topic.topicId))) {
          const match = await metadata.find('topic', topic.topicId, signal);
          if (match.data.viewMode !== 'fields') return match.data.collectionId;
        }
      })
  );
  return Promise.all(
    [...new Set(assignments.filter((id): id is string => Boolean(id)))].map((id) =>
      metadata.find('collection', id, signal)
    )
  );
}

export function useAlarmRead<T>(
  request: ((signal: AbortSignal) => Promise<T>) | undefined,
  refreshKey = 0,
  pollInterval = 0
) {
  const [revision, setRevision] = useState(0);
  const [result, setResult] = useState<{ request: typeof request; revision: number; value?: T; failed?: true }>();
  useEffect(() => {
    if (!request) return;
    const controller = new AbortController();
    let timer: ReturnType<typeof setTimeout>;
    function schedule() {
      if (pollInterval && !controller.signal.aborted) {
        timer = setTimeout(() => (document.hidden ? schedule() : read()), pollInterval);
      }
    }
    const read = () =>
      void request(controller.signal)
        .then((value) => {
          if (!controller.signal.aborted) setResult({ request, revision, value });
        })
        .catch(() => {
          if (!controller.signal.aborted) {
            setResult((previous) => ({
              request,
              revision,
              value: previous?.request === request ? previous.value : undefined,
              failed: true,
            }));
          }
        })
        .finally(schedule);
    read();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [request, revision, refreshKey, pollInterval]);
  const latest = result?.request === request ? result : undefined;
  const refresh = () => setRevision((value) => value + 1);
  return {
    data: latest?.value,
    loading: Boolean(request) && latest?.revision !== revision,
    failed: !!latest?.failed,
    refresh,
  };
}

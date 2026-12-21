import { type RuntimeInt64, sameRuntimeInt64 } from '../../../../../apis/core-api/runtime-int64.ts';
import type { FlowTagRow } from './flow-tag-table';

export type TagQualityTone = 'good' | 'bad' | 'uncertain' | 'unknown';

export type TagLiveValue = {
  value: unknown;
  quality?: string;
  tone: TagQualityTone;
  unit?: string;
  updatedAt?: number;
  recordId?: string;
  sampleSchema?: unknown;
  source: 'record' | 'sample' | 'preview' | 'topic';
  error?: string;
};

export type TagRecordLike = {
  id: string;
  data?: Record<string, unknown>;
  sourceTime?: number | null;
  updatedAt?: number;
};

export type WritebackSnapshotEntry = {
  ok: boolean;
  value?: unknown;
  statusCode?: string;
  error?: string;
};

export function classifyQualityTone(quality?: string, ok?: boolean): TagQualityTone {
  if (ok === false) return 'bad';
  if (!quality) return ok === true ? 'good' : 'unknown';
  const normalized = quality.trim().toLowerCase();
  if (!normalized) return ok === true ? 'good' : 'unknown';
  if (normalized === 'good' || normalized.startsWith('good') || normalized === 'ok') return 'good';
  if (normalized.includes('bad') || normalized.includes('error') || normalized.includes('fail')) return 'bad';
  if (normalized.includes('uncertain') || normalized.includes('stale') || normalized.includes('warn')) {
    return 'uncertain';
  }
  return 'unknown';
}

function unwrapCurrentValue(raw: unknown): unknown {
  if (raw === null || raw === undefined) return undefined;
  if (typeof raw !== 'object' || Array.isArray(raw)) return raw;
  const obj = raw as Record<string, unknown>;
  if ('value' in obj) return obj.value;
  const keys = Object.keys(obj);
  if (keys.length === 1) return obj[keys[0]];
  return obj;
}

export function extractValueFromRecord(record: TagRecordLike, field?: string): TagLiveValue | undefined {
  const data = record.data;
  if (!data || typeof data !== 'object') return undefined;

  let value: unknown;
  if (field) {
    value = data[field];
  } else if ('current' in data && data.current !== undefined) {
    value = unwrapCurrentValue(data.current);
  } else if ('value' in data && data.value !== undefined) {
    value = data.value;
  } else {
    return undefined;
  }

  const quality = typeof data.quality === 'string' && data.quality.trim() ? data.quality.trim() : undefined;
  const unit = typeof data.unit === 'string' && data.unit.trim() ? data.unit.trim() : undefined;
  const updatedAt =
    typeof record.sourceTime === 'number' && record.sourceTime > 0
      ? record.sourceTime
      : typeof record.updatedAt === 'number' && record.updatedAt > 0
        ? record.updatedAt
        : undefined;

  return {
    value,
    quality,
    tone: classifyQualityTone(quality, quality ? undefined : true),
    unit,
    updatedAt,
    recordId: record.id,
    source: 'record',
  };
}

function normalizeNodeKey(raw: unknown): string {
  return typeof raw === 'string' ? raw.trim().toLowerCase() : '';
}

function stripProtoPrefix(ref: string): string {
  return ref
    .replace(/^(opcua|modbus|s7|knx|bacnet|snmp|mqtt):/i, '')
    .trim()
    .toLowerCase();
}

export function matchCollectionRecordsToTags(
  rows: FlowTagRow[],
  collectionId: string,
  records: TagRecordLike[],
  recordIdsByRow?: Map<string, string>
): Record<string, TagLiveValue> {
  const result: Record<string, TagLiveValue> = {};
  if (!records.length) return result;

  const byId = new Map<string, TagRecordLike>();
  const byExactId = new Map<string, TagRecordLike>();
  const byNodeId = new Map<string, TagRecordLike>();
  const byAddress = new Map<string, TagRecordLike>();

  for (const rec of records) {
    if (rec.id) {
      byId.set(rec.id.trim().toLowerCase(), rec);
      byExactId.set(rec.id, rec);
    }
    const nodeId = normalizeNodeKey(rec.data?.nodeId);
    if (nodeId) {
      byNodeId.set(nodeId, rec);
      byNodeId.set(stripProtoPrefix(nodeId), rec);
    }
    const addr = normalizeNodeKey(rec.data?.address);
    if (addr) byAddress.set(addr, rec);
  }

  for (const row of rows) {
    if (row.targetCollectionId !== collectionId && row.edgeCollectionId !== collectionId) continue;
    const tagCodeKey = row.tagCode.trim().toLowerCase();
    const refKey = row.resourceRef.trim().toLowerCase();
    const bareRef = stripProtoPrefix(row.resourceRef);
    const addrKey = row.address.trim().toLowerCase();

    const stableId = row.recordId ?? recordIdsByRow?.get(row.key);
    const matched = stableId
      ? byExactId.get(stableId)
      : (byId.get(tagCodeKey) ??
        byNodeId.get(refKey) ??
        byNodeId.get(bareRef) ??
        byAddress.get(addrKey) ??
        byId.get(bareRef));
    if (!matched) continue;

    const sampled = row.sampled === true;
    const extracted = sampled ? undefined : extractValueFromRecord(matched, row.recordField);
    result[row.key] = extracted
      ? { ...extracted, unit: extracted.unit || row.unit }
      : {
          source: sampled ? 'sample' : 'record',
          recordId: matched.id,
          ...(sampled && matched.data && Object.hasOwn(matched.data, 'sampleSchema')
            ? { sampleSchema: matched.data.sampleSchema }
            : {}),
          unit: (typeof matched.data?.unit === 'string' && matched.data.unit) || row.unit,
          tone: 'unknown',
          value: undefined,
        };
  }

  return result;
}

// Driver pointIdentity hashes two JSON strings. Go's encoder escapes the two line separators.
export async function opcuaRecordId(sourceId: RuntimeInt64, key: string) {
  if (!Number.isSafeInteger(sourceId) || !globalThis.crypto?.subtle) return;
  try {
    const encode = (value: unknown) =>
      JSON.stringify(value).replaceAll('\u2028', '\\u2028').replaceAll('\u2029', '\\u2029');
    const pair = JSON.parse(key);
    if (!Array.isArray(pair) || pair.length !== 2 || pair.some((v) => typeof v !== 'string')) return;
    const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(encode([sourceId, encode(pair)])));
    return Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, '0')).join('');
  } catch {
    return;
  }
}

export function latestTagSampleValue(data?: Record<string, unknown>) {
  return data && Object.keys(data).length ? unwrapCurrentValue(data) : undefined;
}

export function applyLatestTagSamples(
  values: Record<string, TagLiveValue>,
  latest: { recordId: string; sample: { data: Record<string, unknown>; quality: string; time: number } | null }[]
) {
  const byRecord = new Map(latest.map(({ recordId, sample }) => [recordId, sample]));
  for (const [key, tag] of Object.entries(values)) {
    if (tag.source !== 'sample' || !tag.recordId) continue;
    const sample = byRecord.get(tag.recordId);
    values[key] = {
      ...tag,
      value: latestTagSampleValue(sample?.data),
      tone: classifyQualityTone(sample?.quality),
      quality: sample?.quality,
      updatedAt: sample?.time,
    };
  }
  return values;
}

export function extractInvokePayload(invocation: unknown): Record<string, unknown> | undefined {
  if (!invocation || typeof invocation !== 'object') return undefined;
  const obj = invocation as Record<string, unknown>;
  if (obj.result && typeof obj.result === 'object') {
    const inner = (obj.result as Record<string, unknown>).data;
    if (inner && typeof inner === 'object') return inner as Record<string, unknown>;
  }
  if (obj.data && typeof obj.data === 'object') return obj.data as Record<string, unknown>;
  return undefined;
}

export function matchWritebackSnapshotToTags(
  rows: FlowTagRow[],
  streamId: RuntimeInt64,
  targetRefById: Map<string, string>,
  snapshot: Record<string, WritebackSnapshotEntry>,
  now: number = Date.now()
): Record<string, TagLiveValue> {
  const result: Record<string, TagLiveValue> = {};
  const byRef = new Map<string, WritebackSnapshotEntry>();
  for (const [targetId, entry] of Object.entries(snapshot)) {
    const ref = targetRefById.get(targetId);
    if (ref) byRef.set(ref.trim().toLowerCase(), entry);
  }

  for (const row of rows) {
    if (row.direction === 'collect' && row.sampled) continue;
    if (!sameRuntimeInt64(row.writebackStreamId, streamId) && !sameRuntimeInt64(row.streamId, streamId)) continue;
    const entry = snapshot[row.tagCode] ?? byRef.get(row.resourceRef.trim().toLowerCase());
    if (!entry) continue;
    result[row.key] = {
      value: entry.value,
      quality: entry.statusCode || (entry.ok ? 'Good' : 'Bad'),
      tone: classifyQualityTone(entry.statusCode, entry.ok),
      unit: row.unit,
      updatedAt: now,
      source: 'preview',
      ...(entry.error ? { error: entry.error } : {}),
    };
  }
  return result;
}

export function extractTopicLiveValue(row: FlowTagRow): TagLiveValue | undefined {
  if (row.direction !== 'topic' || !row.latestPayload) return undefined;
  const raw = row.latestPayload.trim();
  if (!raw) return undefined;
  try {
    const parsed = JSON.parse(raw);
    return {
      value: parsed,
      quality: 'Live',
      tone: 'good',
      unit: row.unit,
      source: 'topic',
    };
  } catch {
    return {
      value: raw,
      quality: 'Live',
      tone: 'good',
      unit: row.unit,
      source: 'topic',
    };
  }
}

export function formatMqttContainer(value: object): string {
  if (Array.isArray(value)) return `[${value.length}]`;
  const keys = Object.keys(value);
  if (keys.length === 1) {
    const item = (value as Record<string, unknown>)[keys[0]];
    if (item !== null && typeof item !== 'object') return formatTagValue(item);
  }
  return keys.length ? formatTagValue(`{ ${keys.slice(0, 3).join(', ')}${keys.length > 3 ? ', …' : ''} }`) : '{}';
}

export function formatTagValue(value: unknown, maxLen = 28): string {
  if (value === undefined || value === null) return '—';
  if (typeof value === 'boolean') return value ? 'true' : 'false';
  if (typeof value === 'number') {
    if (!Number.isFinite(value)) return String(value);
    if (Number.isInteger(value)) return String(value);
    return Number(value.toFixed(4)).toString();
  }
  if (typeof value === 'string') {
    return value.length > maxLen ? `${value.slice(0, maxLen - 1)}…` : value;
  }
  try {
    const s = JSON.stringify(value);
    return s.length > maxLen ? `${s.slice(0, maxLen - 1)}…` : s;
  } catch {
    return String(value);
  }
}

export function formatCompactTime(ts?: number): string {
  if (!ts || !Number.isFinite(ts)) return '';
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return '';
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export type TagDiagnosticTone = 'good' | 'bad' | 'warn' | 'muted';
export type TagDiagnosticAction = 'source' | 'stream' | 'none';
export type TagStatusFilterBucket = 'healthy' | 'warning' | 'issue' | 'disabled' | 'draft';

export type TagDiagnostic = {
  code:
    | 'unknown-quality'
    | 'bad-quality'
    | 'source-unhealthy'
    | 'watch-failed'
    | 'needs-redeploy'
    | 'source-disabled'
    | 'stream-disabled'
    | 'draft'
    | 'uncertain'
    | 'good'
    | 'live'
    | 'starting'
    | 'no-data';
  tone: TagDiagnosticTone;
  detail?: string;
  action: TagDiagnosticAction;
  updatedAt?: number;
};

export function tagDiagnosticFilterBucket(diag: Pick<TagDiagnostic, 'code' | 'tone'>): TagStatusFilterBucket {
  if (diag.tone === 'bad') return 'issue';
  if (diag.tone === 'good') return 'healthy';
  if (diag.code === 'draft') return 'draft';
  if (diag.code === 'stream-disabled' || diag.code === 'source-disabled') return 'disabled';
  return 'warning';
}

export function resolveTagDiagnostic(
  row: Pick<
    FlowTagRow,
    'direction' | 'streamState' | 'executionState' | 'sourceHealth' | 'sourceHealthMessage' | 'sourceName'
  >,
  liveVal?: TagLiveValue
): TagDiagnostic {
  // 1. Intentional inactive lifecycle states take precedence so disabled/draft
  //    streams are not misreported as active production faults.
  if (row.streamState === 'draft') {
    return {
      code: 'draft',
      tone: 'muted',
      action: 'stream',
    };
  }
  if (row.streamState === 'disabled') {
    return {
      code: 'stream-disabled',
      tone: 'muted',
      action: 'stream',
    };
  }
  if (row.executionState === 'source-disabled') {
    return {
      code: 'source-disabled',
      tone: 'muted',
      detail: row.sourceName,
      action: 'source',
    };
  }

  // 2. Live point quality error (e.g., BadNodeIdUnknown, BadNoCommunication)
  if (liveVal?.tone === 'bad') {
    return {
      code: 'bad-quality',
      tone: 'bad',
      detail:
        liveVal.error && liveVal.quality && liveVal.quality !== 'Bad' && !liveVal.error.includes(liveVal.quality)
          ? [liveVal.quality, liveVal.error].join(' · ')
          : liveVal.error || liveVal.quality,
      action: 'source',
      updatedAt: liveVal.updatedAt,
    };
  }

  // A reported Uncertain status belongs to this point (suppress bare "uncertain" so timestamp is shown instead of duplicating the title)
  if (liveVal?.tone === 'uncertain') {
    const rawQual = liveVal.quality?.trim();
    const specificQuality = rawQual && rawQual.toLowerCase() !== 'uncertain' ? rawQual : undefined;
    return {
      code: 'uncertain',
      tone: 'warn',
      detail: specificQuality,
      action: 'source',
      updatedAt: liveVal.updatedAt,
    };
  }

  // 3. Active Source / Stream runtime fault
  if (row.executionState === 'source-unhealthy' || row.sourceHealth === 'unhealthy') {
    return {
      code: 'source-unhealthy',
      tone: 'bad',
      detail: row.sourceHealthMessage || row.sourceName,
      action: 'source',
      updatedAt: liveVal?.updatedAt,
    };
  }
  if (row.executionState === 'source-watch-failed' || row.streamState === 'issue') {
    return {
      code: 'watch-failed',
      tone: 'bad',
      detail: row.sourceHealthMessage,
      action: 'stream',
      updatedAt: liveVal?.updatedAt,
    };
  }
  if (row.executionState === 'needs-redeploy') {
    return {
      code: 'needs-redeploy',
      tone: 'warn',
      action: 'stream',
      updatedAt: liveVal?.updatedAt,
    };
  }

  if (liveVal?.tone === 'unknown' && liveVal.quality) {
    return {
      code: 'unknown-quality',
      tone: 'warn',
      detail: liveVal.quality,
      updatedAt: liveVal.updatedAt,
      action: 'source',
    };
  }

  // Healthy with recent value
  if (liveVal?.tone === 'good' || row.direction === 'topic') {
    return {
      code: row.direction === 'topic' ? 'live' : 'good',
      tone: 'good',
      detail:
        liveVal?.quality && liveVal.quality !== 'Good' && liveVal.quality !== 'Live' ? liveVal.quality : undefined,
      action: 'none',
      updatedAt: liveVal?.updatedAt,
    };
  }

  // 6. Active but starting / awaiting first value
  if (row.executionState === 'starting') {
    return {
      code: 'starting',
      tone: 'warn',
      action: 'stream',
    };
  }
  return {
    code: 'no-data',
    tone: 'muted',
    detail: row.sourceHealth === 'unverified' ? row.sourceName : undefined,
    action: 'stream',
  };
}

export function formatTagPrimaryLabel(row: Pick<FlowTagRow, 'tagCode' | 'name'>): {
  primary: string;
  secondaryCode?: string;
} {
  const code = (row.tagCode || '').trim();
  const name = (row.name || '').trim();
  if (name && name !== code) {
    return { primary: name, secondaryCode: code || undefined };
  }
  const stripped = code.replace(/^ns=\d+;[sibg]=/i, '').trim();
  return { primary: stripped || code };
}

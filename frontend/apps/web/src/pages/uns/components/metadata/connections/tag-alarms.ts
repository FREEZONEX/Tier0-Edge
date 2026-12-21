import type { ConnectStream } from '@/apis/core-api/connect-workspace';
import type { AlarmPoint, AlarmRule, AlarmBinding, AlarmSeverity } from '@/apis/core-api/fleet-alarms';
import type { FlowTagRow } from './flow-tag-table';
import type { MetaSchema } from '@/apis/core-api/uns-metadata';

export function sampledTag(row: FlowTagRow) {
  return (
    row.direction === 'collect' &&
    row.sampled === true &&
    row.streamState !== 'draft' &&
    !!row.streamId &&
    !!row.targetCollectionId
  );
}

export function isBooleanTag(dataType: string, value: unknown) {
  if (typeof value === 'boolean') return true;
  if (typeof value === 'number') return false;
  return /^bool(ean)?$/i.test(dataType.trim());
}

export function pointKey(streamId: string, collectionId: string, recordId: string) {
  return JSON.stringify([streamId, collectionId, recordId]);
}

// A scripted Stream need not use the input tag name as its output Record ID.
// Only use the active version's unique output when the input is also unambiguous.
export function singleInput(stream: ConnectStream) {
  const sources = stream.active?.sources;
  return (
    !stream.extensions &&
    !stream.recordBindings?.length &&
    !!stream.alarmEntryId &&
    sources?.length === 1 &&
    sources[0].resources?.length === 1
  );
}

export function singleOutput(
  page: { list: AlarmPoint[]; total: number; summary?: { activeVersion: string } } | undefined,
  version: string
) {
  if (page?.summary?.activeVersion === version && page.total === 1 && page.list.length === 1) return page.list[0];
}

export type PointRules = { rules: AlarmRule[]; stale: boolean };
export function indexRules(items: AlarmRule[], staleIds: string[], version: string) {
  const stale = new Set(staleIds);
  const points = new Map<string, PointRules>();
  for (const rule of items) {
    const { streamId, collectionId, recordId, versionId } = rule.binding;
    if (!streamId || !collectionId || !recordId) continue;
    const key = pointKey(streamId, collectionId, recordId);
    const point = points.get(key) ?? { rules: [], stale: false };
    point.rules.push(rule);
    if (versionId !== version || stale.has(rule.id)) point.stale = true;
    points.set(key, point);
  }
  return points;
}

export function numericField(properties: Record<string, MetaSchema> = {}) {
  const fields = Object.entries(properties).filter(([, field]) => field.type === 'number' || field.type === 'integer');
  // Never pick one of several unrelated measurements by object order.
  return fields.find(([key]) => key === 'value') ?? (fields.length === 1 ? fields[0] : undefined);
}

export function limitsFor(point?: PointRules) {
  if (!point || point.stale) return;
  const thresholds = point.rules.filter((rule) => rule.kind === 'threshold');
  return thresholds.length === 1 ? thresholds[0] : undefined;
}

export interface LimitTarget {
  name: string;
  unit: string;
  binding: AlarmBinding;
  existing?: AlarmRule;
}

export function prepareLimitTargets(targets: LimitTarget[], group: string, update: boolean) {
  const unique = new Map<string, LimitTarget>();
  for (const target of targets) {
    if (targetGroup(target) !== group || (!update && target.existing)) continue;
    const { streamId, collectionId, recordId } = target.binding;
    if (streamId && collectionId && recordId) unique.set(pointKey(streamId, collectionId, recordId), target);
  }
  return Array.from(unique.values());
}

export const targetGroup = ({ binding, unit }: LimitTarget) => JSON.stringify([binding.field, unit]);

export function limitChange(
  target: LimitTarget,
  low?: number,
  high?: number,
  severity?: AlarmSeverity
): AlarmRule | undefined {
  const { existing, binding } = target;
  const gap = existing?.hysteresis ?? 0;
  if (low === undefined && high === undefined) return;
  if (low !== undefined && !Number.isFinite(low + gap)) return;
  if (high !== undefined && !Number.isFinite(high - gap)) return;
  if (low !== undefined && high !== undefined && (low >= high || low + gap > high - gap)) return;
  return {
    ...(existing ?? { id: '', revision: 0, enabled: true, kind: 'threshold', binding }),
    low,
    high,
    severity: severity ?? existing?.severity ?? 'warning',
  };
}

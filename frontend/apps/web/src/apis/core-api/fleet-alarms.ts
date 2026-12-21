import type { UnsRecord } from './uns-metadata';
import { coreApi } from './core-adapter';
import type { AxiosWrapperRequestConfig } from '@/utils/request';

export const dataAlarmKinds = [
  'quality',
  'missing',
  'threshold',
  'state',
  'rate',
  'stale',
  'flat',
  'frequency',
] as const;
export const runtimeAlarmKinds = ['sourceWatch', 'streamExecution', 'streamWrite'] as const;
export const alarmKinds = [...dataAlarmKinds, ...runtimeAlarmKinds] as const;
export const alarmSeverities = ['warning', 'critical'] as const;

export type AlarmKind = (typeof alarmKinds)[number];
export type AlarmSeverity = (typeof alarmSeverities)[number];
export type AlarmState = 'open' | 'resolved';
export type AlarmScalar = boolean | number | string;

export const alarmKindLabelKey = (kind: AlarmKind) => (kind === 'state' ? 'stateMatch' : kind);
export const alarmRequiresInterval = (kind: AlarmKind) => kind === 'missing' || kind === 'flat' || kind === 'frequency';

export interface AlarmBinding {
  sourceId?: string;
  streamId?: string;
  versionId?: string;
  generation?: string;
  entryId?: string;
  collectionId?: string;
  recordId?: string;
  field?: string;
  resourceRef?: string;
  unit?: string;
}

export interface AlarmRecipients {
  mode: 'inherit' | 'custom';
  userIds?: string[];
  groupIds?: string[];
  connectorIds?: string[];
}

export interface AlarmRule {
  recipients?: AlarmRecipients;
  id: string;
  revision: number;
  kind: AlarmKind;
  binding: AlarmBinding;
  enabled: boolean;
  severity: AlarmSeverity;
  high?: number;
  low?: number;
  stateValue?: AlarmScalar;
  rateLimit?: number;
  frequencyTolerancePercent?: number;
  delayMs?: number;
  recoveryMs?: number;
  expectedIntervalMs?: number;
  graceMs?: number;
  hysteresis?: number;
  failCount?: number;
}

export interface AlarmRecord {
  objectName?: string;
  id: string;
  instanceId: string;
  nodeId: string;
  target?: string;
  state: AlarmState;
  reason: string;
  rule: AlarmRule;
  occurredAt: number;
  value?: number;
  observedState?: AlarmScalar;
  openedAt?: number;
  resolvedAt?: number;
  acknowledgedAt?: number;
  acknowledgedBy?: string;
  deliveryState?: string;
  notificationMessageId?: string;
}

interface AlarmRecordQuery {
  acknowledged?: boolean;
  search?: string;
  page: number;
  size: number;
  state?: AlarmState;
  kind?: AlarmKind;
  severity?: AlarmSeverity;
  instanceId?: string;
  sourceId?: string;
  streamId?: string;
  collectionId?: string;
  recordId?: string;
  field?: string;
  from?: number;
  to?: number;
}

export interface AlarmNotificationConfig {
  revision: number;
  userIds: string[];
  groupIds: string[];
  connectorIds?: string[];
  kinds: AlarmKind[];
  severities: AlarmSeverity[];
  onOpen: boolean;
  onResolved: boolean;
}

export type AlarmRuleTarget = { streamId: string; sourceId?: never } | { sourceId: string; streamId?: never };

type AlarmRuleQuery = AlarmRuleTarget & {
  points?: { page: number; size: number; activeVersion: string; search: string };
};
interface AlarmRuleSnapshot {
  pointPage?: { list: AlarmPoint[]; total: number; summary?: { activeVersion: string } };
  items: AlarmRule[];
  droppedObservations?: number;
  staleRuleIds?: string[];
}

export const getAlarmRules = (
  nodeId: string,
  signal: AbortSignal,
  target?: AlarmRuleQuery
): Promise<AlarmRuleSnapshot> =>
  coreApi.post('/v2/fleet/alarms/rules/get', { nodeId, ...target }, { signal, _noMessage: true });

export type AlarmPoint = Pick<UnsRecord, 'id' | 'collectionId' | 'data'> & {
  latestSample?: { data: Record<string, unknown>; time: number; quality: string };
};

export type SampleStatus = 'all' | 'abnormal' | 'missing' | 'notGood';

export async function getAlarmPoints(
  nodeId: string | undefined,
  streamId: string,
  points: {
    page: number;
    size: number;
    search: string;
    locate?: string;
    collectionId?: string;
    hasRules?: boolean;
    locateCollectionId?: string;
    activeVersion?: string;
    sampleStatus?: SampleStatus;
  },
  signal: AbortSignal
) {
  const path = nodeId ? '/v2/fleet/alarms/rules/get' : '/v2/fleet/alarms/local/rules/get';
  const snapshot: {
    pointPage?: {
      list: AlarmPoint[];
      total: number;
      page: number;
      size: number;
      summary?: { activeVersion: string; reported: number; abnormal: number; missing: number; notGood?: number };
    };
  } = await coreApi.post(
    path,
    { nodeId, streamId, points: nodeId ? points : { ...points, pageOnly: true } },
    { signal, _noMessage: true }
  );
  if (
    !snapshot.pointPage ||
    (points.activeVersion && snapshot.pointPage.summary?.activeVersion !== points.activeVersion)
  )
    throw new Error('Missing or stale point page');
  return snapshot.pointPage;
}

export interface PointSelection {
  versionId: string;
  entryId: string;
  collectionId?: string;
  hasRules?: boolean;
  search: string;
  all: boolean;
  keys: [string, string][];
}
export interface PointGroup {
  field: string;
  unit: string;
  kind: 'threshold' | 'state';
}
export interface PointBatchPreview {
  limit?: number;
  snapshot: string;
  total: number;
  remaining: number;
  groups: { group: PointGroup; create: number; existing: number }[];
}
export interface PointBatchChange {
  snapshot: string;
  group: PointGroup;
  replace: boolean;
  severity: AlarmSeverity;
  low?: number;
  high?: number;
  state?: boolean;
  delayMs: number;
  recoveryMs: number;
  hysteresis: number;
}

export const localPointBatch = (
  streamId: string,
  selection: PointSelection,
  change?: PointBatchChange,
  signal?: AbortSignal
): Promise<PointBatchPreview> =>
  coreApi.post(
    '/v2/fleet/alarms/local/rules/put',
    { streamId, expectedRevision: 0, rule: { kind: 'pointBatch', ...selection, ...change } },
    { signal, _noMessage: true }
  );

export const putAlarmRule = (
  nodeId: string,
  rule: AlarmRule,
  target?: AlarmRuleTarget,
  options?: AxiosWrapperRequestConfig
): Promise<AlarmRule> =>
  coreApi.post('/v2/fleet/alarms/rules/put', { nodeId, ...target, expectedRevision: rule.revision, rule }, options);

export const getLocalAlarmRules = (target: AlarmRuleQuery, signal: AbortSignal): Promise<AlarmRuleSnapshot> =>
  coreApi.post('/v2/fleet/alarms/local/rules/get', target, { signal, _noMessage: true });

export const putLocalAlarmRule = (
  target: AlarmRuleTarget,
  rule: AlarmRule,
  options?: AxiosWrapperRequestConfig
): Promise<AlarmRule> =>
  coreApi.post('/v2/fleet/alarms/local/rules/put', { ...target, expectedRevision: rule.revision, rule }, options);

export const getAlarmRecords = (
  nodeId: string,
  query: AlarmRecordQuery,
  signal: AbortSignal
): Promise<{ items: AlarmRecord[]; total: number; page: number; size: number }> =>
  nodeId
    ? coreApi.post('/v2/fleet/alarms/records/list', { nodeId, ...query }, { signal, _noMessage: true })
    : coreApi.post('/v2/fleet/alarms/local/records/list', query, { signal, _noMessage: true });

export const acknowledgeAlarmRecord = (nodeId: string, instanceId: string, streamId?: string): Promise<AlarmRecord> =>
  nodeId
    ? coreApi.post('/v2/fleet/alarms/records/ack', { nodeId, instanceId })
    : coreApi.post('/v2/fleet/alarms/local/records/ack', { streamId, instanceId });

export const getAlarmNotifications = (signal: AbortSignal): Promise<AlarmNotificationConfig> =>
  coreApi.post('/v2/fleet/alarms/notifications/get', {}, { signal, _noMessage: true });

export const putAlarmNotifications = (config: AlarmNotificationConfig): Promise<AlarmNotificationConfig> =>
  coreApi.post('/v2/fleet/alarms/notifications/put', config, { _noMessage: true });

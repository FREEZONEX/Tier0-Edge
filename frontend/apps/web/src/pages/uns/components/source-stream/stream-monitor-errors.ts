import type { useTranslate } from '@/hooks';
import type { OpcuaAcquisitionObservation, StreamObservation, StreamRun } from '@/apis/core-api/source-stream';

export type MonitorErrorSeverity = 'error' | 'warning';

export interface MonitorErrorItem {
  key: string;
  acquisition?: OpcuaAcquisitionObservation;
  sourceId?: string;
  runId: string;
  severity: MonitorErrorSeverity;
  status: string;
  code?: string;
  stage?: string;
  message?: string;
  repair?: string;
  hostDetail?: string;
  entryId?: string;
  occurrences: number;
  firstAt: number;
  lastAt: number;
}

const WARNING_STATUSES = new Set(['unknown', 'result-unknown', 'partial', 'localAccepted']);
const ERROR_STATUSES = new Set(['failed', 'partial-failure', 'rejected', 'canceled', 'dropped']);

export function isAbnormalRunStatus(status?: string): boolean {
  if (!status) return false;
  return ERROR_STATUSES.has(status) || WARNING_STATUSES.has(status);
}

export function classifyRunSeverity(status?: string, code?: string): MonitorErrorSeverity {
  if (status && WARNING_STATUSES.has(status)) return 'warning';
  if (code === 'RESULT_UNKNOWN') return 'warning';
  return 'error';
}

export function extractRunHostDetail(run?: Pick<StreamRun, 'diagnostics'>): string | undefined {
  const host = run?.diagnostics?.hostError;
  if (typeof host === 'string' && host.trim()) return host.trim();
  if (host && typeof host === 'object') {
    const msg = typeof host.message === 'string' ? host.message.trim() : '';
    const code = typeof host.code === 'string' ? host.code.trim() : '';
    const text = msg && code && !msg.includes(code) ? `${code}: ${msg}` : msg || code;
    return [host.operation, text].filter(Boolean).join(' · ') || undefined;
  }
  return undefined;
}

export function genericRunFailure(code?: string, message?: string) {
  return code === 'EXECUTION_FAILED' && (!message || message === 'The Stream execution failed.');
}

export function runFailureTitle(
  code: string | undefined,
  message: string | undefined,
  entry: string | undefined,
  t: ReturnType<typeof useTranslate>
) {
  if (genericRunFailure(code, message) && entry) return t('SourceStream.runDetail.entryFailed', { entry });
  if (code && /^SOURCE_HTTP_[345]\d\d$/.test(code)) return t('SourceStream.runError.http', { status: code.slice(-3) });
  if (message && !code) return message;
  if (code === 'EXECUTION_FAILED' && message && !genericRunFailure(code, message)) return message;
  return code ? t(`SourceStream.runError.${code}`, {}, message || code) : undefined;
}

export function runSummaryError(run: StreamRun) {
  if (!isAbnormalRunStatus(run.status)) return undefined;
  const failure = run.summary?.scriptFailure;
  if (
    failure &&
    typeof failure === 'object' &&
    'message' in failure &&
    typeof failure.message === 'string' &&
    failure.message.trim()
  ) {
    return failure.message.trim();
  }
  const error = run.summary?.error;
  return typeof error === 'string' && error.trim() && !error.startsWith('SourceStream.') ? error.trim() : undefined;
}

// Minute counters own occurrence totals. Receipts enrich their representative run.
export function buildMonitorErrors(observation?: StreamObservation, recentRuns: StreamRun[] = []): MonitorErrorItem[] {
  const runsById = new Map<string, StreamRun>();
  for (const run of recentRuns) {
    if (run.id) runsById.set(run.id, run);
  }

  const groups = new Map<string, MonitorErrorItem>();
  const coveredRunIds = new Set<string>();
  const incidents = observation?.activity?.incidents ?? [];
  type Outcome = NonNullable<StreamObservation['diagnostics']['latestRun']>;
  const inWindow = (run: Outcome) =>
    !observation ||
    (String(run.versionId) === String(observation.activeVersion) &&
      (run.diagnosticAt ?? run.createdAt) >= observation.window.from &&
      (run.diagnosticAt ?? run.createdAt) <= observation.window.to);
  const covered = (run: Outcome) => {
    if (coveredRunIds.has(run.id)) return true;
    const at = run.diagnosticAt ?? run.createdAt;
    const status = run.status === 'result-unknown' ? 'unknown' : run.status;
    return incidents.some(
      (inc) =>
        Math.floor(at / 60000) * 60000 === inc.bucketStart &&
        (run.entryId === undefined || run.entryId === inc.entryId) &&
        status === inc.status &&
        (run.diagnosticCode === undefined || run.diagnosticCode === inc.errorCode)
    );
  };

  const upsert = (entry: Omit<MonitorErrorItem, 'key'>) => {
    const groupKey = JSON.stringify([entry.status, entry.code || '', entry.entryId || '']);
    const existing = groups.get(groupKey);
    if (!existing) {
      groups.set(groupKey, { ...entry, key: groupKey });
      return;
    }
    existing.occurrences += entry.occurrences;
    if (entry.firstAt > 0 && (existing.firstAt === 0 || entry.firstAt < existing.firstAt)) {
      existing.firstAt = entry.firstAt;
    }
    if (entry.lastAt >= existing.lastAt) {
      existing.lastAt = entry.lastAt;
      if (entry.runId) {
        existing.runId = entry.runId;
        existing.hostDetail = entry.hostDetail;
        existing.stage = entry.stage;
        existing.message = entry.message;
        existing.repair = entry.repair;
      }
    }
    if (entry.severity === 'error') existing.severity = 'error';
  };

  // 1. Start from minute-grouped incidents (enriched with full error details if sample run is loaded)
  for (const inc of observation?.activity?.incidents ?? []) {
    const representative = runsById.get(inc.firstRunId);
    const sampleRun =
      representative && (representative.status === 'result-unknown' ? 'unknown' : representative.status) === inc.status
        ? representative
        : undefined;
    if (inc.firstRunId) coveredRunIds.add(inc.firstRunId);
    const code = inc.errorCode || sampleRun?.error?.code || undefined;
    upsert({
      runId: inc.firstRunId,
      severity: classifyRunSeverity(inc.status, code),
      status: inc.status,
      code,
      stage: sampleRun?.error?.stage || undefined,
      message: (sampleRun && runSummaryError(sampleRun)) || sampleRun?.error?.message || undefined,
      repair: sampleRun?.error?.repair || undefined,
      hostDetail: extractRunHostDetail(sampleRun),
      entryId: inc.entryId || sampleRun?.entryId || undefined,
      occurrences: Math.max(1, inc.occurrences || 1),
      firstAt: inc.firstAt || inc.bucketStart || 0,
      lastAt: inc.lastAt || inc.firstAt || inc.bucketStart || 0,
    });
  }

  // Only receipts outside the returned minute groups contribute additional occurrences.
  for (const run of recentRuns) {
    if (!inWindow(run)) continue;
    if (!run.error && !isAbnormalRunStatus(run.status)) continue;
    if (covered(run)) continue;
    coveredRunIds.add(run.id);
    const code = run.error?.code || undefined;
    upsert({
      runId: run.id,
      severity: classifyRunSeverity(run.status, code),
      status: run.status,
      code,
      stage: run.error?.stage || undefined,
      message: runSummaryError(run) || run.error?.message || undefined,
      repair: run.error?.repair || undefined,
      hostDetail: extractRunHostDetail(run),
      entryId: run.entryId || undefined,
      occurrences: 1,
      firstAt: run.diagnosticAt ?? run.createdAt,
      lastAt: run.diagnosticAt ?? run.createdAt,
    });
  }

  const latest = observation?.diagnostics?.latestRun;
  if (latest && inWindow(latest) && (latest.error || isAbnormalRunStatus(latest.status)) && !covered(latest)) {
    const code = latest.error?.code || undefined;
    upsert({
      runId: latest.id,
      entryId: latest.entryId,
      severity: classifyRunSeverity(latest.status, code),
      status: latest.status,
      code,
      stage: latest.error?.stage || undefined,
      message: latest.error?.message || undefined,
      repair: latest.error?.repair || undefined,
      occurrences: 1,
      firstAt: latest.diagnosticAt ?? latest.createdAt,
      lastAt: latest.diagnosticAt ?? latest.createdAt,
    });
  }
  for (const scope of observation?.opcuaAcquisition ?? []) {
    const failure = scope.lastFailure;
    if (
      !failure ||
      !observation ||
      failure.observedAt < observation.window.from ||
      failure.observedAt > observation.window.to
    )
      continue;
    // A shared collector publishes the same failure to each subscribed entry.
    const entryId = failure.scope === 'shared' ? undefined : scope.entryId;
    const key = JSON.stringify([
      'acquisition',
      scope.versionId,
      scope.sourceId,
      scope.configRevision,
      entryId,
      failure.observedAt,
      failure.method,
      failure.stage,
      failure.code,
      failure.message,
      failure.readBatch?.batchNumber,
    ]);
    groups.set(key, {
      key,
      sourceId: scope.sourceId,
      acquisition: failure,
      runId: '',
      severity: 'error',
      status: 'failed',
      code: failure.code,
      entryId,
      occurrences: 1,
      firstAt: failure.observedAt,
      lastAt: failure.observedAt,
    });
  }
  return [...groups.values()].sort((a, b) => b.lastAt - a.lastAt);
}

const reasons: Record<string, string> = {
  EOF: 'closed',
  ECONNRESET: 'reset',
  ECONNREFUSED: 'refused',
  ENOTFOUND: 'notFound',
  EAI_AGAIN: 'dnsUnavailable',
  EHOSTUNREACH: 'hostUnreachable',
  ENETUNREACH: 'networkUnreachable',
  ETIMEDOUT: 'timeout',
  BadTimeout: 'timeout',
  BadRequestTimeout: 'timeout',
  'context deadline exceeded': 'timeout',
  'OPC UA connection failed.': 'connection',
  'OPC UA session failed.': 'session',
  'OPC UA authentication failed.': 'authentication',
  'OPC UA runtime unavailable.': 'unavailable',
};

export function acquisitionFailureReason(failure: OpcuaAcquisitionObservation, t: ReturnType<typeof useTranslate>) {
  const reason = reasons[failure.code ?? ''] ?? reasons[failure.message ?? ''];
  if (reason) return t('Acquisition.reason.' + reason);
  if (failure.message && failure.message !== 'OPC UA watch failed.') return failure.message;
  if (failure.readBatch) return t('Acquisition.readFailed');
  return t(failure.method === 'subscribe' ? 'Acquisition.subscribeFailed' : 'Acquisition.pollFailed');
}

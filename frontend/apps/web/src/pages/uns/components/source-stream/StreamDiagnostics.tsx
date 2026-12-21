import { type RuntimeInt64, hasRuntimeID } from '../../../../apis/core-api/runtime-int64.ts';
import { useEffect, useMemo, useRef, useState } from 'react';
import { Alert, Descriptions, Empty, Spin, Tag, Tooltip } from 'antd';
import { useRequest } from 'ahooks';
import { Renew } from '@carbon/icons-react';
import dayjs from 'dayjs';
import IssueDetailDrawer from './IssueDetailDrawer';
import DiagnosticRecords from './DiagnosticRecords';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { formatTimestamp } from '@/utils/format';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import type { StreamObservation, StreamRun } from '@/apis/core-api/source-stream';
import styles from './index.module.scss';
import OpcuaAcquisitionDiagnostics from './OpcuaAcquisitionDiagnostics';
import {
  acquisitionFailureReason,
  buildMonitorErrors,
  runFailureTitle,
  type MonitorErrorItem,
} from './stream-monitor-errors';

const emptyRuns: StreamRun[] = [];

type TopStatusTone = 'good' | 'error' | 'warning' | 'muted';

function resolveTopStatus(observation: StreamObservation): { tone: TopStatusTone; labelKey: string } {
  const { diagnostics } = observation;
  const { state, evidence } = diagnostics;
  if (state === 'executionFailed' || state === 'commitBlocked') {
    return { tone: 'error', labelKey: `SourceStream.diag.${state}` };
  }
  if (state === 'outcomeUnknown' || state === 'localAccepted') {
    return { tone: 'warning', labelKey: `SourceStream.diag.${state}` };
  }
  if (state === 'zeroOutput' && evidence.failedRuns > 0) {
    return { tone: 'error', labelKey: 'SourceStream.diag.hasErrors' };
  }
  if (state === 'zeroOutput') {
    return { tone: 'muted', labelKey: 'SourceStream.diag.zeroOutput' };
  }
  if (state === 'writeCommitted') {
    return { tone: 'good', labelKey: 'SourceStream.diag.writeCommitted' };
  }
  if (state === 'waiting') {
    return { tone: 'good', labelKey: 'SourceStream.diag.waiting' };
  }
  if (state === 'dropped') {
    return { tone: 'warning', labelKey: 'SourceStream.diag.dropped' };
  }
  return { tone: 'muted', labelKey: 'SourceStream.diag.noEvidence' };
}

function formatCompactErrorTime(ts?: number): string {
  if (!ts) return '—';
  const d = dayjs(ts);
  return d.isSame(dayjs(), 'day') ? d.format('HH:mm:ss') : d.format('MM-DD HH:mm:ss');
}

export function useStreamDiagnostics(streamId: RuntimeInt64, ready: boolean) {
  const api = useSourceStreamApi();
  const request = useRef<AbortController>();
  useEffect(() => () => request.current?.abort(), []);

  const { data, error, loading, refresh } = useRequest(
    async () => {
      request.current?.abort();
      const controller = new AbortController();
      request.current = controller;
      return api.observation(streamId, controller.signal);
    },
    { ready, refreshDeps: [api, streamId] }
  );

  const observation =
    data?.diagnostics?.evidence && String(data.id) === String(streamId) && data.window && !error ? data : undefined;
  return { observation, loading, refresh };
}

function useIssueRuns(observation: StreamObservation) {
  const api = useSourceStreamApi();
  const [runs, setRuns] = useState<StreamRun[]>(emptyRuns);
  useEffect(() => {
    const controller = new AbortController();
    async function load() {
      const runsPage = await api
        .runs({ streamId: observation.id, page: 1, size: 25 }, controller.signal)
        .catch(() => ({ list: [] as StreamRun[] }));
      const recentRuns = runsPage.list ?? [];
      const loadedIds = new Set(recentRuns.map((r) => r.id));
      const missingIncidentIds = [
        ...new Set(
          (observation.activity?.incidents ?? [])
            .map((inc) => inc.firstRunId)
            .filter((id): id is string => Boolean(id) && !loadedIds.has(id))
        ),
      ].slice(0, 3);
      if (missingIncidentIds.length > 0 && !controller.signal.aborted) {
        const extra = await Promise.all(
          missingIncidentIds.map((id) => api.run(id, controller.signal).catch(() => undefined))
        );
        for (const item of extra) {
          if (item) recentRuns.push(item);
        }
      }
      if (!controller.signal.aborted) setRuns(recentRuns);
    }
    void load();
    return () => controller.abort();
  }, [api, observation]);
  return runs;
}

export default function StreamDiagnostics({
  observation,
  loading,
  refresh,
  onOpenRun,
  onIssues,
}: ReturnType<typeof useStreamDiagnostics> & {
  onOpenRun: (id: string) => void;
  onIssues: () => void;
}) {
  const t = useTranslate();
  return (
    <div className={styles['monitor-stack']} aria-busy={loading}>
      {loading && !observation && <Spin size="small" />}
      {!loading && !observation && (
        <div className={styles.row}>
          <Alert type="error" showIcon message={t('SourceStream.loadFailed')} style={{ flex: 1 }} />
          <ComButton size="small" icon={<Renew />} loading={loading} onClick={refresh}>
            {t('SourceStream.refresh')}
          </ComButton>
        </div>
      )}
      {observation && (
        <ObservationSummary
          observation={observation}
          onIssues={onIssues}
          loading={loading}
          onRefresh={refresh}
          onOpenRun={onOpenRun}
        />
      )}
    </div>
  );
}

export function ObservationBreakdown({ observation }: { observation: StreamObservation }) {
  const t = useTranslate();
  const { diagnostics, window } = observation;
  return (
    <Descriptions
      size="small"
      column={{ xs: 1, sm: 2 }}
      items={[
        { key: 'version', label: t('SourceStream.version'), children: diagnostics.release },
        {
          key: 'window',
          label: t('SourceStream.diag.window'),
          children: `${formatTimestamp(window.from)} – ${formatTimestamp(window.to)}`,
        },
        ...Object.entries(diagnostics.evidence).map(([key, count]) => ({
          key,
          label: t(`SourceStream.diag.${key}`),
          children: count,
        })),
      ]}
    />
  );
}

export function ObservationIssues({
  observation,
  onOpenRun,
}: {
  observation: StreamObservation;
  onOpenRun: (id: string) => void;
}) {
  const t = useTranslate();
  const recentRuns = useIssueRuns(observation);
  const errors = useMemo(() => buildMonitorErrors(observation, recentRuns), [observation, recentRuns]);
  const [selected, setSelected] = useState<MonitorErrorItem>();
  const selectedFailure = selected?.acquisition;
  const versionId = String(observation.activeVersion);
  const bucket = Math.floor(observation.window.to / 60000) * 60000;
  const multipleSources = new Set(observation.opcuaAcquisition?.map((scope) => scope.sourceId)).size > 1;
  return (
    <>
      {errors.length > 0 && (
        <div className={styles['alert-list']}>
          {errors.slice(0, 1).map((item) => {
            const failure = item.acquisition;
            const headline = failure
              ? acquisitionFailureReason(failure, t)
              : runFailureTitle(item.code, item.message, item.entryId, t) ||
                t(`SourceStream.status.${item.status === 'unknown' ? 'result-unknown' : item.status}`, {}, item.status);
            const detail = failure?.readBatch
              ? [
                  t('Acquisition.failureBatch', failure.readBatch),
                  t(
                    failure.readBatch.responseHeaderObserved
                      ? 'Acquisition.responseObserved'
                      : 'Acquisition.responseUnconfirmed'
                  ),
                ].join(' ')
              : item.hostDetail
                ? t('SourceStream.runDetail.observedInline', { detail: item.hostDetail })
                : item.repair;
            const metaParts = [
              multipleSources && item.sourceId && t('SourceStream.source') + ' #' + item.sourceId,
              item.entryId,
              failure ? t('Acquisition.' + failure.method) : item.stage,
              item.code && headline !== item.code ? item.code : undefined,
            ]
              .filter(Boolean)
              .join(' · ');
            const timeLabel = formatCompactErrorTime(item.lastAt);
            return (
              <button
                key={item.key}
                type="button"
                className={styles['alert-row']}
                onClick={() => (failure ? setSelected(item) : onOpenRun(item.runId))}
              >
                <span className={styles['alert-severity-col']}>
                  <Tag bordered={false} color={item.severity === 'error' ? 'error' : 'warning'}>
                    {t(
                      failure
                        ? 'SourceStream.diag.acquisitionIssue'
                        : item.severity === 'warning'
                          ? 'SourceStream.diag.severityWarning'
                          : 'SourceStream.diag.runIssue'
                    )}
                  </Tag>
                </span>
                <span className={styles['alert-body-col']}>
                  <span className={styles['alert-title']}>{headline}</span>
                  {detail && <span className={styles['alert-desc']}>{detail}</span>}
                  {metaParts && <code className={styles['alert-meta-code']}>{metaParts}</code>}
                </span>
                <span className={styles['alert-time-col']}>
                  {item.occurrences > 1 && <span className={styles['alert-repeat']}>×{item.occurrences}</span>}
                  <time title={item.lastAt ? formatTimestamp(item.lastAt) : undefined}>{timeLabel}</time>
                </span>
              </button>
            );
          })}
        </div>
      )}
      {hasRuntimeID(observation.activeVersion) && (
        <DiagnosticRecords
          key={versionId + '/' + bucket}
          streamId={observation.id}
          window={{ scope: 'issues24h', bucket, versionId }}
          onOpenRun={onOpenRun}
        />
      )}
      <IssueDetailDrawer
        onClose={() => setSelected(undefined)}
        detail={
          selected && selectedFailure
            ? {
                title: acquisitionFailureReason(selectedFailure, t),
                status: 'acquisition-failed',
                facts: [
                  [t('SourceStream.diag.outcomeTime'), formatTimestamp(selected.lastAt)],
                  [t('SourceStream.diag.acquisitionIssue'), t('Acquisition.' + selectedFailure.method)],
                  [t('SourceStream.diag.errorCode'), selectedFailure.code],
                  [t('SourceStream.source'), selected.sourceId],
                  [t('SourceStream.entryId'), selected.entryId],
                ],
              }
            : undefined
        }
      />
      {!!observation.opcuaAcquisition?.length && (
        <OpcuaAcquisitionDiagnostics observations={observation.opcuaAcquisition} />
      )}
    </>
  );
}

function ObservationSummary({
  observation,
  onIssues,
  loading,
  onRefresh,
  onOpenRun,
}: {
  observation: StreamObservation;
  onIssues: () => void;
  loading: boolean;
  onRefresh: () => void;
  onOpenRun: (id: string) => void;
}) {
  const t = useTranslate();
  const { diagnostics } = observation;
  const { evidence } = diagnostics;
  const failures =
    evidence.acquisitionFailures == null ? undefined : evidence.acquisitionFailures + evidence.failedRuns;
  if (diagnostics.state === 'notDeployed') {
    return (
      <>
        <div className={styles['monitor-topbar']}>
          <span className={styles['monitor-status-line']}>
            <span className={styles['status-dot']} data-tone="muted" aria-hidden="true" />
            <span className={styles['monitor-status-text']}>{t('SourceStream.diag.notDeployed')}</span>
          </span>
          <ComButton size="small" icon={<Renew />} loading={loading} onClick={onRefresh}>
            {t('SourceStream.refresh')}
          </ComButton>
        </div>
        <div className={styles['monitor-card']}>
          <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('SourceStream.diag.notDeployed')} />
        </div>
      </>
    );
  }

  const { latestRun } = diagnostics;
  const topStatus = resolveTopStatus(observation);
  const metrics = [
    { key: 'committedWrites', value: evidence.committedWrites, hint: t('SourceStream.diag.writeCountHint') },
    { key: 'zeroOutputRuns', value: evidence.zeroOutputRuns },
    {
      key: 'failures',
      value: failures,
      hint: t('SourceStream.diag.failureCounts', {
        acquisition: evidence.acquisitionFailures?.toLocaleString() ?? '—',
        runs: evidence.failedRuns.toLocaleString(),
      }),
    },
    ...(evidence.unknownRuns ? [{ key: 'unknownRuns', value: evidence.unknownRuns }] : []),
  ];

  return (
    <>
      <div className={styles['monitor-overview-group']}>
        <div className={styles['monitor-topbar']}>
          <div className={styles['monitor-status-line']}>
            <span className={styles['status-dot']} data-tone={topStatus.tone} aria-hidden="true" />
            <span className={styles['monitor-status-text']}>{t(topStatus.labelKey)}</span>
            {latestRun && (
              <time className={styles['monitor-time']} dateTime={new Date(latestRun.createdAt).toISOString()}>
                {formatCompactErrorTime(latestRun.createdAt)}
              </time>
            )}
            <span className={styles['monitor-divider']} aria-hidden="true">
              ·
            </span>
            <span className={styles['monitor-window']}>{t('SourceStream.diag.currentWindow')}</span>
            {latestRun && (
              <button type="button" className={styles['monitor-text-link']} onClick={() => onOpenRun(latestRun.id)}>
                {t('SourceStream.runDetail')}
              </button>
            )}
          </div>
          <ComButton size="small" icon={<Renew />} loading={loading} onClick={onRefresh}>
            {t('SourceStream.refresh')}
          </ComButton>
        </div>

        <div className={styles['monitor-metric-row']}>
          {metrics.map(({ key, value: val, hint }) => {
            const actionable = key === 'failures' || key === 'unknownRuns';
            const card = (
              <div
                key={key}
                className={styles['kpi-card']}
                data-tone={val && val > 0 ? key : undefined}
                tabIndex={hint && !(actionable && val) ? 0 : undefined}
              >
                <span className={styles['kpi-label']}>{t(`SourceStream.diag.${key}`)}</span>
                {actionable && val ? (
                  <button
                    type="button"
                    className={styles['kpi-value']}
                    onClick={onIssues}
                    aria-label={t('SourceStream.diag.allIssues')}
                  >
                    {val.toLocaleString()}
                  </button>
                ) : (
                  <span className={styles['kpi-value']}>{val?.toLocaleString() ?? '—'}</span>
                )}
              </div>
            );
            return hint ? (
              <Tooltip key={key} title={hint} trigger={['focus', 'hover']}>
                {card}
              </Tooltip>
            ) : (
              card
            );
          })}
        </div>
      </div>
    </>
  );
}

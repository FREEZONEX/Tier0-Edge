import { hasRuntimeID, type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { useCallback, useEffect, useRef, useState } from 'react';
import { Alert, Input, Segmented, Select, Table } from 'antd';
import { useSize, useUpdateEffect } from 'ahooks';
import { Close } from '@carbon/icons-react';
import { type RunFilter, type StreamRun } from '@/apis/core-api/source-stream';
import { useSourceStreamApi, useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import ComDrawer from '@/components/com-drawer';
import ComButton from '@/components/com-button';
import { usePagination, useTranslate } from '@/hooks';
import styles from './index.module.scss';
import { formatTimestamp } from '@/utils/format';
import RunDetail, { formatRunDuration } from './RunDetail';
import RunStatusTag, { runStatusKey } from './RunStatusTag';
import StreamDiagnostics, { ObservationBreakdown, ObservationIssues, useStreamDiagnostics } from './StreamDiagnostics';
import { activityTimeline } from './stream-activity';
import StreamActivity, { MinuteHistory } from './StreamActivity';
import DiagnosticRecords from './DiagnosticRecords';
import { useIntegrationRoute } from './IntegrationTabs';
import StreamTracePanel from './StreamTracePanel';
import { extractRunHostDetail, genericRunFailure, runFailureTitle, runSummaryError } from './stream-monitor-errors';

const compactStatuses = ['failed', 'unknown', 'succeeded', 'partial-failure', 'dropped'] as const;
type FooterView = 'runs' | 'minutes' | 'issues' | 'trace' | 'breakdown';

type MonitorProps = { streamId: RuntimeInt64; onEditStream?: () => void };

function StreamMonitor({ streamId, onEditStream }: MonitorProps) {
  const { runScope, runBucket, runVersion, runId, go, topicId, sourceId } = useIntegrationRoute();
  const focusedWindow =
    runScope && runBucket && runVersion ? { scope: runScope, bucket: runBucket, versionId: runVersion } : undefined;
  const clearFocus = () =>
    go({ view: 'stream', streamId, topicId: topicId || undefined, sourceId: sourceId || undefined, tab: 'runs' }, true);
  const sourceStreamApi = useSourceStreamApi();
  const { nodeId } = useSourceStreamScope();
  const t = useTranslate();
  const [detail, setDetail] = useState<StreamRun>();
  const [detailError, setDetailError] = useState('');
  const { observation, loading, refresh } = useStreamDiagnostics(streamId, !focusedWindow);
  const [refreshKey, setRefreshKey] = useState(0);
  const [minutePage, setMinutePage] = useState(1);
  const [minute, setMinute] = useState<{ bucket: number; versionId: string }>();
  const [footerView, setFooterView] = useState<FooterView>('runs');
  const [statusFilter, setStatusFilter] = useState<string | undefined>();
  const detailRequest = useRef<AbortController>();
  useEffect(() => () => detailRequest.current?.abort(), []);

  const openRun = useCallback(
    async (id: string) => {
      if (!id.trim()) return;
      detailRequest.current?.abort();
      const controller = new AbortController();
      detailRequest.current = controller;
      setDetailError('');
      try {
        const run = await sourceStreamApi.run(id.trim(), controller.signal);
        if (controller.signal.aborted) return;
        if (String(run.streamId) !== String(streamId)) {
          setDetailError('SourceStream.otherStreamRun');
          return;
        }
        setDetail(run);
      } catch {
        if (!controller.signal.aborted) setDetailError('SourceStream.loadFailed');
      }
    },
    [sourceStreamApi, streamId]
  );
  useEffect(() => {
    if (runId) void openRun(runId);
  }, [runId, openRun]);
  const closeDetail = () => {
    setDetail(undefined);
    if (runId) clearFocus();
  };

  const deployed = observation && observation.diagnostics.state !== 'notDeployed';
  const activity = deployed && hasRuntimeID(observation.activeVersion) ? observation.activity : undefined;
  const timeline = activity && activityTimeline(activity);
  const versionId = String(observation?.activeVersion);
  const selectMinute = (bucket: number) => {
    if (!timeline?.rows.some((row) => row.bucketStart === bucket)) return;
    setMinute({ bucket, versionId });
    setFooterView('minutes');
  };
  const refreshAll = () => {
    setRefreshKey((key) => key + 1);
    refresh();
  };
  const viewOptions = [
    { value: 'runs', label: t('SourceStream.allVersionRuns') },
    ...(activity ? [{ value: 'minutes', label: t('SourceStream.diag.byMinute') }] : []),
    ...(deployed || observation?.opcuaAcquisition?.length
      ? [{ value: 'issues', label: t('SourceStream.diag.errors') }]
      : []),
    ...(!nodeId && observation?.activity ? [{ value: 'trace', label: t('SourceStream.trace.title') }] : []),
    ...(deployed ? [{ value: 'breakdown', label: t('SourceStream.diag.evidence') }] : []),
  ];
  const activeView: FooterView = viewOptions.some((o) => o.value === footerView) ? footerView : 'runs';

  const selected = activeView === 'minutes' && minute?.versionId === versionId ? minute.bucket : undefined;

  return (
    <div className={styles['monitor-panel']}>
      {focusedWindow ? (
        <DiagnosticRecords streamId={streamId} window={focusedWindow} onOpenRun={openRun} onExit={clearFocus} />
      ) : (
        <>
          <StreamDiagnostics
            observation={observation}
            loading={loading}
            refresh={refreshAll}
            onOpenRun={openRun}
            onIssues={() => setFooterView('issues')}
          />
          {activity && timeline && (
            <StreamActivity activity={activity} series={timeline.series} selected={selected} onSelect={selectMinute} />
          )}

          <section className={styles['monitor-card']}>
            <div className={styles['card-header']}>
              <Segmented
                className={styles['monitor-views']}
                size="small"
                value={activeView}
                onChange={(val) => {
                  setMinute(undefined);
                  setFooterView(val as FooterView);
                }}
                options={viewOptions}
              />
              {activeView === 'runs' && (
                <div className={styles['card-header-controls']}>
                  <Select
                    allowClear
                    size="small"
                    value={statusFilter}
                    placeholder={t('SourceStream.diag.filterAll')}
                    aria-label={t('SourceStream.status')}
                    style={{ width: 132 }}
                    onChange={setStatusFilter}
                    options={compactStatuses.map((value) => ({
                      value,
                      label: t(runStatusKey(value)),
                    }))}
                  />
                  <Input.Search
                    size="small"
                    style={{ width: 180 }}
                    placeholder={t('SourceStream.findRun')}
                    aria-label={t('SourceStream.runId')}
                    onSearch={openRun}
                  />
                </div>
              )}
            </div>

            <div hidden={activeView !== 'runs'}>
              <RunHistory streamId={streamId} statusFilter={statusFilter} onOpenRun={openRun} refreshKey={refreshKey} />
            </div>
            {activeView === 'minutes' &&
              timeline &&
              (selected === undefined ? (
                <MinuteHistory
                  rows={timeline.rows}
                  onSelect={selectMinute}
                  page={minutePage}
                  onPageChange={setMinutePage}
                />
              ) : (
                <DiagnosticRecords
                  key={[versionId, selected, refreshKey].join('/')}
                  streamId={streamId}
                  window={{ scope: 'minute', bucket: selected, versionId }}
                  embedded
                  onOpenRun={openRun}
                  onExit={() => setMinute(undefined)}
                />
              ))}
            {activeView === 'issues' && observation && (
              <ObservationIssues
                key={versionId + '/' + observation.window.to}
                observation={observation}
                onOpenRun={openRun}
              />
            )}
            {activeView === 'trace' && <StreamTracePanel streamId={streamId} embedded />}
            {activeView === 'breakdown' && observation && <ObservationBreakdown observation={observation} />}
          </section>
        </>
      )}
      {detailError && <Alert type="error" showIcon message={t(detailError)} />}
      <ComDrawer
        open={Boolean(detail)}
        title={t('SourceStream.runDetail')}
        width="min(640px, 100vw)"
        extra={
          <ComButton type="text" aria-label={t('common.close')} icon={<Close size={16} />} onClick={closeDetail} />
        }
        onClose={closeDetail}
      >
        {detail && <RunDetail key={detail.id} run={detail} onClose={closeDetail} onEditStream={onEditStream} />}
      </ComDrawer>
    </div>
  );
}

function RunHistory({
  streamId,
  statusFilter,
  refreshKey,
  onOpenRun,
}: {
  streamId: RuntimeInt64;
  statusFilter?: string;
  refreshKey: number;
  onOpenRun: (id: string) => void;
}) {
  const sourceStreamApi = useSourceStreamApi();
  const t = useTranslate();
  const container = useRef<HTMLDivElement>(null);
  const compact = (useSize(container)?.width ?? 640) < 640;
  const [failed, setFailed] = useState(false);
  const { data, loading, pagination, setSearchParams, refreshRequest } = usePagination<StreamRun>({
    firstNotGetData: true,
    fetchApi: async (
      { pageNo, pageSize, ...filters }: RunFilter & { pageNo: number; pageSize: number },
      { signal }: { signal: AbortSignal }
    ) => {
      try {
        const result = await sourceStreamApi.runs({ streamId, ...filters, page: pageNo, size: pageSize }, signal);
        setFailed(false);
        return { data: result.list, total: result.total, pageNo };
      } catch (error) {
        if (!signal.aborted) setFailed(true);
        throw error;
      }
    },
  });

  useEffect(() => {
    setSearchParams({ status: statusFilter });
  }, [statusFilter, setSearchParams]);
  useUpdateEffect(() => {
    refreshRequest();
  }, [refreshKey]);

  return (
    <div ref={container} className={styles['history-wrap']}>
      {failed && <Alert type="error" showIcon message={t('SourceStream.loadFailed')} />}
      <Table<StreamRun>
        rowKey="id"
        size="small"
        loading={loading}
        dataSource={failed ? [] : data}
        tableLayout="fixed"
        pagination={{
          current: pagination.page,
          pageSize: pagination.pageSize,
          total: pagination.total,
          onChange: pagination.onChange,
          size: 'small',
          showSizeChanger: false,
          hideOnSinglePage: true,
        }}
        onRow={(row) => ({
          onClick: () => onOpenRun(row.id),
          className: styles['history-clickable-row'],
        })}
        columns={[
          {
            title: t('SourceStream.createdAt'),
            dataIndex: 'createdAt',
            width: compact ? undefined : 160,
            onHeaderCell: () => ({ style: { whiteSpace: 'nowrap' } }),
            className: styles['history-time-col'],
            render: (at: number, row) => (
              <>
                <button type="button" className={styles['monitor-text-link']} aria-haspopup="dialog">
                  {formatTimestamp(at) || '—'}
                </button>
                {compact && <span className={styles['history-subline']}>{row.entryId}</span>}
              </>
            ),
          },
          {
            title: t('SourceStream.status'),
            dataIndex: 'status',
            width: compact ? '42%' : 112,
            onHeaderCell: () => ({ style: { whiteSpace: 'nowrap' } }),
            render: (status: string, row) => (
              <>
                <RunStatusTag status={status} />
                {compact && <span className={styles['history-subline']}>{formatRunDuration(row)}</span>}
              </>
            ),
          },
          {
            title: t('SourceStream.entryId'),
            dataIndex: 'entryId',
            hidden: compact,
            width: 110,
            ellipsis: true,
            onHeaderCell: () => ({ style: { whiteSpace: 'nowrap' } }),
            render: (id: string) => id || '—',
          },
          {
            title: t('SourceStream.diag.errorColumn'),
            dataIndex: 'error',
            hidden: compact,
            ellipsis: true,
            render: (_: unknown, row: StreamRun) => {
              const code = row.error?.code || row.diagnosticCode;
              const host = extractRunHostDetail(row);
              const msg =
                (genericRunFailure(code, row.error?.message) && runSummaryError(row)) ||
                runFailureTitle(code, row.error?.message, row.entryId, t) ||
                host;
              if (!msg && !code) return <span className={styles['monitor-window']}>—</span>;
              return (
                <span
                  className={styles['history-error-cell']}
                  title={[code, msg, host, row.error?.repair].filter(Boolean).join(' — ')}
                >
                  <span className={styles['history-error-msg']}>{msg || code}</span>
                  {code && msg && <code className={styles['history-error-code']}>{code}</code>}
                </span>
              );
            },
          },
          {
            title: t('SourceStream.duration'),
            dataIndex: 'durationMs',
            hidden: compact,
            width: 104,
            align: 'right',
            onHeaderCell: () => ({ style: { whiteSpace: 'nowrap' } }),
            render: (_: number, row: StreamRun) => formatRunDuration(row),
          },
        ]}
      />
    </div>
  );
}

export default function RunsPanel({ streamId, onEditStream }: MonitorProps) {
  const { nodeId } = useSourceStreamScope();
  const { runScope, runVersion, runBucket, runId } = useIntegrationRoute();
  return (
    <StreamMonitor
      key={[nodeId, streamId, runScope, runBucket, runVersion, runId].join('/')}
      streamId={streamId}
      onEditStream={onEditStream}
    />
  );
}

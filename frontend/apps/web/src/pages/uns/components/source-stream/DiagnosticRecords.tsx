import { type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { useCallback, useEffect, useState } from 'react';
import { Alert, Pagination, Space, Table } from 'antd';
import type { DiagnosticGroup, DiagnosticReceipt, DiagnosticWindow } from '@/apis/core-api/source-stream';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { formatTimestamp } from '@/utils/format';
import IssueDetailDrawer from './IssueDetailDrawer';
import { runFailureTitle } from './stream-monitor-errors';
import RunStatusTag from './RunStatusTag';
import RunErrorLabel from './RunErrorLabel';
import styles from './index.module.scss';

const pageSize = 20;

function useDiagnosticPage<T>(load: (signal: AbortSignal) => Promise<T> | undefined) {
  const t = useTranslate();
  const [result, setResult] = useState<{ load: typeof load; retry: number; data?: T }>();
  const [retry, setRetry] = useState(0);
  useEffect(() => {
    const controller = new AbortController();
    load(controller.signal)
      ?.then((rows) => {
        if (!controller.signal.aborted) setResult({ load, retry, data: rows });
      })
      .catch(() => {
        if (!controller.signal.aborted) setResult({ load, retry });
      });
    return () => controller.abort();
  }, [load, retry]);
  const current = result?.load === load && result.retry === retry ? result : undefined;
  const error = current && !current.data && (
    <Alert
      type="error"
      showIcon
      message={t('SourceStream.loadFailed')}
      action={
        <ComButton size="small" onClick={() => setRetry((n) => n + 1)}>
          {t('SourceStream.refresh')}
        </ComButton>
      }
    />
  );
  return { data: current?.data, error };
}

export default function DiagnosticRecords({
  streamId,
  window,
  onOpenRun,
  onExit,
  embedded,
}: {
  streamId: RuntimeInt64;
  window: DiagnosticWindow;
  onOpenRun: (id: string) => void;
  onExit?: () => void;
  embedded?: boolean;
}) {
  const api = useSourceStreamApi();
  const t = useTranslate();
  const [group, setGroup] = useState<DiagnosticGroup>();
  const [groupPage, setGroupPage] = useState(1);
  const { scope, bucket, versionId } = window;
  const issueHistory = scope === 'issues24h';
  const usesDrawer = (row: DiagnosticGroup) => issueHistory || row.status === 'acquisition-failed';
  const inlineGroup = group && !usesDrawer(group) ? group : undefined;
  const load = useCallback(
    (signal: AbortSignal) => api.diagnosticGroups(streamId, { scope, bucket, versionId }, groupPage, pageSize, signal),
    [api, streamId, scope, bucket, versionId, groupPage]
  );
  const { data: groups, error } = useDiagnosticPage(load);
  const acquisitionReason = (row: DiagnosticGroup) =>
    t('StreamRegistry.acquisition.' + row.errorCode, {}, row.errorCode || '—');
  const reason = (row: DiagnosticGroup) =>
    row.status === 'acquisition-failed' ? acquisitionReason(row) : <RunErrorLabel code={row.errorCode} />;
  const [receiptPage, setReceiptPage] = useState(1);
  const loadReceipts = useCallback(
    (signal: AbortSignal) =>
      group && group.status !== 'acquisition-failed'
        ? api.diagnosticReceipts(
            streamId,
            { scope: 'minute', bucket: group.bucketStart, versionId },
            { entryId: group.entryId, status: group.status, errorCode: group.errorCode },
            receiptPage,
            pageSize,
            signal
          )
        : undefined,
    [api, streamId, versionId, group, receiptPage]
  );
  const { data: records, error: receiptError } = useDiagnosticPage(loadReceipts);
  const summary = group?.status === 'acquisition-failed' ? group : records?.group;
  const receipts =
    group &&
    group.status !== 'acquisition-failed' &&
    (receiptError || (
      <>
        {records?.group && (
          <p>{t('SourceStream.diag.retainedReceipts', { count: records.total, total: records.group.occurrences })}</p>
        )}
        <Table<DiagnosticReceipt>
          size="small"
          rowKey="id"
          pagination={false}
          loading={!records}
          dataSource={records?.list}
          columns={[
            {
              title: t('SourceStream.runId'),
              dataIndex: 'id',
              render: (id: string) => (
                <ComButton
                  type="link"
                  onClick={() => {
                    if (issueHistory) setGroup(undefined);
                    onOpenRun(id);
                  }}
                >
                  {id}
                </ComButton>
              ),
            },
            {
              title: t('SourceStream.diag.outcomeTime'),
              dataIndex: 'at',
              render: (at: number) => formatTimestamp(at),
            },
          ]}
        />

        {records && records.total > pageSize && (
          <Pagination
            size="small"
            current={receiptPage}
            pageSize={pageSize}
            total={records.total}
            showSizeChanger={false}
            onChange={setReceiptPage}
          />
        )}
      </>
    ));
  return (
    <div className={issueHistory || embedded ? styles['history-wrap'] : styles['monitor-card']}>
      {!issueHistory && (
        <div className={styles['card-header']}>
          <Space wrap>
            {!embedded && (
              <h4>{t(inlineGroup || scope === 'minute' ? 'StreamRegistry.byMinute' : 'StreamRegistry.failures24h')}</h4>
            )}
            <span>
              {!inlineGroup && scope === 'failures24h' && formatTimestamp(bucket - 86400000) + ' – '}
              {formatTimestamp(inlineGroup?.bucketStart ?? bucket)}
            </span>
            {inlineGroup && (
              <>
                <RunStatusTag status={inlineGroup.status} />
                <span>{inlineGroup.entryId}</span>
              </>
            )}
          </Space>
          <ComButton size="small" onClick={inlineGroup ? () => setGroup(undefined) : onExit}>
            {t(inlineGroup || embedded ? 'common.back' : 'SourceStream.monitoring')}
          </ComButton>
        </div>
      )}
      {inlineGroup
        ? receipts
        : error || (
            <>
              <Table<DiagnosticGroup>
                scroll={{ x: true }}
                size="small"
                rowKey={(row) => JSON.stringify([row.bucketStart, row.entryId, row.status, row.errorCode])}
                pagination={false}
                loading={!groups}
                dataSource={groups?.list}
                columns={[
                  {
                    title: t(issueHistory ? 'SourceStream.diag.lastSeen' : 'SourceStream.diag.outcomeTime'),
                    dataIndex: 'lastAt',
                    render: (at: number) => formatTimestamp(at),
                  },
                  {
                    title: t('SourceStream.status'),
                    dataIndex: 'status',
                    render: (status: string) => <RunStatusTag status={status} />,
                  },
                  { title: t('SourceStream.entryId'), dataIndex: 'entryId', render: (entry: string) => entry || '—' },
                  {
                    title: t('SourceStream.diag.errorColumn'),
                    dataIndex: 'errorCode',
                    render: (_, row) => reason(row),
                  },
                  {
                    title: t(issueHistory ? 'SourceStream.diag.minuteOccurrences' : 'SourceStream.diag.occurrences'),
                    dataIndex: 'occurrences',
                  },
                  {
                    title: t('common.operation'),
                    render: (_, row) => (
                      <ComButton
                        type="link"
                        onClick={() => {
                          setReceiptPage(1);
                          setGroup(row);
                        }}
                      >
                        {t(usesDrawer(row) ? 'common.detail' : 'SourceStream.allVersionRuns')}
                      </ComButton>
                    ),
                  },
                ]}
              />
              {groups && groups.total > pageSize && (
                <Pagination
                  size="small"
                  current={groupPage}
                  pageSize={pageSize}
                  total={groups.total}
                  showSizeChanger={false}
                  onChange={setGroupPage}
                />
              )}
            </>
          )}
      {!inlineGroup && (
        <IssueDetailDrawer
          onClose={() => setGroup(undefined)}
          detail={
            group && {
              status: group.status,
              title:
                group.status === 'acquisition-failed'
                  ? acquisitionReason(group)
                  : runFailureTitle(group.errorCode, undefined, group.entryId, t) || t('SourceStream.diag.issue'),
              facts: [
                [t('SourceStream.diag.occurrences'), summary?.occurrences],
                [t('SourceStream.entryId'), group.entryId],
                [t('SourceStream.diag.firstSeen'), summary && formatTimestamp(summary.firstAt)],
                [t('SourceStream.diag.lastSeen'), summary && formatTimestamp(summary.lastAt)],
                [t('SourceStream.diag.errorCode'), group.status === 'acquisition-failed' ? undefined : group.errorCode],
              ],
            }
          }
        >
          {receipts}
        </IssueDetailDrawer>
      )}
    </div>
  );
}

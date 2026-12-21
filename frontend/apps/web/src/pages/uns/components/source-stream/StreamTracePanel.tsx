import { type RuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { useEffect, useRef, useState } from 'react';
import { Alert, Space, Table, Typography } from 'antd';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { readStreamTrace, type StreamTraceSample } from '@/apis/core-api/source-stream-trace';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { formatTimestamp } from '@/utils/format';
import styles from './index.module.scss';

const maxTraceBytes = 256 * 1024;
const maxTraceSamples = 200;
const pollInterval = 2000;
type TraceStatus = 'idle' | 'running' | 'stopped' | 'expired' | 'limit' | 'notDeployed' | 'failed';

export default function StreamTracePanel({ streamId, embedded }: { streamId: RuntimeInt64; embedded?: boolean }) {
  const { nodeId } = useSourceStreamScope();
  return nodeId ? null : <LocalStreamTrace key={streamId} streamId={streamId} embedded={embedded} />;
}

function LocalStreamTrace({ streamId, embedded }: { streamId: RuntimeInt64; embedded?: boolean }) {
  const t = useTranslate();
  const [status, setStatus] = useState<TraceStatus>('idle');
  const [samples, setSamples] = useState<StreamTraceSample[]>([]);
  const [version, setVersion] = useState('');
  const pending = useRef<AbortController>();
  const timer = useRef<number>();
  useEffect(
    () => () => {
      pending.current?.abort();
      window.clearTimeout(timer.current);
    },
    []
  );

  function stop(reason: TraceStatus) {
    pending.current?.abort();
    window.clearTimeout(timer.current);
    setStatus(reason);
  }

  function start() {
    pending.current?.abort();
    window.clearTimeout(timer.current);
    const request = new AbortController();
    pending.current = request;
    setStatus('running');
    setSamples([]);
    setVersion('');
    let bytes = 0;
    let count = 0;
    const encoder = new TextEncoder();
    const poll = async (cursor: string) => {
      try {
        const page = await readStreamTrace(streamId, cursor, request.signal);
        if (request.signal.aborted) return;
        setVersion(page.version);
        const accepted: StreamTraceSample[] = [];
        for (const sample of page.samples) {
          bytes += encoder.encode(JSON.stringify(sample)).length;
          if (count >= maxTraceSamples || bytes > maxTraceBytes) break;
          accepted.push(sample);
          count++;
        }
        if (accepted.length) setSamples((previous) => [...previous, ...accepted]);
        if (count >= maxTraceSamples || bytes > maxTraceBytes || page.stopReason) {
          stop(page.stopReason || 'limit');
          return;
        }
        if (!page.cursor) {
          stop('failed');
          return;
        }
        const next = page.cursor;
        const delay = Math.max(0, Math.min(pollInterval, page.expiresAt - page.serverTime));
        timer.current = window.setTimeout(() => void poll(next), delay);
      } catch {
        if (!request.signal.aborted) stop('failed');
      }
    };
    void poll('');
  }

  return (
    <section className={embedded ? styles.section : `${styles.section} ${styles['trace-panel']}`}>
      <div className={styles.row}>
        <Space wrap>
          {!embedded && <strong>{t('SourceStream.trace.title')}</strong>}
          <Typography.Text type="secondary">{t('SourceStream.trace.scope')}</Typography.Text>
          {version && (
            <Typography.Text type="secondary">
              {t('SourceStream.version')} {version}
            </Typography.Text>
          )}
        </Space>
        {status === 'running' ? (
          <ComButton size="small" onClick={() => stop('stopped')}>
            {t('SourceStream.trace.stop')}
          </ComButton>
        ) : (
          <ComButton size="small" onClick={start}>
            {t('SourceStream.trace.start')}
          </ComButton>
        )}
      </div>
      {status === 'failed' ? (
        <Alert type="error" showIcon message={t('SourceStream.trace.failed')} />
      ) : (
        status !== 'idle' && (
          <Typography.Text type="secondary" role="status">
            {t(`SourceStream.trace.${status}`, { count: samples.length })}
          </Typography.Text>
        )
      )}
      {samples.length > 0 && (
        <Table<StreamTraceSample>
          size="small"
          rowKey="id"
          dataSource={[...samples].reverse()}
          pagination={{ pageSize: 10, showSizeChanger: false, hideOnSinglePage: true }}
          scroll={{ x: 570 }}
          columns={[
            { title: t('SourceStream.createdAt'), dataIndex: 'at', render: (at: number) => formatTimestamp(at) },
            { title: t('SourceStream.entryId'), dataIndex: 'entryId', ellipsis: true },
            {
              title: t('SourceStream.trace.evidence'),
              dataIndex: 'kind',
              render: (kind: string) => t(`SourceStream.trace.${kind}`),
            },
            {
              title: t('SourceStream.status'),
              dataIndex: 'status',
              render: (value: string) =>
                value === 'localAccepted'
                  ? t('SourceStream.trace.localAccepted')
                  : t(`SourceStream.status.${value === 'unknown' ? 'result-unknown' : value}`, {}, value),
            },
            {
              title: t('SourceStream.diag.committedWrites'),
              dataIndex: 'committedWrites',
              render: (count?: number) => count ?? '—',
            },
          ]}
        />
      )}
    </section>
  );
}

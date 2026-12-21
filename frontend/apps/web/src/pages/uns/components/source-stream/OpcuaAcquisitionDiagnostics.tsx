import { useState } from 'react';
import { Select, Table } from 'antd';
import type { OpcuaAcquisition, OpcuaReadBatch } from '@/apis/core-api/source-stream';
import useTranslate from '@/hooks/useTranslate';
import { formatRegistryTime } from './registry-time';

import styles from './index.module.scss';

const counts = ['requested', 'returned', 'good', 'bad', 'uncertain', 'unknown', 'unattempted'] as const;

const scopeKey = (item: OpcuaAcquisition) => JSON.stringify([item.versionId, item.sourceId, item.entryId]);

export default function OpcuaAcquisitionDiagnostics({ observations }: { observations: OpcuaAcquisition[] }) {
  const t = useTranslate();
  const [selected, setSelected] = useState<string>();
  const observation = observations.find((item) => scopeKey(item) === selected) ?? observations[0];
  if (!observation) return null;
  const { latest, batches: entries = [] } = observation;
  const batches = entries.flatMap((entry) => (entry.readBatch ? [entry.readBatch] : []));
  const last = entries.at(-1);
  return (
    <details className={styles['acquisition-batches']}>
      <summary className={styles['card-count']}>{t('Acquisition.details')}</summary>
      <div className={styles['acquisition-section']}>
        <div className={styles['card-header']}>
          <div className={styles['card-header-left']}>
            {latest && (
              <span className={styles['card-count']}>
                {[t('Acquisition.' + latest.method), latest.scope === 'shared' && t('Acquisition.sharedScope')]
                  .filter(Boolean)
                  .join(' · ')}
              </span>
            )}
          </div>
          {observations.length > 1 && (
            <Select
              size="small"
              aria-label={t('Acquisition.scopeSelector')}
              value={scopeKey(observation)}
              onChange={setSelected}
              options={observations.map((item) => ({
                value: scopeKey(item),
                label: [item.entryId, t('SourceStream.source') + ' #' + item.sourceId].filter(Boolean).join(' · '),
              }))}
            />
          )}
        </div>
        {last && batches.length > 0 ? (
          <>
            <span className={styles['card-count']}>
              {t('Acquisition.batchSnapshot', {
                time: formatRegistryTime(last.observedAt),
                total: last.readBatch?.total,
                duration: last.readBatch?.cycleDurationMs,
              })}
            </span>
            <Table<OpcuaReadBatch>
              size="small"
              pagination={{ pageSize: 20, hideOnSinglePage: true, showSizeChanger: false, size: 'small' }}
              rowKey="batchNumber"
              dataSource={batches}
              scroll={{ x: 'max-content', y: 360 }}
              columns={[
                { title: t('Acquisition.batchNumber'), dataIndex: 'batchNumber' },
                ...counts.map((key) => ({ title: t('Acquisition.count.' + key), dataIndex: key })),
                { title: t('SourceStream.duration'), dataIndex: 'durationMs', render: (ms: number) => `${ms} ms` },
                {
                  title: t('Acquisition.batchStatus'),
                  dataIndex: 'statusCode',
                  render: (code?: string) => code || '—',
                },
              ]}
            />
          </>
        ) : latest?.method === 'subscribe' ? (
          <span className={styles['card-count']}>
            {t('Acquisition.lastObservation', { time: formatRegistryTime(latest.observedAt) })}
          </span>
        ) : (
          <span className={styles['card-count']}>{t('Acquisition.noBatchObservation')}</span>
        )}
      </div>
    </details>
  );
}

import { useState } from 'react';
import { Alert, Button, DatePicker, Drawer, Pagination, Table } from 'antd';
import dayjs, { type Dayjs } from 'dayjs';
import { metadataApi, type UnsMetadata, type UnsRecord, type UnsSample } from '@/apis/core-api/uns-metadata';
import { usePagination, useTranslate } from '@/hooks';
import { storageOpt } from '@/utils/storage';
import SampleColumnOrder from './sample-column-order';
import { DataValue, displayTime, isNonGoodQuality, QualityTag, recordName, sampleSchemaForRecord } from './data-values';
import useSampleTimeSort from './use-sample-time-sort';
import styles from './collection-detail.module.scss';

function lastDay(): [Dayjs, Dayjs] {
  const end = dayjs();
  return [end.subtract(24, 'hour'), end];
}

export default function RecordSamplesDrawer({
  collection,
  record,
  loadSamples = metadataApi.samples,
  nodeId,
  streamId,
  onClose,
}: {
  collection: UnsMetadata;
  record: Pick<UnsRecord, 'id' | 'data'>;
  loadSamples?: typeof metadataApi.samples;
  nodeId?: string;
  streamId?: string;
  onClose: () => void;
}) {
  const t = useTranslate();
  const recordMode = collection.data.sampleSchemaMode === 'record';
  const scope = nodeId ? `fleet:${nodeId}:` : '';
  const storageKey = `uns.sample-column-order:${scope}${collection.id}` + (recordMode ? ':' + record.id : '');
  const [columnOrder, setColumnOrder] = useState<string[]>(() => {
    const saved = storageOpt.get(storageKey);
    return Array.isArray(saved) ? saved.filter((key): key is string => typeof key === 'string') : [];
  });
  const [range, setRange] = useState(lastDay);
  const [failed, setFailed] = useState(false);
  const { data, loading, pagination, setSearchParams, refreshRequest, reload } = usePagination<UnsSample>({
    defaultParams: { startTime: range[0].valueOf(), endTime: range[1].valueOf() },
    fetchApi: async (
      {
        pageNo,
        pageSize,
        startTime,
        endTime,
      }: { pageNo: number; pageSize: number; startTime: number; endTime: number },
      { signal }: { signal: AbortSignal }
    ) => {
      try {
        const result = await loadSamples(
          collection.id,
          { recordId: record.id, page: pageNo, size: pageSize, startTime, endTime, timeOrder, streamId },
          signal
        );
        if (!signal.aborted) setFailed(false);
        return { data: result.list, total: result.total, pageNo };
      } catch (error) {
        if (!signal.aborted) setFailed(true);
        throw error;
      }
    },
  });
  const { timeOrder, timeSorter, onTimeSort } = useSampleTimeSort(reload);
  const schema = sampleSchemaForRecord(collection.data, record);
  const properties = schema?.properties ?? {};
  const fields = [...new Set([...Object.keys(properties), ...data.flatMap((row) => Object.keys(row.data))])];
  const readingFields = ['value', 'valueJson'].filter((name) => fields.includes(name));
  const orderedFields = [...readingFields, ...fields.filter((name) => !readingFields.includes(name))];
  const showQuality = recordMode || data.some((row) => !!row.quality);
  const columns = [
    { ...timeSorter, key: 'sample.time', title: t('UnsMeta.eventTime'), dataIndex: 'time', render: displayTime },
    ...(showQuality
      ? [
          {
            key: 'sample.quality',
            title: t('UnsMeta.quality'),
            dataIndex: 'quality',
            render: (quality: string) => <QualityTag quality={quality} />,
          },
        ]
      : []),
    ...orderedFields.map((name) => ({
      title: [properties[name]?.title || name, properties[name]?.unit && `(${properties[name].unit})`]
        .filter(Boolean)
        .join(' '),
      key: 'data.' + name,
      render: (_: unknown, sample: UnsSample) => (
        <DataValue
          value={sample.data[name]}
          badQuality={isNonGoodQuality(sample.quality)}
          sampleResource={name === 'value' ? record.data.nodeId : undefined}
        />
      ),
    })),
  ];
  const columnKeys = [...new Set([...columnOrder, ...columns.map((column) => column.key)])];
  const orderedColumns = columnKeys.flatMap((key) => columns.filter((column) => column.key === key));
  return (
    <Drawer
      open
      width={560}
      onClose={onClose}
      title={
        <>
          {recordName(record)} · {schema?.title?.trim() || t('UnsMeta.recentSamples')}
          <small className={styles['sample-context']}>
            {collection.data.name} · {record.id}
          </small>
        </>
      }
    >
      <div className={styles['sample-history']}>
        <div className={styles['sample-toolbar']}>
          <DatePicker.RangePicker
            showTime
            value={range}
            aria-label={t('UnsOverview.timeRange')}
            onChange={(value) => {
              const next: [Dayjs, Dayjs] = value?.[0] && value[1] ? [value[0], value[1]] : lastDay();
              setRange(next);
              setSearchParams({ startTime: next[0].valueOf(), endTime: next[1].valueOf() });
            }}
          />
          <SampleColumnOrder
            columns={orderedColumns}
            onChange={(keys) => {
              setColumnOrder(keys);
              storageOpt.set(storageKey, keys);
            }}
          />
        </div>
        <small>
          {t('UnsMeta.eventTime')} · {Intl.DateTimeFormat().resolvedOptions().timeZone}
        </small>
        {failed ? (
          <Alert
            type="error"
            message={t('UnsMeta.loadFailed')}
            action={<Button onClick={() => refreshRequest()}>{t('UnsMeta.retry')}</Button>}
          />
        ) : (
          <>
            <Table<UnsSample>
              size="small"
              rowKey={(sample) => sample.time}
              loading={loading}
              dataSource={data}
              pagination={false}
              scroll={{ x: 'max-content' }}
              locale={{ emptyText: t('UnsOverview.emptyRange') }}
              columns={orderedColumns}
              onChange={onTimeSort}
            />
            {pagination.total > 0 && (
              <Pagination
                simple={{ readOnly: true }}
                current={pagination.page}
                pageSize={pagination.pageSize}
                total={pagination.total}
                showSizeChanger={false}
                onChange={(page, pageSize) => pagination.onChange({ page, pageSize })}
              />
            )}
          </>
        )}
      </div>
    </Drawer>
  );
}

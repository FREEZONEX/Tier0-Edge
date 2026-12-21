import { useCallback, useEffect, useMemo, useState, type FC } from 'react';
import { Alert, DatePicker, Drawer, Pagination, Segmented, Table } from 'antd';
import dayjs, { type Dayjs } from 'dayjs';
import { Download, RefreshCw } from 'lucide-react';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { recordPage, sampleHistory } from '@/apis/core-api/uns-v2';
import type { UnsRecord, UnsSample } from '@/apis/core-api/uns-metadata';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { DataValue, displayTime, isNonGoodQuality, QualityTag } from '../data-values';
import { tagDataMode, type FlowTagRow } from './flow-tag-table';
import { formatTagPrimaryLabel, formatTagValue, matchCollectionRecordsToTags, opcuaRecordId } from './flow-tag-values';
import styles from './graph.module.scss';

type RangePreset = '1h' | '6h' | '24h' | '7d' | '30d' | 'custom';

function presetRange(preset: Exclude<RangePreset, 'custom'>): [Dayjs, Dayjs] {
  const end = dayjs();
  switch (preset) {
    case '1h':
      return [end.subtract(1, 'hour'), end];
    case '6h':
      return [end.subtract(6, 'hour'), end];
    case '24h':
      return [end.subtract(24, 'hour'), end];
    case '7d':
      return [end.subtract(7, 'day'), end];
    case '30d':
      return [end.subtract(30, 'day'), end];
  }
}

function primaryNumericValue(sample: UnsSample): number | undefined {
  const data = sample.data;
  if (!data || typeof data !== 'object') return undefined;
  const candidate = 'value' in data ? data.value : Object.values(data)[0];
  if (typeof candidate === 'number' && Number.isFinite(candidate)) return candidate;
  return undefined;
}

const HistoryTrendChart: FC<{ samples: UnsSample[]; unit?: string; resourceRef: string }> = ({
  samples,
  unit,
  resourceRef,
}) => {
  const t = useTranslate();
  const points = useMemo(() => {
    const out: { time: number; value: number }[] = [];
    for (let i = samples.length - 1; i >= 0; i--) {
      const val = primaryNumericValue(samples[i]);
      if (val !== undefined) out.push({ time: samples[i].time, value: val });
    }
    return out;
  }, [samples]);

  if (points.length < 2) return null;

  const values = points.map((p) => p.value);
  const min = Math.min(...values);
  const max = Math.max(...values);
  const latest = samples[0];
  const span = max - min || 1;
  const width = 560;
  const height = 104;
  const padX = 8;
  const padY = 10;

  const coords = points.map((pt, idx) => {
    const x = padX + (idx / (points.length - 1)) * (width - padX * 2);
    const y = padY + (1 - (pt.value - min) / span) * (height - padY * 2);
    return `${x.toFixed(1)},${y.toFixed(1)}`;
  });

  const linePoints = coords.join(' ');
  const areaPoints = `${padX},${height - padY} ${linePoints} ${width - padX},${height - padY}`;

  return (
    <div className={styles.historyTrendCard}>
      <div className={styles.historyStats}>
        <span>
          <small>{t('FlowTagTable.historyLatest')}</small>
          <strong>
            <DataValue
              value={primaryNumericValue(latest)}
              unit={unit}
              badQuality={isNonGoodQuality(latest.quality)}
              sampleResource={typeof latest.data?.value === 'number' ? resourceRef : undefined}
            />
          </strong>
        </span>
        <span>
          <small>{t('FlowTagTable.historyMin')}</small>
          <strong>
            {formatTagValue(min)}
            {unit ? ` ${unit}` : ''}
          </strong>
        </span>
        <span>
          <small>{t('FlowTagTable.historyMax')}</small>
          <strong>
            {formatTagValue(max)}
            {unit ? ` ${unit}` : ''}
          </strong>
        </span>
      </div>
      <svg
        className={styles.historySvg}
        viewBox={`0 0 ${width} ${height}`}
        preserveAspectRatio="none"
        aria-hidden="true"
      >
        <polygon points={areaPoints} className={styles.historyArea} />
        <polyline points={linePoints} className={styles.historyLine} />
      </svg>
    </div>
  );
};

const TagHistoryDrawer: FC<{
  row?: FlowTagRow;
  recordId?: string;
  onClose: () => void;
}> = ({ row, recordId: initialRecordId, onClose }) => {
  const t = useTranslate();
  const { dataAction } = useSourceStreamScope();
  const [preset, setPreset] = useState<RangePreset>('24h');
  const [range, setRange] = useState<[Dayjs, Dayjs]>(() => presetRange('24h'));
  const [page, setPage] = useState(1);
  const pageSize = 25;
  const [resolvedRecordId, setResolvedRecordId] = useState<string | undefined>(initialRecordId);
  const [rows, setRows] = useState<(UnsRecord | UnsSample)[]>([]);
  const [total, setTotal] = useState(0);
  const [loading, setLoading] = useState(false);
  const [failed, setFailed] = useState(false);
  const [reloadTick, setReloadTick] = useState(0);
  const mode = row && tagDataMode(row);
  const recordMode = mode === 'records';
  const sampleMode = mode === 'samples';
  const tableRecords = recordMode && !resolvedRecordId && !row?.recordId;
  const valueUnit = tableRecords ? undefined : row?.unit;
  const samples = useMemo(() => rows.filter((item): item is UnsSample => 'time' in item), [rows]);

  const runQuery = useCallback(
    async (
      targetRow: FlowTagRow,
      knownRecordId: string | undefined,
      activeRange: [Dayjs, Dayjs],
      pageNo: number,
      signal?: AbortSignal
    ) => {
      const collectionId = targetRow.targetCollectionId;
      const queryMode = tagDataMode(targetRow);
      if (!collectionId || !queryMode) return;
      setLoading(true);
      setFailed(false);
      try {
        let recId = targetRow.recordId ?? knownRecordId;
        if (!recId && targetRow.sourceId && targetRow.opcuaPointKey)
          recId = await opcuaRecordId(targetRow.sourceId, targetRow.opcuaPointKey);
        if (signal?.aborted) return;
        if (queryMode === 'samples' && !recId) {
          const recPage = await recordPage(collectionId, { page: 1, size: 200 }, signal, dataAction);
          const matched = matchCollectionRecordsToTags([targetRow], collectionId, recPage.list);
          recId = matched[targetRow.key]?.recordId;
        }
        if (signal?.aborted) return;
        const paging = { page: pageNo, size: pageSize };
        const result =
          queryMode === 'records'
            ? await recordPage(
                collectionId,
                { ...paging, ...(recId ? { recordIds: [recId] } : {}) },
                signal,
                dataAction
              )
            : recId
              ? await sampleHistory(
                  collectionId,
                  recId,
                  { ...paging, startTime: activeRange[0].valueOf(), endTime: activeRange[1].valueOf() },
                  signal,
                  dataAction
                )
              : { list: [], total: 0 };
        if (signal?.aborted) return;
        setResolvedRecordId(recId);
        setRows(result.list);
        setTotal(result.total);
      } catch {
        if (!signal?.aborted) setFailed(true);
      } finally {
        if (!signal?.aborted) setLoading(false);
      }
    },
    [dataAction]
  );

  useEffect(() => {
    if (!row) return;
    const controller = new AbortController();
    const timer = window.setTimeout(() => {
      void runQuery(row, initialRecordId, range, page, controller.signal);
    }, 0);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [row, initialRecordId, range, page, reloadTick, runQuery]);

  const handlePresetChange = (next: RangePreset) => {
    setPreset(next);
    if (next !== 'custom') {
      setRange(presetRange(next));
      setPage(1);
    }
  };

  const fields = useMemo(() => {
    const names = [...new Set(rows.flatMap((item) => Object.keys(item.data || {})))];
    const primary = ['value', 'valueJson'].filter((k) => names.includes(k));
    return [...primary, ...names.filter((k) => !primary.includes(k))];
  }, [rows]);

  const handleExportCsv = () => {
    if (!row || !rows.length) return;
    const cols = [...(recordMode ? ['recordId', 'updatedAt'] : ['time', 'quality']), ...fields];
    const esc = (v: unknown) => {
      const s = v === undefined || v === null ? '' : typeof v === 'object' ? JSON.stringify(v) : String(v);
      return /[",\n\r]/.test(s) ? `"${s.replace(/"/g, '""')}"` : s;
    };
    const lines = [
      cols.join(','),
      ...rows.map((item) => {
        const identity =
          'id' in item
            ? [item.id, dayjs(item.updatedAt).toISOString()]
            : [dayjs(item.time).toISOString(), item.quality || ''];
        return [...identity, ...fields.map((field) => item.data?.[field])].map(esc).join(',');
      }),
    ];
    const blob = new Blob([lines.join('\n')], { type: 'text/csv;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url;
    const filename = tableRecords ? row.targetTableName || row.targetCollectionId : row.tagCode;
    link.download = `${filename}-${recordMode ? 'records' : 'history'}.csv`;
    link.click();
    URL.revokeObjectURL(url);
  };

  const label = row ? formatTagPrimaryLabel(row) : undefined;

  return (
    <Drawer
      open={!!row}
      width={640}
      onClose={onClose}
      destroyOnClose
      title={
        row && label ? (
          <div className={styles.historyHeader}>
            <div className={styles.historyTitleRow}>
              <span>{tableRecords ? row.targetTableName || row.targetCollectionId : label.primary}</span>
              <span className={styles.historyTitleSub}>
                {t(recordMode ? 'UnsMeta.records' : 'FlowTagTable.historyTitle')}
              </span>
            </div>
            <div className={styles.historyContext}>
              <span className={styles.protoChip}>{row.protocol}</span>
              <span>{row.address}</span>
              {!tableRecords && row.targetTableName && (
                <>
                  <span>·</span>
                  <span>{row.targetTableName}</span>
                </>
              )}
            </div>
          </div>
        ) : (
          t('FlowTagTable.historyTitle')
        )
      }
      extra={
        <div className={styles.historyExtra}>
          <ComButton
            size="small"
            icon={<RefreshCw size={13} className={loading ? styles.spinIcon : undefined} />}
            disabled={!mode || loading}
            onClick={() => setReloadTick((v) => v + 1)}
          >
            {t('FlowTagTable.refreshValues')}
          </ComButton>
          <ComButton size="small" icon={<Download size={13} />} disabled={!rows.length} onClick={handleExportCsv}>
            {t('TagTable.exportCsv')}
          </ComButton>
        </div>
      }
    >
      {row && (
        <div className={styles.historyBody}>
          {sampleMode && (
            <div className={styles.historyToolbar}>
              <Segmented<RangePreset>
                size="small"
                value={preset}
                onChange={(val) => handlePresetChange(val)}
                options={[
                  { value: '1h', label: '1h' },
                  { value: '6h', label: '6h' },
                  { value: '24h', label: '24h' },
                  { value: '7d', label: '7d' },
                  { value: '30d', label: '30d' },
                ]}
              />
              <DatePicker.RangePicker
                size="small"
                showTime
                value={range}
                aria-label={t('UnsOverview.timeRange')}
                onChange={(value) => {
                  if (value?.[0] && value[1]) {
                    setPreset('custom');
                    setRange([value[0], value[1]]);
                    setPage(1);
                  } else {
                    handlePresetChange('24h');
                  }
                }}
              />
            </div>
          )}

          {sampleMode && <HistoryTrendChart samples={samples} unit={row.unit} resourceRef={row.resourceRef} />}

          {failed ? (
            <Alert
              showIcon
              type="error"
              message={t('UnsMeta.loadFailed')}
              action={
                <ComButton size="small" onClick={() => setReloadTick((v) => v + 1)}>
                  {t('UnsMeta.retry')}
                </ComButton>
              }
            />
          ) : (
            <>
              <Table<UnsRecord | UnsSample>
                size="small"
                rowKey={(item) => ('id' in item ? item.id : `${item.time}-${item.receivedAt}`)}
                loading={loading}
                dataSource={rows}
                pagination={false}
                scroll={{ x: 'max-content' }}
                locale={{ emptyText: t(sampleMode ? 'UnsOverview.emptyRange' : 'common.noData') }}
                columns={[
                  ...(recordMode ? [{ key: 'id', title: t('UnsMeta.recordId'), dataIndex: 'id' }] : []),
                  {
                    key: 'time',
                    title: t(recordMode ? 'UnsMeta.updatedAt' : 'UnsMeta.eventTime'),
                    dataIndex: recordMode ? 'updatedAt' : 'time',
                    width: 185,
                    render: displayTime,
                  },
                  ...fields.map((field) => ({
                    key: `data.${field}`,
                    title: field === 'value' && valueUnit ? `${t('FlowTagTable.colValue')} (${valueUnit})` : field,
                    render: (_: unknown, item: UnsRecord | UnsSample) => (
                      <DataValue
                        value={item.data?.[field]}
                        unit={field === 'value' ? valueUnit : undefined}
                        badQuality={'quality' in item && isNonGoodQuality(item.quality)}
                        sampleResource={!recordMode && field === 'value' ? row.resourceRef : undefined}
                      />
                    ),
                  })),
                  ...(sampleMode
                    ? [
                        {
                          key: 'quality',
                          title: t('UnsMeta.quality'),
                          dataIndex: 'quality',
                          width: 110,
                          render: (quality: string) => <QualityTag quality={quality} />,
                        },
                      ]
                    : []),
                ]}
              />
              {total > 0 && (
                <div className={styles.historyPager}>
                  <span className={styles.historyCount}>
                    {resolvedRecordId ? `${resolvedRecordId} · ` : ''}
                    {total}
                  </span>
                  <Pagination
                    size="small"
                    simple={{ readOnly: true }}
                    current={page}
                    pageSize={pageSize}
                    total={total}
                    showSizeChanger={false}
                    onChange={(nextPage) => setPage(nextPage)}
                  />
                </div>
              )}
            </>
          )}
        </div>
      )}
    </Drawer>
  );
};

export default TagHistoryDrawer;

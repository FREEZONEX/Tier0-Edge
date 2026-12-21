import { Table } from 'antd';
import dayjs from 'dayjs';
import {
  CartesianGrid,
  Legend,
  Line,
  LineChart,
  ReferenceLine,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from 'recharts';
import type { Activity } from './stream-activity';
import { useTranslate } from '@/hooks';
import { formatTimestamp } from '@/utils/format';
import styles from './index.module.scss';

type Minute = Activity['minutes'][number];

export function MinuteHistory({
  rows,
  onSelect,
  page,
  onPageChange,
}: {
  rows: Minute[];
  onSelect: (at: number) => void;
  page: number;
  onPageChange: (page: number) => void;
}) {
  const t = useTranslate();
  return (
    <Table<Minute>
      size="small"
      rowKey="bucketStart"
      dataSource={rows}
      pagination={{
        current: Math.min(page, Math.ceil(rows.length / 20) || 1),
        pageSize: 20,
        onChange: onPageChange,
        size: 'small',
        showSizeChanger: false,
        hideOnSinglePage: true,
      }}
      onRow={(row) => ({ className: styles['history-clickable-row'], onClick: () => onSelect(row.bucketStart) })}
      columns={[
        {
          title: t('SourceStream.diag.minute'),
          dataIndex: 'bucketStart',
          render: (at: number) => (
            <button type="button" className={styles['monitor-text-link']} title={formatTimestamp(at)}>
              {dayjs(at).format('MM-DD HH:mm')}
            </button>
          ),
        },
        {
          title: t('SourceStream.diag.acceptedInputs'),
          dataIndex: 'inputs',
          align: 'right',
          render: (n: number) => n.toLocaleString(),
        },
        {
          title: t('SourceStream.diag.committedWrites'),
          dataIndex: 'committedWrites',
          align: 'right',
          render: (n: number) => n.toLocaleString(),
        },
        {
          title: t('SourceStream.diag.issueCount'),
          dataIndex: 'issueCount',
          align: 'right',
          render: (count?: number) =>
            count ? (
              <button type="button" className={styles['monitor-text-link']} data-tone="error">
                {count.toLocaleString()}
              </button>
            ) : (
              <span className={styles['minute-quiet']}>{count ?? '—'}</span>
            ),
        },
      ]}
    />
  );
}

function formatCompactAt(ts?: number): string {
  if (!ts) return '—';
  const d = dayjs(ts);
  return d.isSame(dayjs(), 'day') ? d.format('HH:mm:ss') : d.format('MM-DD HH:mm:ss');
}

export default function StreamActivity({
  activity,
  series,
  selected,
  onSelect,
}: {
  activity: Activity;
  series: Minute[];
  selected?: number;
  onSelect: (at: number) => void;
}) {
  const t = useTranslate();
  return (
    <section className={styles['monitor-card']}>
      <div className={styles['card-header']}>
        <div className={styles['card-header-left']}>
          <h4>{t('SourceStream.diag.minuteTrend')}</h4>
          <span
            className={styles['monitor-window']}
            title={`${formatTimestamp(activity.from)} – ${formatTimestamp(activity.to)}`}
          >
            {dayjs(activity.from).format('HH:mm')} – {dayjs(activity.to).format('HH:mm')}
          </span>
        </div>
        <div className={styles['trend-meta']}>
          <span title={activity.lastInputAt ? formatTimestamp(activity.lastInputAt) : undefined}>
            {t('SourceStream.diag.lastInput')} <strong>{formatCompactAt(activity.lastInputAt)}</strong>
          </span>
          <span title={activity.lastWriteAt ? formatTimestamp(activity.lastWriteAt) : undefined}>
            {t('SourceStream.diag.lastWrite')} <strong>{formatCompactAt(activity.lastWriteAt)}</strong>
          </span>
          {activity.lastWriteWaitMs != null && (
            <span>
              {t('SourceStream.diag.writeWait')} <strong>{activity.lastWriteWaitMs} ms</strong>
            </span>
          )}
        </div>
      </div>
      <div className={styles['activity-chart']} role="img" aria-label={t('SourceStream.diag.minuteTrend')}>
        <ResponsiveContainer width="100%" height="100%">
          <LineChart
            data={series}
            onClick={(state) => {
              const at = Number(state?.activeLabel);
              if (Number.isFinite(at)) onSelect(at);
            }}
            margin={{ top: 4, right: 12, left: 0, bottom: 0 }}
          >
            <CartesianGrid stroke="var(--ui-line-color)" vertical={false} />
            <XAxis
              dataKey="bucketStart"
              minTickGap={32}
              tick={{ fontSize: 11, fill: 'var(--ui-description-card-color)' }}
              tickFormatter={(at) => dayjs(at).format('HH:mm')}
            />
            <YAxis allowDecimals={false} width={72} tick={{ fontSize: 11, fill: 'var(--ui-description-card-color)' }} />
            <Tooltip
              labelFormatter={(at) => formatTimestamp(Number(at))}
              contentStyle={{ background: 'var(--ui-bg-color)', borderColor: 'var(--ui-line-color)' }}
            />
            {selected !== undefined && (
              <ReferenceLine x={selected} stroke="var(--ui-theme-color)" strokeDasharray="3 3" />
            )}
            <Legend wrapperStyle={{ fontSize: 12 }} />
            <Line
              dataKey="inputs"
              name={t('SourceStream.diag.acceptedInputs')}
              stroke="var(--ui-text-color)"
              strokeDasharray="4 3"
              dot={series.length === 1}
              isAnimationActive={false}
            />
            <Line
              dataKey="committedWrites"
              name={t('SourceStream.diag.committedWrites')}
              stroke="var(--ui-theme-color)"
              dot={series.length === 1}
              isAnimationActive={false}
            />
          </LineChart>
        </ResponsiveContainer>
      </div>
    </section>
  );
}

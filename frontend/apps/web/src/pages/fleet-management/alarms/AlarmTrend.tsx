import { useCallback } from 'react';
import { ChartLine, Renew } from '@carbon/icons-react';
import dayjs from 'dayjs';
import {
  ResponsiveContainer,
  LineChart,
  Line,
  ReferenceArea,
  ReferenceDot,
  ReferenceLine,
  CartesianGrid,
  XAxis,
  YAxis,
  Tooltip,
} from 'recharts';
import { fleetMetadata } from '@/apis/core-api/fleet-metadata';
import { metadataApi } from '@/apis/core-api/uns-metadata';
import type { AlarmRule } from '@/apis/core-api/fleet-alarms';
import { useTranslate } from '@/hooks';
import { displayTime } from '@/pages/uns/components/metadata/data-values';
import { useAlarmRead } from './alarm-targets';
import { thresholdSeries, thresholdPeriods } from './alarm-preview';
import styles from './FleetAlarms.module.scss';

export default function AlarmTrend({
  rule,
  nodeId,
  at,
  unit = rule.binding.unit,
}: {
  unit?: string;
  rule: AlarmRule;
  nodeId?: string;
  at?: number;
}) {
  const t = useTranslate('fleet.alarm');
  const common = useTranslate('common');
  const { recordId, collectionId, field } = rule.binding;
  const load = useCallback(
    async (signal: AbortSignal) => {
      if (!recordId || !collectionId) return [];
      const api = nodeId ? fleetMetadata(nodeId, { quietDataReads: true }) : metadataApi;
      const page = await api.samples(
        collectionId,
        { recordId, size: 100, endTime: at === undefined ? Date.now() + 1 : at + 1 },
        signal
      );
      return at === undefined ? page.list : page.list.filter((s) => (s.receivedAt || s.time) <= at);
    },
    [nodeId, recordId, collectionId, at]
  );
  const history = useAlarmRead(load);
  if (!recordId || !collectionId || !field) return null;
  if (history.loading)
    return (
      <span role="status" className={styles.muted}>
        {common('loading')}
      </span>
    );
  const refresh = at === undefined && (
    <button
      type="button"
      className={styles.refreshTrend}
      onClick={history.refresh}
      title={t('refreshSamples')}
      aria-label={t('refreshSamples')}
    >
      <Renew size={16} />
    </button>
  );
  const points = thresholdSeries(history.data ?? [], rule);
  const values = points.flatMap((p) => (p.value === null ? [] : [p.value]));
  if (history.failed)
    return (
      <div>
        <span className={styles.muted}>{t('samplesFailed')}</span>
        {refresh}
      </div>
    );
  if (values.length < 2)
    return (
      <div className={at === undefined ? styles.missingTrend : styles.muted}>
        {at === undefined && <ChartLine size={32} aria-hidden />}
        <span>
          {t(points.length ? 'sampleCount' : 'noStreamSamples', { count: values.length, total: points.length })}
        </span>
        {refresh}
      </div>
    );

  const trial = at === undefined;
  const limits = [rule.low, rule.high].filter((v): v is number => v != null);
  const recovery = rule.hysteresis
    ? [
        ...new Set(
          [
            rule.low == null ? undefined : rule.low + rule.hysteresis,
            rule.high == null ? undefined : rule.high - rule.hysteresis,
          ]
            .filter((v): v is number => v != null)
            .map((n) => Number(n.toPrecision(15)))
        ),
      ]
    : [];
  const periods = trial ? thresholdPeriods(points, rule) : [];
  const first = points[0].time,
    last = points[points.length - 1];
  const format = (time: number) =>
    dayjs(time).format(dayjs(first).isSame(last.time, 'day') ? 'HH:mm:ss' : 'MM-DD HH:mm:ss');
  const valueLabel = (n: number) => [n, unit].filter((x) => x !== undefined && x !== '').join(' ');

  return (
    <div className={styles.trend}>
      {trial && (
        <div className={styles.sampleInfo}>
          <span>{t('lastSample', { value: last.value === null ? '—' : valueLabel(last.value) })}</span>
          <small title={`${displayTime(first)} – ${displayTime(last.time)}`}>
            {dayjs(last.time).format('YYYY-MM-DD HH:mm:ss')}
          </small>
          {refresh}
        </div>
      )}
      <div className={styles.legend}>
        {!trial && <strong title={`${displayTime(first)} – ${displayTime(last.time)}`}>{t('beforeEvent')}</strong>}
        {(trial || field !== 'value' || unit) && (
          <span>
            {field} {unit && '(' + unit + ')'}
          </span>
        )}
        {!!limits.length && (
          <span>
            <i />
            {t('triggerLine')}
          </span>
        )}
        {!!recovery.length && (
          <span>
            <i className={styles.recoveryLine} />
            {t('recoveryLine')}
          </span>
        )}
        {!!periods.length && (
          <span>
            <i className={styles.zone} />
            {t('alarmPeriod')}
          </span>
        )}
      </div>
      <div className={styles.plot} role="img" aria-label={t('sampleTrend')}>
        <ResponsiveContainer width="100%" height="100%">
          <LineChart data={points} margin={{ top: 8, right: 12, bottom: 0, left: 0 }}>
            <CartesianGrid vertical={false} stroke="var(--ui-border-color)" />
            <XAxis
              dataKey="time"
              type="number"
              domain={['dataMin', 'dataMax']}
              tickFormatter={format}
              minTickGap={24}
              tickLine={false}
              axisLine={false}
            />
            <YAxis
              domain={['auto', 'auto']}
              width={54}
              tickFormatter={(n) => String(Number(n.toPrecision(5)))}
              tickLine={false}
              axisLine={false}
            />
            <Tooltip
              labelFormatter={(time) => displayTime(Number(time))}
              formatter={(value) => [valueLabel(Number(value)), field]}
              contentStyle={{ background: 'var(--ui-bg-color)', borderColor: 'var(--ui-border-color)' }}
            />
            {periods.map((p) => (
              <ReferenceArea
                key={p.side + p.start}
                x1={p.start}
                x2={p.end ?? last.time}
                fill="var(--ui-error-color)"
                fillOpacity={0.1}
              />
            ))}
            {limits.map((n) => (
              <ReferenceLine
                ifOverflow="extendDomain"
                key={n}
                y={n}
                stroke="var(--ui-error-color)"
                strokeDasharray="5 4"
              />
            ))}
            {recovery.map((n) => (
              <ReferenceLine
                ifOverflow="extendDomain"
                key={'r' + n}
                y={n}
                stroke="var(--ui-description-card-color)"
                strokeDasharray="3 4"
              />
            ))}
            <Line
              dataKey="value"
              type="linear"
              stroke="var(--ui-text-color)"
              strokeWidth={1.8}
              dot={false}
              isAnimationActive={false}
            />
            {periods.flatMap(({ start, end, side }) =>
              [start, end].map((time, index) => {
                if (time === undefined) return null;
                const value = points.find((point) => point.time === time)?.value;
                return value == null ? null : (
                  <ReferenceDot
                    key={side + start + '-' + index}
                    x={time}
                    y={value}
                    r={3.5}
                    stroke="var(--ui-bg-color)"
                    fill={index ? 'var(--ui-success-color)' : 'var(--ui-error-color)'}
                  />
                );
              })
            )}
          </LineChart>
        </ResponsiveContainer>
      </div>
      {trial && !!limits.length && (
        <>
          <strong>{t('trialResult', { count: periods.length })}</strong>
          {!!periods.length && (
            <div className={styles.events}>
              <table>
                <thead>
                  <tr>
                    <th>{t('openedAt')}</th>
                    <th>{t('resolvedAt')}</th>
                    <th>{t('periodDuration')}</th>
                    <th>{t('peakValue')}</th>
                  </tr>
                </thead>
                <tbody>
                  {periods.map((p) => (
                    <tr key={p.side + p.start}>
                      <td>{format(p.start)}</td>
                      <td>{p.end === undefined ? t('open') : format(p.end)}</td>
                      <td>{p.end === undefined ? '—' : (p.end - p.start) / 1000 + ' ' + t('secondsUnit')}</td>
                      <td>
                        {p.side === 'high' ? '↑ ' : '↓ '}
                        {valueLabel(p.extreme)}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </>
      )}
    </div>
  );
}

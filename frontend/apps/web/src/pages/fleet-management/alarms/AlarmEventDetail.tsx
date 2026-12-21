import { ArrowDown, ArrowUp, ChevronRight } from '@carbon/icons-react';
import dayjs from 'dayjs';
import { alarmKindLabelKey, type AlarmRecord } from '@/apis/core-api/fleet-alarms';
import { useTranslate } from '@/hooks';
import { displayTime } from '@/pages/uns/components/metadata/data-values';
import { alarmCondition, recoveryCondition } from './alarm-preview';
import AlarmTrend from './AlarmTrend';
import styles from './AlarmEventDetail.module.scss';

const localizedReasons = new Set([
  'stateMatched',
  'stateChanged',
  'rateExceeded',
  'rateNormal',
  'sampleStale',
  'sampleFresh',
  'flatSignal',
  'signalChanged',
  'frequencyDeviation',
  'frequencyNormal',
]);

interface Props {
  record: AlarmRecord;
  nodeId: string;
  name?: string;
  path: string;
  value: string;
  elapsed: string;
  acknowledging: boolean;
  onAcknowledge?: () => void;
  onViewRule?: () => void;
}

export default function AlarmEventDetail({
  record,
  nodeId,
  name,
  path,
  value,
  elapsed,
  acknowledging,
  onAcknowledge,
  onViewRule,
}: Props) {
  const t = useTranslate('fleet.alarm');
  const { rule, state, value: sample, acknowledgedAt, occurredAt } = record;
  const open = state === 'open';
  const start = record.openedAt || (open ? occurredAt : undefined);
  const end = record.resolvedAt || (!open ? occurredAt : undefined);
  const threshold = rule.kind === 'threshold';
  const high = threshold && sample != null && rule.high != null && sample > rule.high;
  const low = threshold && sample != null && rule.low != null && sample < rule.low;
  const type = t(alarmKindLabelKey(rule.kind));
  const condition = alarmCondition(rule, t);
  const fields = [
    [type, condition],
    [t('autoRecover'), recoveryCondition(rule, t)],
    [t('target'), path],
    [t('observedValue'), value],
    ...(threshold
      ? [
          [t('lowLimit'), rule.low],
          [t('highLimit'), rule.high],
        ]
      : []),
    [t('occurredAt'), displayTime(occurredAt)],
    [t('openedAt'), displayTime(record.openedAt)],
    [t('resolvedAt'), displayTime(record.resolvedAt)],
    [t('reason'), localizedReasons.has(record.reason) ? t('eventReason.' + record.reason) : record.reason],
    [t('acknowledgedAt'), displayTime(acknowledgedAt)],
    [t('acknowledgedBy'), record.acknowledgedBy],
    [
      t('deliveryState'),
      record.deliveryState && t('delivery.' + record.deliveryState, undefined, record.deliveryState),
    ],
    [t('streamVersion'), rule.binding.versionId],
    [t('ruleRevision'), rule.revision],
    [t('instance'), record.instanceId],
    ...(nodeId ? [[t('node'), record.nodeId]] : []),
  ];

  return (
    <section className={styles.event} aria-label={name || path}>
      <header>
        <h3>{name || path}</h3>
        <span className={styles.status} data-open={open}>
          {t(state)}
        </span>
      </header>
      <div className={styles.reading}>
        {value !== '—' && <strong title={t('observedValue')}>{value}</strong>}
        {high || low ? (
          <span>
            {high ? <ArrowUp aria-hidden /> : <ArrowDown aria-hidden />}
            {t(high ? 'highLimit' : 'lowLimit')} {high ? rule.high : rule.low} {rule.binding.unit}
          </span>
        ) : (
          <span>{value === '—' || threshold ? condition || type : type}</span>
        )}
      </div>
      <dl className={styles.times}>
        <div>
          <dt>{t('triggered')}</dt>
          <dd title={displayTime(start)}>{start ? dayjs(start).format('YYYY-MM-DD HH:mm:ss') : '—'}</dd>
        </div>
        {!!end && (
          <div>
            <dt>{t('resolved')}</dt>
            <dd title={displayTime(end)}>
              {dayjs(end).format(start && dayjs(start).isSame(end, 'day') ? 'HH:mm:ss' : 'YYYY-MM-DD HH:mm:ss')}
            </dd>
          </div>
        )}
        <div>
          <dt>{t('elapsed')}</dt>
          <dd>{elapsed}</dd>
        </div>
      </dl>
      {threshold && <AlarmTrend rule={rule} nodeId={nodeId} at={start || occurredAt} />}
      <footer>
        <div className={styles.actions}>
          {acknowledgedAt ? (
            <span title={displayTime(acknowledgedAt)}>{t('acknowledged')}</span>
          ) : (
            onAcknowledge && (
              <button type="button" disabled={acknowledging} onClick={onAcknowledge}>
                {t('acknowledge')}
              </button>
            )
          )}
          {onViewRule && (
            <button type="button" onClick={onViewRule}>
              {t('gotoRule')}
            </button>
          )}
        </div>
        <details>
          <summary>
            <ChevronRight aria-hidden />
            {t('detail')}
          </summary>
          <dl className={styles.fields}>
            {fields.map(([label, content]) => (
              <div key={label}>
                <dt>{label}</dt>
                <dd>{content ?? '—'}</dd>
              </div>
            ))}
          </dl>
        </details>
      </footer>
    </section>
  );
}

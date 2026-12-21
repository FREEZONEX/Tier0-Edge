import { useCallback, useState, type FormEvent } from 'react';
import {
  ArrowRight,
  Checkmark,
  ChevronLeft,
  ChevronRight,
  Close,
  Filter,
  Notification,
  Renew,
  Search,
} from '@carbon/icons-react';
import dayjs from 'dayjs';
import { useDebounce, useInterval } from 'ahooks';
import { positiveRuntimeInt64 } from '@/apis/core-api/runtime-int64';
import AlarmEventDetail from './AlarmEventDetail';
import { alarmCondition } from './alarm-preview';
import { useTranslate } from '@/hooks';
import {
  acknowledgeAlarmRecord,
  alarmKindLabelKey,
  alarmKinds,
  alarmSeverities,
  getAlarmRecords,
  type AlarmRule,
  type AlarmKind,
  type AlarmRecord,
  type AlarmSeverity,
  type AlarmState,
} from '@/apis/core-api/fleet-alarms';
import { displayTime } from '@/pages/uns/components/metadata/data-values';
import { alarmRateUnit, displayAlarmScalar, useAlarmRead } from './alarm-targets';
import styles from './FleetAlarmHistory.module.scss';

const pageSize = 20;
const objectKinds = ['sourceId', 'streamId', 'collectionId', 'recordId', 'field'] as const;
type ObjectKind = (typeof objectKinds)[number];
const objectPath = (rule: AlarmRule, t: (key: string) => string) => {
  const { binding } = rule;
  if (binding.recordId) {
    return binding.field ? `${binding.recordId} / ${binding.field}` : binding.recordId;
  }
  return (
    [
      binding.sourceId && t('sourceId') + ' ' + binding.sourceId,
      binding.streamId && t('streamId') + ' ' + binding.streamId,
      binding.entryId,
      binding.resourceRef,
    ]
      .filter(Boolean)
      .join(' / ') || '—'
  );
};

function observedValue(record: AlarmRecord, secondsUnit: string) {
  if (record.observedState !== undefined) return displayAlarmScalar(record.observedState);
  if (record.value === undefined) return '—';
  const { kind, binding } = record.rule;
  if (kind === 'stale') return `${record.value} ${secondsUnit}`;
  if (kind === 'frequency') return `${record.value}%`;
  const unit = kind === 'rate' ? alarmRateUnit(binding.unit, secondsUnit) : binding.unit;
  return unit ? `${record.value} ${unit}` : String(record.value);
}

type Filters = {
  ack?: 'yes' | 'no';
  kind?: AlarmKind;
  severity?: AlarmSeverity;
  objectKind?: ObjectKind;
  objectFilter?: string;
  from?: number;
  to?: number;
};

function RecordFilters({ filters, onApply }: { filters: Filters; onApply: (filters: Filters) => void }) {
  const t = useTranslate('fleet.alarm');
  const common = useTranslate('common');
  const [objectKind, setObjectKind] = useState(filters.objectKind ?? 'recordId');
  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const data = new FormData(event.currentTarget);
    const read = (key: string) => String(data.get(key) || '').trim() || undefined;
    const from = read('from');
    const to = read('to');
    const objectFilter = read('object');
    onApply({
      kind: read('kind') as AlarmKind | undefined,
      severity: read('severity') as AlarmSeverity | undefined,
      ack: read('ack') as Filters['ack'],
      objectKind: objectFilter ? objectKind : undefined,
      objectFilter,
      from: from ? new Date(from).getTime() : undefined,
      to: to ? new Date(to).getTime() : undefined,
    });
  };
  const [start, setStart] = useState(filters.from ? dayjs(filters.from).format('YYYY-MM-DDTHH:mm:ss') : '');
  return (
    <form className={styles.filters} onSubmit={submit}>
      <label>
        {t('type')}
        <select name="kind" defaultValue={filters.kind}>
          <option value="">{t('allTypes')}</option>
          {alarmKinds.map((v) => (
            <option key={v} value={v}>
              {t(alarmKindLabelKey(v))}
            </option>
          ))}
        </select>
      </label>
      <label>
        {t('severity')}
        <select name="severity" defaultValue={filters.severity}>
          <option value="">{t('allSeverities')}</option>
          {alarmSeverities.map((v) => (
            <option key={v} value={v}>
              {t(v)}
            </option>
          ))}
        </select>
      </label>
      <label>
        {t('ackStatus')}
        <select name="ack" defaultValue={filters.ack}>
          <option value="">{t('allAcks')}</option>
          <option value="yes">{t('acknowledged')}</option>
          <option value="no">{t('unconfirmed')}</option>
        </select>
      </label>
      <label>
        {t('rangeStart')}
        <input name="from" type="datetime-local" step="1" value={start} onChange={(e) => setStart(e.target.value)} />
      </label>
      <label>
        {t('rangeEnd')}
        <input
          name="to"
          type="datetime-local"
          step="1"
          min={start || undefined}
          defaultValue={filters.to ? dayjs(filters.to).format('YYYY-MM-DDTHH:mm:ss') : ''}
        />
      </label>
      <div>
        <select
          aria-label={t('objectFilter')}
          value={objectKind}
          onChange={(e) => setObjectKind(e.target.value as ObjectKind)}
        >
          {objectKinds
            .filter((v) => v !== 'streamId' && v !== 'sourceId')
            .map((v) => (
              <option key={v} value={v}>
                {t(v)}
              </option>
            ))}
        </select>
        <input
          key={objectKind}
          name="object"
          aria-label={t('objectId')}
          placeholder={t('objectId')}
          defaultValue={filters.objectKind === objectKind ? filters.objectFilter : ''}
          pattern={objectKind === 'sourceId' || objectKind === 'streamId' ? '[1-9][0-9]*' : undefined}
          title={objectKind === 'sourceId' || objectKind === 'streamId' ? t('invalidObjectId') : undefined}
        />
      </div>
      <footer>
        <button type="button" onClick={() => onApply({})}>
          {common('reset')}
        </button>
        <button type="submit" className={styles.primary}>
          {common('apply')}
        </button>
      </footer>
    </form>
  );
}

export default function FleetAlarmHistory({
  instanceId,
  localStreamId,
  localStreamName,
  canAcknowledge = true,
  onGotoRule,
}: {
  instanceId?: string;
  localStreamId: string;
  localStreamName?: string;
  canAcknowledge?: boolean;
  onGotoRule: (streamId: string, alarmRuleId?: string) => void;
}) {
  const t = useTranslate('fleet.alarm');
  const common = useTranslate('common');
  const [related, setRelated] = useState(instanceId);
  const [page, setPage] = useState(1);
  const [tab, setTab] = useState<AlarmState>('open');
  const [filters, setFilters] = useState<Filters>({});
  const { ack, severity, kind, objectKind = 'recordId', objectFilter, from, to } = filters;
  const [showFilters, setShowFilters] = useState(false);
  const [query, setQuery] = useState('');
  const search = useDebounce(query.trim(), { wait: 250 });
  const state = related ? undefined : tab;
  const [revision, refresh] = useState(0);
  const loadMissed = useCallback(
    (signal: AbortSignal) =>
      getAlarmRecords({ streamId: localStreamId, state: 'resolved', acknowledged: false, page: 1, size: 1 }, signal),
    [localStreamId]
  );
  const missed = useAlarmRead(tab === 'open' && !related ? loadMissed : undefined, revision, 30000);
  const [detailId, setDetailId] = useState<string>();
  const [acknowledging, setAcknowledging] = useState<string>();
  const request = useCallback(
    (signal: AbortSignal) =>
      getAlarmRecords(
        {
          page,
          size: pageSize,
          state,
          search: search || undefined,
          acknowledged: ack ? ack === 'yes' : undefined,
          kind,
          severity,
          instanceId: related,
          from,
          to,
          ...(objectFilter ? { [objectKind]: objectFilter } : {}),
          streamId: localStreamId,
        },
        signal
      ),
    [localStreamId, page, state, search, ack, kind, severity, related, from, to, objectFilter, objectKind]
  );
  const history = useAlarmRead(request, revision, 30000);
  const items = history.data?.items ?? [];
  const detail = items.find((r) => r.instanceId === detailId) ?? items[0];
  const streamPrefix = localStreamName && localStreamName + ' · ';
  const detailStreamId = positiveRuntimeInt64(detail?.rule.binding.streamId);
  const switchTab = (next: typeof tab, unseen = false) => {
    setTab(next);
    setRelated(undefined);
    setPage(1);
    setDetailId(undefined);
    setFilters(unseen ? { ack: 'no' } : {});
    setQuery('');
    setShowFilters(false);
  };
  const acknowledge = async (record: AlarmRecord) => {
    setAcknowledging(record.instanceId);
    try {
      await acknowledgeAlarmRecord(record.instanceId, localStreamId);
      if (ack === 'no' && items.length === 1 && page > 1) setPage(page - 1);
      refresh((n) => n + 1);
    } catch {
      // 请求层保留服务端错误提示。
    } finally {
      setAcknowledging(undefined);
    }
  };
  const [now, tick] = useState(Date.now);
  useInterval(() => tick(Date.now()), tab === 'open' ? 1000 : undefined);
  const age = (r: AlarmRecord) => {
    const start = r.openedAt || (r.state === 'open' ? r.occurredAt : undefined);
    if (!start) return '—';
    const seconds = Math.max(
      0,
      Math.floor(((r.resolvedAt || (r.state === 'resolved' ? r.occurredAt : now)) - start) / 1000)
    );
    return [Math.floor(seconds / 3600), Math.floor(seconds / 60) % 60, seconds % 60]
      .map((n) => String(n).padStart(2, '0'))
      .join(':');
  };
  const count = [kind, severity, ack, objectFilter, from || to].filter(Boolean).length;
  const filtered = count > 0 || !!search;
  const empty = !history.failed && !history.loading && !items.length;
  const missedLink = !!missed.data?.total && !filtered && (
    <button type="button" className={styles.missed} onClick={() => switchTab('resolved', true)}>
      {t('missed', { count: missed.data.total })}
      <ArrowRight aria-hidden />
    </button>
  );
  const nameFor = (record: AlarmRecord) =>
    streamPrefix && record.objectName?.startsWith(streamPrefix)
      ? record.objectName.slice(streamPrefix.length)
      : record.objectName;
  const changePage = (n: number) => {
    setDetailId(undefined);
    setPage(n);
  };
  const total = history.data?.total ?? 0;
  const pages = Math.ceil(total / pageSize);
  const severityLabel = (level: AlarmSeverity) => (
    <span className={styles.level} data-critical={level === 'critical'}>
      {t(level)}
    </span>
  );
  return (
    <section className={styles.history} aria-label={t('history')}>
      <div className={styles.toolbar}>
        <div className={styles.states} role="group" aria-label={t('state')}>
          {(['open', 'resolved'] as const).map((key) => (
            <button
              type="button"
              key={key}
              aria-pressed={!related && tab === key}
              onClick={() => {
                if (related || tab !== key) switchTab(key);
              }}
            >
              {t(key)}
            </button>
          ))}
          {related && <strong>{t('linkedRecord')}</strong>}
        </div>
        {!related && (
          <>
            <label className={styles.search}>
              <Search aria-hidden />
              <input
                type="search"
                value={query}
                placeholder={t('search')}
                aria-label={t('search')}
                onChange={(e) => {
                  changePage(1);
                  setQuery(e.target.value);
                }}
              />
            </label>
            <button type="button" aria-expanded={showFilters} onClick={() => setShowFilters(!showFilters)}>
              <Filter aria-hidden />
              {common('filter')}
              {count > 0 && <b>{count}</b>}
            </button>
          </>
        )}
        <button
          type="button"
          className={styles.icon}
          title={t('refresh')}
          aria-label={t('refresh')}
          onClick={() => {
            history.refresh();
            missed.refresh();
          }}
        >
          <Renew aria-hidden />
        </button>
      </div>
      {showFilters && (
        <RecordFilters
          filters={filters}
          onApply={(next) => {
            setFilters(next);
            changePage(1);
            setShowFilters(false);
          }}
        />
      )}
      {!showFilters && count > 0 && (
        <div className={styles.chips}>
          {kind && <span>{t(alarmKindLabelKey(kind))}</span>}
          {severity && <span>{t(severity)}</span>}
          {ack && <span>{t(ack === 'yes' ? 'acknowledged' : 'unconfirmed')}</span>}
          {objectFilter && (
            <span>
              {t(objectKind)} · {objectFilter}
            </span>
          )}
          {(from || to) && (
            <span>
              {from ? displayTime(from) : '…'} – {to ? displayTime(to) : '…'}
            </span>
          )}
          <button
            type="button"
            aria-label={common('clearFilters')}
            title={common('clearFilters')}
            onClick={() => {
              setFilters({});
              changePage(1);
            }}
          >
            <Close aria-hidden />
          </button>
        </div>
      )}
      {history.failed && (
        <div className={styles.feedback} role="alert">
          {t('historyLoadFailed')}
          <button type="button" onClick={history.refresh}>
            {t('refresh')}
          </button>
        </div>
      )}
      {history.loading && !history.data && (
        <div className={styles.loading} role="status" aria-label={common('loading')} />
      )}
      {empty && (
        <div className={styles.empty} role="status">
          {filtered ? <Search size={24} aria-hidden /> : <Notification size={24} aria-hidden />}
          <strong>{t(filtered || related ? 'noMatches' : tab === 'open' ? 'noActive' : 'noResolved')}</strong>
          {filtered ? (
            <button type="button" onClick={() => switchTab(tab)}>
              {common('clearFilters')}
            </button>
          ) : (
            missedLink
          )}
        </div>
      )}
      {detail && (
        <>
          {missedLink}
          <div className={styles.board}>
            <div className={styles.feed}>
              <div className={styles.list}>
                {items.map((record) => {
                  const open = record.state === 'open';
                  const title = nameFor(record) || objectPath(record.rule, t);
                  const time = record.resolvedAt || record.occurredAt;
                  const condition = alarmCondition(record.rule, t);
                  const value = open ? observedValue(record, t('secondsUnit')) : '—';
                  return (
                    <article key={record.instanceId} data-selected={record === detail}>
                      <button
                        type="button"
                        className={styles.item}
                        aria-pressed={detail === record}
                        onClick={() => setDetailId(record.instanceId)}
                      >
                        <strong title={title}>{title}</strong>
                        <time title={open ? t('elapsed') : t('resolvedAt') + ' · ' + displayTime(time)}>
                          {open
                            ? age(record)
                            : dayjs(time).format(dayjs(time).isSame(dayjs(), 'day') ? 'HH:mm:ss' : 'MM-DD HH:mm:ss')}
                        </time>
                        <span className={styles.condition} title={condition}>
                          {value !== '—' && value + ' · '}
                          {condition || t(alarmKindLabelKey(record.rule.kind))}
                        </span>
                        {severityLabel(record.rule.severity)}
                      </button>
                      {record.acknowledgedAt ? (
                        <span className={styles.ack}>
                          <Checkmark aria-hidden />
                          {t('acknowledged')}
                        </span>
                      ) : (
                        canAcknowledge && (
                          <button
                            type="button"
                            className={styles.ack}
                            aria-busy={acknowledging === record.instanceId}
                            disabled={!!acknowledging}
                            onClick={() => void acknowledge(record)}
                          >
                            {t('acknowledge')}
                          </button>
                        )
                      )}
                    </article>
                  );
                })}
              </div>
              {pages > 1 && (
                <div className={styles.pager}>
                  <button
                    type="button"
                    aria-label={common('prev_page')}
                    disabled={page <= 1}
                    onClick={() => changePage(page - 1)}
                  >
                    <ChevronLeft aria-hidden />
                  </button>
                  <select aria-label={common('page')} value={page} onChange={(e) => changePage(Number(e.target.value))}>
                    {Array.from({ length: pages }, (_, i) => (
                      <option key={i} value={i + 1}>
                        {i + 1} / {pages}
                      </option>
                    ))}
                  </select>
                  <button
                    type="button"
                    aria-label={common('next_page')}
                    disabled={page >= pages}
                    onClick={() => changePage(page + 1)}
                  >
                    <ChevronRight aria-hidden />
                  </button>
                </div>
              )}
            </div>
            <div className={styles.detail}>
              <AlarmEventDetail
                key={detail.instanceId}
                record={detail}
                name={nameFor(detail)}
                path={objectPath(detail.rule, t)}
                value={observedValue(detail, t('secondsUnit'))}
                elapsed={age(detail)}
                acknowledging={!!acknowledging}
                onAcknowledge={canAcknowledge ? () => acknowledge(detail) : undefined}
                onViewRule={detailStreamId ? () => onGotoRule(detailStreamId, detail.rule.id) : undefined}
              />
            </div>
          </div>
        </>
      )}
    </section>
  );
}

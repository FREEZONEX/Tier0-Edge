import { useCallback, useMemo, useState, type ReactNode } from 'react';
import { Alert, App, Button, Checkbox, Drawer, Spin } from 'antd';
import {
  localPointBatch,
  type AlarmPoint,
  type AlarmRule,
  type AlarmSeverity,
  type PointSelection,
  type PointBatchPreview,
} from '@/apis/core-api/fleet-alarms';
import { useTranslate } from '@/hooks';
import { useAlarmRead } from './alarm-targets';
import AlarmOptions, { SeverityOptions } from './AlarmOptions';
import styles from './FleetAlarms.module.scss';

interface Props {
  streamId: string;
  filter: Omit<PointSelection, 'all' | 'keys'>;
  rows: AlarmPoint[];
  rules: AlarmRule[];
  total: number;
  pagination: ReactNode;
  loading: boolean;
  disabled: boolean;
  failed: boolean;
  retry: () => void;
  fieldFor: (row: AlarmPoint) => { key: string; unit: string; type?: string } | undefined;
  label: (row: AlarmPoint) => { primary: string; secondaryCode?: string };
  openPoint: (row: AlarmPoint) => void;
  onSaved: () => void;
}

const pointKey = (row: AlarmPoint) => JSON.stringify([row.collectionId, row.id]);

export default function PointBatch({
  streamId,
  filter,
  rows,
  rules,
  total,
  pagination,
  loading,
  disabled,
  failed,
  retry,
  fieldFor,
  label,
  openPoint,
  onSaved,
}: Props) {
  const t = useTranslate('fleet.alarm');
  const common = useTranslate('common');
  const tags = useTranslate('FlowTagTable');
  const { message } = App.useApp();
  const [all, setAll] = useState(false);
  const [keys, setKeys] = useState(new Set<string>());
  const [selection, setSelection] = useState<PointSelection>();
  const [saving, setSaving] = useState(false);
  const preview = useCallback(
    (signal: AbortSignal) => localPointBatch(streamId, selection!, undefined, signal),
    [streamId, selection]
  );
  const plan = useAlarmRead(selection ? preview : undefined);
  const checked = (row: AlarmPoint) => all !== keys.has(pointKey(row));
  const count = all ? Math.max(0, total - keys.size) : keys.size;
  const pageCount = rows.filter(checked).length;
  const reset = (value: boolean) => {
    setAll(value);
    setKeys(new Set());
  };
  const toggle = (items: AlarmPoint[], value: boolean) => {
    const next = new Set(keys);
    for (const row of items) {
      if (all === value) next.delete(pointKey(row));
      else next.add(pointKey(row));
    }
    setKeys(next);
  };
  const byPoint = useMemo(() => {
    const result = new Map<string, AlarmRule[]>();
    for (const rule of rules) {
      const b = rule.binding;
      if (b.entryId !== filter.entryId) continue;
      const key = JSON.stringify([b.collectionId, b.recordId]);
      const list = result.get(key) ?? [];
      list.push(rule);
      result.set(key, list);
    }
    return result;
  }, [rules, filter.entryId]);
  const configure = () => {
    const request = { ...filter, all, keys: Array.from(keys, (key) => JSON.parse(key) as [string, string]) };
    if (new TextEncoder().encode(JSON.stringify(request)).length > 60 * 1024) {
      message.warning(t('batchLarge'));
      return;
    }
    setSelection(request);
  };
  return (
    <>
      <div className={styles.batchBar}>
        <strong>{count ? t('batchSelected', { count }) : t('pointName') + ' · ' + total}</strong>
        {!all && total > pageCount && (
          <button type="button" disabled={loading || failed} onClick={() => reset(true)}>
            {t('batchSelectAll', { count: total })}
          </button>
        )}
        {count > 0 && (
          <button type="button" onClick={() => reset(false)}>
            {common('clear')}
          </button>
        )}
        <div className={styles.actions}>
          <button
            type="button"
            className={styles.primary}
            disabled={!count || disabled || loading || failed}
            onClick={configure}
          >
            {t('batchSet')}
          </button>
        </div>
      </div>
      {failed ? (
        <Alert type="error" message={t('recordLoadFailed')} action={<Button onClick={retry}>{t('refresh')}</Button>} />
      ) : loading ? (
        <div role="status" className={styles.pointStatus}>
          <Spin size="small" />
          {common('loading')}
        </div>
      ) : !rows.length ? (
        <div className={styles.pointStatus}>{t('noRecords')}</div>
      ) : (
        <div className={styles.batchScroll}>
          <table>
            <thead>
              <tr>
                <th>
                  <Checkbox
                    aria-label={tags('selectPage')}
                    checked={pageCount === rows.length}
                    indeterminate={pageCount > 0 && pageCount < rows.length}
                    onChange={(e) => toggle(rows, e.target.checked)}
                  />
                </th>
                <th>{t('pointName')}</th>
                <th>{t('batchField')}</th>
                <th>{tags('colValue')}</th>
                <th>{t('lowLimit')}</th>
                <th>{t('highLimit')}</th>
                <th>{t('stateValue')}</th>
                <th>{tags('colAlarm')}</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((row) => {
                const field = fieldFor(row);
                const key = pointKey(row);
                const list = byPoint.get(key) ?? [];
                const limits = list.find((r) => r.kind === 'threshold' && r.binding.field === field?.key);
                const state = list.find((r) => r.kind === 'state' && r.binding.field === field?.key);
                const value = field && row.latestSample?.data[field.key];
                const { primary, secondaryCode } = label(row);
                return (
                  <tr key={key} data-checked={checked(row)}>
                    <td>
                      <Checkbox
                        aria-label={primary}
                        checked={checked(row)}
                        onChange={(e) => toggle([row], e.target.checked)}
                      />
                    </td>
                    <td>
                      <button type="button" onClick={() => openPoint(row)} title={primary}>
                        {primary}
                      </button>
                      {secondaryCode && <small title={secondaryCode}>{secondaryCode}</small>}
                    </td>
                    <td>{field ? [field.key, field.unit || field.type].filter(Boolean).join(' · ') : '—'}</td>
                    <td>{value != null && typeof value !== 'object' ? String(value) : '—'}</td>
                    <td>{limits?.low ?? '—'}</td>
                    <td>{limits?.high ?? '—'}</td>
                    <td>{String(state?.stateValue ?? '—')}</td>
                    <td>
                      {list.length ? (
                        <span data-enabled={list.some((rule) => rule.enabled)}>
                          {t('configuredShort', { count: list.length })}
                        </span>
                      ) : (
                        <small>{t('unconfigured')}</small>
                      )}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {pagination}
      <Drawer
        open={!!selection}
        title={t('batchSet')}
        width={452}
        maskClosable={!saving}
        keyboard={!saving}
        closable={!saving}
        onClose={() => setSelection(undefined)}
      >
        {plan.loading ? (
          <div className={styles.pointStatus}>
            <Spin />
            {common('loading')}
          </div>
        ) : plan.failed ? (
          <Alert
            type="error"
            message={t('batchChanged')}
            action={<Button onClick={plan.refresh}>{t('refresh')}</Button>}
          />
        ) : (
          selection &&
          plan.data && (
            <BatchForm
              key={plan.data.snapshot}
              streamId={streamId}
              selection={selection}
              plan={plan.data}
              saving={saving}
              setSaving={setSaving}
              refresh={plan.refresh}
              onClose={() => setSelection(undefined)}
              onSaved={() => {
                reset(false);
                setSelection(undefined);
                onSaved();
              }}
            />
          )
        )}
      </Drawer>
    </>
  );
}

function BatchForm({
  plan,
  selection,
  streamId,
  onSaved,
  onClose,
  saving,
  setSaving,
  refresh,
}: {
  plan: PointBatchPreview;
  selection: PointSelection;
  streamId: string;
  onSaved: () => void;
  onClose: () => void;
  saving: boolean;
  setSaving: (value: boolean) => void;
  refresh: () => void;
}) {
  const t = useTranslate('fleet.alarm');
  const tags = useTranslate('FlowTagTable');
  const common = useTranslate('common');
  const { message } = App.useApp();
  const [index, setIndex] = useState(0);
  const [replace, setReplace] = useState(false);
  const [failed, setFailed] = useState(false);
  const [severity, setSeverity] = useState<AlarmSeverity>('warning');
  const [low, setLow] = useState('');
  const [high, setHigh] = useState('');
  const [gap, setGap] = useState('');
  const [state, setState] = useState('false');
  const [delay, setDelay] = useState('');
  const [recovery, setRecovery] = useState('');
  if (plan.limit) return <Alert type="warning" message={t('batchTooMany', { count: plan.limit })} />;
  const item = plan.groups[index];
  if (!item) return <Alert type="info" message={t('batchEmpty')} />;
  const { group, create, existing } = item;
  const update = replace ? existing : 0;
  const count = create + update;
  const numeric = group.kind === 'threshold';
  const invalid =
    numeric && low && high
      ? Number(low) >= Number(high)
        ? 'invalidLimits'
        : Number(high) - Number(low) < Number(gap) * 2
          ? 'batchGap'
          : undefined
      : undefined;
  const canSave =
    count > 0 && !failed && !saving && !invalid && create <= plan.remaining && (!numeric || !!low || !!high);
  const submit = async () => {
    if (!canSave) return;
    setSaving(true);
    try {
      await localPointBatch(streamId, selection, {
        snapshot: plan.snapshot,
        group,
        replace,
        severity,
        delayMs: Math.round(Number(delay) * 1000),
        recoveryMs: Math.round(Number(recovery) * 1000),
        hysteresis: numeric ? Number(gap) : 0,
        ...(numeric
          ? { low: low ? Number(low) : undefined, high: high ? Number(high) : undefined }
          : { state: state === 'true' }),
      });
      message.success(t('batchSaved', { count }));
      onSaved();
    } catch {
      setFailed(true);
    } finally {
      setSaving(false);
    }
  };
  const input = (key: string, value: string, set: (v: string) => void, duration = false) => (
    <label className={styles['form-field']}>
      {t(key)}
      <input
        className={styles.select}
        type="number"
        value={value}
        onChange={(event) => set(event.target.value)}
        step={duration ? '0.001' : 'any'}
        min={duration || key === 'hysteresis' ? 0 : undefined}
        max={duration ? 86400 : undefined}
        placeholder={duration || key === 'hysteresis' ? '0' : '—'}
      />
    </label>
  );
  return (
    <form
      className={styles.alarms}
      onSubmit={(e) => {
        e.preventDefault();
        void submit();
      }}
    >
      <fieldset disabled={saving} className={styles.batchForm}>
        <label className={styles['form-field']}>
          {t('batchGroup')}
          <select
            className={styles.select}
            value={index}
            onChange={(e) => {
              setIndex(Number(e.target.value));
              setLow('');
              setHigh('');
              setGap('');
              setReplace(false);
              setState('false');
            }}
          >
            {plan.groups.map(({ group: g, create, existing }, i) => (
              <option key={i} value={i}>
                {[t(g.kind === 'state' ? 'stateMatch' : 'threshold'), g.field, g.unit, create + existing]
                  .filter(Boolean)
                  .join(' · ')}
              </option>
            ))}
          </select>
        </label>
        <strong>{t('triggerCondition')}</strong>
        {numeric ? (
          <div className={styles.limitFields}>
            {input('lowLimit', low, setLow)}
            {input('highLimit', high, setHigh)}
          </div>
        ) : (
          <AlarmOptions
            label={t('stateValue')}
            options={['false', 'true'].map((value) => ({ value, label: value }))}
            value={state}
            onChange={setState}
          />
        )}
        <div className={styles.limitFields}>
          {input('delay', delay, setDelay, true)}
          {input('batchRecovery', recovery, setRecovery, true)}
        </div>
        {numeric && input('hysteresis', gap, setGap)}
        {invalid && <Alert type="error" message={t(invalid)} />}
        <strong>{t('severity')}</strong>
        <SeverityOptions value={severity} onChange={setSeverity} />
        {!!existing && (
          <Checkbox checked={replace} onChange={(e) => setReplace(e.target.checked)}>
            {t('batchReplace')}
          </Checkbox>
        )}
        <div className={styles.batchSummary}>
          <strong>{tags('limitSummary', { create, update, skip: plan.total - count })}</strong>
          {!!create && <small>{t('batchNew')}</small>}
        </div>
        {create > plan.remaining && <Alert type="warning" message={t('batchLimit', { count: plan.remaining })} />}
        {failed && (
          <Alert type="error" message={t('batchChanged')} action={<Button onClick={refresh}>{t('refresh')}</Button>} />
        )}
        <div className={styles.actions}>
          <button type="button" onClick={onClose}>
            {common('cancel')}
          </button>
          <button type="submit" className={styles.primary} disabled={!canSave}>
            {saving ? common('loading') : tags('applyLimits', { count })}
          </button>
        </div>
      </fieldset>
    </form>
  );
}

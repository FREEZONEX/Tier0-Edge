import { isEqual } from 'lodash-es';
import { ChevronLeft, ChevronRight, Close } from '@carbon/icons-react';
import { useEffect, useMemo, useRef, useState } from 'react';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import {
  aggregations,
  applyPointRules,
  effectiveThreshold,
  filterOutputPoints,
  maxOutputSeconds,
  outputUnits,
  pointOutputIssue,
  pointPolicy,
  pointsWithTypeIssue,
  type PointOutput,
  type OutputPoint,
  type OutputPolicy,
  type RuleSource,
} from './point-output';
import styles from './point-output.module.scss';

type EditorProps = {
  compact?: boolean;
  value?: PointOutput;
  points: OutputPoint[];
  discoveryType?: string;
  resolving?: { done: number; total: number };
  disabled: boolean;
  onChange: (value?: PointOutput) => void;
};

const defaultOutput: PointOutput = { policy: { mode: 'every' } };
const pageSize = 50;

export function policySummary(r: OutputPolicy, t: ReturnType<typeof useTranslate>, unit = '') {
  if (r.mode === 'window')
    return [r.aggregation && t(r.aggregation), r.windowMs && r.windowMs / 1000 + ' s'].filter(Boolean).join(' · ');
  return [
    t(r.mode),
    r.deadband &&
      r.threshold !== undefined &&
      t('deadband') + ' ' + r.threshold + (r.deadband === 'percent' ? '%' : unit),
    r.maxSilenceMs && t('silence', { seconds: r.maxSilenceMs / 1000 }),
  ]
    .filter(Boolean)
    .join(' · ');
}

export function PointOutputSummary({
  output = defaultOutput,
  count,
  automatic,
}: {
  output?: PointOutput;
  count: number;
  automatic: boolean;
}) {
  const t = useTranslate('PointOutput');
  const translate = useTranslate();
  const overrides = Object.values(output.overrides ?? {});
  const summary = policySummary(output.policy, t);
  if (!overrides.length) return <div>{summary}</div>;
  const groups = new Map<string, number>();
  if (count > overrides.length) groups.set(summary, count - overrides.length);
  for (const rule of overrides) {
    const label = policySummary(rule, t);
    groups.set(label, (groups.get(label) ?? 0) + 1);
    if (automatic || groups.size > 6)
      return (
        <>
          <div>
            {t('defaultRule')} · {summary}
          </div>
          <div>{translate('Workflow.outputOverrides', { count: overrides.length })}</div>
        </>
      );
  }
  return [...groups].map(([name, n]) => (
    <div className={styles.heading} key={name}>
      <span className={styles.title}>{name}</span>
      <span>{n}</span>
    </div>
  ));
}

export default function PointOutputEditor({
  compact,
  value = defaultOutput,
  points,
  disabled,
  discoveryType,
  resolving,
  onChange,
}: EditorProps) {
  const t = useTranslate('PointOutput');
  const [dialog, setDialog] = useState<RuleSource | 'invalid'>();
  const count = Object.keys(value.overrides ?? {}).length;
  const feedback = pointOutputIssue(value, points, discoveryType);
  const invalid =
    !resolving && (feedback === 'numericError' || feedback === 'averageError')
      ? pointsWithTypeIssue(value, points, feedback)
      : [];
  return (
    <>
      <fieldset className={styles.output} data-simple={value.policy.mode === 'every'} disabled={disabled}>
        <div className={styles.heading}>
          <span className={styles.title}>
            {t('title')}
            <HelpTooltip title={t('impact')} />
          </span>
          {points.length > 0 && (
            <>
              {count > 0 && (
                <button type="button" className={styles.link} onClick={() => setDialog('custom')}>
                  {t('summary', { count, total: points.length })}
                </button>
              )}
              <button type="button" className={styles.action} onClick={() => setDialog('all')}>
                {t('configure')}
              </button>
            </>
          )}
        </div>
        <RuleFields
          label={compact && value.policy.mode === 'every' && !count ? '' : t('defaultRule')}
          policy={value.policy}
          units={outputUnits(value, points)}
          setPolicy={(policy) => onChange(policy.mode === 'every' && !count ? undefined : { ...value, policy })}
        />
        {resolving && (
          <div role="status" className={styles.progress}>
            <progress value={resolving.done} max={resolving.total} />
            {t('resolving', resolving)}
          </div>
        )}
        {feedback && !(resolving && feedback === 'numericError') && (
          <div className={styles.error} role="alert">
            {t(feedback)}
            {invalid.length > 0 && (
              <button type="button" className={styles.link} onClick={() => setDialog('invalid')}>
                {t('editSelected', { count: invalid.length })}
              </button>
            )}
          </div>
        )}
      </fieldset>
      {dialog && (
        <PointRuleDialog
          value={value}
          points={dialog === 'invalid' ? invalid : points}
          initialSource={dialog === 'invalid' ? 'all' : dialog}
          selectAll={dialog === 'invalid'}
          onChange={onChange}
          onClose={() => setDialog(undefined)}
        />
      )}
    </>
  );
}

function RuleFields({
  label,
  policy,
  units,
  setPolicy,
  disabled,
}: {
  label: string;
  policy?: OutputPolicy;
  units: Set<string>;
  setPolicy: (p: OutputPolicy) => void;
  disabled?: boolean;
}) {
  const t = useTranslate('PointOutput');
  const unit = units.size === 1 ? units.values().next().value : undefined;
  const effective = policy && effectiveThreshold(policy);
  return (
    <fieldset className={styles.row} disabled={disabled}>
      <label>
        {label}
        <select
          aria-label={label || t('title')}
          value={policy?.mode ?? ''}
          onChange={(e) => {
            const mode = e.target.value as OutputPolicy['mode'];
            setPolicy(mode === 'window' ? { mode, windowMs: 10000, aggregation: 'last' } : { mode });
          }}
        >
          {!policy && (
            <option value="" disabled>
              {t('mixed')}
            </option>
          )}
          {['every', 'change', 'window'].map((item) => (
            <option key={item} value={item}>
              {t(item)}
            </option>
          ))}
        </select>
      </label>
      {policy && policy.mode !== 'every' && <PolicyFields policy={policy} unit={unit} setPolicy={setPolicy} />}
      {effective !== undefined && (
        <output>
          {t('effective')} {effective} {unit}
        </output>
      )}
    </fieldset>
  );
}

type DialogProps = Pick<EditorProps, 'value' | 'points' | 'onChange'> & {
  onClose: () => void;
  initialSource?: RuleSource;
  selectAll?: boolean;
};

export function PointRuleDialog({
  value = defaultOutput,
  points,
  initialSource = 'all',
  selectAll,
  onChange,
  onClose,
}: DialogProps) {
  const t = useTranslate('PointOutput');
  const typeName = useTranslate('Acquisition.type');
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const dialog = ref.current!;
    dialog.showModal();
    return () => dialog.close();
  }, []);
  const [search, setSearch] = useState('');
  const [type, setType] = useState('');
  const [group, setGroup] = useState('');
  const groups = useMemo(
    () => Array.from(new Set(points.map((p) => p.group).filter((g): g is string => !!g))),
    [points]
  );
  const [source, setSource] = useState(initialSource);
  const groupLabel = (group: string) => {
    const tail = group.split(' / ').at(-1);
    return groups.some((g) => g !== group && g.split(' / ').at(-1) === tail) ? group : tail;
  };
  const [page, setPage] = useState(0);
  const [selected, setSelected] = useState(() => new Set(selectAll ? points.map((p) => p.key) : []));
  const [draft, setDraft] = useState<OutputPolicy>();
  const types = useMemo(() => Array.from(new Set(points.map((p) => p.type))), [points]);
  const matches = useMemo(
    () => filterOutputPoints(points, value, search, type, source, group),
    [points, value, search, type, source, group]
  );
  const pages = Math.ceil(matches.length / pageSize);
  const current = Math.max(0, Math.min(page, pages - 1));
  const visible = matches.slice(current * pageSize, (current + 1) * pageSize);
  const chosen = useMemo(() => matches.filter((p) => selected.has(p.key)), [selected, matches]);
  const count = chosen.length;
  const all = count > 0 && count === matches.length;
  const custom = (key: string) => Object.hasOwn(value.overrides ?? {}, key);
  const common = useMemo(() => {
    if (!chosen.length) return value.policy;
    const first = pointPolicy(value, chosen[0].key);
    return chosen.every((p) => isEqual(pointPolicy(value, p.key), first)) ? first : undefined;
  }, [chosen, value]);
  const policy = draft ?? common;
  // UA 目录中未识别的点位，应用数值规则后由采集编辑器异步解析并校验类型。
  const issue =
    policy && count
      ? pointOutputIssue(
          { policy },
          chosen.map((p) => (p.type === 'unknown' ? { ...p, type: 'unresolved' } : p))
        )
      : undefined;
  const choose = (next: Set<string>) => {
    setSelected(next);
    setDraft(undefined);
  };
  const reset = () => {
    setPage(0);
    choose(new Set());
  };
  const toggle = (key: string) => {
    const next = new Set(selected);
    if (next.has(key)) next.delete(key);
    else next.add(key);
    setSelected(next);
    if (!next.size) setDraft(undefined);
  };
  const apply = (rule?: OutputPolicy) => {
    onChange(
      applyPointRules(
        value,
        chosen.map((p) => p.key),
        rule
      )
    );
    onClose();
  };
  const typeText = (kind: string) => (kind === 'unknown' || kind === 'unresolved' ? t('pending') : typeName(kind));
  const summary = (p: OutputPoint) => policySummary(pointPolicy(value, p.key), t, p.unit);
  return (
    <dialog ref={ref} className={styles.dialog} aria-label={t('dialog')} onCancel={onClose}>
      <header className={styles.heading}>
        <strong>{t('dialog')}</strong>
        <button type="button" className={styles.icon} aria-label={t('close')} onClick={onClose}>
          <Close size={20} />
        </button>
      </header>
      <div className={styles.filters}>
        <input
          type="search"
          aria-label={t('search')}
          placeholder={t('search')}
          value={search}
          onChange={(e) => {
            setSearch(e.target.value);
            reset();
          }}
        />
        {groups.length > 1 && groups.length <= pageSize && (
          <select
            aria-label={t('allGroups')}
            value={group}
            title={group}
            onChange={(e) => {
              setGroup(e.target.value);
              reset();
            }}
          >
            <option value="">{t('allGroups')}</option>
            {groups.map((g) => (
              <option key={g} value={g} title={g}>
                {groupLabel(g)}
              </option>
            ))}
          </select>
        )}
        <select
          aria-label={t('type')}
          value={type}
          onChange={(e) => {
            setType(e.target.value);
            reset();
          }}
        >
          <option value="">{t('allTypes')}</option>
          {types.map((item) => (
            <option key={item} value={item}>
              {typeText(item)}
            </option>
          ))}
        </select>
        <select
          aria-label={t('origin')}
          value={source}
          onChange={(e) => {
            setSource(e.target.value as RuleSource);
            reset();
          }}
        >
          <option value="all">{t('allSources')}</option>
          <option value="inherited">{t('inherited')}</option>
          <option value="custom">{t('custom')}</option>
        </select>
      </div>
      <div className={styles.toolbar}>
        <label>
          <input
            type="checkbox"
            checked={all}
            ref={(el) => {
              if (el) el.indeterminate = count > 0 && !all;
            }}
            disabled={!matches.length}
            onChange={() => choose(new Set(all ? [] : matches.map((p) => p.key)))}
          />
          {t('selectMatches', { count: matches.length })}
        </label>
        <span aria-live="polite">{t('selected', { count })}</span>
        {pages > 1 && (
          <nav>
            <button
              type="button"
              className={styles.icon}
              disabled={current === 0}
              onClick={() => setPage(current - 1)}
              aria-label={t('previous')}
            >
              <ChevronLeft />
            </button>
            {current + 1} / {pages}
            <button
              type="button"
              className={styles.icon}
              disabled={current + 1 === pages}
              onClick={() => setPage(current + 1)}
              aria-label={t('next')}
            >
              <ChevronRight />
            </button>
          </nav>
        )}
      </div>
      <div className={styles.grid} key={JSON.stringify([search, type, source, group, current])}>
        <table>
          <thead>
            <tr>
              <th>{t('point')}</th>
              <th>{t('address')}</th>
              <th>{t('type')}</th>
              <th>{t('activeRule')}</th>
              <th>{t('origin')}</th>
            </tr>
          </thead>
          <tbody>
            {visible.map((p) => {
              const address = [p.address, p.group].filter(Boolean).join(' · ');
              const rule = summary(p);
              return (
                <tr key={p.key} data-checked={selected.has(p.key)} onClick={() => toggle(p.key)}>
                  <td title={p.label}>
                    <input
                      aria-label={p.label}
                      type="checkbox"
                      checked={selected.has(p.key)}
                      onClick={(e) => e.stopPropagation()}
                      onChange={() => toggle(p.key)}
                    />
                    {p.label}
                  </td>
                  <td title={address}>
                    {p.address?.startsWith('opcua:') && p.group ? p.group.split(' / ').at(-1) : address || '—'}
                  </td>
                  <td>{[typeText(p.type), p.unit].filter(Boolean).join(' · ')}</td>
                  <td title={rule}>{rule}</td>
                  <td>{custom(p.key) ? t('custom') : t('inherited')}</td>
                </tr>
              );
            })}
            {!matches.length && (
              <tr>
                <td colSpan={5} className={styles.empty}>
                  {t('noMatch')}
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
      <RuleFields
        label={t('mode')}
        policy={policy}
        units={outputUnits(defaultOutput, chosen)}
        setPolicy={setDraft}
        disabled={!count}
      />
      {issue && (
        <div className={styles.error} role="alert">
          {t(issue)}
        </div>
      )}
      <footer className={styles.actions}>
        {chosen.some((p) => custom(p.key)) && (
          <button type="button" className={styles.link} onClick={() => apply()}>
            {t('restore')}
          </button>
        )}
        <button type="button" className={styles.action} onClick={onClose}>
          {t('cancel')}
        </button>
        <button
          type="button"
          disabled={!count || !!issue || !policy}
          className={styles.primary}
          onClick={() => apply(policy)}
        >
          {t('apply', { count })}
        </button>
      </footer>
    </dialog>
  );
}

function PolicyFields({
  policy,
  unit,
  setPolicy,
}: {
  policy: OutputPolicy;
  unit?: string;
  setPolicy: (policy: OutputPolicy) => void;
}) {
  const t = useTranslate('PointOutput');
  const numeric = (key: 'low' | 'high' | 'threshold' | 'maxSilenceMs' | 'windowMs', suffix?: string) => {
    const time = key === 'maxSilenceMs' || key === 'windowMs';
    const value = policy[key];
    return (
      <label>
        {t(key)}
        {suffix && ' (' + suffix + ')'}
        <input
          type="number"
          step={time ? 0.001 : 'any'}
          min={key === 'windowMs' ? 1 : time || key === 'threshold' ? 0 : undefined}
          max={time ? maxOutputSeconds : key === 'threshold' && policy.deadband === 'percent' ? 100 : undefined}
          value={value === undefined ? '' : time ? value / 1000 : value}
          placeholder={key === 'maxSilenceMs' ? t('off') : undefined}
          onChange={(e) => {
            const n = e.target.valueAsNumber;
            setPolicy({ ...policy, [key]: !Number.isFinite(n) ? undefined : time ? Math.round(n * 1000) : n });
          }}
        />
      </label>
    );
  };
  return (
    <>
      {policy.mode === 'change' && (
        <>
          <label>
            {t('deadband')}
            <select
              value={policy.deadband ?? ''}
              onChange={(e) => {
                const deadband = e.target.value as OutputPolicy['deadband'];
                setPolicy({ mode: 'change', maxSilenceMs: policy.maxSilenceMs, ...(deadband && { deadband }) });
              }}
            >
              <option value="">{t('none')}</option>
              <option value="absolute">{t('absolute')}</option>
              <option value="percent">{t('percent')}</option>
            </select>
          </label>
          {policy.deadband && numeric('threshold', policy.deadband === 'percent' ? '%' : unit)}
          {policy.deadband === 'percent' && (
            <>
              {numeric('low', unit)}
              {numeric('high', unit)}
            </>
          )}
          {numeric('maxSilenceMs')}
        </>
      )}
      {policy.mode === 'window' && (
        <>
          {numeric('windowMs')}
          <label>
            {t('aggregation')}
            <select
              value={policy.aggregation}
              onChange={(e) => setPolicy({ ...policy, aggregation: e.target.value as OutputPolicy['aggregation'] })}
            >
              {aggregations.map((item) => (
                <option key={item} value={item}>
                  {t(item)}
                </option>
              ))}
            </select>
          </label>
        </>
      )}
    </>
  );
}

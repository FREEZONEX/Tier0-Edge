import { useId, useRef, useState } from 'react';
import { Help } from '@carbon/icons-react';
import type { AlarmRule, runtimeAlarmKinds } from '@/apis/core-api/fleet-alarms';
import { SeverityOptions } from './AlarmOptions';
import { useTranslate } from '@/hooks';
import styles from './FleetAlarms.module.scss';

const MAX_DURATION_SECONDS = 86_400;
const MAX_FAILURES = 32;
const SECOND_MS = 1000;
const DECIMAL = /^[+-]?(?:\d+\.?\d*|\.\d+)(?:e[+-]?\d+)?$/i;

const numberFields = {
  delayMs: 'delay',
  recoveryMs: 'recovery',
  failCount: 'failCount',
} as const;
type NumericKey = keyof typeof numberFields;
type ManagedRule = AlarmRule & { kind: (typeof runtimeAlarmKinds)[number] };

type RuleDraft = Record<NumericKey, string> & Pick<AlarmRule, 'severity'>;
const toDraft = (rule: ManagedRule): RuleDraft => ({
  severity: rule.severity,
  delayMs: String((rule.delayMs ?? 0) / SECOND_MS),
  recoveryMs: rule.id && rule.recoveryMs ? String(rule.recoveryMs / SECOND_MS) : '',
  failCount: String(Math.max(1, rule.failCount ?? 0)),
});

function editedRule(rule: ManagedRule, draft: RuleDraft, trigger: 'delayMs' | 'failCount'): AlarmRule | string {
  const input = draft[trigger].trim();
  if (!input) return trigger === 'failCount' ? 'invalidCount' : 'invalidDuration';

  const value = Number(input);
  if (!DECIMAL.test(input) || !Number.isFinite(value)) return 'invalidNumber';
  const next = { ...rule, enabled: true, severity: draft.severity };
  if (trigger === 'failCount') {
    if (!Number.isInteger(value) || value < 1 || value > MAX_FAILURES) return 'invalidCount';
    return { ...next, failCount: value };
  }
  const recoveryInput = draft.recoveryMs.trim();
  const recovery = Number(recoveryInput);
  if (recoveryInput && (!DECIMAL.test(recoveryInput) || !Number.isFinite(recovery))) return 'invalidNumber';
  if (value < 0 || value > MAX_DURATION_SECONDS || recovery < 0 || recovery > MAX_DURATION_SECONDS) {
    return 'invalidDuration';
  }
  return { ...next, delayMs: Math.round(value * SECOND_MS), recoveryMs: Math.round(recovery * SECOND_MS) };
}

export default function FleetAlarmRule({
  rule,
  note,
  statusNote,
  readOnly,
  stale,
  onApply,
  onRebind,
}: {
  rule: ManagedRule;
  note?: string;
  statusNote?: string;
  readOnly?: boolean;
  stale?: boolean;
  onApply: (value: AlarmRule) => Promise<void>;
  onRebind?: () => Promise<void>;
}) {
  const t = useTranslate('fleet.alarm');
  const [draft, setDraft] = useState(() => toDraft(rule));
  const common = useTranslate('common');
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string>();
  const committing = useRef(false);
  const feedbackId = useId();
  const [helpOpen, setHelpOpen] = useState(false);
  const name = t(rule.kind);

  const trigger = rule.kind === 'sourceWatch' ? 'delayMs' : 'failCount';

  const preview = !stale ? editedRule(rule, draft, trigger) : undefined;
  const invalid = typeof preview === 'string' ? preview : undefined;
  const feedback = error ?? invalid;
  const patch = (changes: Partial<RuleDraft>) => {
    setError(undefined);
    setDraft((current) => ({ ...current, ...changes }));
  };
  const apply = async (enabled: boolean, pending = draft) => {
    if (readOnly || committing.current) return;
    const next = stale && !enabled ? rule : editedRule(rule, pending, trigger);
    if (typeof next === 'string') {
      setError(next);
      return;
    }
    if (stale && enabled) return;
    committing.current = true;
    setSaving(true);
    try {
      await onApply({ ...next, enabled });
    } catch {
      setError('applyFailed');
    } finally {
      committing.current = false;
      setSaving(false);
    }
  };

  const disabled = saving || readOnly || stale;
  const input = (key: NumericKey) => {
    const failures = key === 'failCount';
    const value = draft[key].trim();
    const invalidField =
      !!invalid &&
      (failures ||
        (!value && key === 'delayMs') ||
        (!!value && (!DECIMAL.test(value) || Number(value) < 0 || Number(value) > MAX_DURATION_SECONDS)));
    return (
      <label className={styles['form-field']}>
        {t(numberFields[key])}
        <span className={styles.unitInput}>
          <input
            type={failures ? 'number' : 'text'}
            inputMode={failures ? 'numeric' : 'decimal'}
            min={failures ? 1 : undefined}
            max={failures ? MAX_FAILURES : undefined}
            placeholder={key === 'recoveryMs' ? '0' : undefined}
            aria-invalid={invalidField}
            aria-describedby={invalidField ? feedbackId : undefined}
            value={draft[key]}
            disabled={disabled}
            onChange={(event) => patch({ [key]: event.target.value })}
          />
        </span>
      </label>
    );
  };
  const saved = toDraft(rule);
  const dirty = (Object.keys(saved) as (keyof RuleDraft)[]).some((key) => saved[key] !== draft[key]);
  return (
    <form
      className={styles.runtimeEditor}
      aria-label={name}
      noValidate
      aria-busy={saving}
      onSubmit={(event) => {
        event.preventDefault();
        if (!stale && !invalid && (!rule.id || dirty)) void apply(!rule.id || rule.enabled);
      }}
    >
      <header>
        <div>
          <h3>{name}</h3>
          <button
            className={styles.ruleHelp}
            type="button"
            aria-label={t(`${rule.kind}Help`)}
            aria-expanded={helpOpen}
            onClick={() => setHelpOpen(!helpOpen)}
          >
            <Help size={16} aria-hidden />
          </button>
          {note && <small>{note}</small>}
        </div>
        {!!rule.id && (
          <label className={styles.toggle}>
            {t(stale ? 'needsBinding' : rule.enabled ? 'ruleOn' : 'ruleOff')}
            <input
              type="checkbox"
              role="switch"
              aria-label={name + ' ' + common('enable')}
              checked={rule.enabled}
              disabled={saving || readOnly || dirty || !!(stale && !rule.enabled)}
              onChange={(e) => void apply(e.target.checked, saved)}
            />
          </label>
        )}
      </header>
      {helpOpen && <div className={styles.muted}>{t(`${rule.kind}Help`)}</div>}
      {stale && (
        <div role="status" className={styles.alarmNotice}>
          {t('needsBindingHelp')}
          {onRebind && !readOnly && (
            <button
              type="button"
              disabled={saving}
              onClick={async () => {
                setSaving(true);
                setError(undefined);
                try {
                  await onRebind();
                } catch {
                  setError('applyFailed');
                } finally {
                  setSaving(false);
                }
              }}
            >
              {t('rebind')}
            </button>
          )}
        </div>
      )}
      <div className={styles.runtimeFields}>
        {input(trigger)}
        {trigger === 'delayMs' && input('recoveryMs')}
        <div className={styles['form-field']}>
          <span>{t('severity')}</span>
          <SeverityOptions value={draft.severity} disabled={disabled} onChange={(severity) => patch({ severity })} />
        </div>
      </div>
      {feedback && (
        <div role="alert" className={styles.alarmNotice} id={feedbackId}>
          {t(feedback)}
        </div>
      )}
      {statusNote && !stale && <small>{statusNote}</small>}
      {!stale && !readOnly && (
        <div className={styles.actions}>
          {dirty && (
            <button
              type="button"
              disabled={saving}
              onClick={() => {
                setDraft(saved);
                setError(undefined);
              }}
            >
              {common('reset')}
            </button>
          )}
          <button type="submit" className={styles.primary} disabled={saving || !!invalid || (!!rule.id && !dirty)}>
            {rule.id || statusNote ? common('save') : t('saveEnable')}
          </button>
        </div>
      )}
    </form>
  );
}

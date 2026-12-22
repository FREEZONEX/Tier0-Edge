import { useEffect, useId, useRef, useState } from 'react';
import { isEqual } from 'lodash-es';
import { createPortal } from 'react-dom';
import AlarmOptions, { SeverityOptions } from './AlarmOptions';
import { Alert, Button, Switch, Tag, Typography } from 'antd';
import { Help } from '@carbon/icons-react';
import {
  alarmKindLabelKey,
  alarmRequiresInterval,
  type AlarmRecipients,
  type AlarmRule,
  type AlarmScalar,
  type AlarmSeverity,
  type dataAlarmKinds,
} from '@/apis/core-api/fleet-alarms';
import { getFleetConnection } from '@/apis/core-api/fleet-connection';
import RecipientSelector, { recipientSubjects, selectedAlarmRecipients } from '@/components/notification-recipients';
import { canSendToConnector } from '@/apis/core-api/connector';
import { useBaseStore } from '@/stores/base';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import { alarmRateUnit, alarmStateFits, displayAlarmScalar, useAlarmRead, type AlarmStateField } from './alarm-targets';
import AlarmTrend from './AlarmTrend';
import ConnectorMessage from './connector-message';
import { invalidMessage, withConnectorMessage } from './connector-message/template';
import { alarmCondition, recoveryCondition, timeoutTooShort } from './alarm-preview';
import styles from './FleetAlarms.module.scss';

type DataAlarmKind = (typeof dataAlarmKinds)[number];
type NumericField = 'high' | 'low' | 'duration' | 'deadband' | 'recovery' | 'rateLimit' | 'frequencyTolerancePercent';
type Draft = Record<NumericField, string> & {
  mode: 'high' | 'low' | 'both';
  enabled: boolean;
  stateValue?: AlarmScalar;
  severity: AlarmSeverity;
  sourceId?: string;
};
export type PointDrafts = Map<string, { draft: Draft; recipients?: AlarmRecipients }>;
type Feedback = { message: string; field?: NumericField | 'stateValue'; request?: true; conflict?: true };

const SECOND_MS = 1000;
const MAX_DURATION_SECONDS = 86_400;
const MAX_FREQUENCY_TOLERANCE_PERCENT = 100;
const DECIMAL = /^[+-]?(?:\d+\.?\d*|\.\d+)(?:e[+-]?\d+)?$/i;
const compactFields: Partial<Record<AlarmRule['kind'], { field: NumericField; help: string }>> = {
  quality: { field: 'duration', help: 'qualityDurationHelp' },
  missing: { field: 'duration', help: 'missingTimeoutHelp' },
  stale: { field: 'duration', help: 'staleAgeHelp' },
  flat: { field: 'duration', help: 'flatDurationHelp' },
  frequency: { field: 'frequencyTolerancePercent', help: 'frequencyToleranceHelp' },
};

function ruleDraft(rule: AlarmRule): Draft {
  const duration =
    rule.kind === 'missing' && rule.enabled && !rule.delayMs ? (rule.expectedIntervalMs ?? 0) * 3 : (rule.delayMs ?? 0);
  const showDuration = duration > 0 || ['quality', 'threshold', 'state', 'rate'].includes(rule.kind);
  return {
    mode: rule.low == null ? 'high' : rule.high == null ? 'low' : 'both',
    enabled: !rule.id || rule.enabled,
    high: rule.high?.toString() ?? '',
    low: rule.low?.toString() ?? '',
    duration: showDuration ? String(duration / SECOND_MS) : '',
    deadband: rule.hysteresis ? String(rule.hysteresis) : '',
    recovery: rule.recoveryMs ? String(rule.recoveryMs / SECOND_MS) : '',
    rateLimit: rule.rateLimit?.toString() ?? '',
    frequencyTolerancePercent: rule.frequencyTolerancePercent?.toString() ?? '',
    stateValue: rule.stateValue,
    severity: rule.severity,
    sourceId: rule.kind === 'missing' ? rule.binding.sourceId : undefined,
  };
}

function numberOrBlank(input: string) {
  const text = input.trim();
  if (!text) return undefined;
  const value = Number(text);
  return DECIMAL.test(text) && Number.isFinite(value) ? value : Number.NaN;
}

function withThreshold(rule: AlarmRule, draft: Draft): AlarmRule | Feedback {
  const high = draft.mode === 'low' ? undefined : numberOrBlank(draft.high);
  const low = draft.mode === 'high' ? undefined : numberOrBlank(draft.low);
  if (Number.isNaN(high)) return { message: 'invalidNumber', field: 'high' };
  if (Number.isNaN(low)) return { message: 'invalidNumber', field: 'low' };
  if (draft.mode !== 'high' && low === undefined) return { message: 'enterLow', field: 'low' };
  if (draft.mode !== 'low' && high === undefined) return { message: 'enterHigh', field: 'high' };
  const hysteresis = numberOrBlank(draft.deadband) ?? 0;
  if (!Number.isFinite(hysteresis) || hysteresis < 0) return { message: 'invalidHysteresis', field: 'deadband' };
  const recovery = numberOrBlank(draft.recovery) ?? 0;
  if (!Number.isFinite(recovery) || recovery < 0 || recovery > MAX_DURATION_SECONDS) {
    return { message: 'invalidDuration', field: 'recovery' };
  }
  if (high !== undefined && low !== undefined && low >= high) {
    return { message: 'invalidLimits', field: 'low' };
  }
  if (
    (high !== undefined && !Number.isFinite(high - hysteresis)) ||
    (low !== undefined && !Number.isFinite(low + hysteresis)) ||
    (high !== undefined && low !== undefined && low + hysteresis > high - hysteresis)
  ) {
    return { message: 'invalidRecoveryRange', field: 'deadband' };
  }
  return { ...rule, enabled: true, high, low, hysteresis, recoveryMs: Math.round(recovery * SECOND_MS) };
}

function withState(rule: AlarmRule, draft: Draft, field: AlarmStateField | undefined): AlarmRule | Feedback {
  const input = draft.stateValue;
  if (input === undefined || (input === '' && !field?.choices)) {
    return { message: 'stateRequired', field: 'stateValue' };
  }
  if (field?.choices) {
    if (alarmStateFits(input, field)) return { ...rule, enabled: true, stateValue: input };
  } else if (field?.type === 'integer') {
    const text = String(input).trim();
    const value = Number(text);
    if (/^[+-]?\d+$/.test(text) && alarmStateFits(value, field)) return { ...rule, enabled: true, stateValue: value };
    return { message: 'invalidStateInteger', field: 'stateValue' };
  } else if (field?.type === 'string' && typeof input === 'string') {
    if (!alarmStateFits(input, field)) return { message: 'invalidStateText', field: 'stateValue' };
    return { ...rule, enabled: true, stateValue: input };
  }
  return { message: 'invalidStateValue', field: 'stateValue' };
}

function withRate(rule: AlarmRule, draft: Draft): AlarmRule | Feedback {
  const rateLimit = numberOrBlank(draft.rateLimit);
  if (rateLimit === undefined) {
    return { message: 'rateRequired', field: 'rateLimit' };
  }
  if (Number.isNaN(rateLimit) || rateLimit <= 0) return { message: 'invalidRate', field: 'rateLimit' };
  return { ...rule, enabled: true, rateLimit };
}

function updatedRule(
  rule: AlarmRule,
  draft: Draft,
  stateField?: AlarmStateField,
  intervalMs?: number
): AlarmRule | Feedback {
  if (rule.kind === 'frequency') {
    const tolerance = numberOrBlank(draft.frequencyTolerancePercent);
    if (tolerance === undefined) return { message: 'invalidFrequencyTolerance', field: 'frequencyTolerancePercent' };
    if (!Number.isFinite(tolerance) || tolerance < 0 || tolerance > MAX_FREQUENCY_TOLERANCE_PERCENT) {
      return { message: 'invalidFrequencyTolerance', field: 'frequencyTolerancePercent' };
    }
    return {
      ...rule,
      enabled: true,
      severity: draft.severity,
      expectedIntervalMs: intervalMs,
      frequencyTolerancePercent: tolerance,
    };
  }
  const duration = numberOrBlank(draft.duration);
  if (duration === undefined) {
    return { message: 'invalidPositiveDuration', field: 'duration' };
  }
  if (Number.isNaN(duration)) return { message: 'invalidNumber', field: 'duration' };
  if (duration < 0 || duration > MAX_DURATION_SECONDS) return { message: 'invalidDuration', field: 'duration' };

  let next: AlarmRule | Feedback = { ...rule, enabled: true };
  if (rule.kind === 'threshold') next = withThreshold(rule, draft);
  if (rule.kind === 'state') next = withState(rule, draft, stateField);
  if (rule.kind === 'rate') next = withRate(rule, draft);
  if ('message' in next || !next.enabled) return next;

  const delayMs = Math.round(duration * SECOND_MS);
  if (duration > 0 && delayMs === 0) return { message: 'invalidPositiveDuration', field: 'duration' };
  if (rule.kind === 'missing' && timeoutTooShort(delayMs, intervalMs))
    return { message: 'shortTimeout', field: 'duration' };
  if ((rule.kind === 'stale' || rule.kind === 'flat') && delayMs === 0) {
    return { message: 'invalidPositiveDuration', field: 'duration' };
  }
  return {
    ...next,
    severity: draft.severity,
    delayMs,
    ...(alarmRequiresInterval(rule.kind) ? { expectedIntervalMs: intervalMs } : {}),
    ...(rule.kind === 'missing' ? { binding: { ...rule.binding, sourceId: draft.sourceId } } : {}),
  };
}

export default function FleetAlarmDataRule({
  kind,
  rule,
  stateField,
  sourceOptions,
  intervalMs,
  readOnly,
  stale,
  onApply,
  onRebind,
  onRefresh,
  title,
  displayUnit,
  samplingMs,
  statusNote,
  drafts,
  draftId,
  workspace,
  actionSlot,
  settingsOpen,
  onToggleSettings,
}: {
  kind: DataAlarmKind;
  rule: AlarmRule;
  stateField?: AlarmStateField;
  sourceOptions?: { value: string; label: string }[];
  intervalMs?: number;
  readOnly?: boolean;
  stale?: boolean;
  onApply: (value: AlarmRule) => Promise<void>;
  onRebind?: () => Promise<void>;
  onRefresh?: () => void;
  title?: string;
  displayUnit?: string;
  samplingMs?: number;
  statusNote?: string;
  drafts: PointDrafts;
  draftId: string;
  workspace?: boolean;
  actionSlot?: HTMLDivElement | null;
  settingsOpen: boolean;
  onToggleSettings: () => void;
}) {
  const t = useTranslate('fleet.alarm');
  const common = useTranslate('common');
  const id = useId();
  const feedbackId = `${id}-feedback`;
  const savedDraft = ruleDraft(rule);
  const cached = drafts.get(draftId);
  const canSend = useBaseStore(canSendToConnector);
  const recipientsLocked = !canSend && !!rule.recipients?.connectorIds?.length;
  const [draft, setDraft] = useState(() => cached?.draft ?? savedDraft);
  const [recipients, setRecipients] = useState<AlarmRecipients | undefined>(
    cached ? cached.recipients : rule.recipients
  );
  const dirty = !isEqual(draft, savedDraft) || !isEqual(recipients, rule.recipients);
  useEffect(() => {
    if (!settingsOpen || readOnly) return;
    if (dirty) drafts.set(draftId, { draft, recipients });
    else drafts.delete(draftId);
  }, [settingsOpen, readOnly, dirty, draftId, drafts, draft, recipients]);
  const connection = useAlarmRead(settingsOpen ? getFleetConnection : undefined);
  const [feedback, setFeedback] = useState<Feedback>();
  const [saving, setSaving] = useState(false);
  const inFlight = useRef(false);
  const threshold = kind === 'threshold';
  const missing = kind === 'missing';
  const compactField = compactFields[kind];
  const unknownInterval = alarmRequiresInterval(kind) && !intervalMs;
  const blocked = stale || unknownInterval;
  const showSource = missing && Boolean(sourceOptions?.length || draft.sourceId);
  const canAct = !readOnly && !saving && !feedback?.conflict;
  const hasConnectors = recipients?.mode === 'custom' && !!recipients.connectorIds?.length;
  const invalidTemplate = hasConnectors && invalidMessage(recipients);

  const publish = async (action: () => Promise<void>) => {
    if (!canAct || inFlight.current) return;
    inFlight.current = true;
    setSaving(true);
    setFeedback(undefined);
    try {
      await action();
    } catch (error) {
      const failure = error as { code?: number; error?: { code?: string } };
      const conflict = failure?.code === 409 || ['CONFLICT', 'VERSION_CONFLICT'].includes(failure?.error?.code ?? '');
      setFeedback(conflict ? { message: 'applyConflict', conflict: true } : { message: 'applyFailed', request: true });
    } finally {
      inFlight.current = false;
      setSaving(false);
    }
  };

  const timing = ['quality', 'threshold', 'state', 'rate'].includes(kind);
  const next = updatedRule(rule, draft, stateField, intervalMs);
  const invalid =
    'message' in next
      ? next
      : recipients?.mode === 'custom' && !recipientSubjects(recipients).length
        ? { message: 'chooseRecipients', field: undefined }
        : undefined;
  const issue = feedback ?? invalid;
  const apply = () => {
    if (!canAct || blocked || invalid || invalidTemplate || 'message' in next) return;
    void publish(() =>
      onApply({
        ...next,
        enabled: draft.enabled,
        recipients: recipients?.mode === 'inherit' ? { mode: 'inherit' } : recipients,
      })
    );
  };
  const close = () => {
    drafts.delete(draftId);
    setDraft(savedDraft);
    setRecipients(rule.recipients);
    setFeedback(undefined);
    if (!workspace) onToggleSettings();
  };
  const help = (key: string) => {
    const description = t(key);
    return (
      <HelpTooltip
        title={description}
        placement="top"
        trigger={['hover', 'focus']}
        icon={<Help tabIndex={0} aria-label={description} />}
      />
    );
  };

  const unit = rule.binding.unit?.trim() || displayUnit || '';
  const secondsUnit = t('secondsUnit');
  const edit = (change: Partial<Draft>) => {
    setDraft((current) => ({ ...current, ...change }));
    setFeedback(undefined);
  };
  const fieldLabel = (inputId: string, label: string, helpKey?: string) => (
    <div className={styles['data-rule-field-label']}>
      <label htmlFor={inputId}>{t(label)}</label>
      {helpKey && help(helpKey)}
    </div>
  );

  const input = (field: NumericField, label?: string, helpKey?: string) => {
    const inputId = `${id}-${field}`;
    const fieldUnit =
      field === 'duration' || field === 'recovery'
        ? secondsUnit
        : field === 'rateLimit'
          ? alarmRateUnit(unit, secondsUnit)
          : field === 'frequencyTolerancePercent'
            ? '%'
            : unit;
    const unitId = `${inputId}-unit`;
    const description = [fieldUnit && unitId, issue && feedbackId].filter(Boolean).join(' ');
    return (
      <div className={styles['data-rule-field']}>
        {label && fieldLabel(inputId, label, helpKey)}
        <div className={styles.unitInput}>
          <input
            id={inputId}

            aria-label={label ? undefined : t('sustainShort')}
            value={draft[field]}
            placeholder={field === 'deadband' || field === 'recovery' ? '0' : undefined}
            inputMode="decimal"
            disabled={readOnly || blocked}
            readOnly={saving || feedback?.conflict}
            aria-invalid={issue?.field === field && !!draft[field]}
            aria-describedby={description || undefined}
            onChange={(event) => edit({ [field]: event.target.value })}
          />
          {fieldUnit && (
            <span id={unitId} className={styles['data-rule-unit']} title={fieldUnit}>
              {fieldUnit}
            </span>
          )}
        </div>
      </div>
    );
  };

  const stateInput = () => {
    const field = 'stateValue';
    const inputId = `${id}-${field}`;
    const invalid = issue?.field === field;
    const props = {
      id: inputId,
      className: styles.select,
      'aria-invalid': invalid,
      'aria-describedby': issue ? feedbackId : undefined,
    };
    const choices = stateField?.choices;
    const options = choices?.map((value) => ({ label: displayAlarmScalar(value), value: JSON.stringify(value) }));
    return (
      <div className={styles['data-rule-field']}>
        {fieldLabel(inputId, 'stateValue', 'stateValueHelp')}
        {options ? (
          <select
            {...props}
            disabled={!canAct || blocked}
            value={draft.stateValue === undefined ? '' : JSON.stringify(draft.stateValue)}
            onChange={(e) => edit({ stateValue: choices?.find((choice) => JSON.stringify(choice) === e.target.value) })}
          >
            <option value="">—</option>
            {options.map((o) => (
              <option key={o.value} value={o.value}>
                {o.label}
              </option>
            ))}
          </select>
        ) : (
          <input
            {...props}
            value={draft.stateValue === undefined ? '' : String(draft.stateValue)}
            inputMode={stateField?.type === 'integer' ? 'decimal' : 'text'}
            disabled={readOnly || blocked}
            readOnly={saving || feedback?.conflict}
            onChange={(event) => edit({ stateValue: event.target.value || undefined })}
          />
        )}
      </div>
    );
  };

  const name = t(kind === 'quality' ? 'recordQuality' : alarmKindLabelKey(kind));
  const inherit = t('noLocalRecipients');
  const audience = (selection?: AlarmRecipients) =>
    selection?.mode === 'custom'
      ? t(selection.connectorIds?.length ? 'connectorAudienceCount' : 'audienceCount', {
          users: selection.userIds?.length ?? 0,
          groups: selection.groupIds?.length ?? 0,
          connectors: selection.connectorIds?.length ?? 0,
        })
      : inherit;
  const warning = stale ? 'needsBindingHelp' : unknownInterval ? 'intervalUnknown' : undefined;
  const toggle = (enabled: boolean) => {
    if (!enabled) {
      void publish(() => onApply({ ...rule, enabled: false }));
      return;
    }
    const restored = updatedRule(rule, savedDraft, stateField, intervalMs);
    if ('message' in restored) {
      onToggleSettings();
      return;
    }
    void publish(() => onApply(restored));
  };
  const feedbackView = feedback && (
    <Alert
      id={feedbackId}
      type="error"
      message={t(feedback.message)}
      action={
        feedback?.conflict && (
          <Button
            onClick={() => {
              if (settingsOpen) close();
              else setFeedback(undefined);
              onRefresh?.();
            }}
          >
            {t('refresh')}
          </Button>
        )
      }
    />
  );
  const actions = (
    <div className={styles.actions}>
      {dirty && <small>{t('unsaved')}</small>}
      {(!workspace || (!readOnly && !blocked)) && (
        <button type="button" disabled={saving || (workspace && !dirty) || feedback?.conflict} onClick={close}>
          {common(workspace ? 'reset' : 'cancel')}
        </button>
      )}
      {!readOnly && !blocked && (
        <button
          type="button"
          className={styles.primary}
          aria-busy={saving}
          disabled={!canAct || !!invalid || invalidTemplate || (!!rule.id && !dirty)}
          onClick={apply}
        >
          {rule.id || statusNote ? common('save') : t('saveEnable')}
        </button>
      )}
    </div>
  );
  return (
    <>
      {rule.id && (!workspace || blocked) && (
        <div className={styles['data-rule-row']}>
          <div>
            <strong>{title ? title + ' · ' + name : name}</strong>
            <div>{alarmCondition(rule, t, unit)}</div>
            <small className={styles.muted}>{audience(rule.recipients)}</small>
          </div>
          <Tag color={rule.severity === 'critical' ? 'error' : 'warning'}>{t(rule.severity)}</Tag>
          <Switch
            aria-label={[title, name, common('enable')].filter(Boolean).join(' ')}
            checked={rule.enabled}
            disabled={!canAct || !!(blocked && !rule.enabled)}
            loading={saving}
            onChange={toggle}
          />
          {!workspace && (
            <Button type="link" onClick={onToggleSettings}>
              {readOnly || blocked ? t('detail') : common('edit')}
            </Button>
          )}
          {warning && (
            <Alert
              className={styles.full}
              type="warning"
              message={t(warning)}
              action={
                onRebind &&
                !readOnly && (
                  <Button disabled={!canAct} onClick={() => void publish(onRebind)}>
                    {t('rebind')}
                  </Button>
                )
              }
            />
          )}
          {!settingsOpen && <div className={styles.full}>{feedbackView}</div>}
        </div>
      )}
      {settingsOpen && (
        <div className={styles.pointEditor}>
          {workspace && actionSlot ? createPortal(actions, actionSlot) : actions}
          <div className={styles.editorFields}>
            <div className={styles.editorBar}>
              <strong>{t('triggerCondition')}</strong>
              {workspace && rule.id && !blocked && (
                <label className={styles.toggle}>
                  {t(draft.enabled ? 'ruleOn' : 'ruleOff')}
                  <input
                    type="checkbox"
                    role="switch"
                    aria-label={name + ' ' + common('enable')}
                    checked={draft.enabled}
                    disabled={!canAct}
                    onChange={(e) => edit({ enabled: e.target.checked })}
                  />
                </label>
              )}
            </div>
            {threshold && (
              <AlarmOptions
                value={draft.mode}
                label={t('threshold')}
                disabled={!canAct || blocked}
                options={(['low', 'high', 'both'] as const).map((value) => ({ value, label: t('mode.' + value) }))}
                onChange={(mode) => edit({ mode })}
              />
            )}
            <div className={threshold ? styles.limitFields : styles.panel}>
              {threshold && draft.mode !== 'high' && input('low', 'lowLimit', 'lowHelp')}
              {threshold && draft.mode !== 'low' && input('high', 'highLimit', 'highHelp')}
              {kind === 'state' && stateInput()}
              {kind === 'rate' && input('rateLimit', 'rateLimit', 'rateLimitHelp')}
              {timing
                ? input('duration', 'triggerDelay', kind === 'quality' ? 'qualityDurationHelp' : 'matchDurationHelp')
                : compactField && input(compactField.field, alarmKindLabelKey(kind), compactField.help)}
            </div>
            {showSource && (
              <div className={styles['form-field']}>
                <span>
                  {t('relatedSource')} {help('relatedSourceHelp')}
                </span>
                <select
                  className={styles.select}
                  aria-label={t('relatedSource')}
                  value={draft.sourceId ?? ''}
                  disabled={!canAct || blocked}
                  onChange={(e) => edit({ sourceId: e.target.value || undefined })}
                >
                  <option value="">{t('independentSampling')}</option>
                  {sourceOptions?.map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </select>
              </div>
            )}

            {threshold && (
              <>
                <strong className={styles.divided}>{t('recoverySettings')}</strong>
                <div className={styles.limitFields}>
                  {input('deadband', 'hysteresis', 'deadbandHelp')}
                  {input('recovery', 'recoveryShort', 'recoveryDelayHelp')}
                </div>
              </>
            )}
            <strong className={styles.divided}>{t('delivery')}</strong>
            <SeverityOptions
              disabled={!canAct || blocked}
              value={draft.severity}
              onChange={(severity) => edit({ severity })}
            />
            <div className={styles['form-field']}>
              <span>{t('recipients')}</span>
              <select
                className={styles.select}
                aria-label={t('recipients')}
                value={recipients?.mode ?? 'inherit'}
                disabled={!canAct || blocked || recipientsLocked}
                onChange={(e) =>
                  setRecipients({ ...recipients, mode: e.target.value === 'custom' ? 'custom' : 'inherit' })
                }
              >
                <option value="inherit">{inherit}</option>
                <option value="custom">{t('customRecipients')}</option>
              </select>
              {recipients?.mode === 'custom' && (
                <RecipientSelector
                  includeConnectors={canSend}
                  disabled={!canAct || blocked || recipientsLocked}
                  value={recipientSubjects(recipients)}
                  onChange={(subjects) =>
                    setRecipients(
                      withConnectorMessage<AlarmRecipients>(
                        { mode: 'custom', ...selectedAlarmRecipients(subjects) },
                        recipients
                      )
                    )
                  }
                />
              )}
              {recipientsLocked && <Typography.Text type="secondary">{t('connectorAccessRequired')}</Typography.Text>}
            </div>
            {hasConnectors && (
              <ConnectorMessage
                disabled={!canAct || blocked || recipientsLocked}
                value={recipients}
                onChange={(template) => setRecipients(withConnectorMessage(recipients, template))}
              />
            )}

            {connection.data && connection.data.businessStatus !== 'available' && recipients?.mode !== 'custom' && (
              <Typography.Text type="secondary">{t('centerOffline')}</Typography.Text>
            )}
            {feedbackView}
          </div>
          <div className={styles.preview} role="region" aria-label={t('preview')}>
            <strong>{t(threshold ? 'trial' : 'preview')}</strong>
            {warning ? (
              <Alert type="warning" message={t(warning)} />
            ) : 'message' in next || invalid ? (
              <Typography.Text
                id={feedback ? undefined : feedbackId}
                type={invalid?.message === 'shortTimeout' ? 'danger' : 'secondary'}
              >
                {t(invalid?.message ?? 'invalidNumber', { seconds: (intervalMs ?? 0) / SECOND_MS })}
              </Typography.Text>
            ) : (
              <>
                <div className={styles.conditionLine}>
                  <span>{t('trigger')}</span>
                  <b>{alarmCondition(next, t, unit)}</b>
                </div>
                <div className={styles.conditionLine}>
                  <span>{t('recoverLabel')}</span>
                  <b>{recoveryCondition(next, t, unit)}</b>
                </div>
                {!workspace && !!samplingMs && (
                  <Typography.Text type="secondary">
                    {t('cadence', { seconds: samplingMs / SECOND_MS })}
                  </Typography.Text>
                )}
                {!threshold && (
                  <Typography.Text type="secondary">
                    {t(draft.severity)} · {audience(recipients)}
                  </Typography.Text>
                )}
              </>
            )}
            {threshold && !warning && (
              <AlarmTrend unit={unit} rule={'message' in next ? { ...rule, high: undefined, low: undefined } : next} />
            )}
          </div>
        </div>
      )}
    </>
  );
}

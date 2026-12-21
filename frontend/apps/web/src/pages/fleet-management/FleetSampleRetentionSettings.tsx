import { useCallback, useEffect, useId, useRef, useState } from 'react';
import { Alert, App, Button, InputNumber, Radio, Spin, Tooltip, Typography } from 'antd';
import {
  DEFAULT_FLEET_RETENTION_DAYS,
  MAX_FLEET_RETENTION_DAYS,
  getFleetSampleRetention,
  saveFleetSampleRetention,
  type FleetSampleRetentionConfig,
  type FleetSampleRetentionPolicy,
} from '@/apis/core-api/fleet-node-config';
import HelpTooltip from '@/components/help-tooltip';
import { Renew } from '@/components/lucide-icon/carbon';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import { formatTimestamp } from '@/utils';
import { useFleetSettingAutoSave } from './useFleetSettingAutoSave';
import styles from './FleetDataSettings.module.scss';

export default function FleetSampleRetentionSettings({
  disabled = false,
}: {
  disabled?: boolean;
}) {
  const t = useTranslate();
  const titleId = useId();
  const modeId = useId();
  const daysId = useId();
  const { message } = App.useApp();
  const canManage = useBaseStore(
    (state) =>
      state.systemInfo?.authEnable === false ||
      state.currentUserInfo?.superAdmin === true ||
      state.currentUserInfo?.resourceKeys?.includes('uns.manage') === true
  );
  const canDelete = useBaseStore(
    (state) =>
      state.systemInfo?.authEnable === false ||
      state.currentUserInfo?.superAdmin === true ||
      state.currentUserInfo?.resourceKeys?.includes('uns.delete') === true
  );
  const [mode, setMode] = useState<'disabled' | 'enabled'>();
  const [days, setDays] = useState<number | null>(DEFAULT_FLEET_RETENTION_DAYS);
  const [rawInvalid, setRawInvalid] = useState(false);
  const [edited, setEdited] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const generation = useRef(0);
  const rawInvalidRef = useRef(false);
  const savePolicy = useCallback(
    (config: FleetSampleRetentionPolicy, revision: number) => {
      if (config.mode === 'enabled' && !canDelete) return Promise.reject(new Error('Sample deletion is not permitted'));
      return saveFleetSampleRetention(config, revision);
    },
    [canDelete]
  );
  const {
    saved,
    saving,
    failed: saveFailed,
    reset,
    schedule,
    cancelPending,
  } = useFleetSettingAutoSave({
    enabled: canManage && !disabled,
    save: savePolicy,
    isSame: (config, value) =>
      config.mode === value.config.mode &&
      config.strategy === value.config.strategy &&
      config.maxAgeDays === value.config.maxAgeDays,
    onFailed: () => message.error(t('fleet.retention.saveFailed')),
  });
  const apply = useCallback((value: FleetSampleRetentionConfig) => {
    setMode(value.config.mode === 'preview' ? undefined : value.config.mode);
    setDays(value.config.maxAgeDays);
    rawInvalidRef.current = false;
    setRawInvalid(false);
    setEdited(false);
  }, []);
  const load = useCallback(() => {
    const request = ++generation.current;
    reset();
    void getFleetSampleRetention()
      .then(
        (value) => {
          if (request === generation.current) {
            reset(value);
            apply(value);
          }
        },
        () => {
          if (request === generation.current) {
            setError('fleet.retention.loadFailed');
          }
        }
      )
      .finally(() => {
        if (request === generation.current) setLoading(false);
      });
  }, [apply, reset]);
  const invalidate = useCallback(() => {
    generation.current++;
  }, []);
  useEffect(() => {
    load();
    return invalidate;
  }, [load, invalidate]);
  const refresh = () => {
    setLoading(true);
    setError('');
    load();
  };
  const showDays = mode === 'enabled';
  const legacyPreview = saved?.config.mode === 'preview';
  const nextDays = showDays ? days : (saved?.config.maxAgeDays ?? DEFAULT_FLEET_RETENTION_DAYS);
  const invalidDays =
    (showDays && rawInvalid) ||
    nextDays === null ||
    !Number.isInteger(nextDays) ||
    nextDays < 1 ||
    nextDays > MAX_FLEET_RETENTION_DAYS;
  const changed =
    saved && mode !== undefined && (invalidDays || mode !== saved.config.mode || nextDays !== saved.config.maxAgeDays);
  const editable = canManage && !disabled && !loading;
  const status =
    !changed &&
    !saving &&
    saved?.status &&
    'policyRevision' in saved.status &&
    saved.status.policyRevision === saved.revision
      ? saved.status
      : undefined;
  const failed = status?.supported === false || status?.reason === 'SAMPLE_RETENTION_SWEEP_FAILED';
  const schedulePolicy = (nextMode: 'disabled' | 'enabled', age: number | null, delayMs = 0) => {
    if (
      !saved ||
      !editable ||
      (nextMode === 'enabled' && !canDelete) ||
      age === null ||
      !Number.isInteger(age) ||
      age < 1 ||
      age > MAX_FLEET_RETENTION_DAYS
    ) {
      cancelPending();
      return;
    }
    schedule({ mode: nextMode, strategy: 'rows', maxAgeDays: age }, delayMs);
  };
  const changeDays = (value: number | null) => {
    setDays(value);
    setEdited(true);
    if (mode === 'enabled' && !rawInvalidRef.current) schedulePolicy(mode, value, 450);
    else cancelPending();
  };
  return (
    <section className={styles.section} aria-labelledby={titleId}>
      <div className={styles['section-header']}>
        <h3 id={titleId} className={styles.heading}>
          {t('fleet.retention.title')}
          <HelpTooltip title={t('fleet.retention.help')} />
        </h3>
        <Tooltip title={t('common.refresh')}>
          <Button
            type="text"
            size="small"
            aria-label={t('fleet.retention.refresh')}
            icon={<Renew size={16} />}
            disabled={saving || loading}
            onClick={refresh}
          />
        </Tooltip>
      </div>
      {(error || saveFailed) && <Alert type="error" showIcon message={t(error || 'fleet.retention.saveFailed')} />}
      <Spin spinning={loading}>
        {saved && (
          <div className={styles.controls}>
            <div className={styles.field}>
              <span id={modeId} className={styles['field-label']}>
                {t('fleet.retention.mode')}
              </span>
              <Radio.Group
                className={styles.choices}
                aria-labelledby={modeId}
                value={mode}
                disabled={!editable}
                onChange={(event) => {
                  const nextMode = event.target.value as 'disabled' | 'enabled';
                  setMode(nextMode);
                  setEdited(true);
                  schedulePolicy(
                    nextMode,
                    nextMode === 'enabled'
                      ? rawInvalidRef.current
                        ? null
                        : days
                      : (saved.config.maxAgeDays ?? DEFAULT_FLEET_RETENTION_DAYS)
                  );
                }}
                options={(['disabled', 'enabled'] as const).map((value) => ({
                  value,
                  label: t(`fleet.retention.${value}`),
                  disabled: value === 'enabled' && !canDelete,
                }))}
              />
            </div>
            {showDays && (
              <div className={styles.field}>
                <label htmlFor={daysId} className={styles['field-label']}>
                  {t('fleet.retention.ageDays')}
                </label>
                <InputNumber
                  id={daysId}
                  className={styles['number-field']}
                  min={1}
                  max={MAX_FLEET_RETENTION_DAYS}
                  precision={0}
                  changeOnBlur={false}
                  status={invalidDays ? 'error' : undefined}
                  aria-invalid={invalidDays}
                  aria-describedby={invalidDays ? `${daysId}-error` : undefined}
                  value={days}
                  disabled={!editable || !canDelete}
                  onChange={changeDays}
                  onInput={(text) => {
                    // InputNumber 的越界输入不触发 onChange，必须撤销之前的有效草稿。
                    const value = /^\d+$/.test(text) ? Number(text) : null;
                    const invalid = value === null || value < 1 || value > MAX_FLEET_RETENTION_DAYS;
                    rawInvalidRef.current = invalid;
                    setRawInvalid(invalid);
                    setEdited(true);
                    if (invalid) cancelPending();
                    else changeDays(value);
                  }}
                  onKeyDownCapture={(event) => {
                    if (event.key === 'Enter' && rawInvalidRef.current) {
                      event.preventDefault();
                      event.stopPropagation();
                    }
                  }}
                  onStep={(value) => {
                    rawInvalidRef.current = false;
                    setRawInvalid(false);
                    changeDays(value);
                  }}
                />
              </div>
            )}
          </div>
        )}
      </Spin>
      {saved && edited && (saving || (!changed && !saveFailed)) && (
        <Typography.Text type="secondary" className={styles.hint} role="status">
          {saving ? t('fleet.settings.saving') : t('UnsMeta.saved')}
        </Typography.Text>
      )}
      {legacyPreview && (
        <Typography.Text type="secondary" className={styles.hint}>
          {t('fleet.retention.legacyPreview')}
        </Typography.Text>
      )}
      {saved && showDays && (
        <Typography.Text type="secondary" className={styles.hint}>
          {t('fleet.retention.enabledHint')}
        </Typography.Text>
      )}
      {saved && invalidDays && (
        <Typography.Text type="danger" id={`${daysId}-error`}>
          {t('fleet.retention.daysRange')}
        </Typography.Text>
      )}
      {saved && canManage && !disabled && !canDelete && (
        <Typography.Text type="secondary" className={styles.hint}>
          {t('fleet.retention.deleteRequired')}
        </Typography.Text>
      )}
      {failed && <Alert type="warning" showIcon message={t('fleet.retention.cleanupFailed')} />}
      {!failed && !!status?.checkedAt && (
        <div className={styles.result} role="status">
          <Typography.Text strong>
            {status.more
              ? t('fleet.retention.scanning')
              : t('fleet.retention.cleanupResult', {
                  eligible: status.eligibleSamples,
                  deleted: status.deletedSamples,
                })}
          </Typography.Text>
          <Typography.Text type="secondary" className={styles.hint}>
            {t('fleet.retention.lastCheck', { time: formatTimestamp(status.checkedAt) })}
          </Typography.Text>
        </div>
      )}
      {!changed && !loading && saved && showDays && !status && (
        <Typography.Text type="secondary" className={styles.hint}>
          {t('fleet.retention.awaitingCheck')}
        </Typography.Text>
      )}
    </section>
  );
}

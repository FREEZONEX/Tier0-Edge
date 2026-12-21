import { useCallback, useEffect, useId, useRef, useState } from 'react';
import { Alert, App, Button, InputNumber, Spin, Tooltip, Typography } from 'antd';
import {
  DEFAULT_FLEET_UPLOAD_INTERVAL_MS,
  getFleetUploadPolicy,
  saveFleetUploadPolicy,
  type FleetUploadPolicy as UploadPolicy,
  type FleetUploadPolicyConfig,
} from '@/apis/core-api/fleet-node-config';
import HelpTooltip from '@/components/help-tooltip';
import { Renew } from '@/components/lucide-icon/carbon';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import { useFleetSettingAutoSave } from './useFleetSettingAutoSave';
import styles from './FleetDataSettings.module.scss';

export default function FleetUploadPolicy({
  disabled = false,
  onSaved,
}: {
  disabled?: boolean;
  onSaved?: (value: FleetUploadPolicyConfig) => void;
}) {
  const t = useTranslate();
  const { message } = App.useApp();
  const intervalId = useId();
  const canManage = useBaseStore(
    (state) =>
      state.systemInfo?.authEnable === false ||
      state.currentUserInfo?.superAdmin === true ||
      state.currentUserInfo?.resourceKeys?.includes('uns.manage') === true
  );
  const [seconds, setSeconds] = useState<number | null>(DEFAULT_FLEET_UPLOAD_INTERVAL_MS / 1000);
  const [loading, setLoading] = useState(true);
  const [edited, setEdited] = useState(false);
  const [error, setError] = useState('');
  const generation = useRef(0);
  const savePolicy = useCallback(
    (config: UploadPolicy, revision: number) => saveFleetUploadPolicy(config, revision),
    []
  );
  const isSame = useCallback(
    (config: UploadPolicy, value: FleetUploadPolicyConfig) =>
      config.mode === 'periodic' &&
      value.config.mode === 'periodic' &&
      config.flushIntervalMs === value.config.flushIntervalMs,
    []
  );
  const onFailed = useCallback(() => {
    message.error(t('fleet.upload.saveFailed'));
  }, [message, t]);
  const { saved, saving, failed, reset, schedule, cancelPending } = useFleetSettingAutoSave<
    UploadPolicy,
    FleetUploadPolicyConfig
  >({ enabled: canManage && !disabled && !loading, save: savePolicy, isSame, onSaved, onFailed });
  const load = useCallback(() => {
    const request = ++generation.current;
    cancelPending();
    setLoading(true);
    setError('');
    void getFleetUploadPolicy()
      .then(
        (value) => {
          if (request !== generation.current) return;
          reset(value);
          setEdited(false);
          setSeconds(
            (value.config.mode === 'periodic' ? value.config.flushIntervalMs : DEFAULT_FLEET_UPLOAD_INTERVAL_MS) / 1000
          );
        },
        () => {
          if (request === generation.current) {
            reset();
            setError('fleet.upload.loadFailed');
          }
        }
      )
      .finally(() => {
        if (request === generation.current) setLoading(false);
      });
  }, [cancelPending, reset]);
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
  const invalidInterval = seconds === null || !Number.isFinite(seconds) || seconds < 1 || seconds > 3600;
  const savedDraft =
    saved?.config.mode === 'periodic' &&
    seconds !== null &&
    Math.round(seconds * 1000) === saved.config.flushIntervalMs;
  const changeSeconds = (value: number | null) => {
    const invalid = value === null || !Number.isFinite(value) || value < 1 || value > 3600;
    if (value === seconds && !invalid) return;
    setSeconds(value);
    setEdited(true);
    setError('');
    if (!saved || disabled || !canManage || loading || invalid || value === null) {
      cancelPending();
      return;
    }
    schedule({ mode: 'periodic', flushIntervalMs: Math.round(value * 1000) }, 450);
  };
  const inputSeconds = (input: string) => {
    const raw = input.trim();
    const parsed = /^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:e[+-]?\d+)?$/i.test(raw) ? Number(raw) : NaN;
    // RC InputNumber can suppress onChange for unparsed input. Invalid text
    // must still replace the numeric draft and cancel its queued autosave.
    changeSeconds(Number.isFinite(parsed) ? parsed : null);
  };
  return (
    <section className={styles.section} aria-labelledby={`${intervalId}-title`}>
      <div className={styles['section-header']}>
        <h3 id={`${intervalId}-title`} className={styles.heading}>
          {t('fleet.upload.title')}
          <HelpTooltip title={t('fleet.upload.help')} />
        </h3>
        <Tooltip title={t('common.refresh')}>
          <Button
            type="text"
            size="small"
            aria-label={t('fleet.upload.refresh')}
            icon={<Renew size={16} />}
            disabled={saving || loading}
            onClick={refresh}
          />
        </Tooltip>
      </div>
      {error && <Alert type="error" showIcon message={t(error)} />}
      {failed && <Alert type="error" showIcon message={t('fleet.upload.saveFailed')} />}
      {saved?.config.mode === 'immediate' && (
        <Typography.Text type="secondary" className={styles.hint}>
          {t('fleet.upload.legacyImmediate')}
        </Typography.Text>
      )}
      <Spin spinning={loading}>
        {saved && (
          <div className={styles.controls}>
            <div className={styles.field}>
              <label className={styles['field-label']} htmlFor={intervalId}>
                {t('fleet.upload.intervalSeconds')}
              </label>
              <InputNumber
                id={intervalId}
                aria-label={t('fleet.upload.intervalSeconds')}
                aria-invalid={invalidInterval}
                aria-describedby={invalidInterval ? `${intervalId}-error` : undefined}
                status={invalidInterval ? 'error' : undefined}
                aria-valuemin={1}
                aria-valuemax={3600}
                precision={invalidInterval ? undefined : 3}
                formatter={(value, { userTyping, input }) => (userTyping ? input : String(value ?? ''))}
                step={1}
                value={seconds}
                disabled={disabled || !canManage || loading}
                onChange={changeSeconds}
                onInput={inputSeconds}
                className={styles['number-field']}
              />
            </div>
            {saving && (
              <Typography.Text type="secondary" className={styles.hint} role="status" aria-live="polite">
                <Spin size="small" /> {t('fleet.settings.saving')}
              </Typography.Text>
            )}
            {edited && savedDraft && !saving && !failed && !invalidInterval && (
              <Typography.Text type="secondary" className={styles.hint} role="status">
                {t('UnsMeta.saved')}
              </Typography.Text>
            )}
          </div>
        )}
      </Spin>
      {saved && invalidInterval && (
        <Typography.Text type="danger" id={`${intervalId}-error`}>
          {t('fleet.upload.intervalRange')}
        </Typography.Text>
      )}
    </section>
  );
}

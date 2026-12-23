import { useEffect, useRef, useState, type ReactNode } from 'react';
import { Alert, App, Button, Input, Space, Spin } from 'antd';
import { Check, Image as ImageIcon, Pencil, X } from 'lucide-react';
import { v4 as uuid } from 'uuid';
import {
  getNativeAppConfiguration,
  nativeAppAssetUrl,
  nativeAppErrorMessage,
  saveAppDetails,
  updateNativeAppConfiguration,
  type NativeAppConfiguration,
  type NativeAppInstallation,
} from '@/apis/core-api/native-app';
import { recordAppWork } from '@/apis/core-api/home';
import { openConfirmModal } from '@/components/confirm-modal';
import { useTranslate } from '@/hooks';
import AppIcon from '@/pages/launchpad/components/AppIcon';
import NativeAppEnvironmentFields from './NativeAppEnvironmentFields';
import { MAX_LENGTHS } from '@/utils/limits';
import styles from './NativeAppPanel.module.scss';

type EditField = 'name' | 'description';

export default function NativeAppOverview({
  app,
  editable,
  onSaved,
}: {
  app: NativeAppInstallation;
  editable: boolean;
  onSaved: () => Promise<void>;
}) {
  const t = useTranslate();
  const { message, modal } = App.useApp();
  const [edit, setEdit] = useState<{ field: EditField; value: string; original: NativeAppInstallation }>();
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const [configuration, setConfiguration] = useState<NativeAppConfiguration>();
  const [configurationRevision, setConfigurationRevision] = useState(0);
  const [configurationLoading, setConfigurationLoading] = useState(false);
  const [configurationSaving, setConfigurationSaving] = useState(false);
  const [configurationError, setConfigurationError] = useState('');
  const attempt = useRef({ payload: '', key: '' });
  const finish = () => {
    setEdit(undefined);
    setError('');
  };
  useEffect(() => {
    if (!editable) return;
    let active = true;
    setConfigurationLoading(true);
    setConfigurationError('');
    void getNativeAppConfiguration(app.appId)
      .then((result) => {
        if (!active) return;
        setConfiguration(result.configuration);
        setConfigurationRevision(result.revision);
      })
      .catch((e) => {
        if (active) setConfigurationError(nativeAppErrorMessage(e, 'nativeApp.configurationLoadFailed', t));
      })
      .finally(() => {
        if (active) setConfigurationLoading(false);
      });
    return () => {
      active = false;
    };
  }, [app.appId, editable, t]);
  const save = async () => {
    if (!editable || !edit || saving) return;
    const { field, original } = edit;
    const value = edit.value.trim();
    if (value === (original[field] || '')) {
      finish();
      return;
    }
    if (field === 'name' && !value) return;
    const payload = JSON.stringify([original.appId, original.definitionRevision, field, value]);
    if (attempt.current.payload !== payload) attempt.current = { payload, key: uuid() };
    setSaving(true);
    setError('');
    try {
      await saveAppDetails(
        original.appId,
        field === 'name' ? value : original.name,
        field === 'description' ? value : original.description || '',
        attempt.current.key,
        original
      );
      recordAppWork(original.appId, 'activity');
      await onSaved();
      finish();
    } catch (e) {
      setError(e instanceof Error ? e.message : t('nativeApp.actionFailed'));
    } finally {
      setSaving(false);
    }
  };
  const saveEnvironment = () => {
    if (!editable || !configuration || configurationSaving) return;
    const willRestart = app.desiredState === 'running';
    openConfirmModal(modal, {
      title: t(willRestart ? 'nativeApp.configurationRestartTitle' : 'nativeApp.configurationSaveTitle'),
      content: t(willRestart ? 'nativeApp.configurationRestartConfirm' : 'nativeApp.configurationSaveConfirm', {
        name: app.name,
      }),
      okText: t('common.confirm'),
      cancelText: t('common.cancel'),
      onOk: async () => {
        setConfigurationSaving(true);
        setConfigurationError('');
        try {
          const result = await updateNativeAppConfiguration(app.appId, {
            expectedRevision: configurationRevision,
            environment: configuration.environment
              .filter((variable) => variable.scope === 'runtime' || variable.scope === 'both')
              .map((variable) => ({ ...variable, scope: 'runtime' as const })),
          });
          setConfiguration(result.configuration);
          setConfigurationRevision(result.revision);
          message.success(
            t(
              !result.changed
                ? 'nativeApp.configurationUnchanged'
                : result.restarted
                  ? 'nativeApp.configurationUpdated'
                  : 'nativeApp.configurationSaved'
            )
          );
          await onSaved();
        } catch (e) {
          setConfigurationError(nativeAppErrorMessage(e, 'nativeApp.configurationUpdateFailed', t));
          const failure = e as { code?: number };
          try {
            const latest = await getNativeAppConfiguration(app.appId);
            setConfigurationRevision(latest.revision);
            if (failure?.code === 409) setConfiguration(latest.configuration);
          } catch {
            // Keep the original save error visible; reloading the page refreshes the revision.
          }
          await onSaved().catch(() => undefined);
        } finally {
          setConfigurationSaving(false);
        }
      },
    });
  };
  const row = (label: string, value: ReactNode) => (
    <div className={styles['setting-row']}>
      <dt>{label}</dt>
      <dd>{value}</dd>
    </div>
  );
  const textRow = (field: EditField, label: string) =>
    row(
      label,
      editable && edit?.field === field ? (
        <form
          className={styles['inline-edit']}
          onSubmit={(event) => {
            event.preventDefault();
            void save();
          }}
        >
          <Input
            autoFocus
            aria-label={label}
            value={edit.value}
            disabled={saving}
            maxLength={MAX_LENGTHS[field]}
            onChange={(e) => setEdit({ ...edit, value: e.target.value })}
            onKeyDown={(e) => {
              if (e.key === 'Escape' && !saving) finish();
            }}
          />
          <Button
            htmlType="submit"
            type="text"
            aria-label={t('common.save')}
            icon={<Check size={16} />}
            loading={saving}
            disabled={field === 'name' && !edit.value.trim()}
          />
          <Button
            type="text"
            disabled={saving}
            aria-label={t('common.cancel')}
            icon={<X size={16} />}
            onClick={finish}
          />
        </form>
      ) : (
        <Space>
          <span>{app[field] || '—'}</span>
          {editable && (
            <Button
              type="text"
              size="small"
              disabled={!!edit}
              icon={<Pencil size={14} />}
              aria-label={t('common.edit') + ' ' + label}
              onClick={() => setEdit({ field, value: app[field] || '', original: app })}
            />
          )}
        </Space>
      )
    );
  const cover = app.coverUrl || nativeAppAssetUrl(app.coverAssetId);
  return (
    <>
      {error && <Alert type="error" showIcon message={error} />}
      <dl className={styles.overview}>
        {textRow('name', t('AppManagement.appName'))}
        {textRow('description', t('common.description'))}
        {row(
          t('apps.icon'),
          <span className={styles['setting-icon']}>
            <AppIcon
              iconUrl={app.iconUrl || nativeAppAssetUrl(app.iconAssetId)}
              size={22}
              imgClassName={styles['catalog-icon']}
            />
          </span>
        )}
        {row(
          t('apps.coverImage'),
          <span className={styles['setting-cover']}>
            {cover ? <img src={cover} alt={t('apps.coverImage')} /> : <ImageIcon size={24} />}
          </span>
        )}
      </dl>
      {editable && (
        <section className={styles['configuration-section']} aria-label={t('nativeApp.environment')}>
          {configurationLoading ? (
            <Spin />
          ) : (
            <>
              {configurationError && <Alert type="error" showIcon message={configurationError} />}
              {configuration && (
                <>
                  <NativeAppEnvironmentFields
                    value={configuration.environment}
                    disabled={configurationSaving}
                    runtimeOnly
                    onChange={(environment) => setConfiguration({ ...configuration, environment })}
                  />
                  <div className={styles['configuration-actions']}>
                    <Button type="primary" loading={configurationSaving} onClick={saveEnvironment}>
                      {t('common.save')}
                    </Button>
                  </div>
                </>
              )}
            </>
          )}
        </section>
      )}
    </>
  );
}

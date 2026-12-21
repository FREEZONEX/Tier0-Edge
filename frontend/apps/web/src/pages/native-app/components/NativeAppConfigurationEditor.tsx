import { useEffect, useRef, useState } from 'react';
import { Alert, Button, Checkbox, Collapse, Form, Input, Select } from 'antd';
import { Add, TrashCan } from '@carbon/icons-react';
import {
  nativeAppAssetUrl,
  nativeAppErrorMessage,
  uploadNativeApp,
  type NativeAppBundle,
  type NativeAppConfiguration,
} from '@/apis/core-api/native-app';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import AppMediaFields, { type AppMediaKind } from '@/pages/project/components/AppMediaFields';
import { readAppBundleContents } from '@/utils/app-bundle-meta';
import { MAX_LENGTHS } from '@/utils/limits';
import styles from './NativeAppInstaller.module.scss';
import NativeAppAccessFields from './NativeAppAccessFields';

interface ConfigurationEditorProps {
  bundle: NativeAppBundle;
  file?: File;
  value: NativeAppConfiguration;
  disabled: boolean;
  onChange: (value: NativeAppConfiguration) => void;
  onMediaBusyChange: (busy: boolean) => void;
  onError: (error: string) => void;
}

export default function NativeAppConfigurationEditor({
  bundle,
  file,
  value,
  disabled,
  onChange,
  onMediaBusyChange,
  onError,
}: ConfigurationEditorProps) {
  const t = useTranslate();
  const [media, setMedia] = useState<{ file?: File; icon?: string; cover?: string }>({});
  const [uploadingKind, setUploadingKind] = useState<AppMediaKind>();
  const mediaUpload = useRef<AbortController>();
  useEffect(() => {
    let active = true;
    const urls: string[] = [];
    if (file) {
      void readAppBundleContents(file)
        .then((contents) => {
          if (!active) return;
          const next: { icon?: string; cover?: string } = {};
          for (const kind of ['icon', 'cover'] as const) {
            if (contents[kind]) {
              next[kind] = URL.createObjectURL(contents[kind]);
              urls.push(next[kind]);
            }
          }
          setMedia({ file, ...next });
        })
        .catch(() => {
          // 包的有效性由后端预检判断，图片缺失使用默认图。
        });
    }
    return () => {
      active = false;
      mediaUpload.current?.abort();
      urls.forEach((url) => URL.revokeObjectURL(url));
    };
  }, [file]);
  const currentMedia = media.file === file ? media : {};
  const setField = <K extends keyof NativeAppConfiguration>(key: K, next: NativeAppConfiguration[K]) =>
    onChange({ ...value, [key]: next });
  const updateEnvironment = (index: number, patch: Partial<NativeAppConfiguration['environment'][number]>) =>
    setField(
      'environment',
      value.environment.map((item, position) => (position === index ? { ...item, ...patch } : item))
    );
  const updateVolume = (index: number, patch: Partial<NativeAppConfiguration['volumes'][number]>) =>
    setField(
      'volumes',
      value.volumes.map((item, position) => (position === index ? { ...item, ...patch } : item))
    );
  const selectMedia = async (kind: AppMediaKind, selected: File) => {
    const controller = new AbortController();
    mediaUpload.current = controller;
    setUploadingKind(kind);
    onMediaBusyChange(true);
    onError('');
    try {
      const result = await uploadNativeApp(selected, controller.signal, () => undefined);
      if (controller.signal.aborted) return;
      if (!result?.filePath) throw new Error(t('nativeApp.uploadFailed'));
      setField(kind === 'icon' ? 'iconAssetId' : 'coverAssetId', result.filePath);
    } catch (error) {
      if (!controller.signal.aborted) {
        const failure = nativeAppErrorMessage(error, 'nativeApp.uploadFailed', t);
        onError(failure);
      }
    } finally {
      if (!controller.signal.aborted) {
        setUploadingKind(undefined);
        onMediaBusyChange(false);
      }
    }
  };
  const container = bundle.capabilities?.container === true;
  const advanced = (
    <div className={styles['advanced-fields']}>
      <NativeAppAccessFields value={value} capabilities={bundle.capabilities} disabled={disabled} onChange={onChange} />
      <section className={styles.section}>
        <div className={styles['section-heading']}>
          <h4>{t('nativeApp.environment')}</h4>
          <HelpTooltip title={t('nativeApp.environmentHint')} />
        </div>
        {value.environment.map((variable, index) => (
          <div className={styles['environment-row']} key={index}>
            <Input
              aria-label={t('nativeApp.variableName')}
              placeholder={t('nativeApp.variableName')}
              value={variable.key}
              disabled={disabled}
              onChange={(event) => updateEnvironment(index, { key: event.target.value })}
            />
            <Select
              aria-label={t('nativeApp.variableScope')}
              value={variable.scope}
              disabled={disabled}
              onChange={(scope) => updateEnvironment(index, { scope })}
              options={(['both', 'build', 'runtime'] as const).map((scope) => ({
                value: scope,
                label: t(`nativeApp.scope.${scope}`),
              }))}
            />
            {variable.secret ? (
              <Input.Password
                aria-label={t('nativeApp.variableValue')}
                placeholder={t(
                  variable.configured && variable.value === undefined
                    ? 'nativeApp.secretRetained'
                    : 'nativeApp.variableValue'
                )}
                autoComplete="new-password"
                value={variable.value ?? ''}
                disabled={disabled}
                onChange={(event) => updateEnvironment(index, { value: event.target.value })}
              />
            ) : (
              <Input
                aria-label={t('nativeApp.variableValue')}
                placeholder={t('nativeApp.variableValue')}
                value={variable.value ?? ''}
                disabled={disabled}
                onChange={(event) => updateEnvironment(index, { value: event.target.value })}
              />
            )}
            <Checkbox
              checked={variable.secret}
              disabled={disabled}
              onChange={(event) => updateEnvironment(index, { secret: event.target.checked })}
            >
              {t('nativeApp.secret')}
            </Checkbox>
            <Button
              type="text"
              aria-label={t('common.delete')}
              icon={<TrashCan size={16} />}
              disabled={disabled}
              onClick={() =>
                setField(
                  'environment',
                  value.environment.filter((_, position) => position !== index)
                )
              }
            />
          </div>
        ))}
        <Button
          className={styles['add-field']}
          icon={<Add size={16} />}
          disabled={disabled}
          onClick={() =>
            setField('environment', [...value.environment, { key: '', value: '', scope: 'runtime', secret: false }])
          }
        >
          {t('nativeApp.addVariable')}
        </Button>
      </section>
      <Form.Item
        className={styles['network-alias']}
        label={t('nativeApp.networkAlias')}
        tooltip={t('nativeApp.networkAliasHint')}
      >
        <Input
          aria-label={t('nativeApp.networkAlias')}
          value={value.networkAlias}
          disabled={disabled || !container}
          onChange={(event) => setField('networkAlias', event.target.value)}
        />
      </Form.Item>
      <section className={styles.section}>
        <div className={styles['section-heading']}>
          <h4>{t('nativeApp.volumes')}</h4>
          <HelpTooltip title={t('nativeApp.volumesHint')} />
        </div>
        {!container && <Alert type="info" showIcon message={t('nativeApp.containerUnavailable')} />}
        {value.volumes.map((volume, index) => (
          <div className={styles['volume-row']} key={index}>
            <Input
              aria-label={t('nativeApp.hostPath')}
              placeholder={t('nativeApp.hostPath')}
              value={volume.hostPath}
              disabled={disabled || !container}
              onChange={(event) => updateVolume(index, { hostPath: event.target.value })}
            />
            <Input
              aria-label={t('nativeApp.containerPath')}
              placeholder={t('nativeApp.containerPath')}
              value={volume.containerPath}
              disabled={disabled || !container}
              onChange={(event) => updateVolume(index, { containerPath: event.target.value })}
            />
            <Checkbox
              checked={volume.readOnly}
              disabled={disabled || !container}
              onChange={(event) => updateVolume(index, { readOnly: event.target.checked })}
            >
              {t('nativeApp.readOnly')}
            </Checkbox>
            <Button
              type="text"
              aria-label={t('common.delete')}
              icon={<TrashCan size={16} />}
              disabled={disabled || !container}
              onClick={() =>
                setField(
                  'volumes',
                  value.volumes.filter((_, position) => position !== index)
                )
              }
            />
          </div>
        ))}
        <Button
          className={styles['add-field']}
          icon={<Add size={16} />}
          disabled={disabled || !container}
          onClick={() => setField('volumes', [...value.volumes, { hostPath: '', containerPath: '', readOnly: false }])}
        >
          {t('nativeApp.addVolume')}
        </Button>
      </section>
    </div>
  );
  return (
    <Form layout="vertical" requiredMark className={styles['configuration-form']}>
      <Form.Item label={t('common.name')} required>
        <Input
          aria-label={t('common.name')}
          maxLength={MAX_LENGTHS.name}
          value={value.name}
          disabled={disabled}
          onChange={(event) => setField('name', event.target.value)}
        />
      </Form.Item>
      <div className={styles['identity-fields']}>
        <Form.Item label={t('nativeApp.sourceAppId')}>
          <Input aria-label={t('nativeApp.sourceAppId')} value={bundle.sourceAppId || '—'} readOnly />
        </Form.Item>
        <Form.Item label={t('nativeApp.version')}>
          <Input aria-label={t('nativeApp.version')} value={bundle.version || '—'} readOnly />
        </Form.Item>
      </div>
      <Form.Item label={t('common.description')}>
        <Input.TextArea
          aria-label={t('common.description')}
          rows={3}
          maxLength={MAX_LENGTHS.description}
          showCount
          value={value.description}
          disabled={disabled}
          onChange={(event) => setField('description', event.target.value)}
        />
      </Form.Item>
      <AppMediaFields
        responsive
        iconUrl={nativeAppAssetUrl(value.iconAssetId) || currentMedia.icon}
        coverUrl={nativeAppAssetUrl(value.coverAssetId) || currentMedia.cover}
        disabled={disabled}
        uploadingKind={uploadingKind}
        onSelect={(kind, selected) => void selectMedia(kind, selected)}
      />
      {(value.iconAssetId || value.coverAssetId) && (
        <Button
          disabled={disabled}
          type="link"
          onClick={() => onChange({ ...value, iconAssetId: '', coverAssetId: '' })}
        >
          {t('nativeApp.resetImages')}
        </Button>
      )}
      <Collapse
        ghost
        className={styles['advanced-collapse']}
        items={[{ key: 'advanced', label: t('nativeApp.advanced'), children: advanced }]}
      />
    </Form>
  );
}

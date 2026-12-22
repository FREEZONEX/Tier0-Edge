import { useEffect, useRef, useState } from 'react';
import { Button, Collapse, Form, Input } from 'antd';
import {
  nativeAppAssetUrl,
  nativeAppErrorMessage,
  uploadNativeApp,
  type NativeAppBundle,
  type NativeAppConfiguration,
} from '@/apis/core-api/native-app';
import { useTranslate } from '@/hooks';
import AppMediaFields, { type AppMediaKind } from './AppMediaFields';
import { readAppBundleContents } from '@/utils/app-bundle-meta';
import { MAX_LENGTHS } from '@/utils/limits';
import styles from './NativeAppInstaller.module.scss';
import NativeAppAccessFields from './NativeAppAccessFields';
import NativeAppEnvironmentFields from './NativeAppEnvironmentFields';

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
  const advanced = (
    <div className={styles['advanced-fields']}>
      <NativeAppAccessFields value={value} capabilities={bundle.capabilities} disabled={disabled} onChange={onChange} />
      <NativeAppEnvironmentFields
        value={value.environment}
        disabled={disabled}
        onChange={(environment) => setField('environment', environment)}
      />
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

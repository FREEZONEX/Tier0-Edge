import { useRef, useState, type ReactNode } from 'react';
import { Alert, Button, Input, Space } from 'antd';
import { Check, Image as ImageIcon, Pencil, X } from 'lucide-react';
import { v4 as uuid } from 'uuid';
import { nativeAppAssetUrl, saveAppDetails, type NativeAppInstallation } from '@/apis/core-api/native-app';
import { recordAppWork } from '@/apis/core-api/home';
import { useTranslate } from '@/hooks';
import AppIcon from '@/pages/launchpad/components/AppIcon';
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
  const [edit, setEdit] = useState<{ field: EditField; value: string; original: NativeAppInstallation }>();
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const attempt = useRef({ payload: '', key: '' });
  const finish = () => {
    setEdit(undefined);
    setError('');
  };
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
    </>
  );
}

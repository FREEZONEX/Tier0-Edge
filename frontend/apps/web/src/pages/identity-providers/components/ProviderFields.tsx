import { useEffect, useState, type FC } from 'react';
import { App, Button, Upload, Collapse, Form, Input, Radio, Select, Space, type FormInstance } from 'antd';
import {
  getIdentityProviderGroups,
  identityProviderIconPreview,
  uploadIdentityProviderIcon,
} from '@/apis/core-api/identity-provider';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import { MAX_LENGTHS } from '@/utils/limits';
import type { IdentityProvider } from '@/apis/core-api/identity-provider';
import styles from '../index.module.scss';
import { IssuerField, ProviderTemplateFields, type ProviderFormValues } from './ProviderTemplateFields';

export const connectionFields: (keyof ProviderFormValues)[] = [
  'name',
  'issuer',
  'clientId',
  'authMethod',
  'clientSecret',
  'scopes',
  'entraAudience',
  'tenantId',
  'keycloakBase',
  'keycloakRealm',
];
const authMethods = [
  { value: 'client_secret_basic', label: 'identityProvider.basic' },
  { value: 'client_secret_post', label: 'identityProvider.post' },
  { value: 'none', label: 'identityProvider.public' },
];
export const ConnectionFields: FC<{
  form: FormInstance<ProviderFormValues>;
  provider?: IdentityProvider;
  onIconChange: () => void;
  onIconUploading: (uploading: boolean) => void;
}> = ({ form, provider, onIconChange, onIconUploading }) => {
  const t = useTranslate();
  const [uploading, setUploading] = useState(false);
  const { message } = App.useApp();
  const iconFileId = Form.useWatch('iconFileId', form);
  const method = Form.useWatch('authMethod', form);
  const required = [{ required: true, whitespace: true, message: t('rule.required') }];
  const nameRules = [
    ...required,
    {
      validator: (_: unknown, value: string) =>
        Array.from(value || '').length <= MAX_LENGTHS.name
          ? Promise.resolve()
          : Promise.reject(new Error(t('identityProvider.nameLength', { max: MAX_LENGTHS.name }))),
    },
  ];
  const scopeRules = [
    {
      validator: (_: unknown, value: string[]) =>
        value?.includes('openid') ? Promise.resolve() : Promise.reject(new Error(t('identityProvider.openidRequired'))),
    },
  ];
  const label = (key: string, help: string) => (
    <Space>
      {t(key)}
      <HelpTooltip title={t(help)} />
    </Space>
  );
  return (
    <>
      <div className={styles['section-heading']}>
        <h3>{t('identityProvider.connectionTitle')}</h3>
        <p>{t('identityProvider.connectionIntro')}</p>
      </div>
      {!provider && <ProviderTemplateFields form={form} />}
      <Form.Item name="name" label={t('identityProvider.displayName')} rules={nameRules}>
        <Input
          placeholder={t('identityProvider.nameExample')}
          count={{ max: MAX_LENGTHS.name, strategy: (value) => Array.from(value).length }}
        />
      </Form.Item>
      <Form.Item label={label('identityProvider.icon', 'identityProvider.iconHelp')}>
        <Space>
          {iconFileId > 0 && (
            <img
              src={identityProviderIconPreview(iconFileId)}
              alt=""
              width={32}
              height={32}
              style={{ objectFit: 'contain' }}
            />
          )}
          <Upload
            accept="image/png,image/jpeg"
            showUploadList={false}
            disabled={uploading}
            beforeUpload={async (file) => {
              if (!['image/png', 'image/jpeg'].includes(file.type) || file.size > 1024 * 1024) {
                message.error(t('identityProvider.iconHelp'));
                return Upload.LIST_IGNORE;
              }
              setUploading(true);
              onIconUploading(true);
              try {
                const bitmap = await createImageBitmap(file);
                const valid = bitmap.width <= 1024 && bitmap.height <= 1024;
                bitmap.close();
                if (!valid) {
                  message.error(t('identityProvider.iconHelp'));
                  return Upload.LIST_IGNORE;
                }
                const id = await uploadIdentityProviderIcon(file);
                form.setFieldValue('iconFileId', id);
                // Trigger the editor's dirty state for uploads as well as typed fields.
                form.setFields([{ name: 'iconFileId', touched: true }]);
                onIconChange();
              } catch {
                message.error(t('identityProvider.iconInvalid'));
              } finally {
                setUploading(false);
                onIconUploading(false);
              }
              return Upload.LIST_IGNORE;
            }}
          >
            <Button loading={uploading}>{t('identityProvider.uploadIcon')}</Button>
          </Upload>
          {iconFileId > 0 && (
            <Button
              onClick={() => {
                form.setFieldValue('iconFileId', 0);
                onIconChange();
              }}
            >
              {t('common.delete')}
            </Button>
          )}
        </Space>
      </Form.Item>
      <Form.Item name="iconFileId" hidden>
        <Input />
      </Form.Item>
      {provider && <IssuerField saved />}
      <Form.Item name="clientId" label={t('identityProvider.clientId')} rules={required}>
        <Input disabled={!!provider} />
      </Form.Item>
      {method !== 'none' && (
        <Form.Item
          name="clientSecret"
          preserve={false}
          label={t('identityProvider.secret')}
          rules={[{ required: !provider?.hasSecret, message: t('rule.required') }]}
        >
          <Input.Password
            autoComplete="new-password"
            placeholder={provider?.hasSecret ? t('identityProvider.keepSecret') : undefined}
          />
        </Form.Item>
      )}
      <Collapse
        ghost
        items={[
          {
            key: 'connection',
            forceRender: true,
            label: t('identityProvider.advancedConnection'),
            children: (
              <>
                <Form.Item
                  name="authMethod"
                  label={label('identityProvider.authMethod', 'identityProvider.authHelp')}
                  rules={required}
                >
                  <Select options={authMethods.map((item) => ({ ...item, label: t(item.label) }))} />
                </Form.Item>
                <Form.Item name="scopes" label={t('identityProvider.scopes')} rules={scopeRules}>
                  <Select
                    mode="multiple"
                    aria-label={t('identityProvider.scopes')}
                    options={['openid', 'profile', 'email'].map((value) => ({ value, label: value }))}
                  />
                </Form.Item>
              </>
            ),
          },
        ]}
      />
    </>
  );
};

export const AccountFields: FC<{ form: FormInstance<ProviderFormValues> }> = ({ form }) => {
  const t = useTranslate();
  const { message } = App.useApp();
  const allowCreate = Form.useWatch('allowRegistration', form);
  const [groups, setGroups] = useState<{ value: number; label: string }[]>([]);
  useEffect(() => {
    let active = true;
    getIdentityProviderGroups()
      .then((values) => {
        if (active) setGroups(values);
      })
      .catch(() => {
        if (active) message.error(t('identityProvider.groupLoadError'));
      });
    return () => {
      active = false;
    };
  }, [message, t]);
  return (
    <>
      <div className={styles['section-heading']}>
        <h3>{t('identityProvider.accountTitle')}</h3>
        <p>{t('identityProvider.accountIntro')}</p>
      </div>
      <Form.Item name="allowRegistration" label={t('identityProvider.firstLogin')}>
        <Radio.Group className={styles['policy-options']}>
          <Radio value={false}>
            <span className={styles['policy-title']}>{t('identityProvider.linkOnly')}</span>
            <span className={styles['policy-description']}>{t('identityProvider.linkOnlyHelp')}</span>
          </Radio>
          <Radio value={true}>
            <span className={styles['policy-title']}>{t('identityProvider.allowCreate')}</span>
            <span className={styles['policy-description']}>{t('identityProvider.allowCreateHelp')}</span>
          </Radio>
        </Radio.Group>
      </Form.Item>
      {allowCreate && (
        <Form.Item
          name="defaultUserGroupId"
          getValueProps={(value) => ({ value: value || undefined })}
          normalize={(value) => value || 0}
          label={
            <Space>
              {t('identityProvider.defaultGroup')}
              <HelpTooltip title={t('identityProvider.defaultGroupHelp')} />
            </Space>
          }
        >
          <Select allowClear showSearch optionFilterProp="label" options={groups} />
        </Form.Item>
      )}
    </>
  );
};

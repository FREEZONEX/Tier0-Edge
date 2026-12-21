import { type FC, useState } from 'react';
import { Alert, App, Form, Space, Steps, Tabs, Tag } from 'antd';
import ProModal from '@/components/pro-modal';
import ComButton from '@/components/com-button';
import { openConfirmModal } from '@/components/confirm-modal';
import { useTranslate } from '@/hooks';
import {
  saveIdentityProvider,
  testIdentityProvider,
  type IdentityProvider,
  type IdentityProviderInput,
} from '@/apis/core-api/identity-provider';
import { AccountFields, ConnectionFields, connectionFields } from './ProviderFields';
import ProviderActivation from './ProviderActivation';
import { providerInput, type ProviderFormValues } from './ProviderTemplateFields';
import styles from '../index.module.scss';

const defaults: IdentityProviderInput = {
  name: '',
  issuer: '',
  clientId: '',
  clientSecret: '',
  authMethod: 'client_secret_basic',
  scopes: ['openid', 'profile', 'email'],
  enabled: false,
  allowRegistration: true,
  iconFileId: 0,
  defaultUserGroupId: 0,
  revision: 0,
};
const stepKeys = ['identityProvider.stepConnection', 'identityProvider.stepAccounts', 'identityProvider.stepActivate'];
const permission = 'IdentityProvider.manage';

type Props = {
  initial?: IdentityProvider;
  initialTab: number;
  globalEnabled: boolean;
  onSaved: (provider: IdentityProvider) => void;
  onClose: () => void;
};
const ProviderEditor: FC<Props> = ({ initial, initialTab, globalEnabled, onSaved, onClose }) => {
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const [form] = Form.useForm<ProviderFormValues>();
  const [current, setCurrent] = useState(initial);
  const [active, setActive] = useState(initial ? initialTab : 0);
  const [uploadingIcon, setUploadingIcon] = useState(false);
  const [saving, setSaving] = useState(false);
  const [testing, setTesting] = useState(false);
  const [dirty, setDirty] = useState(false);
  const [confirmed, setConfirmed] = useState(false);
  const [tested, setTested] = useState<'passed' | 'failed' | null>(null);
  const wizard = !initial;
  const initialValues: ProviderFormValues = initial
    ? { ...initial, clientSecret: '' }
    : { ...defaults, template: 'custom', entraAudience: 'single' };
  const close = () => {
    if (saving || testing || uploadingIcon) return;
    if (!dirty) {
      onClose();
      return;
    }
    openConfirmModal(modal, {
      title: t('identityProvider.discardTitle'),
      content: t('identityProvider.discardHelp'),
      okText: t('identityProvider.discard'),
      cancelText: t('common.cancel'),
      onOk: onClose,
    });
  };
  const remember = (provider: IdentityProvider) => {
    setCurrent(provider);
    form.setFieldsValue({ ...provider, clientSecret: '' });
    setDirty(false);
    setTested(null);
    onSaved(provider);
  };
  const save = async () => {
    const values = await form.validateFields();
    setSaving(true);
    try {
      const { provider } = await saveIdentityProvider(current?.id, {
        ...defaults,
        ...providerInput(values, current?.issuer),
        enabled: current?.enabled || false,
        revision: current?.revision || 0,
      });
      remember(provider);
      message.success(t('common.optsuccess'));
      if (wizard) setActive(2);
    } finally {
      setSaving(false);
    }
  };
  const next = async () => {
    await form.validateFields(connectionFields);
    setActive(1);
  };
  const test = async () => {
    if (!current || dirty) return;
    setTesting(true);
    try {
      await testIdentityProvider(current.id);
      setTested('passed');
    } catch {
      setTested('failed');
    } finally {
      setTesting(false);
    }
  };
  const changeEnabled = async (enabled: boolean) => {
    if (!current || dirty) return;
    setSaving(true);
    try {
      const { provider } = await saveIdentityProvider(current.id, { ...current, clientSecret: '', enabled });
      remember(provider);
      message.success(t(enabled ? 'identityProvider.enabledSuccess' : 'identityProvider.disabledSuccess'));
    } finally {
      setSaving(false);
    }
  };
  const disable = () =>
    openConfirmModal(modal, {
      title: t('identityProvider.disableTitle'),
      content: t('identityProvider.disableHelp'),
      okText: t('identityProvider.disable'),
      cancelText: t('common.cancel'),
      onOk: () => changeEnabled(false),
    });
  const actions =
    active < 2 ? (
      <>
        {wizard && active === 1 && (
          <ComButton onClick={() => setActive(0)} disabled={saving}>
            {t('identityProvider.previous')}
          </ComButton>
        )}
        <ComButton onClick={close} disabled={saving}>
          {t('common.cancel')}
        </ComButton>
        {wizard && active === 0 ? (
          <ComButton auth={permission} type="primary" disabled={uploadingIcon} onClick={next}>
            {t('identityProvider.next')}
          </ComButton>
        ) : (
          <ComButton auth={permission} type="primary" loading={saving} disabled={uploadingIcon} onClick={save}>
            {t(wizard ? 'identityProvider.saveContinue' : 'common.save')}
          </ComButton>
        )}
      </>
    ) : (
      <>
        <ComButton onClick={close} disabled={saving || testing}>
          {t(current?.enabled ? 'common.close' : 'identityProvider.finishLater')}
        </ComButton>
        {current?.enabled ? (
          <ComButton auth={permission} onClick={disable} loading={saving} disabled={dirty || testing}>
            {t('identityProvider.disable')}
          </ComButton>
        ) : (
          <ComButton
            auth={permission}
            type="primary"
            onClick={() => changeEnabled(true)}
            loading={saving}
            disabled={!confirmed || tested !== 'passed' || dirty || !globalEnabled || testing}
          >
            {t('identityProvider.enable')}
          </ComButton>
        )}
      </>
    );
  return (
    <ProModal
      open
      title={
        active === 2 && current ? (
          <Space wrap>
            {current.name}
            <Tag>{t(current.enabled ? 'identityProvider.on' : 'identityProvider.off')}</Tag>
          </Space>
        ) : wizard ? (
          t('identityProvider.add')
        ) : (
          current?.name
        )
      }
      size="sm"
      draggable={false}
      fullScreenable={false}
      onCancel={close}
      maskClosable={false}
      footer={<div className={styles['editor-footer']}>{actions}</div>}
      className={styles.editor}
    >
      {wizard ? (
        <Steps size="small" current={active} items={stepKeys.map((key) => ({ title: t(key) }))} />
      ) : (
        <Tabs
          activeKey={String(active)}
          onChange={(key) => setActive(Number(key))}
          items={stepKeys.map((key, index) => ({ key: String(index), label: t(key) }))}
        />
      )}
      <div className={styles['editor-body']}>
        {!globalEnabled && <Alert type="warning" showIcon message={t('identityProvider.globalDisabled')} />}
        {current && active < 2 && <Alert type="warning" showIcon message={t('identityProvider.changeWarning')} />}
        <Form
          form={form}
          layout="vertical"
          initialValues={initialValues}
          onValuesChange={() => {
            setDirty(true);
            setTested(null);
          }}
          disabled={saving || testing}
        >
          <div hidden={active !== 0}>
            <ConnectionFields
              form={form}
              provider={current}
              onIconUploading={setUploadingIcon}
              onIconChange={() => {
                setDirty(true);
                setTested(null);
              }}
            />
          </div>
          <div hidden={active !== 1}>
            <AccountFields form={form} />
          </div>
        </Form>
        {active === 2 && current && (
          <ProviderActivation
            provider={current}
            confirmed={confirmed}
            onConfirm={setConfirmed}
            tested={tested}
            testing={testing}
            dirty={dirty}
            onTest={test}
          />
        )}
      </div>
    </ProModal>
  );
};
export default ProviderEditor;

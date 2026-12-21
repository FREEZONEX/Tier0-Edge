import { type FC, useRef } from 'react';
import { useRequest } from 'ahooks';
import { App, Form, Input, Space, Switch, Tooltip, type FormProps } from 'antd';
import {
  saveConnectorApi,
  testConnectorDraftApi,
  type Connector,
  type ConnectorInput,
  type ConnectorKind,
} from '@/apis/core-api/connector';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';
import { MAX_LENGTHS } from '@/utils/limits';
import ChatFields from './ChatFields';
import ChatPreview from './ChatPreview';
import { chatInput, chatDefaults, mentionedUsers } from './chat';
import SMTPFields from './SMTPFields';
import WebhookFields from './WebhookFields';
import WebhookPreview from './WebhookPreview';
import { DEFAULT_TEMPLATE, webhookInput, type EditorValues } from './webhook';
import styles from '../index.module.scss';
import webhookStyles from './Webhook.module.scss';

type Props = { kind: ConnectorKind; initial?: Connector; onClose: () => void; onSaved: () => void };

const ConnectorEditor: FC<Props> = ({ kind, initial, onClose, onSaved }) => {
  const t = useTranslate();
  const { message } = App.useApp();
  const [form] = Form.useForm<EditorValues>();
  const webhook = kind === 'webhook';
  const chat = !webhook && kind !== 'smtp';
  const preview = kind !== 'smtp';
  const optionsSection = useRef<HTMLDetailsElement>(null);
  const notifyMembers = Form.useWatch((values) => kind === 'wecom' && mentionedUsers(values.config).length > 0, form);
  const { run: save, loading: saving } = useRequest(saveConnectorApi, {
    manual: true,
    // ApiWrapper 已提示失败，避免 ahooks 将含凭据的请求配置写入控制台。
    onError: () => undefined,
    onSuccess: () => {
      message.success(t('common.optsuccess'));
      onSaved();
      onClose();
    },
  });
  const { run: test, loading: testing } = useRequest(testConnectorDraftApi, {
    manual: true,
    onError: (error) => {
      const { msg, code } = error as { msg?: string; code?: number };
      const status = msg?.match(/webhook returned HTTP (\d{3})/i)?.[1];
      if (status) message.error(t('connector.testHttpStatus', { status }));
      else if (code === 403) message.error(t('common.noPermission'));
      else if (msg?.includes('webhook connection failed')) message.error(t('connector.testFailed'));
      else if (code === 502) message.error(t('connector.robotFailed'));
      else message.error(msg || t('common.serverBusy'));
    },
    onSuccess: () => message.success(t('connector.testSuccess')),
  });
  const loading = saving || testing;
  const config = initial?.config;
  const initialValues = webhook
    ? {
        name: initial?.name,
        enabled: initial?.enabled ?? true,
        bodyMode: config?.bodyTemplate ? 'custom' : 'default',
        config: {
          method: config?.method || 'POST',
          authType: config?.authType || 'none',
          username: config?.username,
          headers: config?.headers || [],
          bodyTemplate: config?.bodyTemplate || DEFAULT_TEMPLATE,
        },
      }
    : chat
      ? chatDefaults(initial)
      : initial || { enabled: true, config: { port: 587 } };
  const nameRules = [
    { required: true, whitespace: true, message: t('rule.required') },
    { max: MAX_LENGTHS.name, message: t('rule.customCharacterLimit', { length: MAX_LENGTHS.name }) },
  ];
  const toInput = (values: EditorValues): ConnectorInput => {
    const { config, clearSigningSecret, clearPassword } = values;
    return {
      id: initial?.id,
      revision: initial?.revision,
      enabled: values.enabled,
      clearSigningSecret,
      clearPassword,
      kind,
      name: values.name.trim(),
      config: webhook
        ? webhookInput(values)
        : chat
          ? chatInput(kind, values)
          : {
              ...config,
              username: clearPassword ? undefined : config.username,
              password: clearPassword ? undefined : config.password,
            },
    };
  };
  const showError: NonNullable<FormProps['onFinishFailed']> = ({ errorFields }) => {
    const field = errorFields[0]?.name;
    if (!field) return;
    if ((field[1] === 'headers' || (chat && field[0] === 'config' && field[1] !== 'url')) && optionsSection.current) {
      optionsSection.current.open = true;
    }
    form.scrollToField(field, { block: 'nearest' });
  };
  const testDraft = () => {
    form.validateFields().then((values) => test(toInput(values)), showError);
  };
  const enabled = (
    <Form.Item name="enabled" valuePropName="checked" label={t('common.enable')}>
      <Switch />
    </Form.Item>
  );
  return (
    <ProModal
      open
      size={webhook ? 'md' : chat ? 'sm' : 'xs'}
      className={preview ? webhookStyles.modal : undefined}
      fullScreenable={false}
      maskClosable={false}
      closable={!loading}
      title={t(initial ? 'connector.editKind' : 'connector.addKind', { kind: t(`connector.${kind}`) })}
      onCancel={() => {
        if (!loading) onClose();
      }}
      footer={
        <div className={preview ? webhookStyles.footer : undefined}>
          {preview && (
            <Tooltip title={notifyMembers ? t('connector.testMentions') : undefined}>
              <span>
                <ComButton
                  auth={ButtonPermission['Connector.manage']}
                  loading={testing}
                  disabled={saving}
                  onClick={testDraft}
                >
                  {t('connector.test')}
                </ComButton>
              </span>
            </Tooltip>
          )}
          <Space>
            <ComButton disabled={loading} onClick={onClose}>
              {t('common.cancel')}
            </ComButton>
            <ComButton
              auth={ButtonPermission['Connector.manage']}
              type="primary"
              loading={saving}
              disabled={testing}
              onClick={() => form.submit()}
            >
              {t('common.save')}
            </ComButton>
          </Space>
        </div>
      }
    >
      <Form
        form={form}
        className={preview ? webhookStyles.form : styles.form}
        initialValues={initialValues}
        autoComplete="off"
        layout="vertical"
        onFinish={(values) => save(toInput(values))}
        disabled={loading}
        onFinishFailed={showError}
      >
        <div>
          <div className={preview ? webhookStyles.name : undefined}>
            <Form.Item name="name" label={t('common.name')} rules={nameRules}>
              <Input autoFocus />
            </Form.Item>
            {preview && enabled}
          </div>
          {webhook ? (
            <WebhookFields initial={initial} headerSection={optionsSection} />
          ) : kind === 'smtp' ? (
            <SMTPFields initial={initial} />
          ) : (
            <ChatFields kind={kind} initial={initial} optionsSection={optionsSection} />
          )}
          {!preview && enabled}
        </div>
        {webhook && <WebhookPreview />}
        {chat && <ChatPreview kind={kind} />}
      </Form>
    </ProModal>
  );
};

export default ConnectorEditor;

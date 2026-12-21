import { type FC } from 'react';
import { useRequest } from 'ahooks';
import { App, Checkbox, Form, Input, Space, Switch } from 'antd';
import { saveConnectorApi, type Connector, type ConnectorInput, type ConnectorKind } from '@/apis/core-api/connector';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';
import { MAX_LENGTHS } from '@/utils/limits';
import SMTPFields from './SMTPFields';
import styles from '../index.module.scss';

type Props = { kind: ConnectorKind; initial?: Connector; onClose: () => void; onSaved: () => void };

const ConnectorEditor: FC<Props> = ({ kind, initial, onClose, onSaved }) => {
  const t = useTranslate();
  const { message } = App.useApp();
  const [form] = Form.useForm<ConnectorInput>();
  const clearSecret = Form.useWatch('clearSigningSecret', form);
  const { run, loading } = useRequest(saveConnectorApi, {
    manual: true,
    // ApiWrapper 已提示失败，避免 ahooks 将含凭据的请求配置写入控制台。
    onError: () => undefined,
    onSuccess: () => {
      message.success(t('common.optsuccess'));
      onSaved();
      onClose();
    },
  });
  const initialValues = initial || { enabled: true, config: kind === 'smtp' ? { port: 587 } : {} };
  const nameRules = [
    { required: true, whitespace: true, message: t('rule.required') },
    { max: MAX_LENGTHS.name, message: t('rule.customCharacterLimit', { length: MAX_LENGTHS.name }) },
  ];
  const urlRules = [
    { required: !initial, message: t('rule.required') },
    {
      pattern: kind === 'webhook' ? /^https?:\/\/[^\s#]+$/i : /^https:\/\/[^\s#]+$/i,
      message: t('connector.invalidUrl'),
    },
  ];
  const save = (values: ConnectorInput) => {
    const { config, clearSigningSecret, clearPassword } = values;
    run({
      id: initial?.id,
      revision: initial?.revision,
      ...values,
      kind,
      name: values.name.trim(),
      config: {
        ...config,
        url: config.url?.trim(),
        signingSecret: clearSigningSecret ? undefined : config.signingSecret?.trim(),
        username: clearPassword ? undefined : config.username,
        password: clearPassword ? undefined : config.password,
      },
    });
  };
  return (
    <ProModal
      open
      size="xs"
      fullScreenable={false}
      maskClosable={false}
      closable={!loading}
      title={t(initial ? 'connector.editKind' : 'connector.addKind', { kind: t(`connector.${kind}`) })}
      onCancel={() => {
        if (!loading) onClose();
      }}
      footer={
        <Space>
          <ComButton disabled={loading} onClick={onClose}>
            {t('common.cancel')}
          </ComButton>
          <ComButton
            auth={ButtonPermission['Connector.manage']}
            type="primary"
            loading={loading}
            onClick={() => form.submit()}
          >
            {t('common.save')}
          </ComButton>
        </Space>
      }
    >
      <Form
        form={form}
        className={styles.form}
        initialValues={initialValues}
        autoComplete="off"
        layout="vertical"
        onFinish={save}
        disabled={loading}
        scrollToFirstError
      >
        <Form.Item name="name" label={t('common.name')} rules={nameRules}>
          <Input autoFocus />
        </Form.Item>
        {kind === 'smtp' ? (
          <SMTPFields initial={initial} />
        ) : (
          <Form.Item
            name={['config', 'url']}
            label={t(kind === 'teams' ? 'connector.workflowUrl' : 'connector.url')}
            normalize={(value: string) => value.trim()}
            rules={urlRules}
          >
            <Input.Password autoComplete="new-password" placeholder={initial ? t('connector.keepSecret') : undefined} />
          </Form.Item>
        )}
        {kind === 'feishu' && (
          <>
            <Form.Item
              name={['config', 'signingSecret']}
              label={t('connector.signingSecret')}
              dependencies={['clearSigningSecret', ['config', 'url']]}
              rules={[
                ({ getFieldValue }) => ({
                  required:
                    initial?.hasSigningSecret &&
                    !getFieldValue('clearSigningSecret') &&
                    !!getFieldValue(['config', 'url']),
                  whitespace: true,
                  message: t('connector.secretChanged'),
                }),
              ]}
            >
              <Input.Password
                autoComplete="new-password"
                disabled={!!clearSecret}
                placeholder={initial?.hasSigningSecret && !clearSecret ? t('connector.keepSecret') : undefined}
              />
            </Form.Item>
            {initial?.hasSigningSecret && (
              <Form.Item name="clearSigningSecret" valuePropName="checked">
                <Checkbox>{t('connector.clearSecret')}</Checkbox>
              </Form.Item>
            )}
          </>
        )}
        <Form.Item name="enabled" valuePropName="checked" label={t('common.enable')}>
          <Switch />
        </Form.Item>
      </Form>
    </ProModal>
  );
};

export default ConnectorEditor;

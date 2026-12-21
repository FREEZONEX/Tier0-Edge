import { type FC } from 'react';
import { Checkbox, Form, Input, InputNumber, Space } from 'antd';
import { type Connector } from '@/apis/core-api/connector';
import HelpTooltip from '@/components/help-tooltip';
import { useTranslate } from '@/hooks';
import styles from '../index.module.scss';

const SMTPFields: FC<{ initial?: Connector }> = ({ initial }) => {
  const t = useTranslate();
  const form = Form.useFormInstance();
  const clear = Form.useWatch('clearPassword', form);
  const required = [{ required: true, message: t('rule.required') }];
  const trim = (value: string) => value.trim();
  return (
    <>
      <div className={styles.fields}>
        <Form.Item name={['config', 'host']} label={t('connector.host')} normalize={trim} rules={required}>
          <Input />
        </Form.Item>
        <Form.Item
          name={['config', 'port']}
          rules={required}
          label={
            <Space>
              {t('common.port')}
              <HelpTooltip title={t('connector.tls')} />
            </Space>
          }
        >
          <InputNumber min={1} max={65535} precision={0} style={{ width: '100%' }} />
        </Form.Item>
        <Form.Item
          name={['config', 'username']}
          normalize={trim}
          label={t('connector.username')}
          dependencies={[['config', 'password'], 'clearPassword']}
          rules={[
            ({ getFieldValue }) => ({
              required:
                !getFieldValue('clearPassword') && !!(initial?.hasPassword || getFieldValue(['config', 'password'])),
              message: t('rule.required'),
            }),
          ]}
        >
          <Input disabled={!!clear} />
        </Form.Item>
        <Form.Item
          name={['config', 'password']}
          label={t('common.password')}
          dependencies={[['config', 'host'], ['config', 'port'], ['config', 'username'], 'clearPassword']}
          rules={[
            ({ getFieldValue }) => {
              const { host, port, username } = getFieldValue('config') || {};
              const existing = initial?.config;
              const keep =
                initial?.hasPassword &&
                host === existing?.host &&
                port === existing?.port &&
                username === existing?.username;
              return {
                required: !getFieldValue('clearPassword') && !!username && !keep,
                message: t(initial?.hasPassword ? 'connector.passwordChanged' : 'rule.required'),
              };
            },
          ]}
        >
          <Input.Password
            autoComplete="new-password"
            disabled={!!clear}
            placeholder={initial?.hasPassword && !clear ? t('connector.keepSecret') : undefined}
          />
        </Form.Item>
      </div>
      {initial?.hasPassword && (
        <Form.Item name="clearPassword" valuePropName="checked">
          <Checkbox>{t('connector.clearPassword')}</Checkbox>
        </Form.Item>
      )}
      <Form.Item name={['config', 'from']} label={t('connector.from')} rules={required} normalize={trim}>
        <Input />
      </Form.Item>
      <Form.Item name={['config', 'to']} label={t('connector.to')} rules={required} normalize={trim}>
        <Input placeholder={t('connector.recipients')} />
      </Form.Item>
    </>
  );
};

export default SMTPFields;

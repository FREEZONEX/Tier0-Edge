import { type FC, type RefObject } from 'react';
import { Add, TrashCan } from '@carbon/icons-react';
import { Alert, Form, Input, Select } from 'antd';
import { type Connector, type ConnectorInput } from '@/apis/core-api/connector';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import WebhookBody from './WebhookBody';
import { headerIssue, MAX_HEADERS, validCredential, webhookOrigin, type EditorValues } from './webhook';
import styles from './Webhook.module.scss';

type Props = { initial?: Connector; headerSection: RefObject<HTMLDetailsElement> };
const methods = ['POST', 'PUT'].map((value) => ({ value, label: value }));
const trim = (value: string) => value.trim();

const WebhookFields: FC<Props> = ({ initial, headerSection }) => {
  const t = useTranslate();
  const form = Form.useFormInstance<EditorValues>();
  const config: ConnectorInput['config'] = Form.useWatch('config', form) || {};
  const { authType = 'none', url, username, headers = [] } = config;
  const insecure = url ? /^http:\/\//i.test(url) : initial?.insecureHttp;
  const keepToken = !url && initial?.config.authType === 'bearer';
  const keepPassword = !url && initial?.config.authType === 'basic' && username === initial.config.username;
  const authOptions = [
    { value: 'none', label: t('common.none') },
    { value: 'bearer', label: t('connector.bearer') },
    { value: 'basic', label: t('connector.basic') },
  ];
  const urlRules = [
    { required: !initial, message: t('rule.required') },
    {
      validator: async (_: unknown, value?: string) => {
        if (value && !webhookOrigin(value)) throw new Error(t('connector.invalidUrl'));
      },
    },
  ];
  const credentialRules = (field: 'username' | 'secret' | 'token', keep = false) => [
    {
      required: !keep,
      message: t(initial && field !== 'username' && url ? 'connector.reenterSecret' : 'rule.required'),
    },
    {
      validator: async (_: unknown, value?: string) => {
        if (value && !validCredential(value, field)) {
          throw new Error(
            t(
              field === 'username'
                ? 'connector.invalidUsername'
                : field === 'token'
                  ? 'connector.invalidToken'
                  : 'connector.invalidSecret'
            )
          );
        }
      },
    },
  ];
  const headerRules = [
    { required: true, message: t('rule.required') },
    {
      validator: async (_: unknown, value?: string) => {
        const issue = value && headerIssue(value, form.getFieldValue(['config', 'headers']));
        if (issue) throw new Error(t(issue));
      },
    },
  ];
  return (
    <>
      <div className={styles.endpoint}>
        <Form.Item name={['config', 'method']} label={t('connector.method')}>
          <Select options={methods} />
        </Form.Item>
        <Form.Item name={['config', 'url']} label={t('connector.url')} normalize={trim} rules={urlRules}>
          <Input.Password autoComplete="new-password" placeholder={initial ? t('connector.keepSecret') : 'https://'} />
        </Form.Item>
      </div>
      <Form.Item name={['config', 'authType']} label={t('connector.authType')}>
        <Select options={authOptions} />
      </Form.Item>
      {authType === 'bearer' && (
        <Form.Item
          name={['config', 'token']}
          label={t('connector.token')}
          preserve={false}
          dependencies={[['config', 'url']]}
          rules={credentialRules('token', keepToken)}
        >
          <Input.Password autoComplete="new-password" placeholder={keepToken ? t('connector.keepSecret') : undefined} />
        </Form.Item>
      )}
      {authType === 'basic' && (
        <div className={styles.credentials}>
          <Form.Item
            name={['config', 'username']}
            label={t('connector.username')}
            normalize={trim}
            rules={credentialRules('username')}
          >
            <Input />
          </Form.Item>
          <Form.Item
            name={['config', 'password']}
            label={t('common.password')}
            preserve={false}
            dependencies={[
              ['config', 'url'],
              ['config', 'username'],
            ]}
            rules={credentialRules('secret', keepPassword)}
          >
            <Input.Password
              autoComplete="new-password"
              placeholder={keepPassword ? t('connector.keepSecret') : undefined}
            />
          </Form.Item>
        </div>
      )}
      {insecure && (authType !== 'none' || headers.length > 0) && (
        <Alert className={styles.warning} showIcon type="warning" message={t('connector.httpWarning')} />
      )}
      <details ref={headerSection} className={styles.headers} open={!!initial?.config.headers?.length}>
        <summary>
          {t('connector.headers')}
          {headers.length > 0 && ' (' + headers.length + ')'}
        </summary>
        <Form.List name={['config', 'headers']}>
          {(fields, { add, remove }) => (
            <>
              {fields.map(({ name, key }) => {
                const headerName = headers[name]?.name?.toLowerCase();
                const keep = !url && initial?.config.headers?.some((item) => item.name.toLowerCase() === headerName);
                return (
                  <div key={key} className={styles.header}>
                    <Form.Item name={[name, 'name']} rules={headerRules} normalize={trim} validateFirst>
                      <Input aria-label={t('connector.headerName')} placeholder={t('connector.headerName')} />
                    </Form.Item>
                    <Form.Item
                      name={[name, 'value']}
                      rules={credentialRules('secret', keep)}
                      dependencies={[
                        ['config', 'url'],
                        ['config', 'headers', name, 'name'],
                      ]}
                    >
                      <Input.Password
                        autoComplete="new-password"
                        aria-label={t('connector.headerValue')}
                        placeholder={t(keep ? 'connector.keepSecret' : 'connector.headerValue')}
                      />
                    </Form.Item>
                    <ComButton
                      type="text"
                      icon={<TrashCan size={16} />}
                      aria-label={t('common.delete')}
                      onClick={() => remove(name)}
                    />
                  </div>
                );
              })}
              <ComButton
                type="text"
                size="small"
                icon={<Add size={16} />}
                disabled={fields.length >= MAX_HEADERS}
                onClick={() => add({ name: '' })}
              >
                {t('connector.addHeader')}
              </ComButton>
            </>
          )}
        </Form.List>
      </details>
      <WebhookBody />
    </>
  );
};

export default WebhookFields;

import { type FC, useMemo, useState } from 'react';
import { Form } from 'antd';
import type { ConnectorInput } from '@/apis/core-api/connector';
import { useTranslate } from '@/hooks';
import { DEFAULT_TEMPLATE, previewBody, webhookOrigin, type EditorValues } from './webhook';
import styles from './Webhook.module.scss';

const WebhookPreview: FC = () => {
  const t = useTranslate();
  const form = Form.useFormInstance<EditorValues>();
  const config: ConnectorInput['config'] = Form.useWatch('config', form) || {};
  const custom = Form.useWatch('bodyMode', form) === 'custom';
  const [timestamp] = useState(() => new Date().toISOString());
  const template = custom ? config.bodyTemplate || '' : DEFAULT_TEMPLATE;
  const { body } = useMemo(() => previewBody(template, timestamp), [template, timestamp]);
  const { url, method = 'POST', headers = [], authType = 'none' } = config;
  const origin = webhookOrigin(url);
  const request = [
    method + ' ' + (origin ? origin + '/…' : '••••••'),
    'Content-Type: application/json',
    authType !== 'none' && 'Authorization: ' + (authType === 'basic' ? 'Basic' : 'Bearer') + ' ••••••',
    ...headers.map(({ name }) => name && name + ': ••••••'),
  ].filter(Boolean);
  return (
    <aside className={styles.preview}>
      <div>{t('connector.preview')}</div>
      <pre>
        <code>
          {request.join('\n')}
          {'\n\n'}
          {body ?? t('connector.previewInvalid')}
        </code>
      </pre>
    </aside>
  );
};

export default WebhookPreview;

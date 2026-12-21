import { useState } from 'react';
import { Alert, App, Button, Checkbox, Form, Space, Spin } from 'antd';
import {
  getAlarmNotifications,
  putAlarmNotifications,
  type AlarmNotificationConfig,
} from '@/apis/core-api/fleet-alarms';
import HelpTooltip from '@/components/help-tooltip';
import { canSendToConnector } from '@/apis/core-api/connector';
import { useBaseStore } from '@/stores/base';
import { useTranslate } from '@/hooks';
import RecipientSelector, {
  type RecipientSubjectValue,
  recipientSubjects,
  selectedAlarmRecipients,
} from '@/components/notification-recipients';
import { useAlarmRead } from './alarm-targets';
import styles from './FleetAlarms.module.scss';

interface NotificationDraft extends Pick<AlarmNotificationConfig, 'onOpen' | 'onResolved'> {
  recipients: RecipientSubjectValue[];
}

function NotificationForm({ initial, onReload }: { initial: AlarmNotificationConfig; onReload: () => void }) {
  const t = useTranslate('fleet.alarm');
  const { message } = App.useApp();
  const [config, setConfig] = useState(initial);
  const canSend = useBaseStore(canSendToConnector);
  const locked = !canSend && !!config.connectorIds?.length;
  const [saving, setSaving] = useState(false);
  const [conflict, setConflict] = useState(false);

  const submit = async ({ recipients, ...fields }: NotificationDraft) => {
    if (saving || conflict || locked) return;
    setSaving(true);
    try {
      const stored = await putAlarmNotifications({ ...config, ...fields, ...selectedAlarmRecipients(recipients) });
      setConfig(stored);
      message.success(t('settingsSaved'));
    } catch (error) {
      const failure = error as { code?: number; error?: { code?: string } };
      if (failure?.code === 409 || failure?.error?.code === 'CONFLICT') {
        setConflict(true);
      } else {
        message.error(t('notificationSaveFailed'));
      }
    } finally {
      setSaving(false);
    }
  };

  return (
    <Form<NotificationDraft>
      layout="vertical"
      disabled={saving || conflict || locked}
      initialValues={{
        recipients: recipientSubjects(initial),
        onOpen: initial.onOpen,
        onResolved: initial.onResolved,
      }}
      onFinish={(value) => void submit(value)}
    >
      <Form.Item
        name="recipients"
        label={
          <Space>
            {t('recipients')}
            <HelpTooltip title={t('recipientsHelp')} />
          </Space>
        }
      >
        <RecipientSelector includeConnectors={canSend} disabled={saving || conflict || locked} />
      </Form.Item>
      {locked && <Alert type="warning" showIcon message={t('connectorAccessRequired')} />}
      <Space wrap>
        <Form.Item name="onOpen" valuePropName="checked">
          <Checkbox>{t('notifyOpen')}</Checkbox>
        </Form.Item>
        <Form.Item name="onResolved" valuePropName="checked">
          <Checkbox>{t('notifyResolved')}</Checkbox>
        </Form.Item>
      </Space>
      {conflict ? (
        <Alert
          type="warning"
          showIcon
          message={t('notificationConflict')}
          action={
            <Button disabled={false} onClick={onReload}>
              {t('refresh')}
            </Button>
          }
        />
      ) : (
        <div>
          <Button type="primary" htmlType="submit" loading={saving}>
            {t('save')}
          </Button>
        </div>
      )}
    </Form>
  );
}

export default function FleetAlarmNotifications() {
  const t = useTranslate('fleet.alarm');
  const settings = useAlarmRead(getAlarmNotifications);
  return (
    <section className={styles['notification-panel']}>
      {settings.failed ? (
        <Alert
          type="error"
          showIcon
          message={t('notificationsLoadFailed')}
          action={<Button onClick={settings.refresh}>{t('refresh')}</Button>}
        />
      ) : settings.data && !settings.loading ? (
        <NotificationForm key={settings.data.revision} initial={settings.data} onReload={settings.refresh} />
      ) : (
        <Spin spinning={settings.loading} />
      )}
    </section>
  );
}

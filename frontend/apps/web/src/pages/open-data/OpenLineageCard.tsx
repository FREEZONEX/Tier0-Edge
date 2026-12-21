import { useCallback, useEffect, useState } from 'react';
import { App, Button, Checkbox, Form, Input, InputNumber, Select, Space, Switch, Table, Tag } from 'antd';
import { FlowData, Renew } from '@carbon/icons-react';
import { AuthButton, AuthWrapper, ComDrawer, HelpTooltip } from '@/components';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import {
  getOpenLineage,
  syncOpenLineage,
  updateOpenLineage,
  type OpenLineageAuthType,
  type OpenLineageProfile,
  type OpenLineageSettings,
  type OpenLineageView,
} from '@/apis/core-api/open-lineage';
import { formatTimestamp } from '@/utils/format';
import cardStyles from './index.module.scss';
import styles from './OpenLineageCard.module.scss';

const profiles: OpenLineageProfile[] = ['atlan', 'snowflake', 'generic'];
const authTypes: OpenLineageAuthType[] = ['bearer', 'none'];

const endpointExamples: Record<OpenLineageProfile, string> = {
  atlan: 'https://<tenant>.atlan.com',
  snowflake: 'https://<account>.snowflakecomputing.com',
  generic: 'https://marquez.example.com',
};

const endpointPattern = /^https?:\/\/[^\s/?#@]+[^\s?#]*$/i;

type FormValues = Omit<OpenLineageSettings, 'revision' | 'updatedAt' | 'hasToken'> & { token?: string };

// A saved token is bound to the scheme, host and port it was entered for.
const originOf = (value?: string) => {
  try {
    return new URL(value || '').origin.toLowerCase();
  } catch {
    return '';
  }
};

const hostOf = (value?: string) => {
  try {
    return new URL(value || '').host;
  } catch {
    return value || '';
  }
};

const label = (text: string, help?: string) => (
  <Space size={4}>
    {text}
    {help ? <HelpTooltip title={help} /> : null}
  </Space>
);

export default function OpenLineageCard() {
  const t = useTranslate('OpenLineage');
  const common = useTranslate();
  const { message, modal } = App.useApp();
  const [view, setView] = useState<OpenLineageView>();
  const [loadFailed, setLoadFailed] = useState(false);
  const [open, setOpen] = useState(false);
  const [saving, setSaving] = useState(false);
  const [syncing, setSyncing] = useState(false);
  const [form] = Form.useForm<FormValues>();
  const profile = (Form.useWatch('profile', form) as OpenLineageProfile | undefined) || 'atlan';
  const authType = Form.useWatch('authType', form) as OpenLineageAuthType | undefined;
  const endpoint = Form.useWatch('endpoint', form) as string | undefined;

  const load = useCallback(async (signal?: AbortSignal) => {
    try {
      const next = await getOpenLineage(signal);
      setView(next);
      setLoadFailed(false);
      return next;
    } catch {
      if (!signal?.aborted) setLoadFailed(true);
      return undefined;
    }
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    getOpenLineage(controller.signal)
      .then((next) => {
        setView(next);
        setLoadFailed(false);
      })
      .catch(() => {
        if (!controller.signal.aborted) setLoadFailed(true);
      });
    return () => controller.abort();
  }, []);

  const openDrawer = async () => {
    const current = (await load()) || view;
    if (!current) return;
    form.setFieldsValue({ ...current.settings, token: undefined });
    setOpen(true);
  };

  const onProfileChange = (next: OpenLineageProfile) => {
    const path = form.getFieldValue('path');
    const defaults = Object.values(view?.defaultPaths || {});
    if (!path || defaults.includes(path)) {
      form.setFieldValue('path', view?.defaultPaths?.[next]);
    }
  };

  const save = async () => {
    const values = await form.validateFields();
    setSaving(true);
    try {
      const token = values.token?.trim();
      const next = await updateOpenLineage({
        ...values,
        token: token || undefined,
        revision: view?.settings.revision || 0,
      });
      setView(next);
      form.setFieldsValue({ ...next.settings, token: undefined });
      message.success(t('saved'));
    } catch {
      // The request layer already shows the server message.
    } finally {
      setSaving(false);
    }
  };

  const sync = async (full: boolean) => {
    setSyncing(true);
    try {
      const next = await syncOpenLineage(full);
      setView(next);
      message.success(t('syncStarted'));
    } catch {
      // The request layer already shows the server message.
    } finally {
      setSyncing(false);
    }
  };

  const confirmResend = () =>
    modal.confirm({
      title: t('resendAll'),
      content: t('resendAllConfirm'),
      okText: common('common.confirm'),
      cancelText: common('common.cancel'),
      onOk: () => sync(true),
    });

  const settings = view?.settings;
  const status = view?.status;
  // The saved token is reused only while the address keeps its scheme, host and port.
  const keepsSavedToken = (value?: string) =>
    !!settings?.hasToken && !view?.tokenUnreadable && originOf(value) === originOf(settings.endpoint);

  const statusTag = settings?.enabled ? (
    <Tag color="success" bordered={false}>
      {t('enabled')}
    </Tag>
  ) : (
    <Tag bordered={false}>{t('disabled')}</Tag>
  );

  const renderSummary = () => {
    if (loadFailed) return <span className={styles.muted}>{t('loadFailed')}</span>;
    if (!view) return null;
    return (
      <div className={styles.summary}>
        <div>
          {statusTag}
          {settings?.endpoint ? (
            <span>
              {t('destination')}: {hostOf(settings.endpoint)}
            </span>
          ) : null}
        </div>
        {settings?.enabled ? (
          <div className={styles.muted}>
            {t('lastRun')}: {status?.lastRunAt ? formatTimestamp(status.lastRunAt) : t('never')} · {t('jobs')}{' '}
            {status?.jobs ?? 0} · {t('delivered')} {status?.delivered ?? 0} · {t('pending')}{' '}
            {(status?.pending ?? 0) + (status?.retrying ?? 0)} · {t('failed')} {status?.failed ?? 0}
          </div>
        ) : null}
        {view.tokenUnreadable ? <div className={styles.error}>{t('tokenUnreadable')}</div> : null}
        {status?.lastError ? <div className={styles.error}>{status.lastError}</div> : null}
      </div>
    );
  };

  return (
    <AuthWrapper auth={ButtonPermission['OpenData.openLineageManage']}>
      <section className={cardStyles.accessCard} aria-label={t('title')}>
        <div className={cardStyles.accessCardTitle}>
          <span className={cardStyles.accessIcon}>
            <FlowData size={20} />
          </span>
          <strong>{t('title')}</strong>
        </div>
        <p>{t('description')}</p>
        {renderSummary()}
        <Space className={styles.actions}>
          <AuthButton auth={ButtonPermission['OpenData.openLineageManage']} type="primary" onClick={openDrawer}>
            {t('configure')}
          </AuthButton>
          {settings?.enabled ? (
            <AuthButton
              auth={ButtonPermission['OpenData.openLineageManage']}
              icon={<Renew size={16} />}
              loading={syncing}
              onClick={() => sync(false)}
            >
              {t('syncNow')}
            </AuthButton>
          ) : null}
        </Space>
      </section>
      <ComDrawer
        open={open}
        width={640}
        title={t('title')}
        onClose={() => setOpen(false)}
        destroyOnHidden
        styles={{ body: { padding: 24 } }}
        footer={
          <Space className={styles.footer}>
            <Button onClick={() => setOpen(false)}>{common('common.cancel')}</Button>
            <Button type="primary" loading={saving} onClick={save}>
              {common('common.save')}
            </Button>
          </Space>
        }
      >
        <Form form={form} layout="vertical" requiredMark={false}>
          <Form.Item name="enabled" label={t('enable')} valuePropName="checked">
            <Switch />
          </Form.Item>
          <Form.Item name="profile" label={label(t('profile'), t('profileHelp'))} rules={[{ required: true }]}>
            <Select
              options={profiles.map((profile) => ({ value: profile, label: t(`profile.${profile}`) }))}
              onChange={onProfileChange}
            />
          </Form.Item>
          <Form.Item
            name="endpoint"
            label={label(t('endpoint'), t('endpointHelp'))}
            dependencies={['enabled']}
            rules={[
              ({ getFieldValue }) => ({
                required: !!getFieldValue('enabled'),
                whitespace: true,
                message: t('endpointRequired'),
              }),
              { pattern: endpointPattern, message: t('endpointInvalid') },
              { max: 2048 },
            ]}
          >
            <Input placeholder={endpointExamples[profile]} autoComplete="off" />
          </Form.Item>
          <Form.Item name="authType" label={t('authType')}>
            <Select options={authTypes.map((value) => ({ value, label: t(`authType.${value}`) }))} />
          </Form.Item>
          {authType !== 'none' ? (
            <Form.Item
              name="token"
              label={label(t('token'), t('tokenHelp'))}
              dependencies={['enabled', 'authType', 'endpoint']}
              rules={[
                ({ getFieldValue }) => ({
                  validator: (_, value?: string) => {
                    if (value?.trim() || !getFieldValue('enabled') || keepsSavedToken(getFieldValue('endpoint'))) {
                      return Promise.resolve();
                    }
                    return Promise.reject(new Error(t('tokenRequired')));
                  },
                }),
              ]}
            >
              <Input.Password
                autoComplete="new-password"
                placeholder={keepsSavedToken(endpoint) ? t('tokenKeep') : undefined}
              />
            </Form.Item>
          ) : null}
          <Form.Item name="path" label={label(t('path'), t('pathHelp'))}>
            <Input placeholder={view?.defaultPaths?.[profile]} />
          </Form.Item>
          <Form.Item
            name="jobNamespace"
            label={label(t('jobNamespace'), t('jobNamespaceHelp'))}
            dependencies={['enabled']}
            rules={[
              ({ getFieldValue }) => ({
                required: !!getFieldValue('enabled'),
                whitespace: true,
                message: t('jobNamespaceRequired'),
              }),
              { max: 255 },
            ]}
          >
            <Input />
          </Form.Item>
          <Form.Item name="datasetNamespace" label={label(t('datasetNamespace'), t('datasetNamespaceHelp'))}>
            <Input placeholder={view?.defaultDatasetNamespace} />
          </Form.Item>
          <Form.Item name="intervalSeconds" label={label(t('interval'), t('intervalHelp'))}>
            <InputNumber min={60} max={86400} step={60} addonAfter={t('seconds')} style={{ width: 200 }} />
          </Form.Item>
          <Form.Item name="includeApps" valuePropName="checked">
            <Checkbox>{label(t('includeApps'), t('includeAppsHelp'))}</Checkbox>
          </Form.Item>
        </Form>
        {settings?.enabled ? (
          <div className={styles.status}>
            <div className={styles.statusHeader}>
              <strong>{t('status')}</strong>
              <Space>
                <Button size="small" loading={syncing} onClick={() => sync(false)}>
                  {t('syncNow')}
                </Button>
                <Button size="small" loading={syncing} onClick={confirmResend}>
                  {t('resendAll')}
                </Button>
              </Space>
            </div>
            <div className={styles.muted}>
              {t('lastRun')}: {status?.lastRunAt ? formatTimestamp(status.lastRunAt) : t('never')} · {t('jobs')}{' '}
              {status?.jobs ?? 0} · {t('delivered')} {status?.delivered ?? 0} · {t('pending')}{' '}
              {(status?.pending ?? 0) + (status?.retrying ?? 0)} · {t('failed')} {status?.failed ?? 0}
            </div>
            {status?.failures?.length ? (
              <Table
                size="small"
                rowKey="job"
                pagination={false}
                dataSource={status.failures}
                columns={[
                  { title: t('job'), dataIndex: 'job', ellipsis: true },
                  { title: t('attempts'), dataIndex: 'attempts', width: 80 },
                  { title: t('error'), dataIndex: 'error', ellipsis: true },
                ]}
              />
            ) : null}
          </div>
        ) : null}
      </ComDrawer>
    </AuthWrapper>
  );
}

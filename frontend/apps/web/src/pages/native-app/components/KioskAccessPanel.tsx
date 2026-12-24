import { useEffect, useRef, useState } from 'react';
import {
  Alert,
  App,
  Button,
  Card,
  Checkbox,
  Descriptions,
  Empty,
  Flex,
  Form,
  Input,
  InputNumber,
  Select,
  Spin,
  Switch,
  Tag,
  Typography,
} from 'antd';
import { Monitor, RefreshCw } from 'lucide-react';
import ProModal from '@/components/pro-modal';
import {
  approveKiosk,
  getKioskAccess,
  kioskError,
  kioskScreenPath,
  kioskState,
  revokeKiosk,
  saveKioskHttpPolicy,
  type KioskAccess,
  type KioskGrant,
  type PairScreen,
} from '@/apis/core-api/native-app-kiosk';
import { parseKioskNetworks } from '@/apis/core-api/native-app-kiosk-networks';
import { useTranslate } from '@/hooks';

const time = (ms: number) => new Date(ms + 8 * 3600000).toISOString().slice(0, 19).replace('T', ' ') + ' UTC+8';

function HttpPolicyDialog({
  access,
  enable,
  saving,
  onSave,
  onCancel,
}: {
  access: KioskAccess;
  enable: boolean;
  saving: boolean;
  onSave: (networks: string) => void;
  onCancel: () => void;
}) {
  const t = useTranslate();
  const [form] = Form.useForm<{ networks: string }>();
  const validate = async (_: unknown, value = '') => {
    if (!parseKioskNetworks(value)) throw new Error(t('nativeApp.kiosk.invalidNetworks'));
  };
  return (
    <ProModal
      open
      fullScreenable={false}
      width={560}
      styles={{ body: { maxHeight: '65vh', overflowY: 'auto' } }}
      footer={(buttons) => buttons}
      title={t(enable ? 'nativeApp.kiosk.httpTitle' : 'nativeApp.kiosk.httpDisable')}
      confirmLoading={saving}
      onCancel={onCancel}
      onOk={() => (enable ? form.submit() : onSave(''))}
      okText={t(enable ? 'common.save' : 'nativeApp.kiosk.httpDisable')}
      okButtonProps={{ danger: !enable }}
      cancelText={t('common.cancel')}
    >
      <Flex vertical gap="middle">
        {enable && (
          <>
            <Alert
              type="warning"
              showIcon
              message={t('nativeApp.kiosk.httpRisk')}
              description={t('nativeApp.kiosk.httpSetup')}
            />
            <Form
              name="display-networks"
              layout="vertical"
              form={form}
              disabled={saving}
              initialValues={{ networks: access.httpPolicy.cidrs.join('\n') }}
              onFinish={({ networks }) => onSave(networks)}
            >
              <Form.Item
                name="networks"
                label={t('nativeApp.kiosk.networks')}
                required
                rules={[{ validator: validate }]}
                validateTrigger="onBlur"
                extra={t('nativeApp.kiosk.networksHint')}
                style={{ marginBottom: 0 }}
              >
                <Input.TextArea autoFocus spellCheck={false} autoSize={{ minRows: 3, maxRows: 6 }} />
              </Form.Item>
            </Form>
          </>
        )}
        {access.httpPolicy.enabled && <Typography.Text>{t('nativeApp.kiosk.httpImpact')}</Typography.Text>}
      </Flex>
    </ProModal>
  );
}

function PairFields({ access, name }: { access: KioskAccess; name: string }) {
  const t = useTranslate();
  const key = Form.useWatch('viewKey');
  const continuous = Form.useWatch('continuous');
  const view = access.views.find((item) => item.key === key) ?? access.views[0];
  return (
    <>
      <Typography.Paragraph strong>
        {name} · {access.version}
      </Typography.Paragraph>
      <Form.Item label={t('nativeApp.kiosk.view')} name="viewKey" rules={[{ required: true }]}>
        <Select
          options={access.views.map((item) => ({
            value: item.key,
            label: item.name ? item.name + ' · ' + item.key : item.key,
            disabled: !item.scopeHash,
          }))}
        />
      </Form.Item>
      <Alert
        type="info"
        message={view.description}
        style={{ marginBottom: 20 }}
        description={
          <Descriptions size="small" column={1} contentStyle={{ overflowWrap: 'anywhere' }}>
            <Descriptions.Item label={t('nativeApp.kiosk.release')}>{access.releaseId}</Descriptions.Item>
            <Descriptions.Item label={t('nativeApp.kiosk.entry')}>{view.entryPath}</Descriptions.Item>
            <Descriptions.Item label={t('nativeApp.kiosk.paths')}>{view.readPaths.join(', ')}</Descriptions.Item>
          </Descriptions>
        }
      />
      <Flex wrap gap="middle">
        <Form.Item
          name="name"
          label={t('nativeApp.kiosk.name')}
          style={{ flex: '1 1 190px' }}
          rules={[{ required: true, whitespace: true, max: 64 }]}
        >
          <Input autoFocus autoComplete="off" maxLength={64} />
        </Form.Item>
        <Form.Item
          name="code"
          label={t('nativeApp.kiosk.code')}
          style={{ flex: '1 1 190px' }}
          normalize={(value: string) => value.trim().toUpperCase()}
          rules={[{ required: true, pattern: /^[A-Z2-7]{10}$/, message: t('nativeApp.kiosk.codeHint') }]}
        >
          <Input autoComplete="off" spellCheck={false} maxLength={10} />
        </Form.Item>
      </Flex>
      <Flex wrap gap="middle" align="end">
        <Form.Item
          name="hours"
          label={t('nativeApp.kiosk.hours')}
          rules={continuous ? [] : [{ required: true, type: 'integer', min: 1, max: 8760 }]}
        >
          <InputNumber disabled={continuous} min={1} max={8760} style={{ width: '100%' }} />
        </Form.Item>
        <Form.Item name="continuous" valuePropName="checked">
          <Checkbox>{t('nativeApp.kiosk.untilRevoked')}</Checkbox>
        </Form.Item>
      </Flex>
    </>
  );
}

function DeviceCard({ access, grant, onRevoke }: { access: KioskAccess; grant: KioskGrant; onRevoke: () => void }) {
  const t = useTranslate();
  const state = kioskState(access, grant);
  const current = state === 'nativeApp.kiosk.active';
  const view = current && access.views.find((item) => item.key === grant.viewKey);
  return (
    <Card size="small">
      <Flex wrap gap="small" align="center" justify="space-between" style={{ marginBottom: 12 }}>
        <Flex gap="small" align="center" wrap>
          <Typography.Text strong style={{ overflowWrap: 'anywhere' }}>
            {grant.name}
          </Typography.Text>
          <Tag color={current ? 'success' : undefined}>{t(state)}</Tag>
        </Flex>
        {!grant.revokedAt && (
          <Button size="small" danger onClick={onRevoke}>
            {t('nativeApp.kiosk.revoke')}
          </Button>
        )}
      </Flex>
      <Descriptions
        size="small"
        column={{ xs: 1, sm: 1, md: 1, lg: 2, xl: 2, xxl: 2 }}
        contentStyle={{ overflowWrap: 'anywhere' }}
      >
        <Descriptions.Item label={t('nativeApp.kiosk.view')}>
          {view && view.name ? view.name + ' · ' : ''}
          {grant.viewKey}
        </Descriptions.Item>
        <Descriptions.Item label={t('nativeApp.kiosk.expires')}>
          {grant.expiresAt ? time(grant.expiresAt) : t('nativeApp.kiosk.untilRevoked')}
        </Descriptions.Item>
        <Descriptions.Item label={t('nativeApp.kiosk.created')}>{time(grant.createdAt)}</Descriptions.Item>
        <Descriptions.Item label={t('nativeApp.kiosk.seen')}>
          {grant.lastSeenAt ? time(grant.lastSeenAt) : t('nativeApp.kiosk.never')}
        </Descriptions.Item>
        {view && <Descriptions.Item label={t('nativeApp.kiosk.entry')}>{view.entryPath}</Descriptions.Item>}
        {view && <Descriptions.Item label={t('nativeApp.kiosk.paths')}>{view.readPaths.join(', ')}</Descriptions.Item>}
        {!!grant.revokedAt && (
          <Descriptions.Item label={t('nativeApp.kiosk.revokedAt')}>{time(grant.revokedAt)}</Descriptions.Item>
        )}
      </Descriptions>
    </Card>
  );
}

export default function KioskAccessPanel({ appId, name }: { appId: string; name: string }) {
  const t = useTranslate();
  const { message } = App.useApp();
  const [access, setAccess] = useState<KioskAccess>();
  const [failure, setFailure] = useState('');
  const [dialog, setDialog] = useState<'pair' | 'editHTTP' | 'disableHTTP' | KioskGrant>();
  const [form] = Form.useForm<PairScreen>();
  const request = useRef<AbortController>();
  const [saving, setSaving] = useState(false);

  const [revision, setRevision] = useState(0);
  const reload = () => {
    setFailure('');
    setAccess(undefined);
    setRevision((value) => value + 1);
  };

  useEffect(() => {
    const controller = new AbortController();
    request.current = controller;
    const { signal } = controller;
    getKioskAccess(appId, signal).then(
      (result) => {
        if (!signal.aborted) setAccess(result);
      },
      (error) => {
        if (!signal.aborted) setFailure(kioskError(error));
      }
    );
    return () => request.current?.abort();
  }, [appId, revision]);

  const refresh = (
    <Button icon={<RefreshCw size={14} />} onClick={reload} disabled={saving}>
      {t('common.refresh')}
    </Button>
  );
  if (failure) return <Alert type="warning" showIcon message={t(failure)} action={refresh} />;
  if (!access || access.appId !== appId) return <Spin />;

  async function save(action: (signal: AbortSignal) => Promise<unknown>, success: string) {
    if (saving) return;
    const controller = new AbortController();
    request.current = controller;
    setSaving(true);
    try {
      await action(controller.signal);
    } catch (error) {
      if (controller.signal.aborted) return;
      const reason = kioskError(error);
      if (dialog === 'pair' && reason === 'nativeApp.kiosk.invalidCode') {
        form.setFields([{ name: 'code', errors: [t(reason)] }]);
        return;
      }
      setDialog(undefined);
      setFailure(reason);
      return;
    } finally {
      if (!controller.signal.aborted) setSaving(false);
    }
    if (controller.signal.aborted) return;
    setDialog(undefined);
    message.success(t(success));
    reload();
  }

  const path = kioskScreenPath(access);
  const hasViews = !!access.releaseId && access.views.some((view) => view.scopeHash);
  const { httpPolicy } = access;
  const revoke = typeof dialog === 'object' ? dialog : undefined;
  return (
    <Flex vertical gap="middle">
      {hasViews && (
        <Card size="small">
          <Flex vertical gap="small">
            <Flex wrap gap="small" justify="space-between" align="center">
              <Flex gap="small" align="center">
                <Switch
                  aria-label={t('nativeApp.kiosk.httpTitle')}
                  checked={httpPolicy.enabled}
                  disabled={saving}
                  onChange={(enabled) => setDialog(enabled ? 'editHTTP' : 'disableHTTP')}
                />
                <Typography.Text strong>{t('nativeApp.kiosk.httpTitle')}</Typography.Text>
              </Flex>
              {httpPolicy.enabled && (
                <Button size="small" disabled={saving} onClick={() => setDialog('editHTTP')}>
                  {t('nativeApp.kiosk.editNetworks')}
                </Button>
              )}
            </Flex>
            {httpPolicy.enabled && (
              <Typography.Text type="secondary" style={{ overflowWrap: 'anywhere' }}>
                {t('nativeApp.kiosk.networks')} · {httpPolicy.cidrs.join(', ')}
              </Typography.Text>
            )}
            {httpPolicy.enabled && !access.httpLAN && (
              <Typography.Text>{t('nativeApp.kiosk.httpPairHint')}</Typography.Text>
            )}
            {access.httpLAN && (
              <Alert
                type="warning"
                showIcon
                message={t('nativeApp.kiosk.httpRisk')}
                description={!httpPolicy.enabled && t('nativeApp.kiosk.httpOff')}
              />
            )}
          </Flex>
        </Card>
      )}
      {path && (
        <Alert
          type="info"
          showIcon
          message={t('nativeApp.kiosk.intro')}
          description={
            <Typography.Text copyable code style={{ overflowWrap: 'anywhere' }}>
              {window.location.origin + path}
            </Typography.Text>
          }
        />
      )}
      {!hasViews && <Alert type="info" showIcon message={t('nativeApp.kiosk.noViews')} />}
      <Flex wrap gap="small" justify="space-between" align="center">
        <Typography.Text strong>
          {t('nativeApp.kiosk.devices')} ({access.grants.length})
        </Typography.Text>
        <Flex gap="small" wrap>
          {refresh}
          {path && (
            <Button type="primary" icon={<Monitor size={16} />} onClick={() => setDialog('pair')}>
              {t('nativeApp.kiosk.new')}
            </Button>
          )}
        </Flex>
      </Flex>
      {!access.grants.length && <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('nativeApp.kiosk.empty')} />}
      {access.grants.map((grant) => (
        <DeviceCard key={grant.id} access={access} grant={grant} onRevoke={() => setDialog(grant)} />
      ))}
      {(dialog === 'editHTTP' || dialog === 'disableHTTP') && (
        <HttpPolicyDialog
          access={access}
          enable={dialog === 'editHTTP'}
          saving={saving}
          onCancel={() => !saving && setDialog(undefined)}
          onSave={(networks) =>
            void save(
              (signal) => saveKioskHttpPolicy(access, dialog === 'editHTTP', networks, signal),
              'nativeApp.kiosk.policySaved'
            )
          }
        />
      )}
      {dialog === 'pair' && path && (
        <ProModal
          open
          fullScreenable={false}
          width={560}
          styles={{ body: { maxHeight: '65vh', overflowY: 'auto' } }}
          footer={(buttons) => buttons}
          title={t('nativeApp.kiosk.new')}
          confirmLoading={saving}
          onCancel={() => !saving && setDialog(undefined)}
          onOk={() => form.submit()}
          okText={t('nativeApp.kiosk.confirm')}
          cancelText={t('common.cancel')}
        >
          <Form
            name="pair-screen"
            layout="vertical"
            form={form}
            disabled={saving}
            preserve={false}
            initialValues={{ viewKey: access.views[0].key, hours: 24, continuous: false }}
            onFinish={(values) =>
              void save((signal) => approveKiosk(access, values, signal), 'nativeApp.kiosk.approved')
            }
          >
            <PairFields access={access} name={name} />
          </Form>
        </ProModal>
      )}
      {revoke && (
        <ProModal
          open
          fullScreenable={false}
          width={460}
          footer={(buttons) => buttons}
          title={t('nativeApp.kiosk.revokeConfirm')}
          confirmLoading={saving}
          onCancel={() => !saving && setDialog(undefined)}
          okButtonProps={{ danger: true }}
          onOk={() => void save((signal) => revokeKiosk(appId, revoke.id, signal), 'nativeApp.kiosk.revoked')}
          okText={t('nativeApp.kiosk.revoke')}
          cancelText={t('common.cancel')}
        >
          <Typography.Paragraph strong style={{ overflowWrap: 'anywhere' }}>
            {name} · {revoke.name} · {revoke.viewKey}
          </Typography.Paragraph>
          <Typography.Paragraph>
            {t('nativeApp.kiosk.deviceId')} {revoke.id}
          </Typography.Paragraph>
          <Typography.Paragraph>{t('nativeApp.kiosk.revokeHint')}</Typography.Paragraph>
        </ProModal>
      )}
    </Flex>
  );
}

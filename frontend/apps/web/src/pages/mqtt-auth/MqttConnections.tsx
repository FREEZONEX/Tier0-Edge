import { useEffect, useId, useMemo, useReducer, useRef, useState, type Key } from 'react';
import { Alert, App, Button, Dropdown, Form, Input, Select, Switch, Tag, type InputRef } from 'antd';
import { Add, Copy, Renew, OverflowMenuHorizontal, Search, CheckmarkOutline, CloseOutline } from '@carbon/icons-react';
import ProTable from '@/components/pro-table';
import ProModal from '@/components/pro-modal';
import { AuthButton } from '@/components/auth';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { copyToClipboard } from '@/utils/common';
import { MAX_LENGTHS } from '@/utils/limits';
import { hasPermission } from '@/utils/auth';
import { formatTimestamp } from '@/utils/format';
import { openConfirmModal } from '@/components/confirm-modal';
import {
  createMqttAuthClient,
  deleteMqttAuthClient,
  disableMqttAuthClient,
  enableMqttAuthClient,
  resetMqttAuthPassword,
  disconnectMqttSession,
  type MqttAuthClient,
  type MqttSession,
} from '@/apis/core-api/mqtt-auth';
import {
  loadConnections,
  filterConnections,
  type ConnectionSnapshot,
  type ConnectionRow,
} from '@/apis/core-api/mqtt-connections';
import MqttIdentity, { IdentityValue } from './MqttIdentity';
import ComEllipsis from '@/components/com-ellipsis';
import styles from './index.module.scss';

export default function MqttConnections({ initialClientId = '' }: { initialClientId?: string }) {
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const [form] = Form.useForm();
  const formId = useId();
  const nameInput = useRef<InputRef>(null);
  const [snapshot, setSnapshot] = useState<ConnectionSnapshot>();
  const [loading, setLoading] = useState(true);
  const [revision, refresh] = useReducer((n) => n + 1, 0);
  const reload = () => {
    setLoading(true);
    refresh();
  };
  const [keyword, setKeyword] = useState(initialClientId);
  const [exactClientId, setExactClientId] = useState(initialClientId);
  const [status, setStatus] = useState('all');
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(10);
  const [expanded, setExpanded] = useState<readonly Key[]>();
  const [creating, setCreating] = useState(false);
  const [saving, setSaving] = useState(false);
  const [credential, setCredential] = useState<MqttAuthClient>();
  useEffect(() => {
    const controller = new AbortController();
    loadConnections(controller.signal)
      .then((next) => {
        if (!controller.signal.aborted) setSnapshot(next);
      })
      .catch(() => {
        if (!controller.signal.aborted) setSnapshot(undefined);
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  }, [revision]);
  const filtered = useMemo(
    () => (snapshot ? filterConnections(snapshot, keyword, exactClientId, status) : []),
    [snapshot, keyword, exactClientId, status]
  );
  const currentPage = Math.min(page, Math.max(1, Math.ceil(filtered.length / pageSize)));
  if (currentPage !== page) setPage(currentPage);
  const visible = filtered.slice((currentPage - 1) * pageSize, currentPage * pageSize);
  const rows: ConnectionRow[] = visible.map((row) =>
    row.sessions.length > 1
      ? {
          ...row,
          children: row.sessions.map((session) => ({
            key: `child:${session.clientId}`,
            child: true,
            sessions: [session],
          })),
        }
      : row
  );
  const autoExpanded = keyword.trim()
    ? visible
        .filter(
          (row) =>
            row.sessions.length > 1 &&
            row.sessions.some((session) =>
              exactClientId
                ? session.clientId === exactClientId
                : [session.clientId, session.ip].some((value) =>
                    value.toLowerCase().includes(keyword.trim().toLowerCase())
                  )
            )
        )
        .map((row) => row.key)
    : [];
  const confirm = (record: MqttAuthClient, kind: 'reset' | 'delete' | 'enable' | 'disable') => {
    openConfirmModal(modal, {
      title: t(`mqttAuth.${kind}Title`),
      content: kind === 'reset' ? t('mqttAuth.resetPasswordContent') : record.name,
      danger: kind === 'delete',
      onOk: async () => {
        const result = await {
          reset: resetMqttAuthPassword,
          delete: deleteMqttAuthClient,
          enable: enableMqttAuthClient,
          disable: disableMqttAuthClient,
        }[kind](record.id);
        if (kind === 'reset') setCredential(result);
        reload();
      },
    });
  };
  const disconnect = (session: MqttSession) =>
    openConfirmModal(modal, {
      title: t('mqttAuth.disconnectTitle'),
      content: t('mqttAuth.disconnectHint', { clientId: session.clientId }),
      onOk: async () => {
        await disconnectMqttSession(session.clientId);
        reload();
      },
    });
  const single = (row: ConnectionRow) => (row.sessions.length === 1 ? row.sessions[0] : undefined);
  const actions = (row: ConnectionRow) => {
    const session = single(row),
      saved = row.credential;
    const toggle = saved?.authStatus === 1 ? 'disable' : 'enable';
    const items = [
      ...(session && hasPermission(ButtonPermission['MqttAuth.disconnect'])
        ? [{ key: 'disconnect', label: t('mqttAuth.disconnect'), onClick: () => disconnect(session) }]
        : []),
      ...(saved
        ? (['reset', toggle, 'delete'] as const)
            .filter((kind) => hasPermission(ButtonPermission[`MqttAuth.${kind}`]))
            .map((kind) => ({
              key: kind,
              label: t(kind === 'delete' ? 'common.delete' : `mqttAuth.${kind}`),
              danger: kind === 'delete',
              onClick: () => confirm(saved, kind),
            }))
        : []),
    ];
    return items.length ? (
      <Dropdown trigger={['click']} menu={{ items }}>
        <Button type="text" icon={<OverflowMenuHorizontal size={16} />} aria-label={t('common.operation')} />
      </Dropdown>
    ) : null;
  };
  return (
    <>
      <div className={styles.toolbar}>
        <h2>{t('mqttAuth.connections')}</h2>
        <div className={styles.controls}>
          <Select
            aria-label={t('mqttAuth.connectionStatus')}
            value={status}
            options={['all', 'online', 'offline'].map((value) => ({
              value,
              label: t(value === 'all' ? 'common.all' : `mqttAuth.${value}`),
            }))}
            onChange={(value) => {
              setStatus(value);
              setPage(1);
              setExpanded(undefined);
            }}
          />
          <Input
            prefix={<Search size={16} />}
            className={styles.search}
            allowClear
            value={keyword}
            placeholder={t('mqttAuth.connectionSearch')}
            onChange={(event) => {
              setKeyword(event.target.value);
              setExactClientId('');
              setPage(1);
              setExpanded(undefined);
            }}
          />
          <Button
            icon={<Renew size={16} />}
            aria-label={t('common.refresh')}
            title={t('common.refresh')}
            loading={loading}
            onClick={reload}
          />
          <AuthButton
            auth={ButtonPermission['MqttAuth.add']}
            type="primary"
            icon={<Add size={16} />}
            onClick={() => {
              form.resetFields();
              setCreating(true);
            }}
          >
            {t('mqttAuth.newCredentials')}
          </AuthButton>
        </div>
      </div>
      {!loading && !snapshot && <Alert type="error" showIcon message={t('mqttAuth.loadFailed')} />}
      {snapshot && !snapshot.brokerAvailable && (
        <Alert type="warning" showIcon message={t('mqttAuth.brokerUnavailable')} />
      )}
      {snapshot && !snapshot.credentialsAvailable && (
        <Alert type="warning" showIcon message={t('mqttAuth.credentialsUnavailable')} />
      )}
      <ProTable
        className={styles['connection-table']}
        columnFit={false}
        locale={{
          emptyText:
            !snapshot || !snapshot.brokerAvailable || !snapshot.credentialsAvailable ? (
              '—'
            ) : keyword || status !== 'all' ? (
              <div>
                {t('mqttAuth.noMatches')}{' '}
                <Button
                  type="link"
                  onClick={() => {
                    setKeyword('');
                    setExactClientId('');
                    setStatus('all');
                    setPage(1);
                  }}
                >
                  {t('common.clearFilters')}
                </Button>
              </div>
            ) : (
              <div>
                <strong>{t('mqttAuth.noConnections')}</strong>
                <div>{t('mqttAuth.noConnectionsHint')}</div>
              </div>
            ),
        }}
        rowKey="key"
        loading={loading}
        dataSource={rows}
        scroll={{ x: 1100 }}
        expandable={{ expandedRowKeys: expanded ?? autoExpanded, onExpandedRowsChange: setExpanded }}
        pagination={{
          current: currentPage,
          pageSize,
          total: filtered.length,
          showSizeChanger: true,
          onChange: (next, size) => {
            setPage(size === pageSize ? next : 1);
            setPageSize(size);
          },
        }}
        columns={[
          {
            title: t('mqttAuth.name'),
            key: 'name',
            width: 190,
            render: (_, row: ConnectionRow) => (
              <ComEllipsis title={[row.credential?.name, row.credential?.description].filter(Boolean).join(' · ')}>
                {row.child ? t('mqttAuth.clientId') : row.credential?.name || '—'}
              </ComEllipsis>
            ),
          },
          {
            title: `${t('mqttAuth.username')} / ${t('mqttAuth.clientId')}`,
            key: 'identity',
            width: 360,
            render: (_, row: ConnectionRow) => {
              const identity = single(row) ?? row.credential;
              if (row.child && identity) return <IdentityValue value={identity.clientId} />;
              return identity ? (
                <MqttIdentity
                  username={row.child ? '' : identity.username}
                  clientId={row.children ? '' : identity.clientId}
                />
              ) : (
                '—'
              );
            },
          },
          {
            title: t('mqttAuth.connectionStatus'),
            key: 'status',
            width: 116,
            render: (_, row: ConnectionRow) =>
              row.sessions.length ? (
                <Tag className={styles.status} color="success" icon={<CheckmarkOutline size={12} />}>
                  {t('mqttAuth.online')}
                </Tag>
              ) : snapshot?.brokerAvailable ? (
                <Tag className={styles.status} icon={<CloseOutline size={12} />}>
                  {t('mqttAuth.offline')}
                </Tag>
              ) : (
                '—'
              ),
          },
          { title: t('mqttAuth.ip'), key: 'ip', width: 160, render: (_, row: ConnectionRow) => single(row)?.ip || '—' },
          {
            title: t('mqttAuth.connectedAt'),
            key: 'connectedAt',
            width: 170,
            render: (_, row: ConnectionRow) => formatTimestamp(single(row)?.connectedAt) || '—',
          },
          {
            title: t('common.operation'),
            key: 'actions',
            width: 104,
            fixed: 'right',
            align: 'right',
            render: (_, row: ConnectionRow) => actions(row),
          },
        ]}
      />
      <ProModal
        open={creating}
        width={460}
        fullScreenable={false}
        title={t('mqttAuth.newCredentials')}
        afterOpenChange={(open) => open && nameInput.current?.focus()}
        onCancel={() => !saving && setCreating(false)}
        footer={(_, { CancelBtn, OkBtn }) => (
          <>
            <CancelBtn />
            <OkBtn />
          </>
        )}
        okText={t('common.create')}
        okButtonProps={{ htmlType: 'submit', form: formId }}
        cancelButtonProps={{ disabled: saving }}
        confirmLoading={saving}
      >
        <Form
          name={formId}
          form={form}
          layout="vertical"
          initialValues={{ clientIdRandomSuffixEnabled: true }}
          onFinish={async (values) => {
            if (saving) return;
            setSaving(true);
            try {
              const result = await createMqttAuthClient({ ...values, type: 'device' });
              setCreating(false);
              setCredential(result);
              reload();
            } finally {
              setSaving(false);
            }
          }}
        >
          <Form.Item
            name="name"
            label={t('mqttAuth.name')}
            rules={[
              { required: true, whitespace: true, message: t('mqttAuth.nameRequired') },
              {
                validator: (_, value) =>
                  [...(value || '')].length <= MAX_LENGTHS.connectionName
                    ? Promise.resolve()
                    : Promise.reject(new Error(t('mqttAuth.nameMaxLength'))),
              },
            ]}
          >
            <Input ref={nameInput} placeholder={t('mqttAuth.namePlaceholder')} autoComplete="off" />
          </Form.Item>
          <div className={styles['suffix-option']}>
            <label htmlFor={`${formId}-suffix`}>{t('mqttAuth.clientIdRandomSuffix')}</label>
            <Form.Item name="clientIdRandomSuffixEnabled" valuePropName="checked" noStyle>
              <Switch id={`${formId}-suffix`} />
            </Form.Item>
          </div>
        </Form>
      </ProModal>
      <ProModal
        open={!!credential}
        width={460}
        fullScreenable={false}
        title={t('mqttAuth.credentials')}
        onCancel={() => setCredential(undefined)}
        footer={
          <Button type="primary" onClick={() => setCredential(undefined)}>
            {t('common.done')}
          </Button>
        }
      >
        {credential && (
          <div className={styles['credential-fields']}>
            {(['clientId', 'username', 'password'] as const).map((field) => {
              const label = t(`mqttAuth.${field}`);
              const value = credential[field];
              const Field = field === 'password' ? Input.Password : Input;
              return (
                <div key={field} className={styles['credential-row']}>
                  <label htmlFor={`${formId}-${field}`}>{label}</label>
                  <Field id={`${formId}-${field}`} value={value} readOnly />
                  <Button
                    type="text"
                    icon={<Copy size={16} />}
                    aria-label={`${t('common.copy')} ${label}`}
                    title={`${t('common.copy')} ${label}`}
                    onClick={() =>
                      copyToClipboard(value, (success) =>
                        success ? message.success(t('common.copySuccess')) : message.error(t('common.copyFail'))
                      )
                    }
                  />
                </div>
              );
            })}
          </div>
        )}
      </ProModal>
    </>
  );
}

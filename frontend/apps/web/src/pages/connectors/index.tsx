import { type FC, useState } from 'react';
import {
  Add,
  Chat,
  Edit,
  Email,
  Group,
  LogoDiscord,
  LogoSlack,
  RecentlyViewed,
  Send,
  TrashCan,
  Webhook,
} from '@carbon/icons-react';
import { useRequest } from 'ahooks';
import { Alert, App, Empty, Space } from 'antd';
import {
  deleteConnectorApi,
  listConnectorsApi,
  testConnectorApi,
  type Connector,
  type ConnectorKind,
} from '@/apis/core-api/connector';
import { ButtonPermission } from '@/common-types/button-permission';
import { ComContent, ComLayout, ProTable } from '@/components';
import { AuthWrapper } from '@/components/auth';
import ComButton from '@/components/com-button';
import { openConfirmModal } from '@/components/confirm-modal';
import { ConnectorSendDialog } from '@/components/connector-share';
import { useTranslate } from '@/hooks';
import ConnectorEditor from './components/ConnectorEditor';
import DeliveryHistory from './components/DeliveryHistory';
import styles from './index.module.scss';

const catalog = [
  { kind: 'teams', Icon: Group },
  { kind: 'slack', Icon: LogoSlack },
  { kind: 'feishu', Icon: Send },
  { kind: 'wecom', Icon: Chat },
  { kind: 'discord', Icon: LogoDiscord },
  { kind: 'webhook', Icon: Webhook },
  { kind: 'smtp', Icon: Email },
] as const;
const manage = ButtonPermission['Connector.manage'];

const Connectors: FC = () => {
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const { data, loading, error, refresh } = useRequest(listConnectorsApi);
  const [editor, setEditor] = useState<{ kind: ConnectorKind; initial?: Connector }>();
  const [target, setTarget] = useState<Connector>();
  const [history, setHistory] = useState(false);

  const confirm = (row: Connector, action: 'delete' | 'test') => {
    const removing = action === 'delete';
    openConfirmModal(modal, {
      title: t(removing ? 'common.deleteConfirm' : 'connector.test'),
      content: t(removing ? 'common.deleteConfirmTarget' : 'connector.confirmTest', { name: row.name }),
      okText: t(removing ? 'common.delete' : 'common.send'),
      cancelText: t('common.cancel'),
      danger: removing,
      onOk: async () => {
        if (removing) {
          await deleteConnectorApi(row);
          message.success(t('common.deleteSuccessfully'));
          refresh();
        } else {
          await testConnectorApi(row);
          message.success(t('connector.queued'));
          setHistory(true);
        }
      },
    });
  };

  return (
    <ComLayout>
      <ComContent
        title={t('connector.title')}
        hasBack={false}
        extra={
          <ComButton auth={manage} icon={<RecentlyViewed size={16} />} onClick={() => setHistory(true)}>
            {t('connector.history')}
          </ComButton>
        }
      >
        <AuthWrapper auth={manage}>
          <section className={styles.channels}>
            <h3 className={styles.heading}>{t('connector.add')}</h3>
            <div className={styles.catalog}>
              {catalog.map(({ kind, Icon }) => (
                <button type="button" key={kind} onClick={() => setEditor({ kind })}>
                  <Icon size={20} />
                  <span>{t(`connector.${kind}`)}</span>
                  <Add size={16} />
                </button>
              ))}
            </div>
          </section>
        </AuthWrapper>
        <h3 className={styles.heading}>{t('connector.configured')}</h3>
        {error ? (
          <Alert
            type="error"
            showIcon
            message={t('connector.loadFailed')}
            action={<ComButton onClick={refresh}>{t('common.refresh')}</ComButton>}
          />
        ) : (
          <ProTable
            className={styles.configured}
            loading={loading}
            dataSource={data ?? []}
            rowKey="id"
            pagination={false}
            scroll={{ x: 740 }}
            locale={{ emptyText: <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('connector.empty')} /> }}
            columns={[
              { title: t('common.name'), dataIndex: 'name', width: 230, minWidth: 146, ellipsis: true },
              {
                title: t('connector.type'),
                dataIndex: 'kind',
                width: 155,
                render: (kind: ConnectorKind) => t(`connector.${kind}`),
              },
              {
                title: t('common.status'),
                dataIndex: 'enabled',
                width: 115,
                render: (enabled: boolean) => t(enabled ? 'connector.enabled' : 'connector.disabled'),
              },
              {
                title: t('common.operation'),
                width: 230,
                minWidth: 190,
                render: (_: unknown, row: Connector) => (
                  <Space size={4} wrap>
                    <ComButton
                      auth={ButtonPermission['Connector.send']}
                      type="text"
                      size="small"
                      disabled={!row.enabled}
                      onClick={() => setTarget(row)}
                    >
                      {t('common.send')}
                    </ComButton>
                    <ComButton
                      auth={manage}
                      type="text"
                      size="small"
                      disabled={!row.enabled}
                      onClick={() => confirm(row, 'test')}
                    >
                      {t('connector.test')}
                    </ComButton>
                    <ComButton
                      auth={manage}
                      type="text"
                      size="small"
                      icon={<Edit size={16} />}
                      title={t('common.edit')}
                      aria-label={t('common.edit')}
                      onClick={() => setEditor({ kind: row.kind, initial: row })}
                    />
                    <ComButton
                      auth={manage}
                      type="text"
                      size="small"
                      danger
                      icon={<TrashCan size={16} />}
                      title={t('common.delete')}
                      aria-label={t('common.delete')}
                      onClick={() => confirm(row, 'delete')}
                    />
                  </Space>
                ),
              },
            ]}
          />
        )}
      </ComContent>
      {editor && <ConnectorEditor {...editor} onClose={() => setEditor(undefined)} onSaved={refresh} />}
      {history && <DeliveryHistory onClose={() => setHistory(false)} />}
      {target && <ConnectorSendDialog target={target} onClose={() => setTarget(undefined)} />}
    </ComLayout>
  );
};

export default Connectors;

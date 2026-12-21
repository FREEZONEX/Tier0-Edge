import { type FC, useEffect } from 'react';
import { Renew } from '@carbon/icons-react';
import { useRequest } from 'ahooks';
import { Alert, Badge, Space } from 'antd';
import { getConnectorHistoryApi, type ConnectorDelivery } from '@/apis/core-api/connector';
import { ProTable } from '@/components';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';
import { formatTimestamp } from '@/utils/format';

const statusColors = {
  pending: 'processing',
  retrying: 'warning',
  sent: 'success',
  failed: 'error',
  canceled: 'default',
} as const;

const DeliveryHistory: FC<{ onClose: () => void }> = ({ onClose }) => {
  const t = useTranslate();
  const { data, error, loading, refresh } = useRequest(getConnectorHistoryApi);
  useEffect(() => {
    if (error || loading || !data?.some((item) => item.status === 'pending' || item.status === 'retrying')) return;
    const timer = window.setTimeout(refresh, 5000);
    return () => window.clearTimeout(timer);
  }, [data, error, loading, refresh]);
  return (
    <ProModal
      open
      size="md"
      onCancel={onClose}
      title={
        <Space>
          {t('connector.history')}
          <ComButton
            type="text"
            icon={<Renew size={16} />}
            aria-label={t('common.refresh')}
            title={t('common.refresh')}
            onClick={refresh}
            loading={loading}
          />
        </Space>
      }
    >
      {error ? (
        <Alert type="error" showIcon message={t('notificationManage.historyLoadFailed')} />
      ) : (
        <ProTable
          rowKey="id"
          dataSource={data ?? []}
          scroll={{ x: 820, y: '50vh' }}
          pagination={false}
          loading={loading && !data}
          columns={[
            {
              title: t('common.latestUpdate'),
              dataIndex: 'updatedAt',
              width: 175,
              render: (ms: number) => formatTimestamp(ms),
            },
            { title: t('common.name'), dataIndex: 'name', width: 190, ellipsis: true },
            {
              title: t('connector.source'),
              dataIndex: 'source',
              width: 110,
              render: (source: string) => t(`connector.source.${source}`),
            },
            {
              title: t('common.status'),
              dataIndex: 'status',
              width: 135,
              render: (status: ConnectorDelivery['status']) => (
                <Badge status={statusColors[status]} text={t(`connector.status.${status}`)} />
              ),
            },
            { title: t('connector.attempts'), dataIndex: 'attempts', width: 100 },
            { title: t('common.errorInfo'), dataIndex: 'error', width: 220, ellipsis: true },
          ]}
        />
      )}
    </ProModal>
  );
};

export default DeliveryHistory;

import { type FC, useState } from 'react';
import { Alert, App, Button, Checkbox, Pagination, Tag } from 'antd';
import { Renew } from '@carbon/icons-react';
import { getMcpAdminGrants, revokeMcpAdminGrant, type McpAdminGrant } from '@/apis/core-api/mcp';
import { ButtonPermission } from '@/common-types/button-permission';
import { AuthButton, ProModal, ProSearch, ProTable } from '@/components';
import { openConfirmModal } from '@/components/confirm-modal';
import type { ProTableColumns } from '@/components/pro-table/types';
import { usePagination, useTranslate } from '@/hooks';
import { formatTimestamp } from '@/utils/format';
import { MCP_APP_DEPLOY_SCOPE, MCP_MQTT_MANAGE_SCOPE, mcpGrantPreset } from '@/utils/mcp-scopes';
import styles from './McpGrantAdmin.module.scss';

interface GrantQuery {
  pageNo: number;
  pageSize: number;
  keyword?: string;
  includeHistory?: boolean;
}

async function loadGrants(
  { pageNo, pageSize, keyword = '', includeHistory = false }: GrantQuery,
  { signal }: { signal: AbortSignal }
) {
  try {
    const { list, total } = await getMcpAdminGrants({ page: pageNo, size: pageSize, keyword, includeHistory }, signal);
    return { data: list, total, pageNo, failed: false };
  } catch {
    return { data: [], total: 0, pageNo: 1, failed: true };
  }
}

const grantOwner = (grant: McpAdminGrant) => grant.userName || `#${grant.userId}`;

const McpGrantAdmin: FC<{ onClose: () => void; onRevoked: () => void }> = ({ onClose, onRevoked }) => {
  const t = useTranslate('MCP');
  const common = useTranslate();
  const { modal, message } = App.useApp();
  const [filters, setFilters] = useState({ keyword: '', includeHistory: false });
  const [failed, setFailed] = useState(false);
  const { data, pagination, loading, setSearchParams, refreshRequest } = usePagination<McpAdminGrant>({
    initPageSize: 10,
    rowKey: 'grantId',
    fetchApi: loadGrants,
    onSuccessCallback: (result) => setFailed(result.failed),
  });

  const filter = (patch: Partial<typeof filters>) => {
    const next = { ...filters, ...patch };
    setFilters(next);
    setSearchParams(next);
  };

  const confirmRevoke = (grant: McpAdminGrant) =>
    openConfirmModal(modal, {
      title: t('revokeGrant'),
      content: t('confirmAdminRevoke', {
        account: grantOwner(grant),
        client: grant.clientName,
        id: grant.grantId.slice(-8),
      }),
      danger: true,
      okText: t('revokeGrant'),
      cancelText: common('common.cancel'),
      onOk: async () => {
        try {
          await revokeMcpAdminGrant(grant.grantId);
          message.success(t('grantRevoked'));
          onRevoked();
        } catch {
          message.error(t('grantRevokeFailed'));
        } finally {
          refreshRequest();
        }
      },
    });

  const columns: ProTableColumns<McpAdminGrant> = [
    {
      title: common('account.account'),
      key: 'owner',
      render: (_, grant) => <bdi>{grantOwner(grant)}</bdi>,
    },
    {
      title: common('MCPOAuth.client'),
      key: 'client',
      render: (_, grant) => (
        <>
          <bdi>{grant.clientName}</bdi>
          <small className={styles.secondary}>{grant.grantId.slice(-8)}</small>
        </>
      ),
    },
    {
      title: t('grantScopes'),
      key: 'scopes',
      render: (_, { scopes }) => {
        const preset = mcpGrantPreset(scopes);
        return (
          <details>
            <summary>
              {t(`access.${preset}`)}
              {preset !== 'all' && scopes.includes(MCP_APP_DEPLOY_SCOPE) && ` · ${t('access.deploy')}`}
              {preset !== 'all' && scopes.includes(MCP_MQTT_MANAGE_SCOPE) && ` · ${t('access.mqtt')}`}
            </summary>
            {scopes.map((scope) => (
              <code className={styles.secondary} key={scope}>
                {scope}
              </code>
            ))}
          </details>
        );
      },
    },
    {
      title: t('authorizedAt'),
      key: 'time',
      width: 214,
      render: (_, grant) => (
        <>
          {formatTimestamp(grant.createdAt)}
          <small className={styles.secondary}>
            {grant.revokedAt ? t('revoked') : t('grantExpires')} {formatTimestamp(grant.revokedAt || grant.expiresAt)}
          </small>
        </>
      ),
    },
    {
      title: common('common.status'),
      key: 'status',
      width: 112,
      render: (_, grant) =>
        grant.revokedAt || grant.expired ? (
          <Tag>{t(grant.revokedAt ? 'revoked' : 'expired')}</Tag>
        ) : (
          <Tag color="success">{t('grantActive')}</Tag>
        ),
    },
    {
      title: common('common.operation'),
      key: 'action',
      width: 148,
      render: (_, grant) =>
        !grant.revokedAt &&
        !grant.expired && (
          <AuthButton
            auth={ButtonPermission['OpenData.mcpGrantManage']}
            type="link"
            size="small"
            danger
            disabled={loading}
            onClick={() => confirmRevoke(grant)}
          >
            {t('revokeGrant')}
          </AuthButton>
        ),
    },
  ];

  return (
    <ProModal title={t('adminGrantsTitle')} open size="md" draggable={false} fullScreenable={false} onCancel={onClose}>
      <div className={styles.filters}>
        <ProSearch
          className={styles.search}
          aria-label={t('searchGrants')}
          placeholder={t('searchGrants')}
          closeButtonLabelText={common('common.clearSearchInput')}
          onSearch={(value) => filter({ keyword: value.trim() })}
        />
        <Checkbox
          checked={filters.includeHistory}
          onChange={(event) => filter({ includeHistory: event.target.checked })}
        >
          {t('showGrantHistory')}
        </Checkbox>
        <Button
          type="text"
          icon={<Renew size={16} />}
          aria-label={common('common.refresh')}
          title={common('common.refresh')}
          loading={loading}
          onClick={() => refreshRequest()}
        />
      </div>
      {failed ? (
        <Alert type="warning" showIcon message={t('grantsFailed')} />
      ) : (
        <>
          <div className={styles.table}>
            <ProTable
              rowKey="grantId"
              columns={columns}
              dataSource={data}
              loading={loading}
              locale={{ emptyText: t('grantsEmpty') }}
              pagination={false}
              resizeable={false}
              wrapperStyle={{ minWidth: 840, height: 'auto' }}
              tableLayout="fixed"
            />
          </div>
          <Pagination
            align="end"
            size="small"
            current={pagination.page}
            pageSize={pagination.pageSize}
            total={pagination.total}
            onChange={pagination.onChange}
            showSizeChanger={false}
            hideOnSinglePage
          />
        </>
      )}
    </ProModal>
  );
};

export default McpGrantAdmin;

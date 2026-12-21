import { useState } from 'react';
import { Alert, App, Button, Empty, Input, Pagination, Space, Spin } from 'antd';
import { Search } from 'lucide-react';
import { openConfirmModal } from '@/components/confirm-modal';
import {
  deleteBusinessRole,
  getBusinessRoles,
  getEffectiveRoleMembers,
  type WorkspaceRole,
} from '@/apis/core-api/native-app';
import { useTranslate } from '@/hooks';
import { useNativeAppRoleAccess, useNativeAppRoleDirectory } from '@/hooks/use-native-app-roles';
import { AppRoleCardList } from '@/pages/native-app/components/AppRoleCards';
import cardStyles from '@/pages/native-app/components/AppRoles.module.scss';
import roleStyles from './EngineerRolesPanel.module.scss';

export default function BusinessRolesPanel() {
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const allowed = useNativeAppRoleAccess();
  const { directory, loading, error, reload } = useNativeAppRoleDirectory(allowed);
  const [search, setSearch] = useState('');
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(10);
  const [deleting, setDeleting] = useState(false);
  const remove = async (role: WorkspaceRole) => {
    setDeleting(true);
    try {
      const latest = await getBusinessRoles();
      const current = latest.roles.find((r) => r.key === role.key);
      if (!current?.canDelete) {
        message.error(t('nativeApp.roleInUse'));
        void reload();
        return;
      }
      const users = getEffectiveRoleMembers(latest, current);
      const groups = latest.groups.filter((g) => current.groupIds?.includes(g.id));
      openConfirmModal(modal, {
        title: t('nativeApp.removeRole', { name: current.name }),
        danger: true,
        content: (
          <Space direction="vertical">
            <span>{t('nativeApp.deleteRoleImpact')}</span>
            <span>
              {t('nativeApp.members')}
              {' · '}
              {users.map((u) => u.name).join(', ') || '—'}
            </span>
            <span>
              {t('account.groupsTab')}
              {' · '}
              {groups.map((g) => g.name).join(', ') || '—'}
            </span>
          </Space>
        ),
        okText: t('common.delete'),
        cancelText: t('common.cancel'),
        onOk: async () => {
          try {
            await deleteBusinessRole(current);
          } catch (e) {
            message.error(e instanceof Error ? e.message : t('nativeApp.actionFailed'));
            void reload();
            throw e;
          }
        },
      });
    } catch {
      message.error(t('nativeApp.roleLoadFailed'));
    } finally {
      setDeleting(false);
    }
  };
  if (!allowed) return null;
  const query = search.trim().toLocaleLowerCase();
  const visibleRoles = directory?.roles.filter(
    ({ name, key, description }) =>
      [name, key, description].some((text) => text?.toLocaleLowerCase().includes(query)) ||
      directory.bindings.some((app) => app.key === key && app.name.toLocaleLowerCase().includes(query))
  );
  const currentPage = Math.min(page, Math.max(1, Math.ceil((visibleRoles?.length ?? 0) / pageSize)));
  return (
    <>
      <div className={roleStyles.toolbar}>
        <h2>{t('fleet.engineer.appRoles')}</h2>
        <Input
          className={roleStyles.search}
          prefix={<Search size={16} />}
          allowClear
          aria-label={t('common.search')}
          placeholder={t('common.search')}
          value={search}
          onChange={(e) => {
            setSearch(e.target.value);
            setPage(1);
          }}
        />
      </div>
      {error ? (
        <Alert
          type="error"
          message={t('nativeApp.roleLoadFailed')}
          action={<Button onClick={reload}>{t('common.refresh')}</Button>}
        />
      ) : !directory ? (
        <Spin />
      ) : !visibleRoles?.length ? (
        <Empty
          image={Empty.PRESENTED_IMAGE_SIMPLE}
          description={t(query ? 'Launchpad.searchEmptyTitle' : 'common.noData')}
        />
      ) : (
        <>
          <AppRoleCardList
            directory={directory}
            roles={visibleRoles.slice((currentPage - 1) * pageSize, currentPage * pageSize)}
            roleOrder={directory.roles}
            loading={loading}
            onDelete={remove}
            deleting={deleting}
          />
          <Pagination
            align="end"
            className={cardStyles.pagination}
            current={currentPage}
            pageSize={pageSize}
            total={visibleRoles.length}
            hideOnSinglePage
            onChange={(next, size) => {
              setPage(next);
              setPageSize(size);
            }}
          />
        </>
      )}
    </>
  );
}

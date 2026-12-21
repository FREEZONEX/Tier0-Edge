import { useState } from 'react';
import { Empty, Input, Tooltip } from 'antd';
import { Search, UserFollow } from '@carbon/icons-react';
import ProModal from '@/components/pro-modal';
import { useTranslate } from '@/hooks';
import { AuthButton } from '@/components/auth';
import { ButtonPermission } from '@/common-types/button-permission';
import { getEffectiveRoleMembers, type BusinessRoleDirectory, type WorkspaceRole } from '@/apis/core-api/native-app';
import { BusinessRoleMember, getRoleMemberGroups } from '@/pages/account-management/components/BusinessRoleMember';
import styles from './AppRoles.module.scss';

export default function AppRoleMembers({
  role,
  directory,
  onAssign,
  onClose,
}: {
  role: WorkspaceRole;
  directory: BusinessRoleDirectory;
  onAssign: () => void;
  onClose: () => void;
}) {
  const t = useTranslate();
  const [search, setSearch] = useState('');
  const query = search.trim().toLowerCase();
  const members = getEffectiveRoleMembers(directory, role).filter((user) => user.name.toLowerCase().includes(query));
  return (
    <ProModal open width={480} title={role.name} fullScreenable={false} onCancel={onClose}>
      <div className={styles['member-toolbar']}>
        <Input
          allowClear
          prefix={<Search size={16} />}
          aria-label={t('nativeApp.searchMembers')}
          placeholder={t('nativeApp.searchMembers')}
          value={search}
          onChange={(event) => setSearch(event.target.value)}
        />
        <Tooltip title={t('nativeApp.assignMembers')}>
          <AuthButton
            auth={ButtonPermission['uns.appManage']}
            aria-label={t('nativeApp.assignMembers')}
            icon={<UserFollow size={16} />}
            onClick={onAssign}
          />
        </Tooltip>
      </div>
      <div className={styles['member-list']}>
        {members.length ? (
          <ul>
            {members.map((user) => (
              <li key={user.id}>
                <BusinessRoleMember
                  name={user.name}
                  direct={role.userIds?.includes(user.id)}
                  groups={getRoleMemberGroups(directory, role, user.id)}
                />
              </li>
            ))}
          </ul>
        ) : (
          <Empty
            image={Empty.PRESENTED_IMAGE_SIMPLE}
            description={t(query ? 'Launchpad.searchEmptyTitle' : 'common.noData')}
          />
        )}
      </div>
    </ProModal>
  );
}

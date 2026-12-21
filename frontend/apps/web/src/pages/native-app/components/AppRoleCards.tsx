import { useState } from 'react';
import { Alert, Avatar, Button, Spin } from 'antd';
import { User, UserPlus } from 'lucide-react';
import { getEffectiveRoleMembers, type BusinessRoleDirectory, type WorkspaceRole } from '@/apis/core-api/native-app';
import { useTranslate } from '@/hooks';
import { ButtonPermission } from '@/common-types/button-permission';
import { useNativeAppRoleAccess, useNativeAppRoleDirectory } from '@/hooks/use-native-app-roles';
import BusinessRoleAssignmentDialog from '@/pages/account-management/components/BusinessRoleAssignmentDialog';
import { MemberAvatar } from '@/pages/account-management/components/BusinessRoleMember';
import AppRoleMembers from './AppRoleMembers';
import RoleCard from './RoleCard';
import styles from './AppRoles.module.scss';

export default function AppRoleCards({ appId }: { appId: string }) {
  const t = useTranslate();
  const allowed = useNativeAppRoleAccess();
  const { directory, loading, error, reload } = useNativeAppRoleDirectory(allowed);
  if (!allowed) return null;
  if (error)
    return (
      <Alert
        type="error"
        message={t('nativeApp.roleLoadFailed')}
        action={<Button onClick={reload}>{t('common.refresh')}</Button>}
      />
    );
  if (!directory) return <Spin />;
  const appRoleKeys = new Set(
    directory.bindings.filter((binding) => binding.id === appId).map((binding) => binding.key)
  );
  const roles = directory.roles.filter((role) => appRoleKeys.has(role.key));
  if (!roles.length) return <Alert type="info" showIcon message={t('nativeApp.noAppRoles')} />;
  return <AppRoleCardList directory={directory} roles={roles} loading={loading} />;
}

export function AppRoleCardList({
  roles,
  roleOrder = roles,
  directory,
  loading,
  onDelete,
  deleting,
}: {
  roles: WorkspaceRole[];
  roleOrder?: WorkspaceRole[];
  directory: BusinessRoleDirectory;
  loading: boolean;
  onDelete?: (role: WorkspaceRole) => void;
  deleting?: boolean;
}) {
  const t = useTranslate();
  const [dialog, setDialog] = useState<{ roleKey: string; mode: 'members' | 'assign' }>();
  const selected = roles.find((role) => role.key === dialog?.roleKey);
  return (
    <>
      <div className={styles.cards} aria-busy={loading}>
        {roles.map((role) => {
          const members = getEffectiveRoleMembers(directory, role);
          return (
            <RoleCard
              key={role.key}
              title={role.name}
              position={roleOrder.indexOf(role)}
              description={role.description}
              summary={{
                label: (
                  <Avatar.Group size={24}>
                    {members.slice(0, 4).map((member) => (
                      <MemberAvatar key={member.id} name={member.name} size={24} />
                    ))}
                  </Avatar.Group>
                ),
                value: (
                  <>
                    {loading ? '—' : members.length} <User size={12} />
                  </>
                ),
                accessibleName: t('nativeApp.viewRoleMembers', { name: role.name }),
                onClick: () => setDialog({ roleKey: role.key, mode: 'members' }),
              }}
              action={{
                label: t('nativeApp.assignMembers'),
                icon: <UserPlus size={16} />,
                onClick: () => setDialog({ roleKey: role.key, mode: 'assign' }),
              }}
              permission={ButtonPermission['uns.appManage']}
              disabled={loading}
              onDelete={onDelete && role.canDelete ? () => onDelete(role) : undefined}
              deleteDisabled={deleting}
            />
          );
        })}
      </div>
      {selected &&
        (dialog?.mode === 'members' ? (
          <AppRoleMembers
            role={selected}
            directory={directory}
            onClose={() => setDialog(undefined)}
            onAssign={() => setDialog({ roleKey: selected.key, mode: 'assign' })}
          />
        ) : (
          <BusinessRoleAssignmentDialog
            target={{ kind: 'role', id: selected.key, name: selected.name }}
            onClose={() => setDialog(undefined)}
          />
        ))}
    </>
  );
}

import { useState } from 'react';
import { Alert, Button, Empty, Pagination, Spin } from 'antd';
import { Pencil, Plus, Shield, UserPlus } from 'lucide-react';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import RoleCard from '@/pages/native-app/components/RoleCard';
import cardStyles from '@/pages/native-app/components/AppRoles.module.scss';
import { isSystemRole } from './useRoleSetting';
import IamRoleMembers from './IamRoleMembers';
import type { IamRole } from '@/apis/core-api/user-manage';
import { ButtonPermission } from '@/common-types/button-permission';
import BusinessRolesPanel from './BusinessRolesPanel';
import roleStyles from './EngineerRolesPanel.module.scss';

interface PlatformRoleDirectory {
  roles: IamRole[] | null | undefined;
  canUpdate: boolean;
  canAssign: boolean;
  reload: () => void;
  open: (roleId: string) => void;
  create?: () => void;
}

function PlatformRoleCards({
  platform,
}: {
  platform?: PlatformRoleDirectory;
}) {
  const t = useTranslate();
  const isAdmin = useBaseStore((s) => s.currentUserInfo?.superAdmin === true);
  const [assigning, setAssigning] = useState<IamRole>();
  const [page, setPage] = useState(1);
  const iam = platform?.roles ?? [];
  const cards = [
    ...iam.map((role, index) => (
      <RoleCard
        key={'iam:' + role.roleId}
        title={role.roleName || role.roleCode}
        position={index}
        description={t('account.pageOperationPermissions')}
        summary={{ label: t('account.defaultHomePage'), value: role.defaultHomePage }}
        headerAction={{
          label: t(
            platform?.canUpdate && !isSystemRole(role) ? 'account.editRolePermissions' : 'account.viewRolePermissions'
          ),
          icon: platform?.canUpdate && !isSystemRole(role) ? <Pencil size={16} /> : <Shield size={16} />,
          onClick: () => platform!.open(role.roleId),
        }}
        action={{
          label: t('nativeApp.assignMembers'),
          icon: <UserPlus size={16} />,
          onClick: () => setAssigning(role),
        }}
        permission={ButtonPermission['UserManagement.edit']}
        disabled={!platform?.canAssign || (role.roleCode === 'admin' && !isAdmin)}
      />
    )),
  ];
  const pending = (platform && platform.roles === undefined);
  const pageSize = 10;
  const current = Math.min(page, Math.max(1, Math.ceil(cards.length / pageSize)));
  return (
    <>
      {assigning && <IamRoleMembers role={assigning} onClose={() => setAssigning(undefined)} />}
      {platform?.roles === null && (
        <Alert
          type="error"
          message={t('account.platformRolesLoadFailed')}
          action={<Button onClick={platform.reload}>{t('common.refresh')}</Button>}
        />
      )}
      {pending && <Spin />}
      {cards.length > 0 && (
        <div className={cardStyles.cards}>{cards.slice((current - 1) * pageSize, current * pageSize)}</div>
      )}
      {!cards.length && !pending && platform?.roles !== null && (
        <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('common.noData')} />
      )}
      <Pagination
        className={cardStyles.pagination}
        current={current}
        onChange={setPage}
        pageSize={pageSize}
        total={cards.length}
        hideOnSinglePage
        showSizeChanger={false}
        size="small"
      />
    </>
  );
}

export default function AccountRolesPanel({
  appRolesEnabled,
  platform,
}: {
  appRolesEnabled: boolean;
  platform?: PlatformRoleDirectory;
}) {
  const t = useTranslate();
  const canCreateIam = Boolean(platform?.create);
  const iamAtLimit = !Array.isArray(platform?.roles) || platform.roles.length >= 10;
  return (
    <>
      <div className={roleStyles.sections}>
        {platform && (
          <section aria-label={t('fleet.engineer.roles')}>
            <div className={roleStyles.toolbar}>
              <h2>{t('fleet.engineer.roles')}</h2>
              {canCreateIam && (
                <Button
                  type="primary"
                  icon={<Plus size={16} />}
                  disabled={canCreateIam && iamAtLimit}
                  onClick={platform?.create}
                >
                  {t('account.addRole')}
                </Button>
              )}
            </div>
            <PlatformRoleCards platform={platform} />
          </section>
        )}
        {appRolesEnabled && (
          <section aria-label={t('fleet.engineer.appRoles')}>
            <BusinessRolesPanel />
          </section>
        )}
      </div>
    </>
  );
}

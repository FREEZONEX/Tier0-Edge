import { useEffect, useState } from 'react';
import { Alert, App, Form, Spin } from 'antd';
import { ButtonPermission } from '@/common-types/button-permission';
import { batchUpdateUsers, getUserManageList, type IamRole } from '@/apis/core-api/user-manage';
import RoleAssignmentModal, { AssignmentFooter } from './RoleAssignmentModal';
import { useTranslate } from '@/hooks';
import { useBaseStore } from '@/stores/base';
import RoleMemberSelection from './RoleMemberSelection';

type Member = {
  id: string;
  preferredUsername: string;
  firstName: string;
  roleList: { roleId: string | number; roleName: string; roleCode: string }[];
};

export default function IamRoleMembers({ role, onClose }: { role: IamRole; onClose: () => void }) {
  const t = useTranslate();
  const { message } = App.useApp();
  const currentUser = useBaseStore((state) => state.currentUserInfo);
  const [users, setUsers] = useState<Member[]>();
  const [selected, setSelected] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let active = true;
    getUserManageList()
      .then(({ data }) => {
        if (active) setUsers(data);
      })
      .catch(() => {
        if (active) setFailed(true);
      });
    return () => {
      active = false;
    };
  }, []);
  const save = async () => {
    if (busy || !selected.length) return;
    setBusy(true);
    try {
      const { updatedCount } = await batchUpdateUsers({ userIds: selected, roleList: [{ roleId: role.roleId }] });
      message.success(t('account.bulk.updateSuccess', { count: updatedCount }));
      onClose();
    } catch {
      // The IAM client displays the error. Keep the selection available for retry.
    } finally {
      setBusy(false);
    }
  };
  const name = role.roleName || role.roleCode;
  const hasStreamAccess = role.resourceList.some(({ uri }) =>
    /^resource:uns\.stream(?:\.(?:manage|deploy|execute))?$/.test(uri)
  );
  return (
    <RoleAssignmentModal busy={busy} onClose={onClose}>
      {failed ? (
        <Alert type="error" message={t('fleet.engineer.directoryFailed')} />
      ) : !users ? (
        <Spin />
      ) : (
        <Form layout="vertical" onFinish={save}>
          <RoleMemberSelection
            roleName={name}
            description={t(hasStreamAccess ? 'account.switchPlatformStreamRole' : 'account.switchPlatformRole', {
              name,
            })}
            disabled={busy}
            members={users.map((user) => {
              const assigned = user.roleList.some((r) => String(r.roleId) === role.roleId);
              const login = user.preferredUsername;
              const display = user.firstName || login;
              return {
                id: user.id,
                name: display.toLowerCase() === login.toLowerCase() ? display : display + ' (' + login + ')',
                login,
                checked: assigned || selected.includes(user.id),
                disabled:
                  assigned ||
                  login.toLowerCase() === 'tier0' ||
                  (!currentUser?.superAdmin && user.roleList.some((r) => ['admin', 'builder'].includes(r.roleCode))),
                detail: assigned ? undefined : user.roleList.map((r) => r.roleName).join(', '),
              };
            })}
            onToggle={(id, checked) =>
              setSelected((ids) => (checked ? [...ids, id] : ids.filter((item) => item !== id)))
            }
          />
          <AssignmentFooter
            busy={busy}
            disabled={!selected.length}
            permission={ButtonPermission['UserManagement.edit']}
            onClose={onClose}
          />
        </Form>
      )}
    </RoleAssignmentModal>
  );
}

import type { ReactNode } from 'react';
import { Button } from 'antd';
import ProModal from '@/components/pro-modal';
import { AuthButton } from '@/components/auth';
import { useTranslate } from '@/hooks';
import styles from './UserGroupsPanel.module.scss';

export default function RoleAssignmentModal({
  children,
  busy,
  onClose,
  title,
}: {
  children: ReactNode;
  busy: boolean;
  onClose: () => void;
  title?: string;
}) {
  const t = useTranslate();
  return (
    <ProModal
      open
      width={title ? 544 : 480}
      fullScreenable={false}
      title={title ?? t('nativeApp.assignMembers')}
      onCancel={() => {
        if (!busy) onClose();
      }}
      closable={!busy}
      styles={{ body: { maxHeight: '72vh', overflowY: 'auto' } }}
    >
      {children}
    </ProModal>
  );
}

export function AssignmentFooter({
  busy,
  disabled,
  onClose,
  permission,
}: {
  busy: boolean;
  disabled: boolean;
  onClose: () => void;
  permission: string;
}) {
  const t = useTranslate();
  return (
    <div className={styles['modal-footer']}>
      <Button disabled={busy} onClick={onClose}>
        {t('common.cancel')}
      </Button>
      <AuthButton auth={permission} type="primary" htmlType="submit" loading={busy} disabled={disabled}>
        {t('common.save')}
      </AuthButton>
    </div>
  );
}

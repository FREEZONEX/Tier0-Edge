import { Avatar } from 'antd';
import { UserAvatar } from '@carbon/icons-react';
import type { BusinessRoleDirectory, WorkspaceRole } from '@/apis/core-api/native-app';
import { useTranslate } from '@/hooks';
import styles from './BusinessRoleMember.module.scss';

// Cloud's eight categorical avatar swatches and name hash keep each member identifiable across role lists.
const avatarColors = [
  ['#fef2f2', '#dc2626'],
  ['#fefce8', '#ca8a04'],
  ['#f5f3ff', '#7c3aed'],
  ['#e7f9b9', '#7ea815'],
  ['#fff7ed', '#ea580c'],
  ['#eff6ff', '#2563eb'],
  ['#ecfeff', '#0891b2'],
  ['#fdf4ff', '#c026d3'],
];

export const getRoleMemberGroups = (directory: BusinessRoleDirectory, role: WorkspaceRole, userId: string) =>
  directory.groups
    .filter((group) => role.groupIds?.includes(group.id) && group.memberIds?.includes(userId))
    .map((group) => group.name);

export function MemberAvatar({ name, size = 32 }: { name: string; size?: number }) {
  const initial = Array.from(name.trim())[0]?.toLocaleUpperCase();
  let hash = 0;
  for (let i = 0; i < name.length; i++) hash = (Math.imul(31, hash) + name.charCodeAt(i)) | 0;
  const [backgroundColor, color] = avatarColors[Math.abs(hash) % avatarColors.length];
  return (
    <Avatar
      size={size}
      className={styles.avatar}
      style={{ backgroundColor, color }}
      aria-hidden="true"
      icon={initial ? undefined : <UserAvatar />}
    >
      {initial}
    </Avatar>
  );
}

export function BusinessRoleMember({
  name,
  direct,
  groups = [],
  detail,
}: {
  name: string;
  direct?: boolean;
  detail?: string;
  groups?: string[];
}) {
  const t = useTranslate();
  return (
    <span className={styles.member}>
      <MemberAvatar name={name} />
      <span className={styles.identity}>
        <span>{name}</span>
        {detail && <span className={styles.source}>{detail}</span>}
        {direct && <span className={styles.source}>{t('nativeApp.directAssignment')}</span>}
        {!!groups.length && (
          <span className={styles.source}>{t('nativeApp.inheritedFromGroups', { groups: groups.join(', ') })}</span>
        )}
      </span>
    </span>
  );
}

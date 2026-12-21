import { useState } from 'react';
import { Checkbox, Empty, Input, Space, Typography } from 'antd';
import { Search } from 'lucide-react';
import { useTranslate } from '@/hooks';
import HelpTooltip from '@/components/help-tooltip';
import { BusinessRoleMember } from './BusinessRoleMember';
import styles from './UserGroupsPanel.module.scss';

type MemberOption = {
  id: string;
  name: string;
  checked: boolean;
  disabled?: boolean;
  direct?: boolean;
  groups?: string[];
  detail?: string;
  login?: string;
};
type Props = {
  roleName: string;
  description: string;
  hint?: string;
  members: MemberOption[];
  disabled: boolean;
  onToggle: (id: string, checked: boolean) => void;
};

export default function RoleMemberSelection({ roleName, description, hint, members, disabled, onToggle }: Props) {
  const t = useTranslate();
  const [search, setSearch] = useState('');
  const query = search.trim().toLocaleLowerCase();
  const matches = members.filter((user) =>
    [user.name, user.login].some((value) => value?.toLocaleLowerCase().includes(query))
  );
  return (
    <div className={styles['role-selection']}>
      <div>
        <Space>
          <Typography.Text strong>{roleName}</Typography.Text>
          {hint && <HelpTooltip title={hint} />}
        </Space>
        <Typography.Text type="secondary" className={styles['role-scope']}>
          {description}
        </Typography.Text>
      </div>
      <Input
        prefix={<Search size={16} />}
        allowClear
        aria-label={t('nativeApp.searchMembers')}
        placeholder={t('nativeApp.searchMembers')}
        value={search}
        onChange={(event) => setSearch(event.target.value)}
        onPressEnter={(event) => event.preventDefault()}
      />
      <div className={styles['role-options']}>
        {matches.map((user) => (
          <Checkbox
            key={user.id}
            className={styles['role-option']}
            aria-label={[user.name, user.detail].filter(Boolean).join(' ')}
            checked={user.checked}
            disabled={disabled || user.disabled}
            onChange={({ target }) => onToggle(user.id, target.checked)}
          >
            <BusinessRoleMember name={user.name} direct={user.direct} detail={user.detail} groups={user.groups} />
          </Checkbox>
        ))}
        {!matches.length && <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('common.noData')} />}
      </div>
    </div>
  );
}

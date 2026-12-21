import { useState } from 'react';
import { Checkbox, Input } from 'antd';
import { Search } from 'lucide-react';
import { useTranslate } from '@/hooks';
import ComFilterPopover from '@/components/com-filter-popover';
import styles from '../index.module.scss';

interface UserFilters {
  statuses: string[];
  roleIds: string[];
  groupIds: string[];
}

export const emptyUserFilters: UserFilters = { statuses: [], roleIds: [], groupIds: [] };

type Option = { label: string; value: string };

interface Props {
  value: UserFilters;
  onChange: (value: UserFilters) => void;
  roleOptions: Option[];
  groupOptions: Option[];
}

export default function UserFilterPopover({ value, onChange, roleOptions, groupOptions }: Props) {
  const t = useTranslate();
  const [search, setSearch] = useState('');
  const count = value.statuses.length + value.roleIds.length + value.groupIds.length;
  const sections: Array<{ key: keyof UserFilters; label: string; options: Option[] }> = [
    {
      key: 'statuses',
      label: t('common.status'),
      options: [
        { value: 'true', label: t('account.available') },
        { value: 'false', label: t('account.unavailable') },
      ],
    },
    { key: 'roleIds', label: t('account.role'), options: roleOptions },
    { key: 'groupIds', label: t('account.groupsTab'), options: groupOptions },
  ];
  const keyword = search.trim().toLowerCase();
  const visibleSections = sections.map((section) => ({
    ...section,
    options: section.options.filter(({ label }) => label.toLowerCase().includes(keyword)),
  }));

  return (
    <ComFilterPopover
      value={value}
      emptyValue={emptyUserFilters}
      count={count}
      onApply={onChange}
      onOpen={() => setSearch('')}
    >
      {(draft, setDraft) => (
        <>
          <Input
            onPressEnter={(event) => event.preventDefault()}
            allowClear
            value={search}
            onChange={(event) => setSearch(event.target.value)}
            prefix={<Search size={16} />}
            aria-label={t('account.bulk.searchOptions')}
            placeholder={t('account.bulk.searchOptions')}
          />
          <div className={styles.filterSections}>
            {visibleSections.map(
              ({ key, label, options }) =>
                (!keyword || options.length > 0) && (
                  <fieldset key={key}>
                    <legend>{label}</legend>
                    {options.length === 0 && <span>{t('common.noData')}</span>}
                    {options.map((option) => (
                      <Checkbox
                        key={option.value}
                        checked={draft[key].includes(option.value)}
                        onChange={({ target: { checked } }) =>
                          setDraft((previous) => ({
                            ...previous,
                            [key]: checked
                              ? [...previous[key], option.value]
                              : previous[key].filter((id) => id !== option.value),
                          }))
                        }
                      >
                        {option.label}
                      </Checkbox>
                    ))}
                  </fieldset>
                )
            )}
            {keyword && visibleSections.every(({ options }) => !options.length) && <span>{t('common.noData')}</span>}
          </div>
        </>
      )}
    </ComFilterPopover>
  );
}

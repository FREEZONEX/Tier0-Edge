import { Plug, User, UserMultiple } from '@carbon/icons-react';
import { useRequest } from 'ahooks';
import { Spin, Tag, TreeSelect, type TreeSelectProps } from 'antd';
import { useCallback, useEffect, useMemo, useState } from 'react';

import {
  getNotificationRecipientOptions,
  type NotificationRecipientGroup,
  type NotificationRecipientUser,
} from '@/apis/core-api/notify';
import { useTranslate } from '@/hooks';
import { getConnectorOptionsApi } from '@/apis/core-api/connector';

import styles from './RecipientSelector.module.scss';

export type RecipientSubjectValue = string | { value: string };

type RecipientSelectorProps = {
  value?: RecipientSubjectValue[];
  onChange?: (value: RecipientSubjectValue[]) => void;
  onSelectionChange?: () => void;
  disabled?: boolean;
  includeConnectors?: boolean;
};

type RecipientTreeNode = NonNullable<TreeSelectProps['treeData']>[number] & {
  searchText?: string;
};

const normalizeSubjectIds = (subjects: RecipientSubjectValue[] = []) =>
  subjects.map((subject) => (typeof subject === 'string' ? subject : String(subject.value)));

export type NotificationRecipients = { userIds: string[]; groupIds: string[] };

export function recipientSubjects(
  recipients?: Partial<NotificationRecipients> & { connectorIds?: string[] }
): string[] {
  return [
    ...(recipients?.userIds ?? []).map((id) => 'user:' + id),
    ...(recipients?.groupIds ?? []).map((id) => 'group:' + id),
    ...(recipients?.connectorIds ?? []).map((id) => 'connector:' + id),
  ];
}

export function selectedAlarmRecipients(value: RecipientSubjectValue[]) {
  return {
    ...selectedRecipients(value),
    connectorIds: normalizeSubjectIds(value)
      .filter((id) => id.startsWith('connector:'))
      .map((id) => id.slice('connector:'.length)),
  };
}

export function selectedRecipients(value: RecipientSubjectValue[]): NotificationRecipients {
  const ids = normalizeSubjectIds(value);
  return {
    userIds: ids.filter((id) => id.startsWith('user:')).map((id) => id.slice(5)),
    groupIds: ids.filter((id) => id.startsWith('group:')).map((id) => id.slice(6)),
  };
}

const buildUserLabel = (displayName?: string, userName?: string, fallback?: string) => {
  const display = String(displayName || '').trim();
  const account = String(userName || '').trim();
  if (display && account && display !== account) return `${display} (${account})`;
  return display || account || String(fallback || '');
};

export const resolveRecipientUserIds = async (subjects: RecipientSubjectValue[] = []) => {
  const selected = selectedRecipients(subjects);
  const validId = (id: number) => Number.isInteger(id) && id > 0;
  const userIds = new Set(selected.userIds.map(Number).filter(validId));
  const selectedGroupIds = new Set(selected.groupIds.map(Number).filter(validId));
  if (selectedGroupIds.size > 0) {
    const options = await getNotificationRecipientOptions();
    options.groups.forEach((group) => {
      if (!selectedGroupIds.has(group.groupId)) return;
      group.userIds.forEach((userId) => {
        if (Number.isInteger(userId) && userId > 0) userIds.add(userId);
      });
    });
  }

  return Array.from(userIds);
};

const RecipientSelector = ({
  value,
  onChange,
  onSelectionChange,
  disabled,
  includeConnectors = false,
}: RecipientSelectorProps) => {
  const formatMessage = useTranslate();
  const connectors = useRequest(getConnectorOptionsApi, { ready: includeConnectors });
  const [users, setUsers] = useState<NotificationRecipientUser[]>([]);
  const [groups, setGroups] = useState<NotificationRecipientGroup[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadFailed, setLoadFailed] = useState(false);
  const t = useCallback(
    (key: string, values?: Record<string, unknown>) => formatMessage(`notificationManage.${key}`, values),
    [formatMessage]
  );

  useEffect(() => {
    let active = true;

    void getNotificationRecipientOptions()
      .then((response) => {
        if (!active) return;
        setUsers(response.users || []);
        setGroups(response.groups || []);
      })
      .catch(() => {
        if (!active) return;
        setUsers([]);
        setGroups([]);
        setLoadFailed(true);
      })
      .finally(() => {
        if (active) setLoading(false);
      });

    return () => {
      active = false;
    };
  }, []);

  const renderOption = useCallback(
    (label: string, type: 'section' | 'group' | 'user' | 'connector', count?: number) => {
      if (type === 'section') return <span className={styles['recipient-option-name']}>{label}</span>;
      const RecipientIcon = type === 'connector' ? Plug : type === 'group' ? UserMultiple : User;
      return (
        <span className={styles['recipient-option']}>
          <RecipientIcon size={16} aria-hidden="true" />
          <span className={styles['recipient-option-name']}>{label}</span>
          {type === 'group' ? (
            <Tag bordered={false} className={styles['recipient-count-tag']}>
              {t('groupMemberCount', { count: count ?? 0 })}
            </Tag>
          ) : null}
        </span>
      );
    },
    [t]
  );

  const treeData = useMemo<RecipientTreeNode[]>(() => {
    const userById = new Map(users.map((user) => [user.userId, user]));
    const groupNodes = groups.map((group) => {
      return {
        title: renderOption(group.groupName, 'group', group.memberCount),
        label: group.groupName,
        searchText: `${group.groupName} ${group.description || ''}`,
        value: `group:${group.groupId}`,
        key: `group:${group.groupId}`,
        isLeaf: group.userIds.length === 0,
        children: group.userIds
          .map((userId) => userById.get(userId))
          .filter((user): user is NotificationRecipientUser => Boolean(user))
          .map((user) => {
            const label = buildUserLabel(user.displayName, user.userName, String(user.userId));
            return {
              title: renderOption(label, 'user'),
              label,
              searchText: `${user.displayName || ''} ${user.userName || ''}`,
              value: `group-user:${group.groupId}:${user.userId}`,
              key: `group-user:${group.groupId}:${user.userId}`,
              isLeaf: true,
              selectable: false,
              checkable: false,
            };
          }),
      };
    });
    const seenUserIds = new Set<string>();
    const userNodes = users.flatMap((user) => {
      const userId = String(user.userId || '');
      if (!userId || seenUserIds.has(userId)) return [];
      seenUserIds.add(userId);
      const label = buildUserLabel(user.displayName, user.userName, userId);
      return [
        {
          title: renderOption(label, 'user'),
          label,
          searchText: `${user.displayName || ''} ${user.userName || ''}`,
          value: `user:${userId}`,
          key: `user:${userId}`,
          isLeaf: true,
        },
      ];
    });

    const connectorLabels = new Map(
      (includeConnectors ? (connectors.data ?? []) : []).map((option) => [
        'connector:' + option.id,
        option.name + ' · ' + formatMessage(`connector.${option.kind}`),
      ])
    );
    for (const subject of normalizeSubjectIds(value)) {
      if (subject.startsWith('connector:') && !connectorLabels.has(subject)) {
        connectorLabels.set(subject, formatMessage('fleet.alarm.unavailableConnector'));
      }
    }
    const sections = [
      {
        title: renderOption(t('recipientGroups'), 'section'),
        value: 'recipient-root-groups',
        key: 'recipient-root-groups',
        className: styles['recipient-tree-section'],
        selectable: false,
        checkable: false,
        children: groupNodes,
      },
      {
        title: renderOption(t('recipientUsers'), 'section'),
        value: 'recipient-root-users',
        key: 'recipient-root-users',
        className: styles['recipient-tree-section'],
        selectable: false,
        checkable: false,
        children: userNodes,
      },
    ];
    if (!connectorLabels.size) return loadFailed ? [] : sections;
    return [
      {
        title: renderOption(formatMessage('connector.title'), 'section'),
        value: 'recipient-root-connectors',
        key: 'recipient-root-connectors',
        className: styles['recipient-tree-section'],
        selectable: false,
        checkable: false,
        children: Array.from(connectorLabels, ([key, label]) => ({
          title: renderOption(label, 'connector'),
          label,
          searchText: label,
          value: key,
          key,
          isLeaf: true,
        })),
      },
      ...sections,
    ];
  }, [groups, renderOption, t, users, includeConnectors, connectors.data, formatMessage, value, loadFailed]);

  return (
    <TreeSelect
      treeCheckable
      treeCheckStrictly
      allowClear
      showSearch
      maxTagCount="responsive"
      value={value}
      disabled={disabled}
      loading={loading || connectors.loading}
      treeData={treeData}
      treeDefaultExpandedKeys={['recipient-root-connectors', 'recipient-root-groups', 'recipient-root-users']}
      treeNodeFilterProp="searchText"
      treeNodeLabelProp="label"
      showCheckedStrategy={TreeSelect.SHOW_PARENT}
      popupClassName={styles['recipient-tree-popup']}
      placeholder={
        includeConnectors ? formatMessage('fleet.alarm.recipientPlaceholder') : t('formRecipientsPlaceholder')
      }
      notFoundContent={
        loading ? <Spin size="small" /> : t(loadFailed ? 'recipientLoadFailed' : 'recipientEmptyOptions')
      }
      onChange={(subjects) => {
        onChange?.(subjects as RecipientSubjectValue[]);
        onSelectionChange?.();
      }}
    />
  );
};

export default RecipientSelector;

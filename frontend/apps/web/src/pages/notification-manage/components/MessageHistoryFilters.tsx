import { type FC, useState } from 'react';
import { DatePicker, Form, Input, Select, Tag, Tooltip } from 'antd';
import { Renew } from '@carbon/icons-react';
import dayjs from 'dayjs';
import ComFilterPopover from '@/components/com-filter-popover';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import type { MessageHistoryListParams, MessageHistorySource, NotificationRecipientUser } from '@/apis/core-api/notify';
import styles from './MessageHistoryTable.module.scss';

type AdvancedFilters = Pick<
  MessageHistoryListParams,
  'type' | 'status' | 'recipientUserId' | 'startTime' | 'endTime'
> & {
  source?: Pick<MessageHistorySource, 'sourceType' | 'sourceId'>;
};
export type HistoryFilters = Pick<MessageHistoryListParams, 'keyword' | 'sourceType'> & AdvancedFilters;

type Props = {
  value: HistoryFilters;
  sources: MessageHistorySource[];
  users: NotificationRecipientUser[];
  loading: boolean;
  onApply: (value: HistoryFilters) => void;
  onRefresh: () => void;
};

const MessageHistoryFilters: FC<Props> = ({ value, sources, users, loading, onApply, onRefresh }) => {
  const t = useTranslate('notificationManage');
  const common = useTranslate();
  const [keyword, setKeyword] = useState(value.keyword || '');
  const { keyword: appliedKeyword, sourceType, ...advanced } = value;
  const sourceOptions = sources
    .filter((source) => !value.sourceType || source.sourceType === value.sourceType)
    .map((source) => ({
      value: JSON.stringify([source.sourceType, source.sourceId]),
      label:
        source.sourceType === 'platform'
          ? t('sourcePlatform')
          : source.sourceName
            ? `${source.sourceName} (${source.sourceId})`
            : source.sourceId,
    }));
  const sourceKey = value.source && JSON.stringify([value.source.sourceType, value.source.sourceId]);
  const userOptions = users.map((user) => ({
    value: user.userId,
    label:
      user.displayName && user.userName && user.displayName !== user.userName
        ? `${user.displayName} (${user.userName})`
        : user.displayName || user.userName || String(user.userId),
  }));
  const typeOptions = ['inbox', 'banner', 'news'].map((type) => ({
    value: type,
    label: t(`type${type.charAt(0).toUpperCase()}${type.slice(1)}`),
  }));
  const statusOptions = [
    { value: 'sent', label: t('statusSent') },
    { value: 'revoked', label: t('statusRevoked') },
  ];
  const tags = [
    { key: 'keyword', label: t('filterKeyword'), text: value.keyword },
    {
      key: 'sourceType',
      label: t('historySource'),
      text: value.sourceType ? t(value.sourceType === 'app' ? 'sourceApp' : 'sourcePlatform') : undefined,
    },
    {
      key: 'source',
      label: t('filterSource'),
      text: value.source
        ? sourceOptions.find((option) => option.value === sourceKey)?.label || value.source.sourceId
        : undefined,
    },
    { key: 'type', label: t('colType'), text: typeOptions.find((option) => option.value === value.type)?.label },
    {
      key: 'status',
      label: t('colStatus'),
      text: statusOptions.find((option) => option.value === value.status)?.label,
    },
    {
      key: 'recipientUserId',
      label: t('filterRecipient'),
      text: value.recipientUserId
        ? userOptions.find((option) => option.value === value.recipientUserId)?.label || String(value.recipientUserId)
        : undefined,
    },
    {
      key: 'timeRange',
      label: t('filterTime'),
      text:
        value.startTime || value.endTime
          ? `${value.startTime ? dayjs(value.startTime).format('YYYY-MM-DD HH:mm:ss') : '…'} – ${value.endTime ? dayjs(value.endTime).format('YYYY-MM-DD HH:mm:ss') : '…'}`
          : undefined,
    },
  ].filter((tag) => tag.text);
  const advancedCount = [
    value.source?.sourceId,
    value.type,
    value.status,
    value.recipientUserId,
    value.startTime || value.endTime,
  ].filter(Boolean).length;
  const removeFilter = (key: string) => {
    const next = { ...value };
    if (key === 'timeRange') {
      delete next.startTime;
      delete next.endTime;
    } else if (key === 'sourceType') {
      delete next.sourceType;
      delete next.source;
    } else {
      delete next[key as keyof HistoryFilters];
    }
    if (key === 'keyword') setKeyword('');
    onApply(next);
  };
  return (
    <div className={styles['history-filters']}>
      <div className={styles.toolbar}>
        <div className={styles['toolbar-filters']}>
          <ComFilterPopover<AdvancedFilters>
            value={advanced}
            emptyValue={{}}
            count={advancedCount}
            className={styles['filter-panel']}
            onApply={(next) => onApply({ keyword: appliedKeyword, sourceType, ...next })}
          >
            {(draft, setDraft) => (
              <Form component="div" layout="vertical">
                <div className={styles['filter-grid']}>
                  <Form.Item label={t('filterSource')}>
                    <Select
                      getPopupContainer={(trigger) => trigger.closest('form')!}
                      aria-label={t('filterSource')}
                      allowClear
                      showSearch
                      optionFilterProp="label"
                      placeholder={t('filterAll')}
                      options={sourceOptions}
                      value={
                        draft.source ? JSON.stringify([draft.source.sourceType, draft.source.sourceId]) : undefined
                      }
                      onChange={(key?: string) => {
                        const source = key
                          ? (JSON.parse(key) as [MessageHistorySource['sourceType'], string])
                          : undefined;
                        setDraft({
                          ...draft,
                          source: source ? { sourceType: source[0], sourceId: source[1] } : undefined,
                        });
                      }}
                    />
                  </Form.Item>
                  <Form.Item label={t('colStatus')}>
                    <Select
                      getPopupContainer={(trigger) => trigger.closest('form')!}
                      aria-label={t('colStatus')}
                      allowClear
                      placeholder={t('filterAll')}
                      options={statusOptions}
                      value={draft.status}
                      onChange={(status) => setDraft({ ...draft, status })}
                    />
                  </Form.Item>
                  <Form.Item label={t('colType')}>
                    <Select
                      getPopupContainer={(trigger) => trigger.closest('form')!}
                      aria-label={t('colType')}
                      allowClear
                      placeholder={t('filterAll')}
                      options={typeOptions}
                      value={draft.type}
                      onChange={(type) => setDraft({ ...draft, type })}
                    />
                  </Form.Item>
                  <Form.Item label={t('filterRecipient')}>
                    <Select
                      getPopupContainer={(trigger) => trigger.closest('form')!}
                      aria-label={t('filterRecipient')}
                      allowClear
                      showSearch
                      optionFilterProp="label"
                      placeholder={t('filterAll')}
                      options={userOptions}
                      value={draft.recipientUserId}
                      onChange={(recipientUserId) => setDraft({ ...draft, recipientUserId })}
                    />
                  </Form.Item>
                  <Form.Item label={t('filterTime')} className={styles['time-filter']}>
                    <DatePicker.RangePicker
                      getPopupContainer={(trigger) => trigger.closest('form')!}
                      aria-label={t('filterTime')}
                      showTime
                      allowEmpty={[true, true]}
                      format="YYYY-MM-DD HH:mm:ss"
                      value={[
                        draft.startTime ? dayjs(draft.startTime) : null,
                        draft.endTime ? dayjs(draft.endTime) : null,
                      ]}
                      onChange={(range) =>
                        setDraft({ ...draft, startTime: range?.[0]?.valueOf(), endTime: range?.[1]?.valueOf() })
                      }
                    />
                  </Form.Item>
                </div>
              </Form>
            )}
          </ComFilterPopover>
          <Input.Search
            allowClear
            className={styles['keyword-filter']}
            aria-label={t('filterKeyword')}
            placeholder={t('filterKeywordHint')}
            value={keyword}
            onChange={(event) => setKeyword(event.target.value)}
            onSearch={(next) => {
              const trimmed = next.trim();
              setKeyword(trimmed);
              onApply({ ...value, keyword: trimmed || undefined });
            }}
          />
          <Select
            className={styles['source-filter']}
            aria-label={t('historySource')}
            allowClear
            placeholder={t('historySource')}
            value={value.sourceType}
            options={[
              { value: 'platform', label: t('sourcePlatform') },
              { value: 'app', label: t('sourceApp') },
            ]}
            onChange={(next) => onApply({ ...value, sourceType: next, source: undefined })}
          />
        </div>
        <Tooltip title={common('common.refresh')}>
          <ComButton
            aria-label={common('common.refresh')}
            icon={<Renew size={16} />}
            loading={loading}
            onClick={onRefresh}
          />
        </Tooltip>
      </div>
      {tags.length > 0 && (
        <div className={styles['filter-tags']}>
          {tags.map((tag) => (
            <Tag
              key={tag.key}
              closable
              onClose={(event) => {
                event.preventDefault();
                removeFilter(tag.key);
              }}
            >
              <span className={styles['filter-tag-label']} title={`${tag.label}: ${tag.text}`}>
                {tag.label}: {tag.text}
              </span>
            </Tag>
          ))}
          <ComButton
            type="link"
            size="small"
            onClick={() => {
              setKeyword('');
              onApply({});
            }}
          >
            {t('filterReset')}
          </ComButton>
        </div>
      )}
    </div>
  );
};

export default MessageHistoryFilters;

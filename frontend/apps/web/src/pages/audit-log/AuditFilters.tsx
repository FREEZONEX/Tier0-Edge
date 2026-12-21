import ComFilterPopover from '@/components/com-filter-popover';
import { Button, DatePicker, Input, InputNumber, Select, Space, Tag } from 'antd';
import dayjs from 'dayjs';
import { useTranslate } from '@/hooks';
import type { AuditFilterOption } from '@/apis/core-api/audit-log';
import { getAuditActionLabel, getAuditModuleLabel } from './presentation';
import { type AuditFilters, cleanFilters, filterKeys } from './filters';
import styles from './index.module.scss';

type Props = {
  value: AuditFilters;
  applied: AuditFilters;
  options: AuditFilterOption[];
  onChange: (value: AuditFilters) => void;
  onApply: (value: AuditFilters, draft?: AuditFilters) => void;
  onReset: () => void;
};

const advancedFields = ({
  resourceKeyword,
  scopeType,
  scopeName,
  operatorId,
  requestId,
  ip,
  resId,
  scopeId,
}: AuditFilters) => ({ resourceKeyword, scopeType, scopeName, operatorId, requestId, ip, resId, scopeId });
const emptyAdvanced = advancedFields({});

export const AuditFilterBar = ({ value, applied, options, onChange, onApply, onReset }: Props) => {
  const t = useTranslate();
  const advanced = advancedFields(applied);
  const update = (key: keyof AuditFilters, next: string | number | undefined) => onChange({ ...value, [key]: next });
  const modules = [...new Set(options.map((item) => item.resType))].filter(Boolean);
  const actions = [
    ...new Set(
      options.filter((item) => !value.resType || item.resType === value.resType).map((item) => item.businessType)
    ),
  ].filter(Boolean);
  const tags = filterKeys.filter((key) => applied[key] !== undefined && applied[key] !== '');
  const tagValue = (key: (typeof filterKeys)[number]) => {
    const raw = String(applied[key]);
    if (key === 'resType') return getAuditModuleLabel(undefined, undefined, raw, t);
    if (key === 'businessType') return getAuditActionLabel(raw, t);
    if (key === 'result') return t(`auditLog.result.${raw}`);
    if (key === 'scopeType') return t(`auditLog.filter.scope${raw}`);
    if (key === 'startTime' || key === 'endTime') return dayjs(raw).format('YYYY-MM-DD HH:mm');
    return raw;
  };
  const label = (key: string) => t(`auditLog.filter.${key}`);
  return (
    <div className={styles['filters']}>
      <div className={styles['filter-grid']}>
        <label className={`${styles['filter-field']} ${styles['filter-time']}`}>
          <span>{label('time')}</span>
          <DatePicker.RangePicker
            aria-label={label('time')}
            showTime
            allowEmpty={[true, true]}
            value={[value.startTime ? dayjs(value.startTime) : null, value.endTime ? dayjs(value.endTime) : null]}
            format="YYYY-MM-DD HH:mm:ss"
            placeholder={[label('startTime'), label('endTime')]}
            presets={[
              { label: label('today'), value: () => [dayjs().startOf('day'), dayjs()] },
              { label: label('last24h'), value: () => [dayjs().subtract(24, 'hour'), dayjs()] },
              { label: label('last7d'), value: () => [dayjs().subtract(7, 'day'), dayjs()] },
              { label: label('last30d'), value: () => [dayjs().subtract(30, 'day'), dayjs()] },
            ]}
            onChange={(dates) =>
              onChange({ ...value, startTime: dates?.[0]?.toISOString(), endTime: dates?.[1]?.toISOString() })
            }
          />
        </label>
        <label className={styles['filter-field']}>
          <span>{label('operatorKeyword')}</span>
          <Input
            aria-label={label('operatorKeyword')}
            placeholder={t('auditLog.operatorPlaceholder')}
            allowClear
            value={value.operatorKeyword || ''}
            onChange={(e) => update('operatorKeyword', e.target.value)}
            onPressEnter={() => onApply(value)}
          />
        </label>
        <label className={styles['filter-field']}>
          <span>{label('resType')}</span>
          <Select
            aria-label={label('resType')}
            allowClear
            showSearch
            optionFilterProp="label"
            value={value.resType}
            placeholder={t('auditLog.all')}
            options={modules.map((item) => ({
              value: item,
              label: getAuditModuleLabel(undefined, undefined, item, t),
            }))}
            onChange={(resType) => onChange({ ...value, resType, businessType: undefined })}
          />
        </label>
        <label className={styles['filter-field']}>
          <span>{label('businessType')}</span>
          <Select
            aria-label={label('businessType')}
            allowClear
            showSearch
            optionFilterProp="label"
            value={value.businessType}
            placeholder={t('auditLog.all')}
            options={actions.map((item) => ({ value: item, label: getAuditActionLabel(item, t) }))}
            onChange={(next) => update('businessType', next)}
          />
        </label>
        <label className={styles['filter-field']}>
          <span>{label('result')}</span>
          <Select
            aria-label={label('result')}
            allowClear
            value={value.result}
            placeholder={t('auditLog.all')}
            options={['success', 'failed', 'accepted'].map((item) => ({
              value: item,
              label: t(`auditLog.result.${item}`),
            }))}
            onChange={(next) => update('result', next)}
          />
        </label>
      </div>
      <div className={styles['filter-actions']}>
        <Space wrap>
          <Button type="primary" onClick={() => onApply(value)}>
            {t('auditLog.query')}
          </Button>
          <Button onClick={onReset}>{t('auditLog.reset')}</Button>
          <ComFilterPopover
            className={styles.advancedPanel}
            value={advanced}
            emptyValue={emptyAdvanced}
            count={Object.keys(cleanFilters(advanced)).length}
            onApply={(next) => {
              const fields = advancedFields(cleanFilters(next));
              onApply({ ...applied, ...fields }, { ...value, ...fields });
            }}
          >
            {(draft, setDraft) => {
              const input = (key: 'resourceKeyword' | 'scopeName' | 'requestId' | 'ip' | 'resId') => (
                <label className={styles['filter-field']} key={key}>
                  <span>{label(key)}</span>
                  <Input
                    aria-label={label(key)}
                    allowClear
                    value={draft[key] || ''}
                    onChange={(e) => setDraft({ ...draft, [key]: e.target.value })}
                  />
                </label>
              );
              return (
                <div className={styles.advancedGrid}>
                  {input('resourceKeyword')}
                  <label className={styles['filter-field']}>
                    <span>{label('scopeType')}</span>
                    <Select
                      aria-label={label('scopeType')}
                      getPopupContainer={(trigger) => trigger.parentElement!}
                      allowClear
                      value={draft.scopeType}
                      placeholder={t('auditLog.all')}
                      options={[-1, 1, 2].map((item) => ({ value: item, label: t(`auditLog.filter.scope${item}`) }))}
                      onChange={(next) => setDraft({ ...draft, scopeType: next })}
                    />
                  </label>
                  {input('scopeName')}
                  <label className={styles['filter-field']}>
                    <span>{label('operatorId')}</span>
                    <InputNumber
                      aria-label={label('operatorId')}
                      min={1}
                      precision={0}
                      value={draft.operatorId}
                      onChange={(next) => setDraft({ ...draft, operatorId: next ?? undefined })}
                    />
                  </label>
                  {input('requestId')}
                  {input('ip')}
                  {advanced.resId !== undefined && input('resId')}
                  {advanced.scopeId !== undefined && (
                    <label className={styles['filter-field']}>
                      <span>{label('scopeId')}</span>
                      <InputNumber
                        aria-label={label('scopeId')}
                        precision={0}
                        value={draft.scopeId}
                        onChange={(next) => setDraft({ ...draft, scopeId: next ?? undefined })}
                      />
                    </label>
                  )}
                </div>
              );
            }}
          </ComFilterPopover>
        </Space>
        <Space wrap size={[0, 6]} className={styles['filter-tags']}>
          {tags.map((key) => (
            <Tag
              key={key}
              closable
              onClose={(e) => {
                e.preventDefault();
                onApply({ ...applied, [key]: undefined }, { ...value, [key]: undefined });
              }}
            >
              {label(key)}: {tagValue(key)}
            </Tag>
          ))}
          {tags.length > 0 && (
            <Button type="link" size="small" onClick={() => onApply({})}>
              {t('auditLog.clearFilters')}
            </Button>
          )}
        </Space>
      </div>
    </div>
  );
};

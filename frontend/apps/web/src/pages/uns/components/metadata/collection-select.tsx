import { Select, Tag } from 'antd';
import { useTranslate } from '@/hooks';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';

export default function CollectionSelect({
  value,
  onChange,
  items,
  loading,
  allowClear,
  placeholder,
  canSelect,
  optionPath,
  optionTag,
  disabled,
}: {
  value?: string;
  onChange?: (id: string | undefined) => void;
  items: UnsMetadata[];
  loading?: boolean;
  allowClear?: boolean;
  placeholder?: string;
  canSelect?: (item: UnsMetadata) => boolean;
  optionPath?: (item: UnsMetadata) => string;
  optionTag?: (item: UnsMetadata) => string | undefined;
  disabled?: boolean;
}) {
  const t = useTranslate();
  return (
    <Select
      style={{ width: '100%' }}
      aria-label={t('Output.collection')}
      placeholder={placeholder ?? t('Output.chooseCollection')}
      value={value}
      onChange={onChange}
      loading={loading}
      disabled={disabled}
      allowClear={allowClear}
      showSearch
      optionFilterProp="search"
      notFoundContent={t(loading ? 'common.loading' : 'Output.noMatchingTables')}
      options={items
        .filter((item) => item.kind === 'collection' && !item.deletedAt)
        .map((item) => {
          const names = Object.keys(item.data.recordSchema?.properties || {});
          const samples = Object.keys(item.data.sampleSchema?.properties || {});
          const path = optionPath?.(item) ?? item.data.name;
          const tag = optionTag?.(item);
          return {
            value: item.id,
            label: path,
            tag,
            disabled: canSelect ? !canSelect(item) : false,
            search: `${path} ${item.id} ${tag ?? ''} ${names.join(' ')} ${samples.join(' ')}`,
            description:
              canSelect && !canSelect(item)
                ? t('Output.unsupportedTarget')
                : [...names, ...samples].slice(0, 5).join(' · ') || t('Output.noSchemaFields'),
          };
        })}
      optionRender={(option) => (
        <div>
          <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
            <strong>{option.label}</strong>
            {option.data.tag && (
              <Tag style={{ marginInlineEnd: 0, fontSize: 11, lineHeight: '18px' }}>{option.data.tag}</Tag>
            )}
          </div>
          <div style={{ fontSize: 12, opacity: 0.65 }}>{option.data.description}</div>
        </div>
      )}
    />
  );
}

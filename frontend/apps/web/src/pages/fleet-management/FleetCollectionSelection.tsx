import { useEffect, useState } from 'react';
import { Alert, Checkbox, Select, Space } from 'antd';
import { useTranslate } from '@/hooks';
import { unsV2Api } from '@/apis/core-api/uns-v2';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import type { FleetCollectionScope } from '@/apis/core-api/fleet-connection';
import { fleetMetadata } from '@/apis/core-api/fleet-metadata';
import styles from './FleetDataSettings.module.scss';

type Selection = Pick<FleetCollectionScope, 'mode' | 'collectionIds'>;
export default function FleetCollectionSelection({
  value,
  onChange,
  nodeId,
  disabled = false,
  allLabel,
  'aria-labelledby': labelledBy,
}: {
  value?: Selection;
  onChange?: (value: Selection) => void;
  nodeId?: string;
  disabled?: boolean;
  allLabel?: string;
  'aria-labelledby'?: string;
}) {
  const t = useTranslate();
  const [options, setOptions] = useState<{ label: string; value: string }[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(false);
  const all = value?.mode === 'all';
  useEffect(() => {
    let active = true;
    const remote = nodeId ? fleetMetadata(nodeId) : undefined;
    const controller = new AbortController();
    const load = async () => {
      setBusy(true);
      try {
        const items: UnsMetadata[] = [];
        for (let page = 1; ; page++) {
          const result = remote
            ? await remote.workspaceMetadata(page, 200, controller.signal).then(({ list, hasMore }) => ({
                items: list,
                pageInfo: { hasMore },
              }))
            : await unsV2Api.metadataAction<{ items: UnsMetadata[]; pageInfo: { hasMore: boolean } }>(
                'find',
                { kinds: ['collection'], state: 'active', page: { mode: 'offset', page, size: 200 } },
                controller.signal
              );
          if (!active) return;
          items.push(...result.items);
          if (!result.pageInfo.hasMore) break;
        }
        setOptions(
          items
            .filter((item) => item.kind === 'collection' && !item.mountId && !item.originNodeId)
            .map((item) => ({ label: item.data.name, value: item.id }))
        );
        setError(false);
      } catch {
        if (active) setError(true);
      } finally {
        if (active) setBusy(false);
      }
    };
    void load();
    return () => {
      active = false;
      controller.abort();
    };
  }, [nodeId]);
  return (
    <Space direction="vertical" style={{ width: '100%' }}>
      <Space>
        <Checkbox
          checked={all}
          disabled={disabled || busy || error}
          onChange={(e) =>
            onChange?.({ mode: e.target.checked ? 'all' : 'selected', collectionIds: value?.collectionIds ?? [] })
          }
        >
          {allLabel || t('fleet.collections.selectAll')}
        </Checkbox>
      </Space>
      {!all && (
        <Select
          aria-labelledby={labelledBy}
          mode="multiple"
          maxCount={2000}
          maxTagCount="responsive"
          showSearch
          optionFilterProp="label"
          value={value?.collectionIds || []}
          loading={busy}
          disabled={disabled || busy || error}
          options={options}
          classNames={{ popup: { root: styles['collection-options'] } }}
          style={{ width: '100%' }}
          placeholder={t('fleet.collections.selectPlaceholder')}
          onChange={(collectionIds) => onChange?.({ mode: 'selected', collectionIds })}
        />
      )}
      {error && <Alert type="error" message={t('fleet.resources.unavailable')} />}
    </Space>
  );
}

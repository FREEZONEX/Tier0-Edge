import { type RuntimeInt64, hasRuntimeID } from '../../../apis/core-api/runtime-int64.ts';
import { useCallback } from 'react';
import { Button, Dropdown } from 'antd';
import { Notification } from '@carbon/icons-react';
import { sourceStreamApi, type Stream } from '@/apis/core-api/source-stream';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { useAlarmRead } from './alarm-targets';

export function usePointAlarmWriters(
  collection: UnsMetadata | undefined,
  items: UnsMetadata[],
  existingStreams?: Stream[]
) {
  const load = useCallback(async (signal: AbortSignal) => {
    const streams: Stream[] = [];
    for (let page = 1; ; page++) {
      const result = await sourceStreamApi.streams({ page, size: 100 }, signal);
      streams.push(...result.list);
      if (!result.list.length || streams.length >= result.total) return streams;
    }
  }, []);
  const enabled =
    !!collection &&
    (collection.data.sampleSchema || collection.data.sampleSchemaMode === 'record') &&
    hasPermission(ButtonPermission['uns.streams']);
  const { data } = useAlarmRead(enabled && !existingStreams ? load : undefined);
  const topics = new Set(
    items
      .filter((i) => i.kind === 'topic' && i.data.viewMode !== 'fields' && i.data.collectionId === collection?.id)
      .map((i) => i.id)
  );
  if (!enabled) return [];
  return (existingStreams ?? data ?? []).filter(
    (s) =>
      hasRuntimeID(s.activeVersion) &&
      s.manifest?.topics?.some(
        (r) =>
          r.location !== 'cloud' &&
          r.access !== 'read' &&
          r.space !== 'legacy' &&
          (r.collectionId === collection?.id || topics.has(r.topicId ?? ''))
      )
  );
}

export default function RecordAlarmAction({
  writers,
  open,
}: {
  writers: Stream[];
  open: (streamId: RuntimeInt64) => void;
}) {
  const t = useTranslate('fleet.alarm');
  if (!writers.length) return null;
  const button = (
    <Button
      size="small"
      type="text"
      title={t('title')}
      aria-label={t('title')}
      icon={<Notification size={16} />}
      onClick={writers.length === 1 ? () => open(writers[0].id) : undefined}
    />
  );
  return writers.length === 1 ? (
    button
  ) : (
    <Dropdown
      trigger={['click']}
      menu={{ items: writers.map((s) => ({ key: s.id, label: s.name, onClick: () => open(s.id) })) }}
    >
      {button}
    </Dropdown>
  );
}

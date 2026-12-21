import { useEffect, useState } from 'react';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { type UnsMetadata } from '@/apis/core-api/uns-metadata';

export default function useWorkflowMetadata(enabled: boolean) {
  const { loadMetadata } = useSourceStreamScope();
  const [items, setItems] = useState<UnsMetadata[]>([]);
  const [loading, setLoading] = useState(false);
  const [failed, setFailed] = useState(false);
  const [revision, setRevision] = useState(0);
  useEffect(() => {
    if (!enabled) return;
    let alive = true;
    setLoading(true);
    setFailed(false);
    loadMetadata()
      .then((items) => {
        if (alive) setItems(items);
      })
      .catch(() => {
        if (alive) setFailed(true);
      })
      .finally(() => {
        if (alive) setLoading(false);
      });
    return () => {
      alive = false;
    };
  }, [enabled, revision, loadMetadata]);
  return {
    items,
    loading,
    failed,
    schemaForTarget: (target: string, sample: boolean) => {
      const data = outputCollection(target, items)?.data;
      if (sample && data?.sampleSchemaMode === 'record') return undefined;
      return sample ? data?.sampleSchema : data?.recordSchema;
    },
    refresh: () => setRevision((v) => v + 1),
    saved: (meta: UnsMetadata) => setItems((items) => [...items.filter((item) => item.id !== meta.id), meta]),
  };
}

export function outputCollection(target: string, items: UnsMetadata[]) {
  const [kind, ...parts] = target.split(':');
  const id = parts.join(':');
  const item = items.find((item) => item.kind === kind && item.id === id && !item.deletedAt);
  return kind === 'collection'
    ? item
    : items.find(
        (collection) =>
          collection.kind === 'collection' && collection.id === item?.data.collectionId && !collection.deletedAt
      );
}

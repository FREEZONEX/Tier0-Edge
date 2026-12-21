import { hasRuntimeID } from '../../../../apis/core-api/runtime-int64.ts';
import { useState } from 'react';
import { Alert, Button, Select, Table } from 'antd';
import { Renew } from '@carbon/icons-react';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useTranslate } from '@/hooks';
import { useIntegrationRoute } from '../source-stream/IntegrationTabs';
import { metadataPath } from './collection-usage';
import type useConnections from './use-connections';
import styles from './collection-detail.module.scss';

export default function CollectionRelations({
  collection,
  items,
  connections,
  onRefresh,
  onSelect,
}: {
  collection: UnsMetadata;
  items: UnsMetadata[];
  connections: ReturnType<typeof useConnections>;
  onRefresh: () => void;
  onSelect: (id: string) => void;
}) {
  const t = useTranslate();
  const route = useIntegrationRoute();
  const [kind, setKind] = useState<'streams' | 'namespace'>('streams');
  const namespaces = items.filter(
    (item) =>
      item.kind === 'topic' &&
      (item.data.collectionId === collection.id || item.data.fields?.some((f) => f.collectionId === collection.id))
  );
  const refIds = new Set(namespaces.map((row) => row.id));
  const streams = connections.readable
    ? connections.streams.filter((s) => {
        const target = s.activeDocument?.metadataTarget;
        return (
          hasRuntimeID(s.activeVersion) &&
          (target?.collectionId === collection.id ||
            refIds.has(target?.topicId || '') ||
            s.manifest?.topics?.some(
              (r) => r.collectionId === collection.id || (r.space !== 'legacy' && refIds.has(r.topicId || ''))
            ))
        );
      })
    : [];
  const rows =
    kind === 'streams'
      ? streams.map((s) => ({ id: String(s.id), name: s.name }))
      : namespaces.map((node) => ({ id: node.id, name: metadataPath(node, items) }));
  return (
    <section className={styles.related}>
      <div className={styles.relationBar}>
        <Select
          aria-label={t('NamespaceView.viewRelations')}
          value={kind}
          onChange={setKind}
          options={[
            { value: 'streams', label: t('SourceStream.stream') },
            { value: 'namespace', label: t('UnsMeta.namespace') },
          ]}
        />
        <Button
          type="text"
          icon={<Renew size={16} />}
          aria-label={t('common.refresh')}
          title={t('common.refresh')}
          disabled={kind === 'streams' && (!connections.readable || connections.loading)}
          onClick={onRefresh}
        />
      </div>
      {kind === 'streams' && !connections.readable ? (
        <Alert message={t('common.noPermission')} />
      ) : kind === 'streams' && connections.failed ? (
        <Alert
          type="error"
          message={t('UnsMeta.loadFailed')}
          action={<Button onClick={onRefresh}>{t('UnsMeta.retry')}</Button>}
        />
      ) : (
        <Table
          size="small"
          rowKey="id"
          dataSource={rows}
          loading={kind === 'streams' && connections.loading}
          pagination={{ pageSize: 20, hideOnSinglePage: true }}
          columns={[
            {
              title: t('UnsMeta.name'),
              dataIndex: 'name',
              render: (name: string, row) => (
                <Button
                  type="link"
                  onClick={() =>
                    kind === 'streams' ? route.go({ view: 'stream', streamId: Number(row.id) }) : onSelect(row.id)
                  }
                >
                  {name}
                </Button>
              ),
            },
            { title: 'ID', dataIndex: 'id' },
          ]}
        />
      )}
    </section>
  );
}

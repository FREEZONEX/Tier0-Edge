import { useState } from 'react';
import { App, Breadcrumb, Button, Descriptions, Dropdown, Modal, Tabs, TreeSelect } from 'antd';
import {
  Copy,
  Edit,
  FolderMoveTo,
  Flow,
  Link,
  OverflowMenuHorizontal,
  Table as TableIcon,
  TrashCan,
} from '@carbon/icons-react';
import type { fleetMetadata } from '@/apis/core-api/fleet-metadata';
import { metadataApi, type UnsMetadata } from '@/apis/core-api/uns-metadata';
import { copyToClipboard } from '@/utils/common';
import { useTranslate } from '@/hooks';
import { useIntegrationRoute } from '../source-stream/IntegrationTabs';
import { displayTime, SchemaView } from './data-panel';
import { metadataPath } from './collection-usage';
import type useConnections from './use-connections';
import RecordAlarmAction, { usePointAlarmWriters } from '@/pages/fleet-management/alarms/RecordAlarmAction';
import CollectionRecords from './collection-records';
import CollectionRelations from './collection-relations';
import CollectionHistory from './collection-history';
import styles from './collection-detail.module.scss';

export default function CollectionDetail({
  collection,
  breadcrumb,
  items,
  connections,
  remote,
  canEdit,
  canDelete,
  onEdit,
  onArchive,
  onReference,
  onFlow,
  onSelect,
  onRefresh,
}: {
  collection: UnsMetadata;
  breadcrumb: UnsMetadata[];
  items: UnsMetadata[];
  connections?: ReturnType<typeof useConnections>;
  remote?: { nodeId: string; api: Pick<ReturnType<typeof fleetMetadata>, 'records' | 'samples' | 'save'> };
  canEdit: boolean;
  canDelete: boolean;
  onEdit: () => void;
  onArchive: () => void;
  onReference?: () => void;
  onFlow?: () => void;
  onSelect: (id?: string) => void;
  onRefresh: () => void;
}) {
  const t = useTranslate();
  const { message } = App.useApp();
  const route = useIntegrationRoute();
  const writers = usePointAlarmWriters(
    collection,
    items,
    remote?.nodeId,
    !remote && connections?.readable ? connections.streams : undefined
  );
  const [move, setMove] = useState(false);
  const [saving, setSaving] = useState(false);
  const [parent, setParent] = useState<string>();
  const go = (detail: string) => route.go({ view: 'namespace', metaId: collection.id, detail });
  const related = !remote && !!connections && (route.detail === 'relations' || route.detail === 'topology');
  const showingHistory = !remote && route.detail === 'history';
  const menu = [
    { key: 'details', label: t('common.detail'), onClick: () => go('details') },
    ...(canEdit && onReference
      ? [{ key: 'reference', label: t('UnsMeta.addReference'), icon: <Link size={16} />, onClick: onReference }]
      : []),
    ...(canDelete
      ? [{ key: 'delete', label: t('common.delete'), danger: true, icon: <TrashCan size={16} />, onClick: onArchive }]
      : []),
  ];
  return (
    <section className={styles.detail}>
      <div className={styles.path}>
        <Breadcrumb
          separator="›"
          items={[
            { title: <button onClick={() => onSelect()}>{t('UnsMeta.root')}</button> },
            ...breadcrumb.map((item) => ({
              title:
                item.id === collection.id ? (
                  item.data.name
                ) : (
                  <button onClick={() => onSelect(item.id)}>{item.data.name}</button>
                ),
            })),
          ]}
        />
        <Button
          type="text"
          size="small"
          icon={<Copy size={13} />}
          onClick={() =>
            copyToClipboard(collection.id, (ok) =>
              ok ? message.success(t('common.copySuccess')) : message.error(t('common.copyFail'))
            )
          }
        >
          {t('NamespaceView.copyTableId')}
        </Button>
      </div>
      <header className={styles.heading}>
        <div>
          <h2>
            <span className={styles.icon}>
              <TableIcon size={18} />
            </span>
            {collection.data.name}
          </h2>
          {collection.data.description && <p>{collection.data.description}</p>}
        </div>
        <div className={styles.actions}>
          {canEdit && (
            <>
              <Button icon={<Edit size={16} />} onClick={onEdit}>
                {t('common.edit')}
              </Button>
              <Button
                icon={<FolderMoveTo size={16} />}
                onClick={() => {
                  setParent(collection.data.parentId || undefined);
                  setMove(true);
                }}
              >
                {t('NamespaceView.move')}
              </Button>
            </>
          )}
          <Dropdown trigger={['click']} menu={{ items: menu }}>
            <Button type="text" aria-label={t('common.more')} icon={<OverflowMenuHorizontal size={18} />} />
          </Dropdown>
        </div>
      </header>
      <Tabs
        className={styles.tabs}
        activeKey={related ? 'relations' : route.detail === 'schema' ? 'schema' : showingHistory ? 'history' : 'data'}
        onChange={go}
        items={[
          { key: 'data', label: t('NamespaceView.records') },
          { key: 'schema', label: t('NamespaceView.schema') },
          ...(!remote ? [{ key: 'history', label: t('NamespaceView.versionAudit') }] : []),
        ]}
        tabBarExtraContent={
          !remote &&
          connections && (
            <div className={styles.actions}>
              <Button
                type={related ? 'default' : 'text'}
                aria-expanded={related}
                icon={<Link size={15} />}
                onClick={() => go(related ? 'data' : 'relations')}
              >
                {t('NamespaceView.viewRelations')}
              </Button>
              {related && onFlow && (
                <Button icon={<Flow size={16} />} onClick={onFlow}>
                  {t('NamespaceView.connections')}
                </Button>
              )}
            </div>
          )
        }
      />
      {related && connections ? (
        <CollectionRelations
          key={collection.id}
          collection={collection}
          items={items}
          connections={connections}
          onRefresh={onRefresh}
          onSelect={onSelect}
        />
      ) : route.detail === 'schema' ? (
        <div className={styles.schema}>
          <SchemaView collection={collection} />
        </div>
      ) : showingHistory ? (
        <CollectionHistory
          key={`${collection.id}:${collection.revision}`}
          collection={collection}
          canEdit={canEdit && !collection.mountId}
          onRolledBack={onRefresh}
        />
      ) : (
        <CollectionRecords
          key={collection.id + ':' + collection.revision}
          collection={collection}
          canAdd={
            canEdit && !remote && !collection.mountId && !collection.originNodeId && !!collection.data.recordSchema
          }
          loadRecords={remote?.api.records}
          loadSamples={remote?.api.samples}
          nodeId={remote?.nodeId}
          alarmAction={
            writers.length
              ? (recordId) => (
                  <RecordAlarmAction
                    writers={writers}
                    open={(streamId) =>
                      route.go({ view: 'stream', tab: 'alarms', streamId, collectionId: collection.id, recordId })
                    }
                  />
                )
              : undefined
          }
        />
      )}
      <Modal open={route.detail === 'details'} title={t('common.detail')} footer={null} onCancel={() => go('data')}>
        <Descriptions
          column={1}
          size="small"
          items={[
            { key: 'id', label: 'ID', children: collection.id },
            { key: 'revision', label: t('NamespaceView.revision'), children: `v${collection.revision}` },
            { key: 'path', label: t('UnsUi.path'), children: metadataPath(collection, items) },
            { key: 'created', label: t('UnsUi.createdAt'), children: displayTime(collection.createdAt) },
            { key: 'updated', label: t('UnsMeta.updatedAt'), children: displayTime(collection.updatedAt) },
          ]}
        />
      </Modal>
      <Modal
        open={canEdit && move}
        title={t('NamespaceView.move')}
        confirmLoading={saving}
        okButtonProps={{ disabled: parent === (collection.data.parentId || undefined) }}
        onCancel={() => !saving && setMove(false)}
        onOk={async () => {
          if (!canEdit || saving) return;
          setSaving(true);
          try {
            const save = remote?.api.save ?? metadataApi.save;
            await save({
              id: collection.id,
              kind: 'collection',
              expectedRevision: collection.revision,
              document: { ...collection.data, parentId: parent },
            });
            setMove(false);
            onRefresh();
          } catch {
            // 接口已显示错误，保留目的目录供重试。
          } finally {
            setSaving(false);
          }
        }}
      >
        <TreeSelect
          allowClear
          showSearch
          treeDefaultExpandAll
          treeDataSimpleMode
          treeNodeFilterProp="title"
          disabled={saving}
          style={{ width: '100%' }}
          value={parent}
          onChange={setParent}
          aria-label={t('UnsMeta.parent')}
          placeholder={t('UnsMeta.root')}
          treeData={items
            .filter((item) => item.kind === 'folder' && !item.mountId)
            .map((item) => ({ id: item.id, pId: item.data.parentId, value: item.id, title: item.data.name }))}
        />
      </Modal>
    </section>
  );
}

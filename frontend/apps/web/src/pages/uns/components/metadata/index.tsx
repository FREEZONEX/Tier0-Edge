import { useEffect, useMemo, useRef, useState } from 'react';
import { Alert, App, Breadcrumb, Dropdown, Space, Spin, Tabs } from 'antd';
import { ancestorIds, namespaceTree, nodeKey, visibleTreeAnchors } from './namespace-tree';
import type { ProTreeRef } from '@/components/pro-tree/types';
import type { MenuProps } from 'antd';
import CopyDialog from './copy-dialog';
import ComLeft from '@/components/com-layout/ComLeft';
import ComContent from '@/components/com-layout/ComContent';
import NamespaceNodeIcon from './namespace-node-icon';
import {
  Add,
  Document,
  Edit,
  Folder,
  TrashCan,
  Link,
  OverflowMenuHorizontal,
  ChevronDown,
  ChevronUp,
} from '@carbon/icons-react';
import { GitBranch, Table2 } from 'lucide-react';
import ComLayout from '@/components/com-layout';
import ComButton from '@/components/com-button';
import ProModal from '@/components/pro-modal';
import TemplateExportDom from '@/pages/uns/components/export-modal/template-dom';
import TemplateImportDom from '@/pages/uns/components/import-modal/TemplateImportDom';
import { openConfirmModal } from '@/components/confirm-modal';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { ButtonPermission } from '@/common-types/button-permission';
import { useBaseStore } from '@/stores/base';
import { canReadUnsMetadata } from '../../metadata-permission';
import {
  loadMetadata,
  metadataApi,
  type MetaDocument,
  type MetaKind,
  type UnsMetadata,
} from '@/apis/core-api/uns-metadata';
import { useIntegrationRoute } from '../source-stream/IntegrationTabs';
import MetadataEditor from './metadata-editor';
import MetadataRecycleBin from './metadata-recycle-bin';
import TopicContent from './topic-content';
import CollectionDetail from './collection-detail';
import Topology from './topology';
import NamespaceConnections from './connections/NamespaceConnections';
import NamespaceOverview from './namespace-overview';
import NamespaceGuide from './namespace-guide';
import NamespaceFolder from './namespace-folder';
import NamespaceTreePanel, { NamespaceTreeEmpty } from './namespace-tree-panel';
import useConnections from './use-connections';
import styles from './index.module.scss';

const emptyItems: UnsMetadata[] = [];

export default function MetadataWorkspace() {
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const route = useIntegrationRoute();
  const user = useBaseStore((state) => state.currentUserInfo);
  const authEnable = useBaseStore((state) => state.systemInfo?.authEnable);
  useBaseStore((state) => state.buttonList);
  const permissionsLoading = useBaseStore((state) => state.loading);
  const readable = !permissionsLoading && canReadUnsMetadata(user, authEnable);
  const [refresh, setRefresh] = useState(0);
  const scope = useMemo(() => (readable ? { userId: user?.sub } : undefined), [readable, user?.sub]);
  const [result, setResult] = useState<{
    scope: NonNullable<typeof scope>;
    refresh: number;
    items: UnsMetadata[];
    failed: boolean;
  }>();
  const current = scope && result?.scope === scope ? result : undefined;
  const items = current?.items ?? emptyItems;
  const loading = readable && current?.refresh !== refresh;
  const failed = !loading && current?.failed === true;
  const [search, setSearch] = useState('');
  const canFlow = hasPermission(ButtonPermission['uns.streams']);
  const [partialFlow, setPartialFlow] = useState(false);
  const namespaceView = canFlow && route.tab === 'flow' ? 'flow' : 'table';
  const [expansion, setExpansion] = useState<{ keys: string[]; selection?: string }>();
  const [copiedId, setCopiedId] = useState<string>();
  const [pasting, setPasting] = useState(false);
  const [copyDialog, setCopyDialog] = useState<{ source: UnsMetadata; parentId?: string }>();
  const [templateExportOpen, setTemplateExportOpen] = useState(false);
  const [templateImportOpen, setTemplateImportOpen] = useState(false);
  const [editor, setEditor] = useState<{
    kind: MetaKind;
    current?: UnsMetadata;
    parentId?: string;
    initialData?: Partial<MetaDocument>;
  }>();
  const connections = useConnections(refresh, readable);
  const reload = () => setRefresh((value) => value + 1);
  useEffect(() => {
    if (!scope) return;
    const controller = new AbortController();
    loadMetadata(false, controller.signal)
      .then((items) => {
        if (!controller.signal.aborted) setResult({ scope, refresh, items, failed: false });
      })
      .catch(() => {
        if (!controller.signal.aborted) setResult({ scope, refresh, items: emptyItems, failed: true });
      });
    return () => controller.abort();
  }, [refresh, scope]);
  const trashOpen = route.detail === 'trash';
  const byId = useMemo(() => new Map(items.map((item) => [item.id, item])), [items]);
  const selected = readable ? byId.get(route.metaId) : undefined;
  const directories = useMemo(() => items.filter((item) => item.kind === 'folder').map((item) => item.id), [items]);
  const expandedKeys = useMemo(() => {
    if (!expansion) return directories;
    if (expansion.selection === route.metaId) return expansion.keys;
    // 从其他页面或浏览器历史进入一个节点时，展示其祖先，并保留用户主动展开的目录。
    return [...new Set([...expansion.keys, ...ancestorIds(byId.get(route.metaId), byId)])];
  }, [byId, directories, expansion, route.metaId]);
  const setExpandedKeys = (keys: string[]) => setExpansion({ selection: route.metaId, keys });
  const collection =
    selected?.kind === 'collection'
      ? selected
      : selected?.data.collectionId
        ? byId.get(selected.data.collectionId)
        : undefined;
  const select = (id?: string) => {
    route.go({
      view: 'namespace',
      tab: 'table',
      metaId: id,
      detail: id && !trashOpen && route.detail !== 'overview' ? route.detail : 'data',
    });
  };
  const create = (parent?: UnsMetadata, kind: MetaKind = 'collection', useSelection = true) => {
    if (loading || failed) return;
    const target = parent || (useSelection ? selected : undefined);
    if (target?.mountId) return;
    setEditor({ kind, parentId: target?.kind === 'folder' ? target.id : target?.data.parentId });
  };
  const canWrite = readable && hasPermission(ButtonPermission['uns.metadataWrite']);
  const createMenu = (parent?: UnsMetadata) => ({
    items: [
      { key: 'collection', label: t('NamespaceGuide.newDataset'), icon: <Document />, disabled: !canWrite },
      { key: 'folder', label: t('UnsUi.createFolder'), icon: <Folder />, disabled: !canWrite },
      { key: 'topic', label: t('UnsMeta.addReference'), icon: <Link />, disabled: !canWrite },
    ],
    onClick: ({ key }: { key: string }) => create(parent, key as MetaKind),
  });
  const tree = useMemo(() => namespaceTree(items, search), [items, search]);
  const treeExpandedKeys = search.trim() ? directories : expandedKeys;
  const treeRowKeys = useMemo(
    () => (namespaceView === 'flow' && !trashOpen ? visibleTreeAnchors(tree, treeExpandedKeys) : []),
    [namespaceView, trashOpen, tree, treeExpandedKeys]
  );
  const treeRef = useRef<ProTreeRef>(null);
  const [pendingReveal, setPendingReveal] = useState<{ id: string }>();
  const revealTarget = (key: string) => {
    const item = items.find((candidate) => nodeKey(candidate) === key);
    if (!item) return;
    const keys = new Set(expandedKeys);
    for (const id of ancestorIds(item, byId)) keys.add(id);
    setExpansion({ selection: item.id, keys: [...keys] });
    setSearch('');
    route.go({ view: 'namespace', tab: 'flow', metaId: item.id, detail: 'data' }, true);
    setPendingReveal({ id: item.id });
  };
  useEffect(() => {
    if (!pendingReveal || namespaceView !== 'flow' || trashOpen || loading) return;
    const frame = requestAnimationFrame(() => {
      treeRef.current?.scrollTo?.({ key: pendingReveal.id, align: 'auto' });
      setPendingReveal(undefined);
    });
    return () => cancelAnimationFrame(frame);
  }, [pendingReveal, namespaceView, trashOpen, loading, treeExpandedKeys]);
  const breadcrumb: UnsMetadata[] = [];
  let node = selected;
  const visited = new Set<string>();
  while (node && !visited.has(node.id)) {
    visited.add(node.id);
    breadcrumb.unshift(node);
    node = items.find((item) => item.id === node?.data.parentId);
  }
  const deleteNode = (meta: UnsMetadata) =>
    openConfirmModal(modal, {
      title: t('common.delete'),
      content: t('UnsMeta.archiveHint'),
      okText: t('common.delete'),
      cancelText: t('common.cancel'),
      danger: true,
      onOk: async () => {
        await metadataApi.state(meta, false);
        message.success(t('common.deleteSuccessfully'));
        reload();
        route.go({ view: 'namespace', tab: namespaceView });
      },
    });
  const list = items.filter(
    (item) =>
      (item.data.parentId || '') === (selected?.kind === 'folder' ? selected.id : '') &&
      (!search || item.data.name.toLowerCase().includes(search.toLowerCase()))
  );
  const topology = selected && (
    <Topology meta={selected} items={items} connections={connections} onSelect={select} onRefresh={reload} />
  );
  const subtreeFolders = (id: string) => {
    const descendants = new Set([id]);
    for (const parentId of descendants) {
      items.forEach((item) => {
        if (item.kind === 'folder' && item.data.parentId === parentId) descendants.add(item.id);
      });
    }
    return descendants;
  };
  const copyNode = (meta: UnsMetadata) => {
    if (meta.kind === 'collection') return;
    setCopiedId(meta.id);
    message.success(t('common.copySuccess'));
  };
  const onCopied = (saved: UnsMetadata) => {
    setCopyDialog(undefined);
    reload();
    route.go({ view: 'namespace', metaId: saved.id, detail: route.detail }, true);
  };
  const pasteNode = async (source: UnsMetadata, parentId?: string) => {
    if (pasting) return;
    setPasting(true);
    try {
      const saved = await metadataApi.copy(source, { parentId });
      message.success(t('uns.pasteSuccess'));
      onCopied(saved);
    } catch {
      // The API interceptor reports failed requests; never show a successful paste.
    } finally {
      setPasting(false);
    }
  };
  const contextMenu = (meta?: UnsMetadata): NonNullable<MenuProps['items']> => {
    if (meta?.mountId) return [{ key: 'refresh', label: t('common.refresh'), onClick: reload }];
    const copied = items.find((item) => item.id === copiedId);
    const parentId = meta?.kind === 'folder' ? meta.id : meta?.data.parentId;
    const blocked =
      !canWrite ||
      pasting ||
      !copied ||
      (copied.kind === 'folder' && !!parentId && subtreeFolders(copied.id).has(parentId));
    return [
      ...(meta?.kind === 'folder' ? [{ key: 'refresh', label: t('common.refresh'), onClick: reload }] : []),
      ...(meta && meta.kind !== 'collection'
        ? [{ key: 'copy', label: t('common.copy'), onClick: () => copyNode(meta) }]
        : []),
      {
        key: 'paste',
        label: t('common.paste'),
        disabled: blocked,
        onClick: () => copied && void pasteNode(copied, parentId),
      },
      {
        key: 'pasteAndEdit',
        label: t('common.pasteAndEdit'),
        disabled: blocked,
        onClick: () => copied && setCopyDialog({ source: copied, parentId }),
      },
      ...createMenu(meta).items.map((item) => ({
        key: item.key,
        label: item.label,
        disabled: item.disabled,
        onClick: () => create(meta, item.key as MetaKind, false),
      })),
      ...(meta?.kind === 'folder'
        ? [
            {
              key: 'expandFolder',
              label: t('common.expandFolder'),
              onClick: () => {
                setSearch('');
                setExpandedKeys([...new Set([...expandedKeys, ...subtreeFolders(meta.id)])]);
              },
            },
            {
              key: 'collapseFolder',
              label: t('common.collapseFolder'),
              onClick: () => {
                setSearch('');
                const collapsed = subtreeFolders(meta.id);
                setExpandedKeys(expandedKeys.filter((key) => !collapsed.has(key)));
              },
            },
          ]
        : []),
      ...(meta
        ? [
            { type: 'divider' as const },
            {
              key: 'delete',
              label: t('common.delete'),
              danger: true,
              disabled: !hasPermission(ButtonPermission['uns.metadataDelete']),
              onClick: () => deleteNode(meta),
            },
          ]
        : []),
    ];
  };
  const toggleTrash = (open: boolean) =>
    route.go({ view: 'namespace', tab: namespaceView, metaId: route.metaId, detail: open ? 'trash' : 'data' });
  const renderTree = (flow?: {
    selected?: string;
    highlighted: ReadonlySet<string>;
    focused: boolean;
    onSelect: (id: string, kind: 'directory' | 'collection' | 'topic') => void;
  }) => {
    const treeSelection = flow ? items.find((item) => nodeKey(item) === flow.selected) : selected;
    return (
      <NamespaceTreePanel
        search={search}
        onSearchChange={(value) => {
          setSearch(value);
          if (trashOpen) toggleTrash(false);
        }}
        loading={loading}
        onRefresh={reload}
        createMenu={createMenu()}
        createAuth={ButtonPermission['uns.metadataWrite']}
        createDisabled={trashOpen || loading || failed || !!selected?.mountId}
        moreMenu={{
          items: [
            {
              key: 'root',
              label: t('NamespaceView.treeTitle'),
              onClick: () => route.go({ view: 'namespace', tab: namespaceView }),
            },
            {
              key: 'overview',
              label: t('NamespaceView.allData'),
              onClick: () => route.go({ view: 'namespace', tab: 'table', detail: 'overview' }),
            },
            { type: 'divider' },
            {
              key: 'expand',
              label: t('NamespaceView.expand'),
              onClick: () => setExpandedKeys(directories),
            },
            { key: 'collapse', label: t('NamespaceView.collapse'), onClick: () => setExpandedKeys([]) },
            { type: 'divider' },
            {
              key: 'template-export',
              label: t('unsTemplate.exportTitle'),
              disabled: !readable,
              onClick: () => setTemplateExportOpen(true),
            },
            {
              key: 'template-import',
              label: t('unsTemplate.importTitle'),
              disabled: !hasPermission(ButtonPermission['uns.metadataWrite']),
              onClick: () => setTemplateImportOpen(true),
            },
          ],
        }}
        flow={!!flow}
        beforeTree={
          flow &&
          failed && (
            <Alert
              type="error"
              message={t('UnsMeta.loadFailed')}
              action={<ComButton onClick={reload}>{t('UnsMeta.retry')}</ComButton>}
            />
          )
        }
        tree={
          !trashOpen
            ? {
                ref: treeRef,
                loading: loading || pasting,
                treeNodeIcon: (node) => (
                  <NamespaceNodeIcon
                    node={node}
                    items={items}
                    expanded={!!search.trim() || expandedKeys.includes(String(node.key))}
                  />
                ),
                treeNodeClassName: (node) => {
                  if (!flow?.focused) return;
                  const key = node['data-connect-anchor'];
                  if (key === flow.selected) return;
                  if (!flow.highlighted.has(key)) return styles['dimmed-node'];
                  if (node.isLeaf) return styles['related-node'];
                },
                rightClickMenuItems: ({ node }) => contextMenu(node && byId.get(String(node.key))),
                treeNodeExtra: (node) => {
                  const meta = byId.get(String(node.key));
                  if (!meta || meta.mountId) return null;
                  return (
                    <Dropdown trigger={['click']} menu={{ items: contextMenu(meta) }}>
                      <ComButton
                        type="text"
                        size="small"
                        icon={<OverflowMenuHorizontal size={16} />}
                        aria-label={t('common.more')}
                        onClick={(event) => event.stopPropagation()}
                      />
                    </Dropdown>
                  );
                },
                expandedKeys: treeExpandedKeys,
                onExpand: (keys) => setExpandedKeys(keys.map(String)),
                treeData: tree,
                selectedKeys: treeSelection ? [treeSelection.id] : [],
                onSelect: (_, { node }) => {
                  const id = String(node.key);
                  const item = byId.get(id);
                  if (flow && item) {
                    flow.onSelect(id, item.kind === 'folder' ? 'directory' : item.kind);
                    route.go({ view: 'namespace', tab: 'flow', metaId: id });
                  } else select(id);
                },
                onDoubleClick: flow ? (_, node) => select(String(node.key)) : undefined,
                empty: <NamespaceTreeEmpty search={search} loading={loading} failed={failed} canWrite={canWrite} />,
              }
            : undefined
        }
        footer={
          readable && (
            <>
              <div className={styles['recycle-toggle']}>
                <ComButton
                  type="text"
                  aria-expanded={trashOpen}
                  icon={<TrashCan />}
                  onClick={() => toggleTrash(!trashOpen)}
                >
                  {t('UnsUi.recycleBin')}
                  {trashOpen ? <ChevronDown size={16} /> : <ChevronUp size={16} />}
                </ComButton>
              </div>
              {trashOpen && (
                <MetadataRecycleBin
                  key={String(user?.sub)}
                  identity={String(user?.sub || 'local')}
                  canRestore={canWrite}
                  canDelete={hasPermission(ButtonPermission['uns.metadataDelete'])}
                  onChanged={reload}
                />
              )}
            </>
          )
        }
      />
    );
  };
  const canSource = hasPermission(ButtonPermission['uns.sources']);
  const content =
    readable && !failed && selected?.kind === 'collection' ? (
      <CollectionDetail
        key={selected.id}
        collection={selected}
        breadcrumb={breadcrumb}
        items={items}
        connections={connections}
        canEdit={canWrite && !selected.mountId}
        canDelete={hasPermission(ButtonPermission['uns.metadataDelete']) && !selected.mountId}
        onEdit={() => setEditor({ kind: 'collection', current: selected })}
        onArchive={() => deleteNode(selected)}
        onReference={() =>
          setEditor({
            kind: 'topic',
            parentId: selected.data.parentId,
            initialData: { collectionId: selected.id, name: selected.data.name },
          })
        }
        onFlow={canFlow ? () => route.go({ view: 'namespace', tab: 'flow', metaId: selected.id }) : undefined}
        onSelect={select}
        onRefresh={reload}
      />
    ) : (
      <div className={styles.content}>
        <div className={`${styles.header} ${!selected ? styles['root-header'] : ''}`}>
          <div>
            <Breadcrumb
              items={[
                { title: <a onClick={() => select()}>{t('NamespaceView.root')}</a> },
                ...breadcrumb.map((item) => ({ title: <a onClick={() => select(item.id)}>{item.data.name}</a> })),
              ]}
            />
            {selected && (
              <h2>
                <NamespaceNodeIcon
                  node={{ key: selected.id, title: selected.data.name, pathType: selected.kind === 'folder' ? 0 : 2 }}
                  items={items}
                />{' '}
                {selected.data.name}
              </h2>
            )}
          </div>
          <Space>
            {selected?.kind === 'folder' && canWrite && (
              <Dropdown trigger={['click']} menu={createMenu(selected)}>
                <ComButton icon={<Add size={16} />}>{t('UnsMeta.create')}</ComButton>
              </Dropdown>
            )}
            {selected && !selected.mountId && (
              <Dropdown
                trigger={['click']}
                menu={{
                  items: [
                    ...(selected.kind === 'folder'
                      ? createMenu(selected).items.map((item) => ({
                          ...item,
                          onClick: () => create(selected, item.key as MetaKind),
                        }))
                      : []),
                    {
                      key: 'edit',
                      label: t('UnsMeta.nodeSettings'),
                      icon: <Edit />,
                      disabled: !canWrite,
                      onClick: () => setEditor({ kind: selected.kind, current: selected }),
                    },
                    ...(collection && selected.kind !== 'collection'
                      ? [
                          {
                            key: 'schema',
                            label: t('UnsUi.editSchema'),
                            icon: <Edit />,
                            disabled: !canWrite || !!collection.mountId,
                            onClick: () => setEditor({ kind: 'collection', current: collection }),
                          },
                        ]
                      : []),
                    { type: 'divider' },
                    {
                      key: 'delete',
                      label: t('common.delete'),
                      icon: <TrashCan />,
                      danger: true,
                      disabled: !hasPermission(ButtonPermission['uns.metadataDelete']),
                      onClick: () => deleteNode(selected),
                    },
                  ],
                }}
              >
                <ComButton type="text" icon={<OverflowMenuHorizontal size={18} />} aria-label={t('common.more')} />
              </Dropdown>
            )}
          </Space>
        </div>
        {!readable ? (
          <Alert type="warning" message={t('common.noPermission')} />
        ) : failed ? (
          <Alert
            type="error"
            message={t('UnsMeta.loadFailed')}
            action={<ComButton onClick={reload}>{t('UnsMeta.retry')}</ComButton>}
          />
        ) : (
          <>
            {route.metaId && !selected ? (
              loading ? (
                <Spin />
              ) : (
                <Alert type="warning" message={t('UnsMeta.notFound')} />
              )
            ) : !selected ? (
              <NamespaceOverview
                items={items}
                loading={loading}
                onSelect={select}
                onCreate={canWrite ? () => create(undefined, 'collection', false) : undefined}
              />
            ) : selected.kind === 'folder' ? (
              <NamespaceFolder
                items={list}
                onSelect={select}
                onCreateCollection={canWrite ? () => create(selected, 'collection') : undefined}
                onCreateFolder={canWrite ? () => create(selected, 'folder') : undefined}
              />
            ) : (
              <TopicContent
                meta={selected}
                collection={collection}
                items={items}
                path={breadcrumb.map((item) => item.data.name).join(' / ')}
                topology={topology}
                onSelect={select}
                onEditSchema={() => collection && setEditor({ kind: 'collection', current: collection })}
              />
            )}
          </>
        )}
      </div>
    );
  if (permissionsLoading) {
    return <Spin className={styles['namespace-loading']} />;
  }
  const tableLanding = namespaceView === 'table' && readable && !failed && !route.metaId && route.detail !== 'overview';
  const treeOnly = tableLanding && trashOpen;
  return (
    <ComLayout className={`unsContainer ${styles.workspace}`}>
          <Tabs
            className={styles['view-tabs']}
            activeKey={namespaceView}
            tabBarExtraContent={
              namespaceView === 'flow' && partialFlow ? (
                <span className={styles['flow-notice']} role="status">
                  {t('NamespaceView.partialFlow')}
                </span>
              ) : undefined
            }
            onChange={(tab) => route.go({ view: 'namespace', tab, metaId: route.metaId, detail: route.detail })}
            items={[
              { key: 'table', label: t('NamespaceView.data'), icon: <Table2 size={15} /> },
              ...(canFlow
                ? [{ key: 'flow', label: t('NamespaceView.connections'), icon: <GitBranch size={15} /> }]
                : []),
            ]}
          />
            <div
              className={styles['workspace-body']}
            >
              {namespaceView === 'flow' ? (
                <NamespaceConnections
                  items={items}
                  collectionId={selected?.kind === 'collection' ? selected.id : undefined}
                  sourceAllowed={canSource}
                  metadataAllowed={readable}
                  refreshKey={refresh}
                  treeRowKeys={treeRowKeys}
                  renderTree={renderTree}
                  onRevealTarget={revealTarget}
                  onPartialChange={setPartialFlow}
                  onRetry={reload}
                />
              ) : (
                <>
                  {readable && (
                    <ComLeft
                      className={styles['table-tree']}
                      resize={!treeOnly}
                      style={{ height: '100%', overflow: 'hidden' }}
                    >
                      {renderTree()}
                    </ComLeft>
                  )}
                  {!treeOnly && (
                    <ComContent wrapperStyle={{ minWidth: 0 }} style={{ padding: 0, display: 'flex', minHeight: 0 }}>
                      {tableLanding ? (
                        <div className={styles.content}>
                          <NamespaceGuide
                            createDisabled={loading}
                            onCreateData={canWrite ? () => create(undefined, 'collection', false) : undefined}
                            onCreateFolder={canWrite ? () => create(undefined, 'folder', false) : undefined}
                            onConnect={
                              canSource || canFlow
                                ? () => route.go({ view: canSource ? 'source' : 'stream' })
                                : undefined
                            }
                          />
                        </div>
                      ) : (
                        content
                      )}
                    </ComContent>
                  )}
                </>
              )}
            </div>
      {copyDialog && (
        <CopyDialog {...copyDialog} items={items} onClose={() => setCopyDialog(undefined)} onSaved={onCopied} />
      )}
      <ProModal
        open={templateExportOpen}
        onCancel={() => setTemplateExportOpen(false)}
        title={t('unsTemplate.exportTitle')}
        className="exportModalWrap"
        width={580}
        destroyOnHidden
      >
        <TemplateExportDom onClose={() => setTemplateExportOpen(false)} />
      </ProModal>
      <ProModal
        open={templateImportOpen}
        onCancel={() => setTemplateImportOpen(false)}
        title={t('unsTemplate.importTitle')}
        width={580}
        destroyOnHidden
      >
        <TemplateImportDom onClose={() => setTemplateImportOpen(false)} onImported={reload} />
      </ProModal>
      {editor && (
        <MetadataEditor
          {...editor}
          items={items}
          connections={connections}
          standalone={editor.current?.kind === 'collection' && selected?.kind === 'collection'}
          onClose={() => setEditor(undefined)}
          onSaved={(saved) => {
            setEditor(undefined);
            reload();
            route.go(
              {
                view: 'namespace',
                metaId: editor.current?.kind === 'collection' && selected?.kind === 'topic' ? selected.id : saved.id,
                detail: 'data',
              },
              true
            );
          }}
        />
      )}
    </ComLayout>
  );
}

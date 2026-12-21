import { useRef, useState, type Key } from 'react';
import { Alert, Input, Popover, Spin, Tag, Tree } from 'antd';
import type { DataNode } from 'antd/es/tree';
import { useLatest, useUnmountedRef } from 'ahooks';
import { ChevronDown, Folder as FolderIcon } from '@carbon/icons-react';
import { type NativeResource, type Source } from '@/apis/core-api/source-stream';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { initialAcquisition } from './opcua-collection';
import {
  browseFolderBranch,
  createFolderCache,
  directoryMembers,
  folderChecks,
  folderOf,
  loadFolderRows,
  type Folder,
} from './opcua-folder-selection';
import { opcuaNodeIdTooLong, pointNodeId } from './opcua-points';
import {
  addWorkflowPoint,
  addWorkflowPoints,
  removeWorkflowPoints,
  readableNodeId,
  removeWorkflowPoint,
  selectedPointLabels,
  type PointSelection,
} from './workflow-opcua-selection';
import styles from './workflow-opcua-point-picker.module.scss';

type PointNode = DataNode & { folder?: Folder; row: NativeResource; id: string; children?: PointNode[] };
type Notice = { key: string; values?: Record<string, string | number>; retry?: Folder };

export default function WorkflowOpcuaPointPicker({
  source,
  selection,
  discovery,
  onFolder,
  readOnly,
  onChange,
}: {
  source: Source;
  selection: PointSelection;
  discovery?: { root: string; namespaceUri: string };
  onFolder?: (folder: Folder) => void;
  readOnly: boolean;
  onChange: (next: PointSelection) => void;
}) {
  const t = useTranslate();
  const api = useSourceStreamApi();
  const latest = useLatest({ selection, readOnly, onChange });
  const unmounted = useUnmountedRef();
  const [cache] = useState(createFolderCache);
  const [open, setOpen] = useState(false);
  const rootKey = JSON.stringify([initialAcquisition.root]);
  const [expanded, setExpanded] = useState<Key[]>([rootKey]);
  const bulkJob = useRef<AbortController>();
  const [bulkBusy, setBulkBusy] = useState(false);
  const [tagLimit, setTagLimit] = useState(5);
  const [loading, setLoading] = useState<string[]>([]);
  const [input, setInput] = useState('');
  const [adding, setAdding] = useState(false);
  const [notice, setNotice] = useState<Notice>();
  const [manualRows, setManualRows] = useState<NativeResource[]>([]);
  const canDiscover = !readOnly && hasPermission(ButtonPermission['uns.sourceManage']);
  const allow = new Set((source.document.opcua?.nodeIds ?? []).map(pointNodeId));
  const root = {
    id: initialAcquisition.root,
    namespaceUri: initialAcquisition.namespaceUri,
    name: t('Acquisition.rootFolder'),
  };
  const selected = new Set(selection.nodeIds.map(pointNodeId));

  const loadRows = (folder: Folder) =>
    loadFolderRows(cache, folder, async () => {
      const parent = allow.size ? '' : 'opcua:' + folder.id;
      const page = await api.browseOpcuaSelection(source.id, source.revision, parent);
      const rows = page.list ?? [];
      if (page.total > rows.length) throw new Error('previewLimit');
      // A configured node list is a flat allowlist, including when it contains objects.
      return allow.size
        ? rows.filter((row) => {
            const id = row.metadata?.nodeId;
            return typeof id === 'string' && allow.has(pointNodeId(id)) && !folderOf(row).length;
          })
        : rows;
    });
  const reportReadError = (error: unknown, folder: Folder, retry?: Folder) => {
    const e = error as { message?: string; code?: string; data?: { code?: string } };
    setNotice(
      e?.message === 'previewLimit' || e?.code === 'previewLimit' || e?.data?.code === 'previewLimit'
        ? { key: 'Workflow.opcuaFolderTruncated' }
        : { key: 'Acquisition.folderReadFailed', values: { name: folder.name }, retry }
    );
  };
  const readFolder = async (folder: Folder) => {
    if (!canDiscover || cache.directories.has(folder.id) || cache.pending.has(folder.id)) return;
    setLoading((previous) => [...previous, folder.id]);
    setNotice(undefined);
    try {
      await loadRows(folder);
    } catch (error) {
      if (!unmounted.current) reportReadError(error, folder, folder);
    } finally {
      if (!unmounted.current) setLoading((previous) => previous.filter((id) => id !== folder.id));
    }
  };

  const choose = (row: NativeResource) => {
    const current = latest.current;
    if (!current || current.readOnly) return false;
    const next = addWorkflowPoint(current.selection, row);
    if (!next) {
      setNotice({ key: 'Workflow.opcuaNamespaceConflict' });
      return false;
    }
    current.onChange(next);
    setNotice(undefined);
    return true;
  };
  const remove = (id: string) => {
    const current = latest.current;
    if (!current || current.readOnly || bulkJob.current) return;
    current.onChange(removeWorkflowPoint(current.selection, id));
    setNotice(undefined);
  };
  const typedId = pointNodeId(input.trim().replace(/^opcua:/, ''));
  const canAdd = canDiscover && /^(?:ns=(?:0|[1-9]\d*);)?[isgb]=[\s\S]+$/.test(typedId);
  const manualAdd = async () => {
    const id = typedId;
    if (!canAdd || adding) return;
    if (opcuaNodeIdTooLong(id)) {
      setNotice({ key: 'Acquisition.importNodeIdTooLong', values: { node: id } });
      return;
    }
    const rejected = { key: 'Acquisition.unknownPoints', values: { count: 1, nodes: id } };
    if (allow.size && !allow.has(id)) {
      setNotice(rejected);
      return;
    }
    setAdding(true);
    setNotice(undefined);
    try {
      const { list } = await api.discover(source.id, source.revision, '', ['opcua:' + id]);
      if (unmounted.current) return;
      const row = list.find((item) => readableNodeId(item) === id);
      if (!row) setNotice(rejected);
      else if (choose(row)) {
        setManualRows((previous) => [...previous.filter((item) => item.id !== row.id), row]);
        setInput('');
      }
    } catch {
      if (!unmounted.current) setNotice({ key: 'SourceStream.loadFailed' });
    } finally {
      if (!unmounted.current) setAdding(false);
    }
  };

  const selectedKeys = new Set<string>();
  for (const { rows } of cache.directories.values()) {
    for (const point of directoryMembers(rows).points) {
      if (selected.has(pointNodeId(point.ref.slice(6)))) selectedKeys.add(point.key);
    }
  }
  const folderState = folderChecks(cache.directories, selectedKeys, () => true);
  const checked: Key[] = [];
  const halfChecked: Key[] = [];
  const rootRow: NativeResource = {
    id: 'opcua:' + root.id,
    name: root.name,
    models: [],
    metadata: {
      nodeClass: 1,
      nodeId: root.id,
      namespaceUri: root.namespaceUri,
      browsable: true,
    },
  };

  const treeNodes = (rows: NativeResource[], path: string[]): PointNode[] =>
    rows.flatMap((row) => {
      const folder = folderOf(row)[0];
      const pointId = readableNodeId(row);
      const id = folder?.id ?? pointId ?? row.metadata?.nodeId;
      if (
        typeof id !== 'string' ||
        path.includes(id) ||
        (allow.size && row !== rootRow && (!allow.has(pointNodeId(id)) || !!folder))
      )
        return [];
      if (discovery && !folder) return [];
      if (!folder && !pointId && row.metadata?.nodeClass !== 2) return [];
      const nextPath = [...path, id];
      const key = JSON.stringify(nextPath);
      if (pointId && selected.has(pointId)) checked.push(key);
      const state = folder ? folderState(nextPath) : undefined;
      if (discovery ? discovery.root === id && discovery.namespaceUri === folder?.namespaceUri : state === 'checked')
        checked.push(key);
      if (state === 'mixed') halfChecked.push(key);
      const cached = cache.directories.get(id);
      return [
        {
          key,
          id,
          row,
          folder,
          title: row.name || id,
          disabled: folder ? !canDiscover : !pointId,
          disableCheckbox: bulkBusy || adding || (!discovery && state === 'empty') || (!!folder && !!query),
          isLeaf: !folder || cached?.rows.length === 0,
          children:
            folder && expanded.includes(key)
              ? treeNodes(cached?.rows ?? (row === rootRow ? rowsAtRoot : []), nextPath)
              : undefined,
        },
      ];
    });
  const rowsAtRoot = cache.directories.get(root.id)?.rows ?? source.resources ?? [];
  const names = new Map<string, string>();
  const parentPaths = new Map<string, string>();
  const query = input.trim().toLowerCase();
  const matches = new Map<string, NativeResource>();
  const remember = (row: NativeResource) => {
    const id = row.metadata?.nodeId;
    if (typeof id !== 'string') return;
    if (selected.has(pointNodeId(id))) names.set(pointNodeId(id), row.name || id);
    if (query && (id.toLowerCase().includes(query) || row.name.toLowerCase().includes(query))) matches.set(id, row);
  };
  source.resources?.forEach(remember);
  const folderPaths = new Map([[root.id, '']]);
  for (const { folder, rows } of cache.directories.values()) {
    const path = folderPaths.get(folder.id);
    for (const row of rows) {
      remember(row);
      if (path === undefined || allow.size) continue;
      const child = folderOf(row)[0];
      if (child && !folderPaths.has(child.id)) {
        folderPaths.set(child.id, path ? path + ' / ' + child.name : child.name);
      }
      const id = row.metadata?.nodeId;
      if (path && typeof id === 'string' && selected.has(pointNodeId(id))) parentPaths.set(pointNodeId(id), path);
    }
  }
  manualRows.forEach(remember);
  const labels = selectedPointLabels(selection.nodeIds, names, parentPaths);
  const nodes = open ? (query ? treeNodes([...matches.values()], [root.id]) : treeNodes([rootRow], [])) : [];
  const toggleFolder = async (folder: Folder, path: string[]) => {
    const job = new AbortController();
    bulkJob.current = job;
    setBulkBusy(true);
    setNotice(undefined);
    const clear = folderState(path) === 'checked';
    const cancelled = () => job.signal.aborted || !!unmounted.current || !!latest.current?.readOnly;
    try {
      const branch = await browseFolderBranch(path, folder, cache.directories, loadRows, cancelled);
      const current = latest.current;
      if (!current || cancelled()) return;
      const rows = [...branch.directories.values()].flatMap((directory) => directory.rows);
      const next = clear
        ? removeWorkflowPoints(current.selection, new Set(rows.map(readableNodeId).filter((id): id is string => !!id)))
        : addWorkflowPoints(current.selection, rows);
      if (next) current.onChange(next);
      else setNotice({ key: 'Workflow.opcuaNamespaceConflict' });
    } catch (error) {
      if (!cancelled()) reportReadError(error, folder);
    } finally {
      if (bulkJob.current === job) {
        bulkJob.current = undefined;
        if (!unmounted.current) setBulkBusy(false);
      }
    }
  };
  const toggle = (node: PointNode) => {
    if (!canDiscover || node.disabled || node.disableCheckbox || bulkJob.current) return;
    if (node.folder) {
      if (discovery) {
        onFolder?.(node.folder);
        setOpen(false);
        return;
      }
      void toggleFolder(node.folder, JSON.parse(String(node.key)));
      return;
    }
    if (selected.has(node.id)) remove(node.id);
    else choose(node.row);
  };
  const expand = (keys: Key[], node: PointNode) => {
    setExpanded(keys);
    if (node.folder && keys.includes(node.key)) void readFolder(node.folder);
  };

  return (
    <>
      {!readOnly && (
        <Popover
          trigger="click"
          placement="bottomRight"
          arrow={false}
          open={open}
          onOpenChange={(next) => {
            setOpen(next);
            if (next) void readFolder(root);
            else bulkJob.current?.abort();
          }}
          content={
            <div className={styles.panel}>
              {!discovery && (
                <div className={styles.search}>
                  <Input
                    allowClear
                    aria-label={t('Acquisition.pointSearch')}
                    placeholder={t('Acquisition.pointSearch')}
                    value={input}
                    disabled={adding}
                    onChange={(event) => setInput(event.target.value)}
                    onPressEnter={() => void manualAdd()}
                  />
                  {canAdd && (
                    <ComButton aria-label={t('Acquisition.manualAdd')} loading={adding} onClick={manualAdd}>
                      {t('common.add')}
                    </ComButton>
                  )}
                </div>
              )}
              <Spin spinning={loading.length > 0 || bulkBusy}>
                {nodes.length ? (
                  <Tree<PointNode>
                    aria-label={t('Acquisition.select')}
                    blockNode
                    checkable
                    checkStrictly
                    selectable
                    height={252}
                    treeData={nodes}
                    checkedKeys={{ checked, halfChecked }}
                    selectedKeys={[]}
                    expandedKeys={expanded}
                    onExpand={(keys, { node }) => expand(keys, node)}
                    onCheck={(_, { node }) => toggle(node)}
                    onSelect={(_, { node }) => {
                      if (node.folder)
                        expand(
                          expanded.includes(node.key)
                            ? expanded.filter((key) => key !== node.key)
                            : [...expanded, node.key],
                          node
                        );
                      else toggle(node);
                    }}
                    titleRender={(node) => (
                      <span className={styles.node} title={node.id}>
                        {node.folder && <FolderIcon size={14} />}
                        <span>{node.row.name || node.id}</span>
                        {node.row.name && node.row.name !== node.id && <small>{node.id}</small>}
                      </span>
                    )}
                  />
                ) : (
                  <div className={styles.empty}>
                    {!loading.length && !notice && t(query ? 'Acquisition.noSearchResults' : 'common.noData')}
                  </div>
                )}
              </Spin>
              {notice && (
                <Alert
                  type="error"
                  showIcon
                  message={t(notice.key, notice.values)}
                  action={
                    notice.retry && (
                      <ComButton size="small" onClick={() => readFolder(notice.retry!)}>
                        {t('SourceStream.refresh')}
                      </ComButton>
                    )
                  }
                />
              )}
            </div>
          }
        >
          <ComButton className={styles.trigger} aria-expanded={open}>
            {discovery
              ? discovery.root || t('Workflow.pickFolder')
              : selection.nodeIds.length
                ? t('Acquisition.selectedPoints', { count: selection.nodeIds.length })
                : t('Acquisition.select')}
            <ChevronDown size={16} />
          </ComButton>
        </Popover>
      )}
      {selection.nodeIds.length > 0 && (
        <div className={styles.tags} aria-label={t('Acquisition.selectionTitle')}>
          {selection.nodeIds.slice(0, tagLimit).map((id, index) => (
            <Tag
              key={id}
              closable={!readOnly}
              title={id}
              onClose={(event) => {
                event.preventDefault();
                remove(id);
              }}
            >
              <span
                className={styles.tagName}
                data-qualified={labels[index] !== names.get(pointNodeId(id)) || undefined}
              >
                {labels[index]}
              </span>
            </Tag>
          ))}
          {selection.nodeIds.length > tagLimit && (
            <ComButton size="small" onClick={() => setTagLimit(tagLimit + 25)}>
              {t('uns.showMore')}
            </ComButton>
          )}
        </div>
      )}
    </>
  );
}

import { Fragment, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useLatest, useSize, useUnmountedRef } from 'ahooks';
import { Alert, Button, Checkbox, Dropdown, Input, Spin, Tree } from 'antd';
import type { DataNode } from 'antd/es/tree';
import {
  Add,
  CheckboxChecked,
  ChevronRight,
  DataClass,
  Document,
  Download,
  Folder as FolderIcon,
  FolderOpen,
  OverflowMenuHorizontal,
  Renew,
  Search,
  TrashCan,
  TreeView,
  CollapseAll,
  ExpandAll,
  Upload,
} from '@carbon/icons-react';
import { useSourceStreamApi } from '@/apis/core-api/source-stream-scope';
import type { NativeResource, Source } from '@/apis/core-api/source-stream';
import ComButton from '@/components/com-button';
import ProTable from '@/components/pro-table';
import { useTranslate } from '@/hooks';
import ProtocolFieldHelp from './ProtocolFieldHelp';
import { MAX_LENGTHS } from '@/utils/limits';
import { downloadFile } from '@/utils/workflowEditor';
import { schemaFieldType } from '../metadata/schema-field-model';
import {
  acquisitionProgram,
  matchesPointType,
  scalarNames,
  initialAcquisition,
  pointOf,
  type AcquisitionForm,
  type DescribedPoint,
  type Point,
} from './opcua-collection';
import { initialProgram } from './program-document';
import {
  describePoints,
  exportPointEntries,
  parseManualNodeIds,
  pointImportTemplateCsv,
  pointNodeId,
  mergePointEntries,
  opcuaNodeIdTooLong,
  opcuaPointLimit,
  parsePointEntries,
  type PointEntry,
} from './opcua-points';
import { groupingPath } from './opcua-table-groups';
import {
  applyFolderPoints,
  browseFolderBranch,
  directoryMembers,
  type Directory,
  folderChecks,
  folderOf,
  resolveFolderPath,
  type Folder,
} from './opcua-folder-selection';
import styles from './opcua-points.module.scss';

type FolderAction = 'expand' | 'select' | 'clear';
type BrowserTreeNode = Omit<DataNode, 'children'> & {
  children?: BrowserTreeNode[];
};
const pageSize = 25;

type BrowserRow = Point | { key: string; folder: Folder };
type Notice = { id: string; type: 'warning' | 'error' | 'success'; values?: Record<string, string | number> };

export default function OpcuaPointWorkspace({
  source,
  folderCache,
  form,
  onChange,
  disabled,
  onBrowseReady,
  onFolderBusy,
  mappingSelection = false,
}: {
  source: Source;
  folderCache: { directories: Map<string, Directory>; read: (folder: Folder) => Promise<NativeResource[]> };
  form: AcquisitionForm;
  onChange: (next: AcquisitionForm) => void;
  disabled: boolean;
  onBrowseReady?: (ready: boolean) => void;
  onFolderBusy: (busy: boolean) => void;
  mappingSelection?: boolean;
}) {
  const t = useTranslate();
  const api = useSourceStreamApi();
  const allow = useMemo(
    () => new Set((source.document.opcua?.nodeIds ?? []).map(pointNodeId)),
    [source.document.opcua?.nodeIds]
  );
  const root: Folder = mappingSelection
    ? (form.rootPath?.at(-1) ?? {
        id: form.root,
        name: form.root === initialAcquisition.root ? t('Acquisition.rootFolder') : form.root,
        namespaceUri: form.namespaceUri,
      })
    : {
        id: initialAcquisition.root,
        name: t('Acquisition.rootFolder'),
        namespaceUri: initialAcquisition.namespaceUri,
      };
  const savedPath =
    !mappingSelection &&
    !allow.size &&
    form.mode === 'rule' &&
    form.rootPath?.[0]?.id === root.id &&
    form.rootPath.at(-1)?.id === form.root &&
    form.rootPath.at(-1)?.namespaceUri === form.namespaceUri
      ? form.rootPath
      : undefined;
  const [folder, setFolder] = useState<Folder>(() =>
    !allow.size && form.mode === 'rule' && form.root !== root.id
      ? (savedPath?.at(-1) ?? { id: form.root, name: form.root, namespaceUri: form.namespaceUri })
      : root
  );
  const [resolved, setResolved] = useState<NativeResource[]>([]);
  const remember = useCallback((resources: NativeResource[]) => {
    if (!resources.length) return;
    setResolved((previous) => [...new Map([...previous, ...resources].map((row) => [row.id, row])).values()]);
  }, []);
  const [resolving, setResolving] = useState(false);
  const [directories, setDirectories] = useState(() => new Map(folderCache.directories));
  const [activePath, setActivePath] = useState(() => savedPath?.map((item) => item.id) ?? [folder.id]);
  const [expanded, setExpanded] = useState<React.Key[]>(() =>
    activePath.map((_, i) => JSON.stringify(activePath.slice(0, i + 1)))
  );
  const currentPath = useLatest(activePath);
  const [failed, setFailed] = useState<false | 'folderLimit' | 'load'>(false);
  const [refresh, setRefresh] = useState(0);
  const [view, setView] = useState<'folder' | 'selected'>('folder');
  const [search, setSearch] = useState('');
  const [page, setPage] = useState(1);
  const [manualId, setManualId] = useState('');
  const [adding, setAdding] = useState(false);
  const [notice, setNotice] = useState<Notice>();
  const inputFile = useRef<HTMLInputElement>(null);
  const treeViewport = useRef<HTMLDivElement>(null);
  const [treeSize, setTreeSize] = useState({ width: 0, height: 0 });
  useEffect(() => {
    const viewport = treeViewport.current;
    if (!viewport) return;
    // The virtual list clamps its horizontal offset using the unrounded viewport width.
    const observer = new ResizeObserver(([entry]) => {
      const { width, height } = entry.contentRect;
      setTreeSize({ width, height });
    });
    observer.observe(viewport);
    return () => observer.disconnect();
  }, [allow.size]);
  const treeContent = useSize(() => treeViewport.current?.querySelector<HTMLElement>('.ant-tree-list-holder-inner'));
  const treeOverflows = !!treeContent && treeContent.width > Math.round(treeSize.width);
  const unmounted = useUnmountedRef();
  const branchJob = useRef<{ controller: AbortController; action: FolderAction; edits: Set<string> }>();
  const [progress, setProgress] = useState<{ action: FolderAction; root: string; name: string }>();
  const [expandedBranch, setExpandedBranch] = useState<string[]>();
  useEffect(
    () => () => {
      branchJob.current?.controller.abort();
      onFolderBusy(false);
    },
    [onFolderBusy]
  );

  const rememberDirectory = useCallback((directory: Directory) => {
    const id = directory.folder.id;
    setDirectories((previous) =>
      previous.get(id)?.rows === directory.rows ? previous : new Map(previous).set(id, directory)
    );
  }, []);
  const currentDirectory = directories.get(folder.id);
  useEffect(() => {
    if (currentDirectory) return;
    let active = true;
    folderCache
      .read(folder)
      .then((rows) => {
        if (active) rememberDirectory({ folder, rows });
      })
      .catch((error) => {
        if (active)
          setFailed(
            error?.code === 'previewLimit' ||
              (error?.data?.field === 'opcua.folder' && error.data.code === 'previewLimit')
              ? 'folderLimit'
              : 'load'
          );
      });
    return () => {
      active = false;
    };
  }, [folder, folderCache, refresh, currentDirectory, rememberDirectory]);

  const observed = useMemo(
    () => [...(source.resources ?? []), ...resolved].map(pointOf).filter((point): point is DescribedPoint => !!point),
    [source.resources, resolved]
  );
  const known = useMemo(() => {
    const points = new Map<string, DescribedPoint>();
    const rememberPoint = (point: DescribedPoint) => {
      if (allow.size && !allow.has(pointNodeId(point.ref.slice(6)))) return;
      if (point.type !== 'unresolved' || !points.has(point.ref)) points.set(point.ref, point);
    };
    observed.forEach(rememberPoint);
    for (const directory of directories.values()) directoryMembers(directory.rows).points.forEach(rememberPoint);
    return points;
  }, [observed, directories, allow]);
  const manual = form.mode === 'manual';
  const selecting = manual || mappingSelection;
  const treeSelection = selecting && (!mappingSelection || !!form.recursive);
  const automatic = !selecting && form.policy === 'auto';
  const editable = !disabled && !automatic && !resolving;
  const bulkSelecting = !!progress && progress.action !== 'expand';
  const inType = useCallback(
    (point: Point) =>
      (manual || matchesPointType(form, point)) && (!mappingSelection || (point.name ?? '').startsWith(form.prefix)),
    [form, mappingSelection, manual]
  );
  const selectedKeys = useMemo(() => new Set(form.points.map((point) => point.key)), [form.points]);
  const checkFolder = useMemo(
    () => folderChecks(directories, selectedKeys, inType),
    [directories, selectedKeys, inType]
  );
  // Recheck saved approvals only against points returned by this browse.
  const confirmedMismatch =
    !manual &&
    !automatic &&
    currentDirectory?.rows.some((row) => {
      const point = known.get(row.id);
      return point && selectedKeys.has(point.key) && !inType(point);
    });
  useEffect(() => {
    onBrowseReady?.((!!currentDirectory || (automatic && failed === 'folderLimit')) && !confirmedMismatch);
  }, [automatic, failed, currentDirectory, confirmedMismatch, onBrowseReady]);
  const members = useMemo(
    () => new Map([...directories].map(([id, directory]) => [id, directoryMembers(directory.rows)])),
    [directories]
  );
  const pointVisible = (point: Point) =>
    manual ||
    ((inType(point) || (!Object.hasOwn(scalarNames, form.type) && point.type === 'unsupported')) &&
      (point.name ?? '').startsWith(form.prefix));
  const directoryPoints = (members.get(folder.id)?.points ?? []).filter(
    (point) => pointVisible(point) && (!allow.size || allow.has(pointNodeId(point.ref.slice(6))))
  );
  const selectedView = view === 'selected' && !automatic;
  const query = search.trim().toLowerCase();
  const matches = useCallback(
    (...values: (string | undefined)[]) => values.some((value) => value?.toLowerCase().includes(query)),
    [query]
  );
  const selectedPoints = useMemo(
    () =>
      !query
        ? form.points
        : form.points.filter((point) =>
            matches(
              point.name,
              point.alias,
              point.ref.slice(6),
              groupingPath(point)
                .map((item) => item.name)
                .join(' / ')
            )
          ),
    [form.points, query, matches]
  );
  const points = selectedView
    ? selectedPoints
    : !query
      ? directoryPoints
      : directoryPoints.filter((point) => matches(point.name, point.alias, point.ref.slice(6)));

  const folders =
    (!mappingSelection || form.recursive) && !selectedView && !allow.size
      ? (members.get(folder.id)?.folders ?? []).filter(
          (child) => !activePath.includes(child.id) && matches(child.name, child.id)
        )
      : [];
  const rows: BrowserRow[] = [...folders.map((child) => ({ key: 'folder:' + child.id, folder: child })), ...points];
  const currentPage = Math.min(page, Math.max(1, Math.ceil(rows.length / pageSize)));
  const visiblePointRefs = useMemo(
    () =>
      selectedView ? selectedPoints.slice((currentPage - 1) * pageSize, currentPage * pageSize).map((p) => p.ref) : [],
    [selectedView, selectedPoints, currentPage]
  );
  const latestKnown = useLatest(known);
  useEffect(() => {
    if (!selectedView) return;
    let cancelled = false;
    const pending = visiblePointRefs.filter((ref) => !latestKnown.current?.get(ref)?.schema);
    if (pending.length) {
      describePoints(
        pending,
        (refs) => api.discover(source.id, source.revision, '', refs),
        () => cancelled
      )
        .then((resources) => {
          if (!cancelled) remember(resources);
        })
        .catch(() => {
          if (!cancelled) setNotice({ id: 'SourceStream.loadFailed', type: 'error' });
        });
    }
    return () => {
      cancelled = true;
    };
  }, [visiblePointRefs, selectedView, api, source.id, source.revision, latestKnown, remember]);
  const browsing = !selectedView && !currentDirectory && !failed;

  const browsePath = (ids: string[]) => {
    const path = resolveFolderPath(ids, root, directories, savedPath);
    return path && mappingSelection && form.rootPath ? [...form.rootPath.slice(0, -1), ...path] : path;
  };
  const chooseFolder = (path: string[]) => {
    const id = path[path.length - 1];
    const trail = browsePath(path);
    const destination =
      trail?.at(-1) ??
      directories.get(id)?.folder ??
      directories
        .get(path[path.length - 2])
        ?.rows.flatMap(folderOf)
        .find((item) => item.id === id);
    if (!destination || (disabled && !manual)) return;
    if (expandedBranch && !expandedBranch.every((part, i) => path[i] === part)) setExpandedBranch(undefined);
    setFolder(destination);
    setActivePath(path);
    setExpanded((keys) => [...new Set([...keys, ...path.map((_, i) => JSON.stringify(path.slice(0, i + 1)))])]);
    setView('folder');
    setSearch('');
    setPage(1);
    setNotice(undefined);
    if (failed && destination.id === folder.id) setRefresh((n) => n + 1);
    setFailed(false);
    if (!selecting) {
      const changed = destination.id !== form.root || destination.namespaceUri !== form.namespaceUri;
      onChange({
        ...form,
        root: destination.id,
        namespaceUri: destination.namespaceUri,
        rootPath: trail,
        points: changed ? [] : form.points,
        ...(changed &&
          form.mapping && {
            mapping: {
              depth: form.mapping.depth,
              single: form.mapping.single,
              targets: form.mapping.single ? form.mapping.targets : {},
            },
          }),
      });
    }
  };
  const setPoints = (points: Point[]) => {
    // The Stream resolves its declarations on the server. Keep the saved selection compact.
    const previousPaths = new Map(form.points.map((point) => [point.key, point.path]));
    const next = {
      ...form,
      points: points.map(
        ({ ref, key, type, legacyType, dataType, name, alias, unit, path = previousPaths.get(key) }) => ({
          ref,
          key,
          type,
          ...(form.mode === 'rule' && dataType && { dataType }),
          ...(legacyType && legacyType !== type && { legacyType }),
          ...(name && { name }),
          ...(alias && { alias }),
          ...(unit && { unit }),
          ...(path && { path }),
        })
      ),
    };
    const limit = opcuaPointLimit(next, acquisitionProgram(initialProgram(), next));
    // Even an oversized historical draft can be corrected a page at a time.
    if (limit && points.length >= form.points.length) {
      setNotice({ id: limit, type: 'error' });
      return false;
    }
    onChange(next);
    setNotice(undefined);
    return true;
  };
  const selection = useLatest({ form, disabled, inType, setPoints });
  const resolvingRef = useRef(false);
  const stopBranch = () => {
    branchJob.current?.controller.abort();
    branchJob.current = undefined;
    setProgress(undefined);
    onFolderBusy(false);
  };
  const browseBranch = async (item: Folder, path: string[], action: FolderAction) => {
    if (resolvingRef.current || (action !== 'expand' && !editable)) return;
    if (branchJob.current) {
      if (branchJob.current.action !== 'expand' || action === 'expand') return;
      stopBranch();
    }
    const job = { controller: new AbortController(), action, edits: new Set<string>() };
    const branchRootPath = action === 'select' ? browsePath(path) : undefined;
    if (action === 'select' && !branchRootPath) {
      setNotice({ id: 'Acquisition.folderReadFailed', type: 'error', values: { name: item.name } });
      return;
    }
    const pathsToExpand = new Set<string>();
    let readingFolder = item.name;
    const reveal = () => {
      if (!pathsToExpand.size) return;
      const paths = [...pathsToExpand];
      pathsToExpand.clear();
      setExpanded((previous) => [...new Set([...previous, ...paths])]);
    };
    branchJob.current = job;
    setProgress({ action, root: item.id, name: item.name });
    onFolderBusy(action !== 'expand');
    setNotice(undefined);
    try {
      const branch = await browseFolderBranch(
        path,
        item,
        folderCache.directories,
        (child) => {
          reveal();
          readingFolder = child.name;
          setProgress({ action, root: item.id, name: readingFolder });
          return folderCache.read(child);
        },
        () => job.controller.signal.aborted,
        (directory, childPath, hasChildren) => {
          if (directories.get(directory.folder.id)?.rows !== directory.rows) rememberDirectory(directory);
          if (action === 'expand' && hasChildren) pathsToExpand.add(JSON.stringify(childPath));
        }
      );
      if (job.controller.signal.aborted || unmounted.current) return;
      if (action === 'expand') {
        reveal();
        if (path.every((id, i) => currentPath.current?.[i] === id)) setExpandedBranch(path);
      } else {
        const latest = selection.current;
        if (latest && !latest.disabled && (latest.form.mode === 'manual' || mappingSelection)) {
          latest.setPoints(
            applyFolderPoints(
              latest.form.points,
              branch.directories.values(),
              latest.inType,
              action === 'select',
              job.edits,
              branchRootPath
            )
          );
        }
      }
    } catch (error) {
      if (!job.controller.signal.aborted && !unmounted.current) {
        const previewLimit =
          typeof error === 'object' &&
          error !== null &&
          (('code' in error && (error as { code?: string }).code === 'previewLimit') ||
            ('data' in error && (error as { data?: { code?: string } }).data?.code === 'previewLimit'));
        setNotice({
          id: previewLimit ? 'Acquisition.folderPreviewLimit' : 'Acquisition.folderReadFailed',
          type: 'error',
          values: { name: readingFolder },
        });
      }
    } finally {
      if (branchJob.current === job && !unmounted.current) stopBranch();
    }
  };
  const editPoints = (next: Point[]) => {
    if (!setPoints(next)) return;
    const job = branchJob.current;
    if (!job || job.action === 'expand') return;
    const nextKeys = new Set(next.map((point) => point.key));
    for (const key of selectedKeys) if (!nextKeys.has(key)) job.edits.add(key);
    for (const key of nextKeys) if (!selectedKeys.has(key)) job.edits.add(key);
  };
  const folderCheckbox = (item: Folder, path: string[]) => {
    const state = checkFolder(path);
    return (
      <Checkbox
        title={t('Acquisition.folderPoints', { name: item.name })}
        aria-label={t('Acquisition.folderPoints', { name: item.name })}
        aria-checked={state === 'mixed' ? 'mixed' : state === 'checked'}
        checked={state === 'checked'}
        indeterminate={state === 'mixed'}
        disabled={!editable || bulkSelecting || state === 'empty'}
        onClick={(e) => e.stopPropagation()}
        onKeyDown={(e) => {
          if (e.key === ' ') e.stopPropagation();
        }}
        onChange={() => browseBranch(item, path, state === 'checked' ? 'clear' : 'select')}
      />
    );
  };
  const selectListedPoints = () => {
    const eligible = points.filter(inType);
    const checked = eligible.filter((point) => selectedKeys.has(point.key)).length;
    const allChecked = eligible.length > 0 && checked === eligible.length;
    return (
      <Checkbox
        aria-label={t('Acquisition.folderPoints', { name: folder.name })}
        checked={allChecked}
        indeterminate={checked > 0 && !allChecked}
        disabled={!editable || !eligible.length}
        onChange={() => {
          const selected = new Map(form.points.map((point) => [point.key, point]));
          const path = !allow.size ? browsePath(activePath) : undefined;
          for (const point of eligible) {
            if (allChecked) selected.delete(point.key);
            else if (!selected.has(point.key)) selected.set(point.key, path ? { ...point, path } : point);
          }
          editPoints([...selected.values()]);
        }}
      />
    );
  };
  const updateAlias = (key: string, alias: string) => {
    if (!editable) return;
    if (Array.from(alias).length > MAX_LENGTHS.name) return;
    editPoints(
      form.points.map((point) => (point.key === key ? { ...point, alias: alias.trim() ? alias : undefined } : point))
    );
  };
  const removePoint = (key: string) => {
    if (!editable) return;
    editPoints(form.points.filter((point) => point.key !== key));
  };
  const expandedSet = new Set(expanded);
  const treeNode = (item: Folder, path: string[]): BrowserTreeNode => {
    const cached = members.get(item.id);
    const nextPath = [...path, item.id];
    // Reopen a saved rule without issuing a browse for every ancestor.
    const savedChild =
      !cached && savedPath && nextPath.every((id, i) => savedPath[i]?.id === id)
        ? savedPath[nextPath.length]
        : undefined;
    const children =
      cached?.folders.filter((child) => !nextPath.includes(child.id)) ?? (savedChild ? [savedChild] : []);
    const pathKey = JSON.stringify(nextPath);
    return {
      key: pathKey,
      title: (
        <span className={styles['tree-label']}>
          {treeSelection && folderCheckbox(item, nextPath)}
          {progress?.root === item.id ? <Spin size="small" /> : <FolderIcon size={16} aria-hidden />}
          <span className={styles['tree-folder-name']} title={item.name}>
            {item.name}
          </span>
        </span>
      ),
      isLeaf: !!cached && !children.length,
      children: expandedSet.has(pathKey) ? children.map((child) => treeNode(child, nextPath)) : undefined,
    };
  };
  const tree = [treeNode(root, [])];
  // A saved rule can open directly at a nested directory before its ancestors have been browsed.
  if (folder.id !== root.id && activePath.length === 1) tree.push(treeNode(folder, []));
  const canImport = manual || (!mappingSelection && form.policy === 'confirm' && !!currentDirectory);
  const applyEntries = async (entries: PointEntry[]) => {
    if (resolvingRef.current || !editable || !entries.length || bulkSelecting) return;
    if (manual) {
      const tooLong = entries.find(({ nodeId }) => opcuaNodeIdTooLong(nodeId));
      if (tooLong) {
        setNotice({ id: 'Acquisition.importNodeIdTooLong', type: 'error', values: { node: tooLong.nodeId } });
        return;
      }
    }
    if (branchJob.current?.action === 'expand') stopBranch();
    resolvingRef.current = true;
    setResolving(true);
    setNotice(undefined);
    try {
      let verified: Point[];
      if (manual) {
        const knownByKey = new Map([...known.values()].map((p) => [p.key, p]));
        const refs = new Set<string>();
        for (const entry of entries) {
          const candidate = entry.namespaceUri
            ? knownByKey.get(JSON.stringify([entry.namespaceUri, entry.nodeId.replace(/^ns=\d+;/, '')]))
            : known.get('opcua:' + entry.nodeId);
          const ref = candidate?.ref ?? 'opcua:' + entry.nodeId;
          if (!allow.size || allow.has(pointNodeId(ref.slice(6)))) refs.add(ref);
        }
        const updates = await describePoints(
          [...refs],
          (batch) => api.discover(source.id, source.revision, '', batch),
          () => !!unmounted.current
        );
        verified = updates.map(pointOf).filter((point): point is DescribedPoint => !!point && inType(point));
        remember(updates);
      } else {
        // Approvals can only admit eligible direct children of the active discovery root.
        const path = browsePath(activePath);
        verified = directoryPoints.filter(inType).map((point) => (path ? { ...point, path } : point));
      }
      const latest = selection.current;
      if (unmounted.current || !latest || latest.disabled || latest.form.mode !== form.mode) return;
      const result = mergePointEntries(entries, verified, latest.form.points);
      if (result.matched && !latest.setPoints(result.points)) return;
      if (result.rejected.length) {
        setNotice({
          id: 'Acquisition.unknownPoints',
          type: 'warning',
          values: {
            count: result.rejected.length,
            nodes: result.rejected.slice(0, 4).join(', '),
          },
        });
      } else {
        setManualId('');
        setNotice({ id: 'Acquisition.importedPoints', type: 'success', values: { count: result.matched } });
      }
    } catch {
      if (!unmounted.current) setNotice({ id: 'SourceStream.loadFailed', type: 'error' });
    } finally {
      resolvingRef.current = false;
      if (!unmounted.current) setResolving(false);
    }
  };

  const applyCurrent = useLatest(editable && canImport ? applyEntries : undefined);

  const switchView = (next: typeof view) => {
    setView(next);
    setSearch('');
    setPage(1);
    setAdding(false);
  };
  const exportPoints = (format: 'csv' | 'json') => {
    const file = new Blob([exportPointEntries(form.points, format)], {
      type: format === 'csv' ? 'text/csv;charset=utf-8' : 'application/json',
    });
    downloadFile(URL.createObjectURL(file), 'opcua-points.' + format);
  };
  const downloadTemplate = () => {
    const file = new Blob([pointImportTemplateCsv()], { type: 'text/csv;charset=utf-8' });
    downloadFile(URL.createObjectURL(file), 'opcua-points-template.csv');
  };
  const emptyText = query
    ? t(selectedView || allow.size ? 'Acquisition.emptyPoints' : 'Acquisition.noSearchResults')
    : selectedView
      ? t('Acquisition.noSelection')
      : t(allow.size ? 'Acquisition.emptyPoints' : 'Acquisition.emptyDirectory');

  return (
    <div className={styles.workspace} data-subtree-open={!!expandedBranch || progress?.action === 'expand'}>
      {!allow.size && (!mappingSelection || form.recursive) && (
        <aside className={styles.directories}>
          <div className={styles['pane-heading']}>
            <TreeView size={16} aria-hidden />
            {t(manual ? 'Acquisition.directories' : 'Acquisition.folder')}
          </div>
          <div className={styles['tree-wrap']} ref={treeViewport}>
            <Tree<BrowserTreeNode>
              height={Math.max(1, treeSize.height - (treeOverflows ? 8 : 0))}
              scrollWidth={treeOverflows ? treeContent.width : treeSize.width}
              blockNode
              aria-label={t('Acquisition.directories')}
              selectedKeys={[JSON.stringify(activePath)]}
              expandedKeys={expanded}
              treeData={tree}
              onSelect={(keys, { node }) => {
                if (keys.length) chooseFolder(JSON.parse(String(node.key)));
              }}
              onExpand={(keys, info) => {
                if (branchJob.current?.action === 'expand') stopBranch();
                setExpandedBranch(undefined);
                if (info.expanded) chooseFolder(JSON.parse(String(info.node.key)));
                setExpanded(keys);
              }}
            />
          </div>
        </aside>
      )}
      <section className={styles.points}>
        <div className={styles['browser-header']}>
          {selectedView ? (
            <strong className={styles.breadcrumbs}>
              <CheckboxChecked size={16} aria-hidden />
              {t('Acquisition.selectionTitle')}
            </strong>
          ) : allow.size ? (
            <strong className={styles.breadcrumbs}>
              <DataClass size={16} aria-hidden />
              {t('Acquisition.availablePoints')}
            </strong>
          ) : (
            <nav className={styles.breadcrumbs} aria-label={t('Acquisition.directories')}>
              <FolderOpen size={16} aria-hidden />
              {activePath[0] !== root.id && (
                <>
                  <button type="button" disabled={disabled && !manual} onClick={() => chooseFolder([root.id])}>
                    {root.name}
                  </button>
                  <ChevronRight size={12} aria-hidden />
                </>
              )}
              {activePath.map((id, index) => {
                const last = index === activePath.length - 1;
                return (
                  <Fragment key={id}>
                    {index > 0 && <ChevronRight size={12} aria-hidden />}
                    {last ? (
                      <span aria-current="location">{folder.name}</span>
                    ) : (
                      <button
                        type="button"
                        disabled={disabled && !manual}
                        onClick={() => chooseFolder(activePath.slice(0, index + 1))}
                      >
                        {id === root.id
                          ? root.name
                          : (directories.get(id)?.folder.name ?? savedPath?.[index]?.name ?? id)}
                      </button>
                    )}
                  </Fragment>
                );
              })}
            </nav>
          )}
          {!automatic && (
            <div className={styles['view-switch']} role="group" aria-label={t('Acquisition.mode')}>
              <button type="button" aria-pressed={!selectedView} onClick={() => switchView('folder')}>
                {t('SourceStream.discover')}
              </button>
              <button type="button" aria-pressed={selectedView} onClick={() => switchView('selected')}>
                {t('Acquisition.selectedTab', { count: form.points.length })}
              </button>
            </div>
          )}
        </div>
        {canImport && editable && !bulkSelecting && (
          <input
            ref={inputFile}
            type="file"
            hidden
            style={{ display: 'none' }}
            accept=".csv,.json,text/csv,application/json"
            onChange={async (event) => {
              const file = event.target.files?.[0];
              event.target.value = '';
              if (!file) return;
              try {
                const entries = parsePointEntries(await file.text());
                if (!unmounted.current) applyCurrent.current?.(entries);
              } catch {
                if (!unmounted.current) setNotice({ id: 'Acquisition.invalidFile', type: 'error' });
              }
            }}
          />
        )}
        <div className={styles.tools}>
          <Input
            className={styles.search}
            allowClear
            prefix={<Search />}
            aria-label={t(selectedView ? 'Acquisition.searchSelectedPoints' : 'Acquisition.searchCurrentFolder')}
            placeholder={t(selectedView ? 'Acquisition.searchSelectedPoints' : 'Acquisition.searchCurrentFolder')}
            value={search}
            onChange={(e) => {
              setSearch(e.target.value);
              setPage(1);
            }}
          />
          {!selectedView && !allow.size && (!mappingSelection || form.recursive) && (
            <ComButton
              className={styles['folder-action']}
              type="text"
              title={t(expandedBranch ? 'Acquisition.collapseFolders' : 'Acquisition.expandFolders')}
              aria-label={t(expandedBranch ? 'Acquisition.collapseFolders' : 'Acquisition.expandFolders')}
              icon={expandedBranch ? <CollapseAll /> : <ExpandAll />}
              disabled={
                progress !== undefined ||
                resolving ||
                (!expandedBranch && !members.get(folder.id)?.folders.some((child) => !activePath.includes(child.id)))
              }
              onClick={() => {
                if (!expandedBranch) {
                  void browseBranch(folder, activePath, 'expand');
                  return;
                }
                setExpanded((keys) =>
                  keys.filter((key) => {
                    const path = JSON.parse(String(key)) as string[];
                    return !expandedBranch.every((id, i) => path[i] === id);
                  })
                );
                setExpandedBranch(undefined);
              }}
            >
              {t(expandedBranch ? 'UnsGraph.collapseAll' : 'UnsGraph.expandAll')}
            </ComButton>
          )}
          {selectedView && editable && !bulkSelecting && form.points.length > 0 && (
            <ComButton
              className={styles['folder-action']}
              type="text"
              danger
              icon={<TrashCan />}
              onClick={() => editPoints([])}
            >
              {t('Acquisition.clearSelection')}
            </ComButton>
          )}
          {canImport && editable && !bulkSelecting && (
            <>
              <ComButton
                className={styles['folder-action']}
                type={adding ? 'default' : 'text'}
                icon={<Add />}
                onClick={() => setAdding(!adding)}
              >
                {t('Acquisition.manualAdd')}
              </ComButton>
              <ComButton
                className={styles['folder-action']}
                type="text"
                icon={<Upload />}
                onClick={() => inputFile.current?.click()}
              >
                {t('common.import')}
              </ComButton>
            </>
          )}
          {!selectedView && (
            <ComButton
              className={styles['icon-action']}
              type="text"
              aria-label={t('common.refresh')}
              title={t('common.refresh')}
              icon={<Renew />}
              loading={!currentDirectory && !failed}
              disabled={progress !== undefined}
              onClick={() => {
                folderCache.directories.delete(folder.id);
                setDirectories((prev) => {
                  const next = new Map(prev);
                  next.delete(folder.id);
                  return next;
                });
                setFailed(false);
                setRefresh((n) => n + 1);
              }}
            />
          )}
          {!automatic && (
            <Dropdown
              trigger={['click']}
              placement="bottomRight"
              menu={{
                items: [
                  ...(canImport && editable && !bulkSelecting
                    ? [
                        {
                          key: 'template',
                          icon: <Document />,
                          label: t('Acquisition.downloadTemplate'),
                          onClick: downloadTemplate,
                        },
                      ]
                    : []),
                  {
                    key: 'export',
                    icon: <Download />,
                    label: t('common.export'),
                    disabled: !form.points.length,
                    children: (['csv', 'json'] as const).map((format) => ({
                      key: format,
                      label: format.toUpperCase(),
                      onClick: () => exportPoints(format),
                    })),
                  },
                ],
              }}
            >
              <ComButton
                className={styles['icon-action']}
                type="text"
                aria-label={t('common.more')}
                title={t('common.more')}
                icon={<OverflowMenuHorizontal />}
              />
            </Dropdown>
          )}
        </div>
        {adding && canImport && editable && !bulkSelecting && (
          <div className={styles.entry}>
            <ProtocolFieldHelp
              label={t('Acquisition.nodeId')}
              hint={t('SourceStream.fieldHelp.opcua.nodeId')}
              showLabel={false}
            />
            <Input.TextArea
              autoFocus
              autoSize={{ minRows: 1, maxRows: 4 }}
              aria-label={t('Acquisition.nodeId')}
              placeholder={t('Acquisition.manualAddPlaceholder')}
              value={manualId}
              onChange={(e) => setManualId(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && (e.ctrlKey || e.metaKey || !e.shiftKey)) {
                  const entries = parseManualNodeIds(manualId);
                  if (entries.length) {
                    e.preventDefault();
                    void applyEntries(entries);
                  }
                }
              }}
            />
            <ComButton
              type="primary"
              disabled={!parseManualNodeIds(manualId).length}
              onClick={() => applyEntries(parseManualNodeIds(manualId))}
            >
              {t('common.add')}
            </ComButton>
          </div>
        )}
        {progress !== undefined && (
          <div className={styles.progress}>
            <Spin size="small" />
            <span role="status">
              {t('SourceStream.loading')} · {progress.name}
            </span>
            <ComButton size="small" type="text" onClick={stopBranch}>
              {t('common.cancel')}
            </ComButton>
          </div>
        )}
        {confirmedMismatch && <Alert type="warning" showIcon message={t('Acquisition.mismatch')} />}
        {notice && <Alert showIcon type={notice.type} message={t(notice.id, notice.values)} />}
        {failed && !selectedView && !(failed === 'load' && notice?.id === 'SourceStream.loadFailed') && (
          <Alert
            type={failed === 'folderLimit' && automatic ? 'info' : 'error'}
            showIcon
            message={t(
              failed === 'folderLimit'
                ? automatic
                  ? 'Acquisition.ruleFolderLimit'
                  : 'Acquisition.manualFolderLimit'
                : 'SourceStream.loadFailed'
            )}
          />
        )}
        <div className={styles.listing}>
          <ProTable
            size="small"
            rowKey="key"
            resizeable={false}
            tableLayout="fixed"
            loading={resolving || browsing}
            dataSource={rows}
            rowNavigationIndicator={false}
            onRow={(row: BrowserRow) =>
              'folder' in row && (!disabled || manual)
                ? {
                    className: styles['folder-row'],
                    onClick: () => chooseFolder([...activePath, row.folder.id]),
                  }
                : {}
            }
            pagination={{
              current: currentPage,
              onChange: setPage,
              pageSize,
              showSizeChanger: false,
              hideOnSinglePage: true,
            }}
            locale={{
              emptyText:
                browsing || (failed && !selectedView) ? (
                  <span />
                ) : (
                  <div className={styles.empty}>
                    {query ? (
                      <Search className={styles['empty-icon']} />
                    ) : selectedView ? (
                      <CheckboxChecked className={styles['empty-icon']} />
                    ) : (
                      <FolderOpen className={styles['empty-icon']} />
                    )}
                    <span>{emptyText}</span>
                  </div>
                ),
            }}
            rowSelection={{
              preserveSelectedRowKeys: true,
              selectedRowKeys: automatic ? directoryPoints.filter(inType).map((point) => point.key) : [...selectedKeys],
              hideSelectAll: !points.length || !editable,
              ...(!selectedView &&
                !automatic && {
                  columnTitle:
                    treeSelection && !allow.size ? () => folderCheckbox(folder, activePath) : selectListedPoints,
                }),
              renderCell: (_checked, row: BrowserRow, _index, checkbox) =>
                'folder' in row
                  ? treeSelection
                    ? folderCheckbox(row.folder, [...activePath, row.folder.id])
                    : null
                  : checkbox,
              getCheckboxProps: (row: BrowserRow) =>
                'folder' in row
                  ? { disabled: true }
                  : {
                      'aria-label': row.alias || row.name || row.ref.slice(6),
                      disabled: !editable || (!selectedKeys.has(row.key) && !inType(row)),
                    },
              onChange: (keys) => {
                if (!editable) return;
                const keep = new Set(keys);
                const selected = new Map(
                  form.points.filter((point) => keep.has(point.key)).map((point) => [point.key, point])
                );
                const path = !selectedView && !allow.size ? browsePath(activePath) : undefined;
                for (const p of points)
                  if (keep.has(p.key) && !selected.has(p.key) && inType(p))
                    selected.set(p.key, path ? { ...p, path } : p);
                editPoints([...selected.values()]);
              },
            }}
            columns={[
              {
                title: t('SourceStream.name'),
                key: 'name',
                render: (_, row: BrowserRow) =>
                  'folder' in row ? (
                    <button
                      type="button"
                      className={styles['folder-link']}
                      disabled={disabled && !manual}
                      onClick={(event) => {
                        event.stopPropagation();
                        chooseFolder([...activePath, row.folder.id]);
                      }}
                    >
                      <FolderIcon size={18} aria-hidden />
                      <span>{row.folder.name}</span>
                    </button>
                  ) : (
                    <div className={styles['row-name']}>
                      <DataClass size={16} aria-hidden />
                      <div>
                        <span className={styles['point-name']}>
                          {selectedView ? row.name || row.ref.slice(6) : row.alias || row.name || row.ref.slice(6)}
                        </span>
                        {(row.alias || row.name) && (
                          <code className={styles['node-id']} title={row.ref.slice(6)}>
                            {row.ref.slice(6)}
                          </code>
                        )}
                      </div>
                    </div>
                  ),
              },
              ...(selectedView
                ? [
                    {
                      title: t('Acquisition.pointAlias'),
                      key: 'alias',
                      width: '22%',
                      render: (_: unknown, row: BrowserRow) =>
                        'folder' in row ? null : editable ? (
                          <Input
                            size="small"
                            placeholder={row.name || row.ref.slice(6)}
                            aria-label={t('Acquisition.pointAlias')}
                            value={row.alias ?? ''}
                            onChange={(event) => updateAlias(row.key, event.target.value)}
                          />
                        ) : (
                          <span>{row.alias || '—'}</span>
                        ),
                    },
                    {
                      title: t('Acquisition.sourceFolder'),
                      key: 'sourceFolder',
                      width: '22%',
                      render: (_: unknown, row: BrowserRow) => {
                        if ('folder' in row) return null;
                        const folderText = groupingPath(row)
                          .map((item) => item.name)
                          .join(' / ');
                        return (
                          <span className={styles['source-folder']} title={folderText || undefined}>
                            {folderText || '—'}
                          </span>
                        );
                      },
                    },
                  ]
                : []),
              {
                title: t('Acquisition.pointType'),
                dataIndex: 'type',
                width: selectedView ? '20%' : '30%',
                render: (type: string, point: BrowserRow) => {
                  if ('folder' in point) return <ChevronRight size={14} aria-hidden />;
                  const declared = known.get(point.ref);
                  const schema = declared?.schema;
                  const actualType = declared?.type ?? type;
                  if (actualType === 'unresolved') return '—';
                  const title = [t('Acquisition.type.' + actualType), declared?.dataType].filter(Boolean).join(' · ');
                  const label = <span className={styles['type-label']}>{title}</span>;
                  if (!schema) return label;
                  const members = Object.entries(schema.properties ?? {});
                  const fieldType = (field: NonNullable<typeof schema>) =>
                    field.type === 'array'
                      ? (field.items ? schemaFieldType(field.items) : 'value') + '[]'
                      : schemaFieldType(field);
                  if (actualType === 'object' || actualType === 'array')
                    return (
                      <details>
                        <summary>{label}</summary>
                        {members.map(([name, field]) => (
                          <div key={name}>
                            <code>{name}</code> · {fieldType(field)}
                          </div>
                        ))}
                      </details>
                    );
                  return label;
                },
              },
              ...(selectedView && editable
                ? [
                    {
                      title: '',
                      key: 'remove',
                      width: 44,
                      render: (_: unknown, row: BrowserRow) =>
                        'folder' in row ? null : (
                          <Button
                            type="text"
                            size="small"
                            aria-label={t('common.delete')}
                            title={t('common.delete')}
                            icon={<TrashCan size={14} />}
                            onClick={() => removePoint(row.key)}
                          />
                        ),
                    },
                  ]
                : []),
            ]}
          />
        </div>
      </section>
    </div>
  );
}

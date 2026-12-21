import { type RuntimeInt64, hasRuntimeID, compareRuntimeInt64 } from '../../../../../apis/core-api/runtime-int64.ts';
import TagTable, { TagIdentity, TagReading, type TagColumn } from './TagTable';
import { TagLimitDrawer, useTagRules } from './TagLimitDrawer';
import { isBooleanTag, limitsFor, pointKey, sampledTag, singleInput } from './tag-alarms';
import TagTableControls from './TagTableControls';
import {
  useCallback,
  useDeferredValue,
  useEffect,
  useMemo,
  useRef,
  useState,
  type FC,
  type PointerEvent as ReactPointerEvent,
} from 'react';
import { App, Checkbox, Empty, Select, Spin, Switch, Tag, Tooltip } from 'antd';
import { Bell, Download, GitBranch, History, Plug, RefreshCw, Send, Table2 } from 'lucide-react';
import { v4 as uuid } from 'uuid';
import type { ConnectSource, ConnectWorkspaceData } from '@/apis/core-api/connect-workspace';
import { isProgramDocument, type ProgramDocument, type Stream } from '@/apis/core-api/source-stream';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { loadTagValues } from './load-tag-values';
import { ButtonPermission } from '@/common-types/button-permission';
import ComButton from '@/components/com-button';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { storageOpt } from '@/utils/storage';
import { ConnectHeaderActions, useConnectTagCount } from '../../source-stream/ConnectHeaderActions';
import { protocolSupportsLiveReadback } from '../../source-stream/protocol-adapters';
import ProgramExecutionModal from '../../source-stream/ProgramExecutionModal';
import { savedWriteback, type WritebackSpec } from '../../source-stream/writeback-program';
import { useNamespaceTopics } from './use-namespace-topics';
import {
  exportFlowTagsCsv,
  extractFlowTags,
  tagDataMode,
  type FlowTagRow,
  type LiveMqttTopicEntry,
} from './flow-tag-table';
import {
  extractInvokePayload,
  extractTopicLiveValue,
  formatCompactTime,
  matchWritebackSnapshotToTags,
  resolveTagDiagnostic,
  tagDiagnosticFilterBucket,
  type TagDiagnostic,
  type TagLiveValue,
  type TagStatusFilterBucket,
  type WritebackSnapshotEntry,
} from './flow-tag-values';
import MqttPayloadDrawer from './MqttPayloadDrawer';
import QuickTagWriteModal from './QuickTagWriteModal';
import TagHistoryDrawer from './TagHistoryDrawer';
import styles from './graph.module.scss';
import TagTableFrame, { TagTableSearch } from './TagTableFrame';

const SELECTION_WIDTH = 46;
const COLUMN_MIN_WIDTHS = {
  tag: 350,
  value: 108,
  status: 184,
  stream: 174,
  source: 150,
  target: 150,
  low: 108,
  high: 108,
  alarm: 112,
  action: 136,
} as const;

type StreamFilter = RuntimeInt64 | 'all' | 'unlinked';

type TagColumnKey = keyof typeof COLUMN_MIN_WIDTHS;
type OptionalColumnKey = Exclude<TagColumnKey, 'tag'>;

const OPTIONAL_COLUMN_KEYS: OptionalColumnKey[] = [
  'value',
  'status',
  'stream',
  'source',
  'target',
  'low',
  'high',
  'alarm',
  'action',
];
const VISIBLE_COLUMNS_STORAGE_KEY = 'connect.all-tags.visible-columns.v2';

const DEFAULT_VISIBLE_COLS: Record<OptionalColumnKey, boolean> = {
  value: true,
  status: true,
  alarm: false,
  low: false,
  high: false,
  stream: true,
  source: false,
  target: false,
  action: true,
};

const DIAG_KEY_BY_CODE: Record<TagDiagnostic['code'], string> = {
  good: 'FlowTagTable.diag.good',
  live: 'FlowTagTable.diag.live',
  'unknown-quality': 'FlowTagTable.diag.unknownQuality',
  'bad-quality': 'FlowTagTable.diag.badQuality',
  'source-unhealthy': 'FlowTagTable.diag.sourceUnhealthy',
  'watch-failed': 'FlowTagTable.diag.watchFailed',
  'needs-redeploy': 'FlowTagTable.diag.needsRedeploy',
  'source-disabled': 'FlowTagTable.diag.sourceDisabled',
  'stream-disabled': 'FlowTagTable.diag.streamDisabled',
  draft: 'FlowTagTable.diag.draft',
  uncertain: 'FlowTagTable.diag.uncertain',
  starting: 'FlowTagTable.diag.starting',
  'no-data': 'FlowTagTable.diag.noData',
};

function loadVisibleCols(): Record<OptionalColumnKey, boolean> {
  const saved = storageOpt.get(VISIBLE_COLUMNS_STORAGE_KEY);
  if (!saved || typeof saved !== 'object' || Array.isArray(saved)) return { ...DEFAULT_VISIBLE_COLS };
  const record = saved as Record<string, unknown>;
  const next = { ...DEFAULT_VISIBLE_COLS };
  for (const key of OPTIONAL_COLUMN_KEYS) {
    if (typeof record[key] === 'boolean') next[key] = record[key];
  }
  return next;
}

const FlowTagTableView: FC<{
  data: ConnectWorkspaceData;
  loadingWorkspace: boolean;
  brokerSources: ConnectSource[];
  search?: string;
  onOpenSource: (sourceId: RuntimeInt64) => void;
  onOpenAlarm?: (streamId: RuntimeInt64, collectionId: string, recordId: string) => void;
  onOpenStream: (streamId: RuntimeInt64) => void;
  onOpenCollection: (collectionId: string) => void;
  onRefresh: () => void;
}> = ({
  data,
  loadingWorkspace,
  brokerSources,
  search: externalSearch,
  onOpenSource,
  onOpenAlarm,
  onOpenStream,
  onOpenCollection,
  onRefresh,
}) => {
  const t = useTranslate();
  const { message } = App.useApp();
  const { api: sourceStreamApi, dataAction, readOnly, nodeId, engineerSite } = useSourceStreamScope();
  const { setTagCount } = useConnectTagCount();
  const canExecute = !readOnly && hasPermission(ButtonPermission['uns.streamExecute']);
  const canQuickCreate =
    canExecute &&
    hasPermission(ButtonPermission['uns.streamManage']) &&
    hasPermission(ButtonPermission['uns.streamDeploy']);

  const [localSearch, setLocalSearch] = useState('');
  const search = externalSearch ?? localSearch;
  const [protocolFilter, setProtocolFilter] = useState<string>('all');
  const [streamFilter, setStreamFilter] = useState<StreamFilter>('all');
  const [stateFilter, setStateFilter] = useState<'all' | TagStatusFilterBucket>('all');
  const [writableOnly, setWritableOnly] = useState(false);
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);

  // Column resize & visibility states
  const [colWidths, setColWidths] = useState<Partial<Record<TagColumnKey, number>>>({});
  const [resizingCol, setResizingCol] = useState<TagColumnKey>();
  const [visibleCols, setVisibleCols] = useState<Record<OptionalColumnKey, boolean>>(loadVisibleCols);

  // On-demand tag value states
  const [valuesByKey, setValuesByKey] = useState<Record<string, TagLiveValue>>({});
  const [loadingValues, setLoadingValues] = useState(false);
  const [refreshingRowKey, setRefreshingRowKey] = useState<string>();
  const [lastRefreshedAt, setLastRefreshedAt] = useState<number>();
  const fetchGenRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);

  // Live writeback & history drawer states
  const [loadingWriteKey, setLoadingWriteKey] = useState<string>();
  const [execTarget, setExecTarget] = useState<{
    stream: Stream;
    document: ProgramDocument;
    focusResourceRef: string;
  }>();
  const [quickWriteRow, setQuickWriteRow] = useState<FlowTagRow>();
  const [inspected, setInspected] = useState<FlowTagRow>();
  const [historyTarget, setHistoryTarget] = useState<{ row: FlowTagRow; recordId?: string }>();

  const brokerIds = useMemo(() => brokerSources.map((s) => s.id), [brokerSources]);
  const brokerNames = useMemo(() => new Map(brokerSources.map((s) => [String(s.id), s.name])), [brokerSources]);
  const brokerConfigKey = useMemo(
    () =>
      JSON.stringify(
        brokerSources
          .map(({ id, configRevision }) => [id, configRevision])
          .sort(([a], [b]) => compareRuntimeInt64(a, b))
      ),
    [brokerSources]
  );
  const live = useNamespaceTopics(nodeId ? [] : brokerIds, 'latest', brokerConfigKey);

  const liveTopics = useMemo<LiveMqttTopicEntry[]>(() => {
    const out: LiveMqttTopicEntry[] = [];
    for (const [path, messages] of live.topics.entries()) {
      const latest = messages?.[0];
      if (!latest) continue;
      out.push({
        path,
        payload: latest.payload,
        sourceId: latest.sourceID,
        sourceName: latest.sourceID ? brokerNames.get(String(latest.sourceID)) : undefined,
      });
    }
    return out;
  }, [live.topics, brokerNames]);

  const allRows = useMemo(() => extractFlowTags(data, liveTopics), [data, liveTopics]);
  const protocols = useMemo(() => [...new Set(allRows.map((row) => row.protocol))].sort(), [allRows]);

  useEffect(() => {
    setTagCount?.(allRows.length);
  }, [allRows.length, setTagCount]);

  const streamById = useMemo(() => new Map(data.streams.map((s) => [s.id, s])), [data.streams]);

  const streamOptions = useMemo(() => {
    const streamIds = new Set(allRows.map((row) => row.streamId));
    const options: { value: StreamFilter; label: string }[] = [
      { value: 'all', label: t('StreamRegistry.allStreams') },
      ...data.streams
        .filter((stream) => streamIds.has(stream.id))
        .map((stream) => ({ value: stream.id, label: stream.name }))
        .sort((a, b) => a.label.localeCompare(b.label)),
    ];
    if (streamIds.has(undefined)) options.push({ value: 'unlinked', label: t('FlowTagTable.noLinkedStream') });
    return options;
  }, [allRows, data.streams, t]);

  const loadValues = useCallback(
    async (targetRows: FlowTagRow[], rowKey?: string) => {
      if (!targetRows.length) return;
      const isFull = !rowKey;
      const gen = isFull ? ++fetchGenRef.current : fetchGenRef.current;

      let signal: AbortSignal | undefined;
      if (isFull) {
        abortRef.current?.abort();
        const controller = new AbortController();
        abortRef.current = controller;
        signal = controller.signal;
        setLoadingValues(true);
      } else {
        setRefreshingRowKey(rowKey);
      }

      try {
        const writebackStreamIds = canExecute
          ? [
              ...new Set(
                targetRows
                  .filter((r) => !r.sampled || r.direction !== 'collect')
                  .map((r) => r.writebackStreamId ?? (r.direction === 'writeback' ? r.streamId : undefined))
                  .filter((id): id is number => typeof id === 'number' && id > 0)
              ),
            ]
          : [];

        const byCollection = new Map<string, FlowTagRow[]>();
        for (const row of targetRows) {
          if (!row.targetCollectionId) continue;
          const list = byCollection.get(row.targetCollectionId) ?? [];
          list.push(row);
          byCollection.set(row.targetCollectionId, list);
        }

        const recordTasks = [...byCollection.entries()].map(([cid, rows]) =>
          loadTagValues(cid, rows, signal, dataAction)
        );

        const previewTasks = writebackStreamIds.map(async (sid) => {
          const stream = streamById.get(sid);
          if (!stream || !hasRuntimeID(stream.activeVersion) || stream.status !== 'enabled') return {};
          const wb = stream.extensions?.writeback as WritebackSpec | undefined;
          if (!wb || wb.version !== 1 || !protocolSupportsLiveReadback(wb.protocol)) return {};
          const resp = await sourceStreamApi.invoke(
            stream.id,
            stream.activeVersion,
            { mode: 'preview' },
            uuid(),
            wb.entryId || 'writeback'
          );
          const payload = extractInvokePayload(resp);
          const snapshot = payload?.snapshot as Record<string, WritebackSnapshotEntry> | undefined;
          if (!snapshot || typeof snapshot !== 'object') return {};
          const refMap = new Map(wb.targets.map((target) => [target.id, target.resourceRef]));
          return matchWritebackSnapshotToTags(targetRows, stream.id, refMap, snapshot, Date.now());
        });

        const [recordResults, previewResults] = await Promise.all([
          Promise.allSettled(recordTasks),
          Promise.allSettled(previewTasks),
        ]);

        if (fetchGenRef.current !== gen || signal?.aborted) return;

        const merged: Record<string, TagLiveValue> = {};
        for (const res of recordResults) {
          if (res.status === 'fulfilled') Object.assign(merged, res.value);
        }
        for (const res of previewResults) {
          if (res.status === 'fulfilled') Object.assign(merged, res.value);
        }

        setValuesByKey((prev) => {
          const next = { ...prev };
          for (const row of targetRows) delete next[row.key];
          return { ...next, ...merged };
        });
        setLastRefreshedAt(Date.now());
      } finally {
        if (isFull) {
          if (fetchGenRef.current === gen) setLoadingValues(false);
        } else {
          setRefreshingRowKey((cur) => (cur === rowKey ? undefined : cur));
        }
      }
    },
    [canExecute, sourceStreamApi, streamById, dataAction]
  );

  const indexedRows = useMemo(
    () =>
      allRows.map((row) => ({
        row,
        haystack: [
          row.tagCode,
          row.name,
          row.protocol,
          row.sourceName,
          row.address,
          row.resourceRef,
          row.streamName,
          row.targetTableName,
          row.unit,
        ]
          .filter(Boolean)
          .join(' ')
          .toLocaleLowerCase(),
      })),
    [allRows]
  );

  const deferredSearch = useDeferredValue(search);

  const effectiveValues = useMemo(() => {
    const map: Record<string, TagLiveValue> = { ...valuesByKey };
    for (const row of allRows) {
      if (!map[row.key] && row.direction === 'topic') {
        const topicVal = extractTopicLiveValue(row);
        if (topicVal) map[row.key] = topicVal;
      }
    }
    return map;
  }, [allRows, valuesByKey]);

  const diagnosticsByKey = useMemo(() => {
    const map: Record<string, TagDiagnostic> = {};
    for (const row of allRows) {
      map[row.key] = resolveTagDiagnostic(row, effectiveValues[row.key]);
    }
    return map;
  }, [allRows, effectiveValues]);

  const issueCount = useMemo(
    () => allRows.filter((row) => diagnosticsByKey[row.key]?.tone === 'bad').length,
    [allRows, diagnosticsByKey]
  );

  const filtered = useMemo(() => {
    const q = deferredSearch.trim().toLocaleLowerCase();
    const out: FlowTagRow[] = [];
    for (const item of indexedRows) {
      const { row, haystack } = item;
      const diag = diagnosticsByKey[row.key];
      if (protocolFilter !== 'all' && row.protocol !== protocolFilter) continue;
      if (streamFilter !== 'all' && (row.streamId ?? 'unlinked') !== streamFilter) continue;
      if (stateFilter !== 'all' && (!diag || tagDiagnosticFilterBucket(diag) !== stateFilter)) continue;
      if (writableOnly && !row.writable) continue;
      if (q && !haystack.includes(q)) continue;
      out.push(row);
    }
    return out;
  }, [indexedRows, diagnosticsByKey, protocolFilter, streamFilter, stateFilter, writableOnly, deferredSearch]);

  const writableCount = useMemo(() => filtered.filter((r) => r.writable).length, [filtered]);
  const totalPages = Math.max(1, Math.ceil(filtered.length / pageSize));
  const safePage = Math.min(page, totalPages);
  const pagedRows = useMemo(
    () => filtered.slice((safePage - 1) * pageSize, safePage * pageSize),
    [filtered, safePage, pageSize]
  );

  const showAlarms = !!onOpenAlarm && !engineerSite;
  const canSetLimits = showAlarms && !readOnly && hasPermission(ButtonPermission['uns.streamManage']);
  const [selected, setSelected] = useState(new Set<string>());
  const [editing, setEditing] = useState<FlowTagRow[]>();
  useEffect(() => {
    setSelected(new Set());
    setEditing(undefined);
  }, [data, nodeId]);
  const eligible = (row: FlowTagRow) =>
    sampledTag(row) &&
    !!row.streamId &&
    !!streamById.get(row.streamId)?.editable &&
    !isBooleanTag(row.dataType, effectiveValues[row.key]?.value);
  const selectable = canSetLimits && allRows.some(eligible);
  const pageTags = selectable ? pagedRows.filter(eligible) : [];
  const checked = pageTags.filter((row) => selected.has(row.key)).length;
  const selectedRows =
    selectable && selected.size ? filtered.filter((row) => selected.has(row.key) && eligible(row)) : [];
  const checkRows = (rows: FlowTagRow[], value: boolean) => {
    setSelected((previous) => {
      const next = new Set(previous);
      for (const row of rows) {
        if (value) next.add(row.key);
        else next.delete(row.key);
      }
      return next;
    });
  };
  const showRuleColumns = showAlarms && (visibleCols.alarm || visibleCols.low || visibleCols.high);
  // The action shortcut still needs the output record for single-input scripts.
  const alarmRows = showRuleColumns
    ? pagedRows
    : pagedRows.filter((row) => {
        const stream = row.streamId && streamById.get(row.streamId);
        return stream && singleInput(stream);
      });
  const alarms = useTagRules(
    data,
    alarmRows,
    showAlarms && (showRuleColumns || visibleCols.action) && !loadingWorkspace
  );

  // MQTT payloads can change every frame. Only a new workspace or a different set of visible keys needs a read.
  const pagedSignature = useMemo(() => JSON.stringify(pagedRows.map((row) => row.key)), [pagedRows]);
  const visibleRows = useRef(pagedRows);
  useEffect(() => {
    visibleRows.current = pagedRows;
  }, [pagedRows]);

  useEffect(() => {
    if (!loadingWorkspace) void loadValues(visibleRows.current);
    return () => abortRef.current?.abort();
  }, [loadingWorkspace, loadValues, pagedSignature]);

  const handleExport = () => {
    const csv = exportFlowTagsCsv(filtered, effectiveValues);
    const blob = new Blob([csv], { type: 'text/csv;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const link = document.createElement('a');
    link.href = url;
    link.download = 'all-tags.csv';
    link.click();
    URL.revokeObjectURL(url);
  };

  const handleWriteClick = async (row: FlowTagRow) => {
    if (row.writebackStreamId) {
      setLoadingWriteKey(row.key);
      try {
        const stream = await sourceStreamApi.stream(row.writebackStreamId);
        const doc = stream.activeDocument;
        if (
          !doc ||
          !isProgramDocument(doc) ||
          !savedWriteback(doc)?.targets.some((target) => target.resourceRef === row.resourceRef)
        ) {
          message.error(t('FlowTagTable.writeLoadFailed'));
          return;
        }
        setExecTarget({ stream, document: doc, focusResourceRef: row.resourceRef });
      } catch {
        message.error(t('FlowTagTable.writeLoadFailed'));
      } finally {
        setLoadingWriteKey(undefined);
      }
      return;
    }
    setQuickWriteRow(row);
  };

  const refreshing = loadingWorkspace || loadingValues;
  const refreshedTimeLabel = formatCompactTime(lastRefreshedAt);

  const activeFilterCount =
    (protocolFilter !== 'all' ? 1 : 0) +
    (streamFilter !== 'all' ? 1 : 0) +
    (stateFilter !== 'all' ? 1 : 0) +
    (writableOnly ? 1 : 0);

  const resetFilters = () => {
    setProtocolFilter('all');
    setStreamFilter('all');
    setStateFilter('all');
    setWritableOnly(false);
  };

  const startResize = (colKey: TagColumnKey, event: ReactPointerEvent<HTMLSpanElement>) => {
    event.preventDefault();
    event.stopPropagation();
    const table = event.currentTarget.closest('table');
    if (!table) return;

    const headers = [...table.querySelectorAll<HTMLTableCellElement>('thead th[data-col-key]')];
    const snapshot: Partial<Record<TagColumnKey, number>> = {};
    for (const th of headers) {
      const key = th.dataset.colKey as TagColumnKey | undefined;
      if (key && key in COLUMN_MIN_WIDTHS) snapshot[key] = Math.round(th.getBoundingClientRect().width);
    }
    const startWidth = snapshot[colKey] ?? COLUMN_MIN_WIDTHS[colKey];
    const startX = event.clientX;
    setColWidths(snapshot);
    setResizingCol(colKey);

    const bodyStyle = table.ownerDocument.body.style;
    const prevCursor = bodyStyle.cursor;
    const prevSelect = bodyStyle.userSelect;
    bodyStyle.cursor = 'col-resize';
    bodyStyle.userSelect = 'none';

    const onMove = (moveEvent: PointerEvent) => {
      const nextWidth = Math.max(COLUMN_MIN_WIDTHS[colKey], Math.round(startWidth + (moveEvent.clientX - startX)));
      setColWidths((prev) => ({ ...prev, [colKey]: nextWidth }));
    };

    const onUp = () => {
      bodyStyle.cursor = prevCursor;
      bodyStyle.userSelect = prevSelect;
      setResizingCol(undefined);
      window.removeEventListener('pointermove', onMove);
      window.removeEventListener('pointerup', onUp);
      window.removeEventListener('pointercancel', onUp);
    };

    window.addEventListener('pointermove', onMove);
    window.addEventListener('pointerup', onUp);
    window.addEventListener('pointercancel', onUp);
  };

  const resetColWidths = () => setColWidths({});
  const toggleCol = (key: OptionalColumnKey, checked: boolean) => {
    setVisibleCols((prev) => {
      const next = { ...prev, [key]: checked };
      storageOpt.set(VISIBLE_COLUMNS_STORAGE_KEY, next);
      return next;
    });
  };
  const resetColumns = () => {
    setVisibleCols({ ...DEFAULT_VISIBLE_COLS });
    storageOpt.set(VISIBLE_COLUMNS_STORAGE_KEY, DEFAULT_VISIBLE_COLS);
    setColWidths({});
  };
  const optionalColumns = OPTIONAL_COLUMN_KEYS.filter((key) => showAlarms || !['alarm', 'low', 'high'].includes(key));
  const isNonDefaultCols = optionalColumns.some((key) => visibleCols[key] !== DEFAULT_VISIBLE_COLS[key]);
  const activeColKeys = ['tag', ...optionalColumns.filter((key) => visibleCols[key])] as TagColumnKey[];
  const hasCustomWidths = Object.keys(colWidths).length > 0;
  const tableWidth = activeColKeys.reduce(
    (sum, key) => sum + (colWidths[key] ?? COLUMN_MIN_WIDTHS[key]),
    selectable ? SELECTION_WIDTH : 0
  );

  const columnLabels: Record<OptionalColumnKey, string> = {
    value: t('FlowTagTable.colValue'),
    alarm: t('FlowTagTable.colAlarm'),
    low: t('fleet.alarm.lowLimit'),
    high: t('fleet.alarm.highLimit'),
    status: t('FlowTagTable.colStatus'),
    stream: t('FlowTagTable.colStream'),
    source: t('SourceStream.source'),
    target: t('FlowTagTable.colTarget'),
    action: t('FlowTagTable.colAction'),
  };

  const alarmCell = (row: FlowTagRow, key: 'alarm' | 'low' | 'high') => {
    const empty = <span className={styles.emptyDash}>—</span>;
    if (!sampledTag(row)) return empty;
    const reading = effectiveValues[row.key];
    const snapshot = alarms.data?.get(String(row.streamId));
    const index = snapshot?.index;
    const output = snapshot?.output?.collectionId === row.targetCollectionId ? snapshot?.output : undefined;
    const recordId = reading?.source === 'sample' ? reading.recordId : (row.recordId ?? output?.id);
    if (alarms.loading || loadingWorkspace || (!recordId && loadingValues))
      return <span className={styles.emptyDash}>…</span>;
    if (!index || alarms.failed)
      return (
        <Tooltip title={t('fleet.alarm.rulesLoadFailed')}>
          <button type="button" className={styles.neutralLinkBtn} onClick={alarms.refresh}>
            {t('UnsMeta.retry')}
          </button>
        </Tooltip>
      );
    if (!recordId) return <Tooltip title={t('fleet.alarm.pointUnavailable')}>{empty}</Tooltip>;
    const point = index.get(pointKey(String(row.streamId), row.targetCollectionId!, recordId));
    const rule = limitsFor(point);
    const openPoint = () => onOpenAlarm?.(row.streamId!, row.targetCollectionId!, recordId);
    if (key !== 'alarm') {
      const value = rule?.[key];
      if (value == null) return empty;
      const text = [
        value,
        rule?.binding.unit ||
          (rule?.binding.field === 'value'
            ? reading?.unit || row.unit || (typeof output?.data.unit === 'string' ? output.data.unit : undefined)
            : undefined),
      ]
        .filter((item) => item != null)
        .join(' ');
      return (
        <button
          type="button"
          title={text}
          className={styles.neutralLinkBtn}
          onClick={canSetLimits && eligible(row) ? () => setEditing([row]) : openPoint}
        >
          <span>{text}</span>
        </button>
      );
    }
    const label = point?.stale
      ? t('fleet.alarm.needsBinding')
      : !point?.rules.length
        ? t('fleet.alarm.unconfigured')
        : !point.rules.some((item) => item.enabled)
          ? t('fleet.alarm.inactive')
          : point.rules.length === 1 && rule
            ? t('fleet.alarm.' + rule.severity)
            : t('fleet.alarm.configuredShort', { count: point.rules.length });
    const quick =
      canSetLimits &&
      eligible(row) &&
      row.streamId &&
      streamById.get(row.streamId)?.alarmEntryId &&
      (!point?.rules.length || !!rule);
    return (
      <button
        type="button"
        className={styles.neutralLinkBtn}
        title={quick ? t('FlowTagTable.alarmSettings') : t('fleet.alarm.title')}
        onClick={quick ? () => setEditing([row]) : openPoint}
      >
        <span>{label}</span>
      </button>
    );
  };

  const cells: Record<TagColumnKey, TagColumn<FlowTagRow>['render']> = {
    alarm: (row) => alarmCell(row, 'alarm'),
    low: (row) => alarmCell(row, 'low'),
    high: (row) => alarmCell(row, 'high'),
    tag: (row) => {
      const scalingText =
        row.scale !== undefined || row.offset !== undefined
          ? `×${row.scale ?? 1}${row.offset ? ` ${row.offset >= 0 ? '+' : ''}${row.offset}` : ''}`
          : undefined;
      return (
        <TagIdentity
          name={row.name}
          tagCode={row.tagCode}
          protocol={row.protocol}
          details={[
            row.address,
            row.dataType !== '-' ? row.dataType : undefined,
            row.jsonPath ? `$.${row.jsonPath}` : undefined,
            scalingText,
          ]}
        />
      );
    },
    value: (row) => {
      const canRefreshRow = Boolean(
        tagDataMode(row) ||
        ((row.writebackStreamId || (row.direction === 'writeback' && row.streamId && row.streamState !== 'draft')) &&
          canExecute)
      );
      const liveVal = effectiveValues[row.key];
      const isRowLoading = refreshingRowKey === row.key || (loadingValues && !liveVal && canRefreshRow);
      return (
        <TagReading
          reading={liveVal}
          loading={isRowLoading}
          onInspect={liveVal?.source === 'topic' ? () => setInspected(row) : undefined}
          action={
            canRefreshRow && (
              <Tooltip title={t('FlowTagTable.refreshRowTooltip')}>
                <span>
                  <ComButton
                    size="small"
                    type="text"
                    className={styles.valueRefreshBtn}
                    data-spinning={refreshingRowKey === row.key}
                    aria-label={t('FlowTagTable.refreshRowTooltip')}
                    icon={
                      <RefreshCw size={12} className={refreshingRowKey === row.key ? styles.spinIcon : undefined} />
                    }
                    disabled={refreshingRowKey === row.key}
                    onClick={() => void loadValues([row], row.key)}
                  />
                </span>
              </Tooltip>
            )
          }
        />
      );
    },
    status: (row) => {
      const diag = diagnosticsByKey[row.key] ?? resolveTagDiagnostic(row, effectiveValues[row.key]);
      const statusLabel = t(DIAG_KEY_BY_CODE[diag.code]);
      const diagTime = formatCompactTime(diag.updatedAt);
      let translatedDetail = diag.detail?.startsWith('SourceStream.') ? t(diag.detail) : diag.detail;
      if (row.protocol === 'opcua' && diag.detail && effectiveValues[row.key]?.quality === diag.detail) {
        const base = diag.detail.split('#')[0];
        const reason = t('FlowTagTable.uaQuality.' + base, {}, diag.detail);
        if (reason !== diag.detail) translatedDetail = [diag.detail, reason].join(' · ');
      }
      const defaultReason =
        diag.code === 'stream-disabled'
          ? t('FlowTagTable.diagHint.enableStream')
          : diag.code === 'draft'
            ? t('FlowTagTable.diagHint.deployStream')
            : diag.code === 'needs-redeploy'
              ? t('FlowTagTable.diagHint.redeployStream')
              : diag.code === 'no-data'
                ? t('FlowTagTable.diagHint.waitSample')
                : diag.code === 'source-unhealthy' || diag.code === 'bad-quality'
                  ? t('FlowTagTable.diagHint.checkSource')
                  : undefined;
      const reasonText =
        diag.tone === 'good' || diag.code === 'uncertain'
          ? [translatedDetail, diagTime].filter(Boolean).join(' · ')
          : translatedDetail || defaultReason || diagTime;
      const canJumpSource = diag.action === 'source' && Boolean(row.sourceId);
      const canJumpStream = diag.action === 'stream' && Boolean(row.streamId);
      const fullDiagTooltip = [statusLabel, translatedDetail || defaultReason, diagTime].filter(Boolean).join(' — ');
      return (
        <Tooltip title={fullDiagTooltip} placement="topLeft">
          <div className={styles.tagStatusCell}>
            <span className={styles.diagHead} data-tone={diag.tone}>
              <i className={styles.qualityDot} data-tone={diag.tone} aria-hidden="true" />
              <span>{statusLabel}</span>
            </span>
            {reasonText &&
              (canJumpSource ? (
                <button
                  type="button"
                  className={styles.diagReasonBtn}
                  data-tone={diag.tone}
                  onClick={() => onOpenSource(row.sourceId!)}
                >
                  {reasonText}
                </button>
              ) : canJumpStream ? (
                <button
                  type="button"
                  className={styles.diagReasonBtn}
                  data-tone={diag.tone}
                  onClick={() => onOpenStream(row.streamId!)}
                >
                  {reasonText}
                </button>
              ) : (
                <span className={styles.diagReasonText} data-tone={diag.tone}>
                  {reasonText}
                </span>
              ))}
          </div>
        </Tooltip>
      );
    },
    stream: (row) => (
      <div className={styles.tagSourceCell}>
        {row.streamId ? (
          <Tooltip title={`${row.streamName} (${t(`FlowTagTable.dir.${row.direction}`)})`} placement="topLeft">
            <button type="button" className={styles.neutralLinkBtn} onClick={() => onOpenStream(row.streamId!)}>
              <GitBranch size={12} />
              <span>{row.streamName}</span>
            </button>
          </Tooltip>
        ) : (
          <span className={styles.emptyDash}>—</span>
        )}
      </div>
    ),
    source: (row) => (
      <div className={styles.tagSourceCell}>
        {row.sourceId ? (
          <Tooltip title={row.sourceName} placement="topLeft">
            <button type="button" className={styles.neutralLinkBtn} onClick={() => onOpenSource(row.sourceId!)}>
              <Plug size={12} />
              <span>{row.sourceName}</span>
            </button>
          </Tooltip>
        ) : (
          <Tooltip title={row.sourceName} placement="topLeft">
            <span className={styles.tagSubEllipsis}>{row.sourceName}</span>
          </Tooltip>
        )}
      </div>
    ),
    target: (row) =>
      row.targetCollectionId ? (
        <Tooltip title={row.targetTableName || row.targetCollectionId} placement="topLeft">
          <button
            type="button"
            className={styles.neutralLinkBtn}
            onClick={() => onOpenCollection(row.targetCollectionId!)}
          >
            <Table2 size={12} />
            <span>{row.targetTableName || row.targetCollectionId}</span>
          </button>
        </Tooltip>
      ) : (
        <span className={styles.emptyDash}>—</span>
      ),
    action: (row) => {
      const liveVal = effectiveValues[row.key];
      const output = alarms.data?.get(String(row.streamId))?.output;
      const alarmRecord =
        liveVal?.source === 'sample'
          ? liveVal.recordId
          : (row.recordId ?? (output?.collectionId === row.targetCollectionId ? output?.id : undefined));
      const dataMode = tagDataMode(row);
      const dataLabel = t(dataMode === 'records' ? 'UnsMeta.records' : 'FlowTagTable.historyTooltip');
      const canWriteRow = row.writable && !!row.sourceId && (row.writebackStreamId ? canExecute : canQuickCreate);
      return (
        <div className={styles.actionButtons}>
          {onOpenAlarm &&
            row.direction === 'collect' &&
            row.streamState !== 'draft' &&
            row.streamId &&
            row.targetCollectionId &&
            sampledTag(row) &&
            alarmRecord && (
              <Tooltip title={t('fleet.alarm.title')}>
                <ComButton
                  size="small"
                  type="text"
                  className={styles.historyActionBtn}
                  aria-label={t('fleet.alarm.title')}
                  icon={<Bell size={13} />}
                  onClick={() => onOpenAlarm(row.streamId!, row.targetCollectionId!, alarmRecord)}
                />
              </Tooltip>
            )}
          {dataMode && (
            <Tooltip title={dataLabel}>
              <span>
                <ComButton
                  size="small"
                  type="text"
                  className={styles.historyActionBtn}
                  aria-label={dataLabel}
                  icon={<History size={13} />}
                  onClick={() => setHistoryTarget({ row, recordId: liveVal?.recordId })}
                />
              </span>
            </Tooltip>
          )}
          {!readOnly && row.writable && row.sourceId ? (
            <Tooltip
              title={
                canWriteRow
                  ? t(row.writebackStreamId ? 'FlowTagTable.writeDirectTooltip' : 'FlowTagTable.quickWriteTooltip')
                  : t('common.noPermission')
              }
            >
              <span>
                <ComButton
                  size="small"
                  type={row.writebackStreamId ? 'primary' : 'default'}
                  icon={<Send size={12} />}
                  loading={loadingWriteKey === row.key}
                  disabled={!canWriteRow}
                  onClick={() => handleWriteClick(row)}
                >
                  {t('FlowTagTable.writeAction')}
                </ComButton>
              </span>
            </Tooltip>
          ) : (
            !dataMode && <span className={styles.emptyDash}>—</span>
          )}
        </div>
      );
    },
  };
  const flexibleColumn = visibleCols.stream ? 'stream' : 'tag';
  const columns = activeColKeys.map((key): TagColumn<FlowTagRow> => ({
    key,
    label: key === 'tag' ? t('FlowTagTable.colTag') : columnLabels[key],
    width: colWidths[key] ?? (key === flexibleColumn ? undefined : COLUMN_MIN_WIDTHS[key]),
    alignEnd: key === 'action',
    resizing: resizingCol === key,
    onResize: key === 'action' ? undefined : (event) => startResize(key, event),
    render: cells[key],
  }));

  if (selectable) {
    columns.unshift({
      key: 'select',
      label: t('FlowTagTable.selectPage'),
      width: SELECTION_WIDTH,
      header: (
        <Checkbox
          aria-label={t('FlowTagTable.selectPage')}
          disabled={!pageTags.length}
          checked={!!pageTags.length && checked === pageTags.length}
          indeterminate={checked > 0 && checked < pageTags.length}
          onChange={(e) => checkRows(pageTags, e.target.checked)}
        />
      ),
      render: (row) =>
        eligible(row) ? (
          <Checkbox
            aria-label={row.name}
            checked={selected.has(row.key)}
            onChange={(e) => checkRows([row], e.target.checked)}
          />
        ) : null,
    });
  }
  const filterContent = (
    <div className={styles.filterPopover}>
      <div className={styles.filterField}>
        <span className={styles.filterFieldLabel}>{t('SourceStream.protocol')}</span>
        <Select
          size="small"
          style={{ width: '100%' }}
          aria-label={t('SourceStream.protocol')}
          value={protocolFilter}
          onChange={setProtocolFilter}
          options={[
            { value: 'all', label: t('FlowTagTable.allProtocols') },
            ...protocols.map((p) => ({ value: p, label: p })),
          ]}
        />
      </div>
      <div className={styles.filterField}>
        <span className={styles.filterFieldLabel}>{t('FlowTagTable.colStream')}</span>
        <Select
          size="small"
          style={{ width: '100%' }}
          aria-label={t('FlowTagTable.colStream')}
          value={streamFilter}
          showSearch
          optionFilterProp="label"
          popupMatchSelectWidth={360}
          styles={{ popup: { root: { maxWidth: 'calc(100vw - 24px)' } } }}
          onChange={(value) => {
            setStreamFilter(value);
            setPage(1);
          }}
          options={streamOptions}
        />
      </div>
      <div className={styles.filterField}>
        <span className={styles.filterFieldLabel}>{t('FlowTagTable.state')}</span>
        <Select
          size="small"
          style={{ width: '100%' }}
          aria-label={t('FlowTagTable.state')}
          value={stateFilter}
          onChange={setStateFilter}
          options={[
            { value: 'all', label: t('FlowTagTable.allStates') },
            {
              value: 'healthy',
              label: (
                <span className={styles.statusOptionLabel}>
                  <i className={styles.qualityDot} data-tone="good" aria-hidden="true" />
                  <span>{t('FlowTagTable.state.healthy')}</span>
                </span>
              ),
            },
            {
              value: 'issue',
              label: (
                <span className={styles.statusOptionLabel}>
                  <i className={styles.qualityDot} data-tone="bad" aria-hidden="true" />
                  <span>{t('FlowTagTable.state.issue')}</span>
                </span>
              ),
            },
            {
              value: 'warning',
              label: (
                <span className={styles.statusOptionLabel}>
                  <i className={styles.qualityDot} data-tone="warn" aria-hidden="true" />
                  <span>{t('FlowTagTable.state.warning')}</span>
                </span>
              ),
            },
            {
              value: 'disabled',
              label: (
                <span className={styles.statusOptionLabel}>
                  <i className={styles.qualityDot} data-tone="muted" aria-hidden="true" />
                  <span>{t('FlowTagTable.state.disabled')}</span>
                </span>
              ),
            },
            {
              value: 'draft',
              label: (
                <span className={styles.statusOptionLabel}>
                  <i className={styles.qualityDot} data-tone="muted" aria-hidden="true" />
                  <span>{t('FlowTagTable.state.draft')}</span>
                </span>
              ),
            },
          ]}
        />
      </div>
      <label className={styles.filterSwitchRow}>
        <span>{t('FlowTagTable.writableOnly')}</span>
        <Switch size="small" checked={writableOnly} onChange={setWritableOnly} />
      </label>
      {activeFilterCount > 0 && (
        <div className={styles.filterPopoverFooter}>
          <ComButton size="small" type="link" onClick={resetFilters}>
            {t('common.reset')}
          </ComButton>
        </div>
      )}
    </div>
  );

  return (
    <div className={styles.tagTableWorkspace}>
      <ConnectHeaderActions>
        {refreshedTimeLabel && (
          <span className={styles.headerMeta}>{t('FlowTagTable.lastRefreshed', { time: refreshedTimeLabel })}</span>
        )}
        <ComButton
          icon={<RefreshCw size={14} className={refreshing ? styles.spinIcon : undefined} />}
          disabled={refreshing}
          onClick={onRefresh}
        >
          {t('common.refresh')}
        </ComButton>
        <ComButton icon={<Download size={14} />} disabled={!filtered.length} onClick={handleExport}>
          {t('TagTable.exportCsv')}
        </ComButton>
      </ConnectHeaderActions>

      <div className={styles.tagTableToolbar}>
        <div className={styles.tagFilterGroup}>
          <TagTableControls
            filterContent={filterContent}
            activeFilterCount={activeFilterCount}
            columns={optionalColumns.map((key) => ({ key, visible: visibleCols[key], label: columnLabels[key] }))}
            toggleCol={toggleCol}
            isNonDefaultCols={isNonDefaultCols}
            canResetColumns={isNonDefaultCols || hasCustomWidths}
            resetColumns={resetColumns}
          />
          {!!selectedRows.length && (
            <>
              <ComButton icon={<Bell size={14} />} onClick={() => setEditing(selectedRows)}>
                {t('FlowTagTable.setLimits', { count: selectedRows.length })}
              </ComButton>
              {checked === pageTags.length &&
                !!checked &&
                filtered.some((row) => eligible(row) && !selected.has(row.key)) && (
                  <ComButton type="link" onClick={() => checkRows(filtered.filter(eligible), true)}>
                    {t('FlowTagTable.selectFiltered')}
                  </ComButton>
                )}
              <ComButton type="link" onClick={() => setSelected(new Set())}>
                {t('common.clear')}
              </ComButton>
            </>
          )}
          {issueCount > 0 && (
            <button
              type="button"
              className={styles.issueQuickBtn}
              data-active={stateFilter === 'issue'}
              onClick={() => setStateFilter((cur) => (cur === 'issue' ? 'all' : 'issue'))}
            >
              <i className={styles.qualityDot} data-tone="bad" aria-hidden="true" />
              <span>{t('FlowTagTable.issuesPill', { count: issueCount })}</span>
            </button>
          )}
          {protocolFilter !== 'all' && (
            <Tag closable className={styles.activeFilterTag} onClose={() => setProtocolFilter('all')}>
              {protocolFilter}
            </Tag>
          )}
          {streamFilter !== 'all' && (
            <Tag closable className={styles.activeFilterTag} onClose={() => setStreamFilter('all')}>
              {streamFilter === 'unlinked'
                ? t('FlowTagTable.noLinkedStream')
                : (streamById.get(streamFilter)?.name ?? `#${streamFilter}`)}
            </Tag>
          )}
          {stateFilter !== 'all' && (
            <Tag closable className={styles.activeFilterTag} onClose={() => setStateFilter('all')}>
              {t(`FlowTagTable.state.${stateFilter}`)}
            </Tag>
          )}
          {writableOnly && (
            <Tag closable className={styles.activeFilterTag} onClose={() => setWritableOnly(false)}>
              {t('FlowTagTable.writableOnly')}
            </Tag>
          )}
          {activeFilterCount > 1 && (
            <ComButton size="small" type="link" onClick={resetFilters}>
              {t('common.clear')}
            </ComButton>
          )}
        </div>
        {externalSearch === undefined && (
          <TagTableSearch label={t('FlowTagTable.searchPlaceholder')} value={localSearch} onChange={setLocalSearch} />
        )}
      </div>

      {canSetLimits && editing && (
        <TagLimitDrawer
          data={data}
          rows={editing}
          onClose={() => setEditing(undefined)}
          onSaved={() => {
            alarms.refresh();
            setSelected(new Set());
          }}
        />
      )}
      <TagTableFrame
        label={t('NamespaceView.tagTableView')}
        page={safePage}
        pageSize={pageSize}
        total={filtered.length}
        summary={t('FlowTagTable.summary', { total: filtered.length, writable: writableCount })}
        onPageChange={(nextPage, nextSize) => {
          setPage(nextSize !== pageSize ? 1 : nextPage);
          setPageSize(nextSize);
        }}
      >
        <div className={styles.tagTableScroll}>
          {filtered.length === 0 ? (
            <div className={styles.tagTableEmpty}>
              {loadingWorkspace ? (
                <Spin />
              ) : (
                <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={t('FlowTagTable.empty')} />
              )}
            </div>
          ) : (
            <TagTable
              rows={pagedRows}
              rowKey={(row) => row.key}
              columns={columns}
              width={tableWidth}
              onResetWidths={resetColWidths}
            />
          )}
        </div>
      </TagTableFrame>

      {execTarget && (
        <ProgramExecutionModal
          mode="invoke"
          stream={execTarget.stream}
          document={execTarget.document}
          manifest={execTarget.stream.manifest}
          focusResourceRef={execTarget.focusResourceRef}
          onClose={() => {
            setExecTarget(undefined);
            void loadValues(pagedRows);
          }}
        />
      )}

      <QuickTagWriteModal row={quickWriteRow} onClose={() => setQuickWriteRow(undefined)} onCompleted={onRefresh} />

      {inspected?.latestPayload && allRows.some((row) => row.key === inspected.key) && (
        <MqttPayloadDrawer
          topic={inspected.address}
          raw={inspected.latestPayload}
          onClose={() => setInspected(undefined)}
        />
      )}

      <TagHistoryDrawer
        key={historyTarget?.row.key ?? 'closed'}
        row={historyTarget?.row}
        recordId={historyTarget?.recordId}
        onClose={() => setHistoryTarget(undefined)}
      />
    </div>
  );
};

export default FlowTagTableView;

import { hasRuntimeID, type RuntimeInt64, compareRuntimeInt64 } from '../../../../apis/core-api/runtime-int64.ts';
import { useSourceStreamApi, useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { permitsStream } from '@/apis/core-api/engineer-site-access';
import { useEffect, useLayoutEffect, useRef, useState, type FC } from 'react';
import { Alert, App, Dropdown, Input, Select, Switch, Tooltip } from 'antd';
import { Add, Close, Filter, Play, Renew, TrashCan } from '@carbon/icons-react';
import dayjs from 'dayjs';
import {
  isProgramDocument,
  type Stream,
  type StreamFilter,
  type StreamRecentRun,
  type StreamRecentSummary,
} from '@/apis/core-api/source-stream';
import type { FleetResourceLifecycle } from '@/apis/core-api/fleet-native-sources';
import { metadataPage } from '@/apis/core-api/uns-v2';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { ButtonPermission } from '@/common-types/button-permission';
import { hasPermission } from '@/utils/auth';
import { formatTimestamp } from '@/utils/format';
import { useBaseStore } from '@/stores/base';
import ComButton from '@/components/com-button';
import { openConfirmModal } from '@/components/confirm-modal';
import { canReadUnsMetadata } from '../../metadata-permission';
import ConnectList from './ConnectList';
import RegistryBulkActions, { useRegistrySelection } from './RegistryBulkActions';
import { streamLifecycleActions } from './registry-lifecycle';
import { type RegistrySort } from './registry-sort';
import { ConnectHeaderActions } from './ConnectHeaderActions';
import ProgramExecutionModal from './ProgramExecutionModal';
import { usePagination, useTranslate } from '@/hooks';
import { type IntegrationTarget, useIntegrationRoute, useRegistryRevision } from './IntegrationTabs';
import {
  resolveStreamFlow,
  streamAttentionState,
  streamHasRunnableEntry,
  streamHasSampleEntry,
  streamVersionLabel,
} from './stream-registry-view';
import styles from './registry.module.scss';
import streamStyles from './stream-registry.module.scss';

const BATCH_SIZE = 200;
const MAX_VISIBLE_FAILURES = 2;

async function readAllMatchingStreams(
  fetchPage: (page: number, size: number) => Promise<{ list: Stream[]; total: number; failed24hTotal?: number }>
) {
  const first = await fetchPage(1, BATCH_SIZE);
  const rows = new Map(first.list.map((row) => [row.id, row]));
  for (let next = 2; (next - 1) * BATCH_SIZE < first.total; next++) {
    const batch = await fetchPage(next, BATCH_SIZE);
    for (const row of batch.list) rows.set(row.id, row);
    if (batch.list.length < BATCH_SIZE) break;
  }
  return {
    list: [...rows.values()],
    total: first.total,
    failed24hTotal: first.failed24hTotal,
  };
}

function failureCount(stream: Stream) {
  const summary = stream.recentSummary;
  return (summary?.failedRuns24h ?? 0) + (summary?.acquisitionFailures24h ?? 0);
}

function acquisitionBlocked(stream: Stream) {
  return stream.executionState === 'source-unhealthy' || stream.executionState === 'source-watch-failed';
}

const countFormatter = new Intl.NumberFormat();

function RecentRunsMenu({
  summary,
  formatRun,
  onSelect,
}: {
  summary: StreamRecentSummary;
  formatRun: (run: StreamRecentRun) => string;
  onSelect: (run: StreamRecentRun) => void;
}) {
  const t = useTranslate();
  const trigger = useRef<HTMLButtonElement>(null);
  const [open, setOpen] = useState(false);
  return (
    <div
      className={streamStyles.runCell}
      onClick={(event) => event.stopPropagation()}
      onKeyDownCapture={(event) => {
        if (event.key === 'Escape' && open) {
          event.preventDefault();
          event.stopPropagation();
          setOpen(false);
          trigger.current?.focus();
        }
      }}
    >
      <Dropdown
        open={open}
        onOpenChange={setOpen}
        trigger={['click']}
        autoFocus
        menu={{
          items: summary.recentRuns.map((run, index) => ({
            key: String(index),
            label: formatRun(run),
            onClick: () => {
              setOpen(false);
              onSelect(run);
            },
          })),
        }}
      >
        <button
          ref={trigger}
          type="button"
          className={streamStyles.runTrigger}
          aria-haspopup="menu"
          aria-expanded={open}
        >
          <span className={streamStyles.runStrip} aria-hidden="true">
            {summary.recentRuns.map((run, index) => (
              <span key={run.runId || index} className={streamStyles.runBar} data-status={run.status}>
                {run.status === 'failed' && <Close size={10} />}
              </span>
            ))}
          </span>
          <span className={streamStyles.granularityTag}>
            {t(summary.granularity === 'minute' ? 'StreamRegistry.minuteCount' : 'StreamRegistry.runCount', {
              count: summary.recentRuns.length,
            })}
          </span>
        </button>
      </Dropdown>
    </div>
  );
}

type StreamRegistryProps = { embedded?: boolean; lifecycle?: FleetResourceLifecycle };

const StreamRegistryContent: FC<StreamRegistryProps> = ({ embedded = false, lifecycle }) => {
  const sourceStreamApi = useSourceStreamApi();
  const { readOnly: remoteReadOnly, nodeId, engineerSite } = useSourceStreamScope();
  const t = useTranslate();
  const { modal, message } = App.useApp();
  const { changed } = useRegistryRevision();
  const { go, topicId } = useIntegrationRoute();
  const user = useBaseStore((state) => state.currentUserInfo);
  const authEnable = useBaseStore((state) => state.systemInfo?.authEnable);
  const sourceAllowed = hasPermission(ButtonPermission['uns.sources']);
  const metadataAllowed = canReadUnsMetadata(user, authEnable);

  const [sort, setSort] = useState<RegistrySort>();
  const [failed, setFailed] = useState(false);
  const [onlyFailed, setOnlyFailed] = useState(false);
  const [busyId, setBusyId] = useState<RuntimeInt64>();
  const [invokeTarget, setInvokeTarget] = useState<Stream>();
  const [filters, setFilters] = useState<Pick<StreamFilter, 'search' | 'status'>>({});
  const [counts, setCounts] = useState<{ all: number; failed24h: number; supported: boolean }>({
    all: 0,
    failed24h: 0,
    supported: true,
  });
  const [sourceNames, setSourceNames] = useState<Record<string, string>>({});
  const [resourceNames, setResourceNames] = useState<Record<string, string>>({});
  const refreshSeq = useRef(0);
  const executionLookup = useRef<AbortController>();

  useEffect(() => () => executionLookup.current?.abort(), [sourceStreamApi, nodeId]);

  useEffect(() => {
    const controller = new AbortController();
    if (sourceAllowed) {
      sourceStreamApi
        .sources({ page: 1, size: 200 }, controller.signal)
        .then((page) => {
          if (controller.signal.aborted) return;
          const next: Record<string, string> = {};
          for (const source of page.list) next[String(source.id)] = source.name;
          setSourceNames(next);
        })
        .catch(() => {});
    }
    if (metadataAllowed && !nodeId) {
      metadataPage<UnsMetadata>(['collection', 'topic'], { page: 1, size: 200 }, controller.signal)
        .then((page) => {
          if (controller.signal.aborted) return;
          const next: Record<string, string> = {};
          for (const row of page.list) {
            if (row.data?.name) next[row.id] = row.data.name;
          }
          setResourceNames(next);
        })
        .catch(() => {});
    }
    return () => controller.abort();
  }, [sourceStreamApi, sourceAllowed, metadataAllowed, nodeId]);

  const { data, loading, pagination, setSearchParams, refreshRequest } = usePagination<Stream>({
    fetchApi: async (
      {
        pageNo,
        pageSize,
        sort: order,
        onlyFailed: failedOnly,
        ...filter
      }: StreamFilter & { pageNo: number; pageSize: number; sort?: RegistrySort; onlyFailed?: boolean },
      { signal }: { signal: AbortSignal }
    ) => {
      const fetchPage = (page: number, size: number) =>
        sourceStreamApi.streams({ ...filter, topicId: topicId || undefined, page, size }, signal);
      try {
        if (!failedOnly && !order) {
          const result = await fetchPage(pageNo, pageSize);
          if (!signal.aborted) {
            setFailed(false);
            const supported =
              result.failed24hTotal !== undefined || result.list.some((row) => row.recentSummary !== undefined);
            const failedCount = result.failed24hTotal ?? result.list.filter((row) => failureCount(row) > 0).length;
            setCounts({ all: result.total, failed24h: failedCount, supported });
          }
          return { data: result.list, total: result.total, pageNo };
        }

        const all = await readAllMatchingStreams(fetchPage);
        const supported = all.failed24hTotal !== undefined || all.list.some((row) => row.recentSummary !== undefined);
        const failedRows = all.list.filter((row) => failureCount(row) > 0);
        const failedCount = all.failed24hTotal ?? failedRows.length;
        const ordered = failedOnly ? failedRows : [...all.list];

        if (order) {
          const collator = new Intl.Collator(undefined, { numeric: true });
          ordered.sort((a, b) => {
            const comparison =
              order.key === 'failures24h' ? failureCount(a) - failureCount(b) : collator.compare(a.name, b.name);
            return (order.desc ? -comparison : comparison) || compareRuntimeInt64(a.id, b.id);
          });
        }

        if (!signal.aborted) {
          setFailed(false);
          setCounts({ all: all.total, failed24h: failedCount, supported });
        }
        return {
          data: ordered.slice((pageNo - 1) * pageSize, pageNo * pageSize),
          total: ordered.length,
          pageNo,
        };
      } catch (error) {
        if (!signal.aborted) setFailed(true);
        throw error;
      }
    },
  });

  const rows = failed ? [] : data;
  const selection = useRegistrySelection(rows, loading || busyId !== undefined);
  const canManage = !remoteReadOnly && hasPermission(ButtonPermission['uns.streamManage']);
  const canDeploy = !remoteReadOnly && hasPermission(ButtonPermission['uns.streamDeploy']);
  const canExecute = !remoteReadOnly && hasPermission(ButtonPermission['uns.streamExecute']);
  const bulkActions =
    !engineerSite && lifecycle && canManage && canDeploy ? streamLifecycleActions(lifecycle) : undefined;

  const filterList = (patch: Pick<StreamFilter, 'search' | 'status'>) => {
    selection.clear();
    setFilters((previous) => ({ ...previous, ...patch }));
    setSearchParams(patch, false);
  };

  const toggleFailedFilter = (next: boolean) => {
    if (next === onlyFailed) return;
    selection.clear();
    setOnlyFailed(next);
    setSearchParams({ onlyFailed: next }, false);
  };

  const openStream = (
    stream: Stream,
    tab?: string,
    focus?: Pick<IntegrationTarget, 'runId' | 'runScope' | 'runBucket' | 'runVersion'>
  ) =>
    go({
      view: 'stream',
      streamId: stream.id,
      topicId: topicId || undefined,
      tab,
      ...focus,
    });

  const executionScope = useRef({ sourceStreamApi, canManage, canExecute, remoteReadOnly, engineerSite, openStream });
  useLayoutEffect(() => {
    executionScope.current = { sourceStreamApi, canManage, canExecute, remoteReadOnly, engineerSite, openStream };
  });

  const openExecution = async (summary: Stream) => {
    if (busyId !== undefined) return;
    executionLookup.current?.abort();
    const controller = new AbortController();
    executionLookup.current = controller;
    setBusyId(summary.id);
    try {
      // 列表摘要不含脚本和入口；仅操作时从原 scope 读取完整对象。
      const stream =
        summary.document && summary.manifest
          ? summary
          : await sourceStreamApi.stream(summary.id, { signal: controller.signal, _noMessage: true });
      const current = executionScope.current;
      if (controller.signal.aborted || current.sourceStreamApi !== sourceStreamApi) return;
      if (stream.id !== summary.id) throw new Error('Unexpected Stream identity');
      const canRun = current.engineerSite
        ? !current.remoteReadOnly && permitsStream(current.engineerSite, 'execute', stream.id)
        : current.canExecute;
      const runnable = streamHasRunnableEntry(stream);
      const canSample = !current.engineerSite && current.canManage && streamHasSampleEntry(stream);
      if (
        stream.model === 'program' &&
        isProgramDocument(stream.document) &&
        !stream.pendingVersion &&
        ((runnable && canRun && stream.status === 'enabled' && stream.executionState === 'ready') ||
          (!runnable && canSample))
      ) {
        setInvokeTarget(stream);
      } else {
        current.openStream(stream);
      }
    } catch {
      if (!controller.signal.aborted && executionScope.current.sourceStreamApi === sourceStreamApi)
        message.error(t('SourceStream.loadFailed'));
    } finally {
      if (executionLookup.current === controller) {
        executionLookup.current = undefined;
        setBusyId(undefined);
      }
    }
  };

  const runMode = (stream: Stream) => {
    const entries = (stream.manifest ?? stream.draftManifest)?.entries;
    if (entries?.length) return [...new Set(entries.map(({ kind }) => t(`StreamRegistry.mode.${kind}`)))].join(' · ');
    if (stream.executionMode)
      return t(`Workflow.runMode.${stream.executionMode === 'mqtt-subscription' ? 'source-event' : 'request'}`);
    return '—';
  };

  const runRowMutation = async (stream: Stream, action: () => Promise<void>, refreshCounts = false) => {
    setBusyId(stream.id);
    try {
      await action();
      refreshSeq.current += 1;
      refreshRequest();
      if (refreshCounts) changed();
    } catch {
      // API adapter reports errors.
    } finally {
      setBusyId(undefined);
    }
  };

  const handleToggleEnabled = (stream: Stream, nextChecked: boolean) => {
    if (nextChecked) {
      const isDraft = !hasRuntimeID(stream.activeVersion);
      openConfirmModal(modal, {
        title: t(isDraft ? 'SourceStream.publish' : 'StreamRegistry.enableStream'),
        content: t(isDraft ? 'SourceStream.deployHint' : 'StreamRegistry.enableHint'),
        okText: t('common.confirm'),
        cancelText: t('common.cancel'),
        onOk: () =>
          runRowMutation(stream, async () => {
            const result = isDraft
              ? await sourceStreamApi.deploy(stream.id, stream.revision, 0)
              : await sourceStreamApi.rollback(stream.id, stream.activeVersion, stream.revision, 0);
            message.info(t(result.pendingVersion ? 'SourceStream.deployPending' : 'SourceStream.deployed'));
          }),
      });
      return;
    }

    openConfirmModal(modal, {
      title: t('SourceStream.disableStream'),
      content: t('SourceStream.disableHint'),
      okText: t('common.confirm'),
      cancelText: t('common.cancel'),
      onOk: () =>
        runRowMutation(stream, async () => {
          await sourceStreamApi.disable(stream.id, {
            expectedRevision: stream.revision,
            expectedActiveVersion: stream.activeVersion,
          });
        }),
    });
  };

  const handleDelete = (stream: Stream) => {
    openConfirmModal(modal, {
      title: t('SourceStream.deleteStream'),
      content: t('SourceStream.deleteStreamHint'),
      danger: true,
      okText: t('common.delete'),
      cancelText: t('common.cancel'),
      onOk: () =>
        runRowMutation(
          stream,
          async () => {
            await sourceStreamApi.deleteStream(stream.id, { expectedRevision: stream.revision });
          },
          true
        ),
    });
  };

  const runStatusLabel = (status: string) => {
    if (status === 'succeeded') return t('SourceStream.status.succeeded');
    if (status === 'failed') return t('SourceStream.status.failed');
    if (status === 'unknown') return t('SourceStream.status.result-unknown');
    if (status === 'dropped') return t('SourceStream.status.dropped');
    if (status === 'pending') return t('SourceStream.status.processing');
    return status;
  };

  const formatBarTooltip = (run: StreamRecentRun, granularity?: 'minute' | 'run') => {
    if (granularity === 'minute') {
      const minuteLabel = dayjs(run.at).format('MM-DD HH:mm');
      const parts = [minuteLabel, t('StreamRegistry.byMinute')];
      if (run.succeeded) parts.push(`${t('SourceStream.status.succeeded')} ${countFormatter.format(run.succeeded)}`);
      if (run.failed) parts.push(`${t('SourceStream.status.failed')} ${countFormatter.format(run.failed)}`);
      if (run.unknown) parts.push(`${t('SourceStream.status.result-unknown')} ${countFormatter.format(run.unknown)}`);
      if (parts.length === 2) parts.push(runStatusLabel(run.status));
      return parts.join(' · ');
    }
    return `${runStatusLabel(run.status)} · ${formatTimestamp(run.at)}`;
  };

  const invokeDoc =
    invokeTarget?.activeDocument && isProgramDocument(invokeTarget.activeDocument)
      ? invokeTarget.activeDocument
      : invokeTarget && isProgramDocument(invokeTarget.document)
        ? invokeTarget.document
        : undefined;

  return (
    <section className={`${styles.registry} ${embedded ? styles.embedded : ''}`}>
      <div className={styles.toolbar}>
        <div className={streamStyles.filterGroup} role="tablist" aria-label={t('SourceStream.stream')}>
          <button
            type="button"
            role="tab"
            aria-selected={!onlyFailed}
            data-active={!onlyFailed}
            className={streamStyles.filterPill}
            onClick={() => toggleFailedFilter(false)}
          >
            <span>{t('StreamRegistry.filterAll')}</span>
            <span className={streamStyles.pillCount}>{countFormatter.format(counts.all)}</span>
          </button>
          {counts.supported && (
            <button
              type="button"
              role="tab"
              aria-selected={onlyFailed}
              data-active={onlyFailed}
              className={streamStyles.filterPill}
              onClick={() => toggleFailedFilter(true)}
            >
              <Filter size={14} />
              <span>{t('StreamRegistry.filterFailed24h')}</span>
              <span className={streamStyles.pillCount} data-alert={counts.failed24h > 0}>
                {countFormatter.format(counts.failed24h)}
              </span>
            </button>
          )}
        </div>

        <Select
          allowClear
          className={styles.filter}
          placeholder={t('SourceStream.status')}
          aria-label={t('SourceStream.status')}
          onChange={(status) => filterList({ status })}
          options={['draft', 'enabled', 'disabled'].map((value) => ({
            value,
            label: t(`SourceStream.status.${value}`),
          }))}
        />

        <Input.Search
          allowClear
          placeholder={t('StreamRegistry.search')}
          aria-label={t('StreamRegistry.search')}
          onSearch={(search) => filterList({ search })}
        />

        <ConnectHeaderActions embedded={embedded}>
          <div className={styles.actions}>
            <ComButton icon={<Renew />} aria-label={t('SourceStream.refresh')} onClick={() => refreshRequest()} />
            {!remoteReadOnly && (!engineerSite || permitsStream(engineerSite, 'edit')) && (
              <ComButton
                auth={engineerSite ? undefined : ButtonPermission['uns.streamManage']}
                type="primary"
                icon={<Add />}
                onClick={() => go({ view: 'stream', create: 'stream' })}
              >
                {t('SourceStream.addStream')}
              </ComButton>
            )}
          </div>
        </ConnectHeaderActions>
      </div>

      {failed && <Alert type="error" showIcon message={t('SourceStream.loadFailed')} />}
      {bulkActions && (
        <RegistryBulkActions
          actions={bulkActions}
          selected={selection.selected}
          disabled={selection.checkboxes.disabled}
          onClear={selection.clear}
          onRefresh={refreshRequest}
        />
      )}

      <ConnectList
        rows={rows}
        loading={loading}
        pagination={{
          ...pagination,
          onChange: (page, size) => {
            selection.clear();
            pagination.onChange({ page, pageSize: size });
          },
        }}
        selection={bulkActions ? selection.checkboxes : undefined}
        sort={sort}
        onSort={(next) => {
          selection.clear();
          setSort(next);
          setSearchParams({ sort: next }, false);
        }}
        onOpen={openStream}
        empty={t(
          onlyFailed
            ? 'StreamRegistry.emptyFailed24h'
            : filters.search || filters.status || topicId
              ? 'common.noData'
              : 'StreamRegistry.empty'
        )}
        columns={[
          {
            title: t('StreamRegistry.nameVersion'),
            dataIndex: 'name',
            track: 'minmax(200px, 1.55fr)',
            render: (name: string, stream: Stream) => {
              const version = streamVersionLabel(stream);
              const attention = acquisitionBlocked(stream) ? undefined : streamAttentionState(stream);
              const flow = resolveStreamFlow(stream, sourceNames, resourceNames);
              const subtitle = flow?.text || runMode(stream);
              return (
                <div className={streamStyles.nameCell}>
                  <div className={streamStyles.nameLine}>
                    <button
                      type="button"
                      className={streamStyles.nameLink}
                      title={name}
                      onClick={(event) => {
                        event.stopPropagation();
                        openStream(stream);
                      }}
                    >
                      {name}
                    </button>
                    {version && <span className={streamStyles.versionTag}>{version}</span>}
                    {attention && (
                      <Tooltip title={t(attention.labelKey)}>
                        <span className={streamStyles.attentionTag} data-tone={attention.tone}>
                          {t(attention.labelKey)}
                        </span>
                      </Tooltip>
                    )}
                  </div>
                  <div className={streamStyles.flowLine} title={flow?.tooltip || subtitle}>
                    {subtitle}
                  </div>
                </div>
              );
            },
          },
          {
            title: t('StreamRegistry.recentRuns'),
            key: 'recentRuns',
            sortable: false,
            track: 'minmax(164px, 1.35fr)',
            render: (_: unknown, stream: Stream) => {
              const summary = stream.recentSummary;
              if (!summary) return <span className={streamStyles.emptyRuns}>—</span>;
              if (!summary.recentRuns.length) {
                return <span className={streamStyles.emptyRuns}>{t('StreamRegistry.noRuns24h')}</span>;
              }
              return (
                <RecentRunsMenu
                  summary={summary}
                  formatRun={(run) => formatBarTooltip(run, summary.granularity)}
                  onSelect={(run) =>
                    openStream(
                      stream,
                      'runs',
                      summary.granularity === 'minute' && summary.windowEndBucket
                        ? { runScope: 'minute', runBucket: run.at, runVersion: String(stream.activeVersion) }
                        : { runId: run.runId }
                    )
                  }
                />
              );
            },
          },
          {
            title: t('StreamRegistry.failures24h'),
            key: 'failures24h',
            align: 'right',
            track: '180px',
            render: (_: unknown, stream: Stream) => {
              const summary = stream.recentSummary;
              const attempts = summary?.acquisitionFailures24h ?? 0;
              const runs = summary?.failedRuns24h ?? 0;
              const blocked = acquisitionBlocked(stream);
              if (!attempts && !runs && !blocked) {
                return <span className={streamStyles.countMuted}>{summary ? '0' : '—'}</span>;
              }
              const failureTags = Object.entries(summary?.acquisitionFailuresByReason ?? {})
                .sort(([left, a], [right, b]) => b - a || left.localeCompare(right))
                .map(([reason, count]) => ({
                  key: 'acquisition-' + reason,
                  onClick: () => openStream(stream, 'runs'),
                  label: t('StreamRegistry.acquisition.' + reason, {}, reason) + ' · ' + countFormatter.format(count),
                }));
              if (failureTags.length === 0 && (attempts || blocked)) {
                failureTags.push({
                  key: 'summary',
                  onClick: () => openStream(stream, 'runs'),
                  label: attempts
                    ? t('SourceStream.diag.acquisitionFailures') + ' · ' + countFormatter.format(attempts)
                    : t('SourceStream.execution.' + stream.executionState),
                });
              }
              if (runs > 0) {
                failureTags.push({
                  key: 'runs',
                  label: t('StreamRegistry.runFailure') + ' · ' + countFormatter.format(runs),
                  onClick: () =>
                    openStream(
                      stream,
                      'runs',
                      summary?.windowEndBucket
                        ? {
                            runScope: 'failures24h',
                            runVersion: String(stream.activeVersion),
                            runBucket: summary.windowEndBucket,
                          }
                        : undefined
                    ),
                });
              }
              const overflow = failureTags.length - MAX_VISIBLE_FAILURES;
              return (
                <div className={streamStyles.failureTags} onClick={(event) => event.stopPropagation()}>
                  {failureTags.slice(0, MAX_VISIBLE_FAILURES).map(({ key, label, onClick }, index) => (
                    <div key={key} className={streamStyles.failureLine}>
                      <button type="button" className={streamStyles.attentionTag} data-tone="error" onClick={onClick}>
                        <span>{label}</span>
                      </button>
                      {overflow > 0 && index === MAX_VISIBLE_FAILURES - 1 && (
                        <Dropdown trigger={['click']} autoFocus menu={{ items: failureTags }}>
                          <button
                            type="button"
                            className={streamStyles.attentionTag}
                            data-tone="muted"
                            aria-label={t('SourceStream.diag.allIssues') + ' (+' + overflow + ')'}
                            aria-haspopup="menu"
                          >
                            +{overflow}
                          </button>
                        </Dropdown>
                      )}
                    </div>
                  ))}
                </div>
              );
            },
          },
          {
            title: t('common.operation'),
            key: 'actions',
            align: 'right',
            sortable: false,
            track: '144px',
            render: (_: unknown, stream: Stream) => {
              const legacy = stream.model !== 'program' || (!!stream.document && !isProgramDocument(stream.document));
              const isEnabled = stream.status === 'enabled';
              const isPending = Boolean(stream.pendingVersion && hasRuntimeID(stream.pendingVersion));
              const isRowBusy = busyId === stream.id;
              const anyBusy = busyId !== undefined;
              const canToggle =
                !legacy &&
                !isPending &&
                (engineerSite
                  ? permitsStream(engineerSite, 'deploy', stream.id) && (isEnabled || !hasRuntimeID(stream.activeVersion))
                  : isEnabled
                    ? canManage
                    : canDeploy);
              const sampleOnly = !engineerSite && !streamHasRunnableEntry(stream) && streamHasSampleEntry(stream);
              const unknownEntries = !stream.manifest;
              const canResolveExecution =
                unknownEntries && !engineerSite && canManage && hasRuntimeID(stream.activeVersion) && !isPending;
              const canInvoke =
                !legacy &&
                !isPending &&
                (engineerSite ? permitsStream(engineerSite, 'execute', stream.id) : canExecute) &&
                isEnabled &&
                stream.executionState === 'ready' &&
                (streamHasRunnableEntry(stream) || unknownEntries) &&
                !anyBusy;
              const canDelete = !engineerSite && !legacy && canManage && !anyBusy;
              const runLabel = t(sampleOnly ? 'SourceStream.testWithSample' : 'StreamRegistry.run');
              const switchTooltip = isEnabled
                ? t('SourceStream.disableStream')
                : hasRuntimeID(stream.activeVersion)
                  ? t('StreamRegistry.enableStream')
                  : t('SourceStream.publish');

              return (
                <div className={streamStyles.rowActions} onClick={(event) => event.stopPropagation()}>
                  <Tooltip title={switchTooltip}>
                    <Switch
                      size="small"
                      className={streamStyles.statusSwitch}
                      checked={isEnabled}
                      loading={isRowBusy}
                      disabled={!canToggle || anyBusy}
                      aria-label={switchTooltip}
                      onChange={(checked) => handleToggleEnabled(stream, checked)}
                    />
                  </Tooltip>
                  <Tooltip title={runLabel}>
                    <ComButton
                      type="text"
                      size="small"
                      className={streamStyles.actionIconBtn}
                      icon={<Play size={16} />}
                      disabled={
                        sampleOnly
                          ? legacy || !canManage || anyBusy
                          : legacy || anyBusy || !(canInvoke || canResolveExecution)
                      }
                      aria-label={runLabel}
                      onClick={() => openExecution(stream)}
                    />
                  </Tooltip>
                  <Tooltip title={t('SourceStream.deleteStream')}>
                    <ComButton
                      type="text"
                      size="small"
                      className={`${streamStyles.actionIconBtn} ${streamStyles.deleteIconBtn}`}
                      icon={<TrashCan size={16} />}
                      disabled={!canDelete}
                      aria-label={t('SourceStream.deleteStream')}
                      onClick={() => handleDelete(stream)}
                    />
                  </Tooltip>
                </div>
              );
            },
          },
        ]}
      />

      <ProgramExecutionModal
        mode={invokeTarget ? (streamHasRunnableEntry(invokeTarget) ? 'invoke' : 'sample') : undefined}
        document={invokeDoc}
        stream={invokeTarget}
        manifest={invokeTarget?.manifest}
        onClose={() => {
          setInvokeTarget(undefined);
          refreshRequest();
        }}
      />
    </section>
  );
};

const StreamRegistry: FC<StreamRegistryProps> = (props) => {
  const { nodeId } = useSourceStreamScope();
  // 不同节点的列表、选择、计数和未完成的详情读取必须独立。
  return <StreamRegistryContent key={nodeId ?? 'local'} {...props} />;
};

export default StreamRegistry;

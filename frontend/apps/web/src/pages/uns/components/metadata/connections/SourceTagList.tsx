import { type RuntimeInt64, hasRuntimeID } from '../../../../../apis/core-api/runtime-int64.ts';
import { memo, useCallback, useDeferredValue, useEffect, useMemo, useRef, useState } from 'react';
import { Button, Input, Popover, Spin, Tooltip, Typography } from 'antd';
import { Close } from '@carbon/icons-react';
import { ArrowUpRight, GitBranch, RefreshCw, Table2 } from 'lucide-react';
import { v4 as uuid } from 'uuid';
import type { ConnectStream } from '@/apis/core-api/connect-workspace';
import { fleetMetadata } from '@/apis/core-api/fleet-metadata';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import { loadTagValues } from './load-tag-values';
import { observeMqttTagValues, type MqttTagRefresh } from './observe-mqtt-tag-values';
import { ButtonPermission } from '@/common-types/button-permission';
import { useTranslate } from '@/hooks';
import { hasPermission } from '@/utils/auth';
import { protocolSupportsLiveReadback } from '../../source-stream/protocol-adapters';
import type { WritebackSpec } from '../../source-stream/writeback-program';
import type { FlowTagRow } from './flow-tag-table';
import {
  extractInvokePayload,
  formatCompactTime,
  formatTagPrimaryLabel,
  formatTagValue,
  matchWritebackSnapshotToTags,
  type TagLiveValue,
  type WritebackSnapshotEntry,
} from './flow-tag-values';
import styles from './mqtt-topics.module.scss';

const ROW_HEIGHT = 28;
const TOOLBAR_HEIGHT = 36;
const OVERSCAN = 8;

function formatScaling(scale?: number, offset?: number): string | undefined {
  const hasScale = typeof scale === 'number' && scale !== 1;
  const hasOffset = typeof offset === 'number' && offset !== 0;
  if (!hasScale && !hasOffset) return undefined;
  const parts: string[] = [];
  if (hasScale) parts.push(`×${scale}`);
  if (hasOffset) parts.push(offset > 0 ? `+${offset}` : `${offset}`);
  return parts.join(' ');
}

function shortAddressPreview(tag: FlowTagRow, primary: string): string {
  const raw = tag.address || '';
  if (!raw) return '';
  const cleaned = raw.replace(/^ns=\d+;[sibg]=/i, '').trim();
  if (!cleaned || cleaned.toLowerCase() === primary.trim().toLowerCase()) return '';
  return cleaned.length > 18 ? `…${cleaned.slice(-17)}` : cleaned;
}

function TagPreviewCard({
  tag,
  live,
  loading,
  onRefresh,
  onOpenStream,
  onRevealCollection,
  onOpenAllTags,
  onClose,
}: {
  tag: FlowTagRow;
  live?: TagLiveValue;
  loading: boolean;
  onRefresh: () => void;
  onOpenStream?: (streamId: RuntimeInt64) => void;
  onRevealCollection?: (collectionId: string) => void;
  onOpenAllTags?: () => void;
  onClose: () => void;
}) {
  const t = useTranslate();
  const { primary, secondaryCode } = formatTagPrimaryLabel(tag);
  const scaling = formatScaling(tag.scale, tag.offset);
  const unit = live?.unit || tag.unit;
  const hasValue = live !== undefined && live.value !== undefined && live.value !== null;
  const formattedVal = hasValue ? formatTagValue(live.value, 64) : undefined;
  const isNumericVal = hasValue && (typeof live.value === 'number' || typeof live.value === 'boolean');

  return (
    <div className={styles.card}>
      <header>
        <h3>
          <strong>{primary}</strong>
          {secondaryCode && <code className={styles['tag-code-chip']}>{secondaryCode}</code>}
        </h3>
        {tag.address && (
          <Typography.Text copyable={{ text: tag.address, tooltips: [tag.address, t('common.copySuccess')] }} />
        )}
        <Button
          type="text"
          size="small"
          icon={<Close size={14} />}
          aria-label={t('UnsTopics.closeTopic')}
          onClick={onClose}
        />
      </header>

      <section className={styles.payload}>
        <header>
          <span className={styles['value-header-left']}>
            {t('FlowTagTable.colValue')}
            {live?.quality && (
              <span className={styles['quality-pill']} data-tone={live.tone}>
                <i className={styles['tag-dot']} data-tone={live.tone} aria-hidden="true" />
                {live.quality}
              </span>
            )}
          </span>
          <span className={styles['value-header-right']}>
            {live?.updatedAt ? <time>{formatCompactTime(live.updatedAt)}</time> : null}
            <Tooltip title={t('FlowTagTable.refreshRowTooltip')}>
              <Button
                type="text"
                size="small"
                className={styles['inline-icon-btn']}
                aria-label={t('FlowTagTable.refreshRowTooltip')}
                icon={<RefreshCw size={12} className={loading ? styles.spin : undefined} />}
                onClick={onRefresh}
              />
            </Tooltip>
          </span>
        </header>
        <div className={styles['payload-body']}>
          {loading && !hasValue ? (
            <Spin size="small" />
          ) : hasValue ? (
            <div className={styles['tag-value-display']}>
              <span className={isNumericVal ? styles.numeric : styles['tag-value-text']}>{formattedVal}</span>
              {unit && <span className={styles['tag-value-unit']}>{unit}</span>}
            </div>
          ) : (
            <span className={styles['tag-value-empty']}>{t('FlowTagTable.noValueYet')}</span>
          )}
        </div>
        {live?.error && <p className={styles['tag-error-note']}>{live.error}</p>}
      </section>

      <dl className={styles['tag-card-meta']}>
        <div>
          <dt>{t('TagTable.colAddress')}</dt>
          <dd title={tag.address || tag.resourceRef}>
            <span className={styles['proto-badge']}>{tag.protocol}</span>
            <code>{tag.address || tag.resourceRef}</code>
          </dd>
        </div>
        <div>
          <dt>{t('TagTable.colType')}</dt>
          <dd>
            <span>{tag.dataType}</span>
            {scaling && <span className={styles['meta-muted']}>· {scaling}</span>}
            {tag.writable && <span className={styles['writable-badge']}>{t('Fieldbus.writable')}</span>}
          </dd>
        </div>
        {tag.streamId !== undefined && tag.streamName && (
          <div>
            <dt>{t('FlowTagTable.colStream')}</dt>
            <dd>
              <button
                type="button"
                className={styles['card-link']}
                onClick={() => {
                  onClose();
                  onOpenStream?.(tag.streamId!);
                }}
              >
                <GitBranch size={12} />
                <span>{tag.streamName}</span>
              </button>
              <span className={styles['state-pill']} data-state={tag.streamState}>
                {t(`FlowTagTable.state.${tag.streamState}`)}
              </span>
            </dd>
          </div>
        )}
        {tag.targetCollectionId && tag.targetTableName && (
          <div>
            <dt>{t('FlowTagTable.colTarget')}</dt>
            <dd>
              <button
                type="button"
                className={styles['card-link']}
                onClick={() => {
                  onClose();
                  onRevealCollection?.(tag.targetCollectionId!);
                }}
              >
                <Table2 size={12} />
                <span>{tag.targetTableName}</span>
              </button>
            </dd>
          </div>
        )}
      </dl>

      {onOpenAllTags && (
        <footer className={styles['tag-card-footer']}>
          <span className={styles['meta-muted']}>{t(`FlowTagTable.dir.${tag.direction}`)}</span>
          <button
            type="button"
            className={styles['card-all-tags']}
            onClick={() => {
              onClose();
              onOpenAllTags();
            }}
          >
            <span>{t('NamespaceView.tagTableView')}</span>
            <ArrowUpRight size={12} />
          </button>
        </footer>
      )}
    </div>
  );
}

export const SourceTagList = memo(function SourceTagList({
  tags,
  nodeId,
  streams,
  allowReadback = true,
  externalQuery,
  onHoverStream,
  onOpenStream,
  onRevealCollection,
  onOpenAllTags,
}: {
  tags: FlowTagRow[];
  nodeId?: string;
  streams: ConnectStream[];
  allowReadback?: boolean;
  externalQuery?: string;
  onHoverStream?: (streamId?: RuntimeInt64) => void;
  onOpenStream?: (streamId: RuntimeInt64) => void;
  onRevealCollection?: (collectionId: string) => void;
  onOpenAllTags?: () => void;
}) {
  const t = useTranslate();
  const { api: sourceStreamApi, dataAction: scopedDataAction } = useSourceStreamScope();
  const dataAction = useMemo(
    () => (nodeId ? fleetMetadata(nodeId, { quietDataReads: true }).dataAction : scopedDataAction),
    [nodeId, scopedDataAction]
  );
  const canExecute = allowReadback && hasPermission(ButtonPermission['uns.streamExecute']);
  const [query, setQuery] = useState('');
  const [valuesByKey, setValuesByKey] = useState<Record<string, TagLiveValue>>({});
  const [loading, setLoading] = useState(false);
  const [card, setCard] = useState<{ key: string; pinned: boolean; anchor: HTMLButtonElement }>();
  const [scrollTop, setScrollTop] = useState(0);
  const [viewportHeight, setViewportHeight] = useState(288);
  const scrollContainerRef = useRef<HTMLDivElement>(null);
  const timer = useRef<ReturnType<typeof setTimeout>>();
  const cardRef = useRef<HTMLDivElement>(null);
  const fetchGenRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);
  const fetchedKeysRef = useRef<Set<string>>(new Set());

  const streamById = useMemo(() => new Map(streams.map((s) => [s.id, s])), [streams]);

  const indexedTags = useMemo(
    () =>
      tags.map((tag) => ({
        tag,
        haystack: [tag.tagCode, tag.name, tag.address, tag.resourceRef, tag.streamName, tag.targetTableName]
          .filter(Boolean)
          .join(' ')
          .toLocaleLowerCase(),
      })),
    [tags]
  );

  const deferredQuery = useDeferredValue((query || externalQuery || '').trim().toLocaleLowerCase());
  const filtered = useMemo(() => {
    if (!deferredQuery) return tags;
    const out: FlowTagRow[] = [];
    for (const item of indexedTags) {
      if (item.haystack.includes(deferredQuery)) out.push(item.tag);
    }
    return out;
  }, [tags, indexedTags, deferredQuery]);

  // Observe container height for accurate virtualization window
  useEffect(() => {
    const el = scrollContainerRef.current;
    if (!el) return;
    const updateHeight = () => {
      if (el.clientHeight > 0) setViewportHeight(el.clientHeight);
    };
    updateHeight();
    const ro = new ResizeObserver(updateHeight);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  const totalHeight = filtered.length * ROW_HEIGHT;
  const maxScrollTop = Math.max(0, totalHeight - Math.max(ROW_HEIGHT, viewportHeight - TOOLBAR_HEIGHT));
  const clampedScrollTop = Math.min(scrollTop, maxScrollTop);
  const startIdx = Math.max(0, Math.floor(Math.max(0, clampedScrollTop - TOOLBAR_HEIGHT) / ROW_HEIGHT) - OVERSCAN);
  const visibleCount = Math.ceil(viewportHeight / ROW_HEIGHT) + OVERSCAN * 2;
  const endIdx = Math.min(filtered.length, startIdx + visibleCount);
  const visibleRows = useMemo(() => filtered.slice(startIdx, endIdx), [filtered, startIdx, endIdx]);

  const loadValues = useCallback(
    async (targetRows: FlowTagRow[], force = false, live?: MqttTagRefresh) => {
      if (live && abortRef.current) return;
      const pending = force ? targetRows : targetRows.filter((row) => !fetchedKeysRef.current.has(row.key));
      if (!pending.length) return;

      const byCollection = new Map<string, FlowTagRow[]>();
      for (const row of pending) {
        const collectionId = row.edgeCollectionId ?? row.targetCollectionId;
        if (!collectionId) continue;
        const list = byCollection.get(collectionId) ?? [];
        list.push(row);
        byCollection.set(collectionId, list);
      }

      const writebackStreamIds =
        canExecute && !live
          ? [
              ...new Set(
                pending
                  .filter((r) => !r.sampled || r.direction !== 'collect')
                  .map((r) => r.writebackStreamId ?? (r.direction === 'writeback' ? r.streamId : undefined))
                  .filter((id): id is number => typeof id === 'number')
              ),
            ]
          : [];
      if (!byCollection.size && !writebackStreamIds.length) return;

      const gen = ++fetchGenRef.current;
      abortRef.current?.abort();
      const controller = live?.controller ?? new AbortController();
      abortRef.current = controller;
      if (!live) setLoading(true);

      try {
        const recordTasks = [...byCollection.entries()].map(([cid, rows]) =>
          loadTagValues(cid, rows, controller.signal, dataAction, live?.samples)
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
          return matchWritebackSnapshotToTags(pending, stream.id, refMap, snapshot, Date.now());
        });

        const [recordResults, previewResults] = await Promise.all([
          Promise.allSettled(recordTasks),
          Promise.allSettled(previewTasks),
        ]);
        if (fetchGenRef.current !== gen || controller.signal.aborted) return;

        for (const row of pending) fetchedKeysRef.current.add(row.key);

        const merged: Record<string, TagLiveValue> = {};
        for (const res of recordResults) {
          if (res.status === 'fulfilled') Object.assign(merged, res.value);
        }
        for (const res of previewResults) {
          if (res.status === 'fulfilled') Object.assign(merged, res.value);
        }
        if (Object.keys(merged).length > 0) {
          setValuesByKey((prev) => ({ ...prev, ...merged }));
        }
      } finally {
        if (fetchGenRef.current === gen) {
          abortRef.current = null;
          if (!live && !controller.signal.aborted) setLoading(false);
        }
      }
    },
    [canExecute, dataAction, sourceStreamApi, streamById]
  );

  // Viewport-scoped debounced value loading (handles 10,000+ tags in O(visible rows))
  const visibleSignature = useMemo(() => visibleRows.map((r) => r.key).join('|'), [visibleRows]);

  useEffect(() => {
    if (!visibleRows.length) return;
    const hasUnfetched = visibleRows.some(
      (r) =>
        !fetchedKeysRef.current.has(r.key) &&
        (r.targetCollectionId || r.writebackStreamId || r.direction === 'writeback')
    );
    if (!hasUnfetched) return;
    const delay = fetchedKeysRef.current.size === 0 ? 0 : 120;
    const handle = window.setTimeout(() => {
      void loadValues(visibleRows, false);
    }, delay);
    return () => {
      window.clearTimeout(handle);
    };
  }, [visibleSignature, visibleRows, loadValues]);

  useEffect(
    () => observeMqttTagValues(visibleRows, (rows, live) => loadValues(rows, true, live)),
    [visibleRows, loadValues]
  );

  useEffect(() => () => abortRef.current?.abort(), []);

  const cardVisible = !!card && visibleRows.some((tag) => tag.key === card.key);
  const cancelHover = () => clearTimeout(timer.current);
  const closeCard = () => {
    cancelHover();
    setCard(undefined);
  };
  const leavePreview = () => {
    cancelHover();
    if (!card?.pinned) timer.current = setTimeout(() => setCard(undefined), 200);
  };

  useEffect(() => () => clearTimeout(timer.current), []);
  useEffect(() => {
    if (!cardVisible) return;
    const close = (event: PointerEvent) => {
      if (!cardRef.current?.contains(event.target as Node) && !card?.anchor.contains(event.target as Node)) {
        setCard(undefined);
      }
    };
    const escape = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        setCard(undefined);
        if (card?.pinned) card.anchor.focus();
      }
    };
    document.addEventListener('pointerdown', close);
    document.addEventListener('keydown', escape);
    return () => {
      document.removeEventListener('pointerdown', close);
      document.removeEventListener('keydown', escape);
    };
  }, [cardVisible, card]);

  const showSearch = tags.length > 5;
  const showMatchCount = deferredQuery.length > 0 && filtered.length !== tags.length;

  return (
    <div
      ref={scrollContainerRef}
      className={`${styles.tree} ${styles['source-tag-tree']}`}
      onScroll={(e) => {
        setScrollTop(e.currentTarget.scrollTop);
        if (card && !card.pinned) closeCard();
      }}
    >
      <div className={styles.toolbar}>
        {showSearch ? (
          <Input
            size="small"
            allowClear
            type="search"
            placeholder={t('TagTable.searchPlaceholder')}
            aria-label={t('TagTable.searchPlaceholder')}
            value={query}
            onChange={(e) => {
              setQuery(e.target.value);
              setScrollTop(0);
              if (scrollContainerRef.current) scrollContainerRef.current.scrollTop = 0;
              closeCard();
            }}
          />
        ) : (
          <span className={styles['toolbar-label']}>
            {t('FlowTagTable.colTag')} ({filtered.length.toLocaleString()})
          </span>
        )}
        {showMatchCount && (
          <span className={styles['toolbar-match-count']} title={`${filtered.length} / ${tags.length}`}>
            {filtered.length.toLocaleString()}
          </span>
        )}
        <Tooltip title={t('FlowTagTable.refreshValues')}>
          <Button
            type="text"
            size="small"
            icon={<RefreshCw size={12} className={loading ? styles.spin : undefined} />}
            aria-label={t('FlowTagTable.refreshValues')}
            onClick={() => void loadValues(visibleRows, true)}
          />
        </Tooltip>
      </div>

      {!filtered.length ? (
        <p role="status">{t('UnsTopics.noMatchingTopics')}</p>
      ) : (
        <div className={styles['virtual-track']} style={{ height: totalHeight }}>
          <div className={styles['virtual-window']} style={{ transform: `translateY(${startIdx * ROW_HEIGHT}px)` }}>
            {visibleRows.map((tag) => {
              const { primary } = formatTagPrimaryLabel(tag);
              const live = valuesByKey[tag.key];
              const hasValue = live !== undefined && live.value !== undefined && live.value !== null;
              const unit = live?.unit || tag.unit;
              const previewText = hasValue
                ? `${formatTagValue(live.value, 16)}${unit ? ` ${unit}` : ''}`
                : loading
                  ? '…'
                  : shortAddressPreview(tag, primary);
              const dotTone = hasValue
                ? live.tone
                : tag.streamState === 'issue'
                  ? 'bad'
                  : tag.direction === 'writeback'
                    ? 'writeback'
                    : 'idle';
              const isCardOpen = cardVisible && card?.key === tag.key;

              const rowButton = (
                <button
                  type="button"
                  className={styles['topic-row']}
                  data-source-tag-key={tag.key}
                  aria-haspopup="dialog"
                  aria-expanded={isCardOpen}
                  onMouseEnter={(e) => {
                    onHoverStream?.(tag.streamId);
                    cancelHover();
                    if (card?.pinned || card?.key === tag.key) return;
                    const anchor = e.currentTarget;
                    timer.current = setTimeout(() => {
                      if (anchor.isConnected) setCard({ key: tag.key, anchor, pinned: false });
                    }, 160);
                  }}
                  onMouseLeave={() => {
                    onHoverStream?.(undefined);
                    leavePreview();
                  }}
                  onClick={(e) => {
                    cancelHover();
                    if (card?.key === tag.key && card.pinned) {
                      closeCard();
                      return;
                    }
                    setCard({ key: tag.key, pinned: true, anchor: e.currentTarget });
                  }}
                >
                  <i className={styles['tag-dot']} data-tone={dotTone} aria-hidden="true" />
                  <span className={styles.name} title={primary}>
                    {primary}
                  </span>
                  {previewText && (
                    <span className={styles.preview} data-live={hasValue || undefined} title={previewText}>
                      {previewText}
                    </span>
                  )}
                </button>
              );

              return (
                <div key={tag.key} className={styles.row} style={{ height: ROW_HEIGHT }}>
                  {isCardOpen ? (
                    <Popover
                      open
                      trigger={[]}
                      placement="rightTop"
                      styles={{ body: { padding: 0 } }}
                      content={
                        <div
                          ref={cardRef}
                          tabIndex={-1}
                          role="dialog"
                          aria-label={primary}
                          onMouseEnter={() => {
                            cancelHover();
                            onHoverStream?.(tag.streamId);
                          }}
                          onMouseLeave={() => {
                            leavePreview();
                            onHoverStream?.(undefined);
                          }}
                        >
                          <TagPreviewCard
                            tag={tag}
                            live={live}
                            loading={loading}
                            onRefresh={() => void loadValues([tag], true)}
                            onOpenStream={onOpenStream}
                            onRevealCollection={onRevealCollection}
                            onOpenAllTags={onOpenAllTags}
                            onClose={() => {
                              closeCard();
                              card?.anchor.focus();
                            }}
                          />
                        </div>
                      }
                    >
                      {rowButton}
                    </Popover>
                  ) : (
                    rowButton
                  )}
                </div>
              );
            })}
          </div>
        </div>
      )}
    </div>
  );
});

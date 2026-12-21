import { useEffect, useMemo, useState, useSyncExternalStore } from 'react';
import { isEqual } from 'lodash-es';
import { useTabLifecycle } from '@/contexts/tabs-lifecycle-context';
import { subscribeStreamPoints } from '@/apis/core-api/source-stream-points';
import { pointValueFeed } from './point-value-feed';
import { Alert, Spin } from 'antd';
import { RecentlyViewed, Renew } from '@carbon/icons-react';
import { useDebounce } from 'ahooks';
import { getAlarmPoints, type AlarmPoint } from '@/apis/core-api/fleet-alarms';
import { fleetMetadata } from '@/apis/core-api/fleet-metadata';
import { useSourceStreamScope } from '@/apis/core-api/source-stream-scope';
import {
  isProgramDocument,
  type Stream,
  type StreamSubscription,
  type StreamSubscriptionPage,
} from '@/apis/core-api/source-stream';
import { policySummary } from './PointOutputEditor';
import { programPreview, type ProgramPreview } from './program-preview';
import {
  configuredPointCount,
  configuredPoints,
  fixedPointSubscription,
  pointSearch,
  sampleRows,
  subscriptionRow,
  type StreamPoint,
} from './stream-points';
import { scalarNames } from './opcua-collection';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useTranslate } from '@/hooks';
import { DataValue, displayTime, isNonGoodQuality, sampleSchemaForRecord } from '../metadata/data-values';
import RecordSamplesDrawer from '../metadata/record-samples-drawer';
import TagTable, { TagIdentity, type TagColumn } from '../metadata/connections/TagTable';
import TagTableFrame, { TagTableSearch } from '../metadata/connections/TagTableFrame';
import tags from '../metadata/connections/graph.module.scss';
import styles from './stream-readme.module.scss';

type Page = Awaited<ReturnType<typeof getAlarmPoints>>;

function sampleTone(quality?: string) {
  if (!quality) return 'muted';
  if (!isNonGoodQuality(quality)) return 'good';
  return /^uncertain/i.test(quality) ? 'warn' : 'bad';
}

function values(point: AlarmPoint, collection?: UnsMetadata) {
  const sample = point.latestSample;
  if (!sample) return '—';
  const fields = Object.entries(sample.data);
  const schema = sampleSchemaForRecord(collection?.data, point)?.properties;
  if (!fields.length) return <DataValue value={undefined} badQuality={isNonGoodQuality(sample.quality)} />;
  return fields.map(([key, value]) => {
    const unit =
      schema?.[key]?.unit || (key === 'value' && typeof point.data.unit === 'string' ? point.data.unit : undefined);
    return (
      <div key={key}>
        {(fields.length > 1 || key !== 'value') && <span className={styles.muted}>{schema?.[key]?.title || key} </span>}
        <DataValue
          value={value}
          unit={unit}
          badQuality={isNonGoodQuality(sample.quality)}
          sampleResource={point.data.nodeId ?? point.data.address}
        />
      </div>
    );
  });
}

type Props = {
  stream: Stream;
  preview?: ProgramPreview;
  canReadData: boolean;
  sampleVersion?: string;
  subscription?: StreamSubscription & { polling: boolean };
};

export default function StreamPoints({ stream, preview, canReadData, sampleVersion, subscription }: Props) {
  const t = useTranslate();
  const { nodeId, engineerSite } = useSourceStreamScope();
  const canWatch = canReadData && !nodeId && !engineerSite && stream.status === 'enabled';
  const [selected, setView] = useState<string>();
  const sameDraft = useMemo(
    () => isEqual(stream.activeDocument, stream.document),
    [stream.activeDocument, stream.document]
  );
  const activePreview = useMemo(() => {
    if (sameDraft) return preview;
    return isProgramDocument(stream.activeDocument) ? programPreview(stream.activeDocument) : undefined;
  }, [sameDraft, preview, stream.activeDocument]);
  const live = canWatch ? (subscription ?? fixedPointSubscription(stream, activePreview)) : undefined;
  const fixed = !!live && !subscription;
  const subscriptionLabel = t(subscription?.polling ? 'Acquisition.poll' : 'StreamReadme.subscription');
  const views = [
    ...(live ? [{ id: 'live', label: fixed ? t('FlowTagTable.state.live') : subscriptionLabel }] : []),
    ...(sampleVersion ? [{ id: 'samples', label: t('StreamReadme.samples') }] : []),
    ...(subscription && !live ? [{ id: 'subscription', label: subscriptionLabel }] : []),
    ...(configuredPointCount(preview) && !(fixed && sameDraft)
      ? [{ id: 'config', label: t('common.configured') }]
      : []),
  ];
  const view = views.find(({ id }) => id === selected)?.id ?? views[0]?.id;
  return (
    <section className={styles.samples}>
      <PointPage
        key={view}
        stream={stream}
        preview={view === 'samples' || (fixed && view === 'live') ? activePreview : preview}
        live={view === 'live' ? live : undefined}
        canReadData={canReadData}
        sampleVersion={view === 'samples' ? sampleVersion : undefined}
        subscription={view === 'live' || view === 'subscription' ? subscription : undefined}
      >
        {views.length > 1 ? (
          <div className={styles['code-bar']} role="group" aria-label={t('SourceStream.tags')}>
            <div>
              {views.map(({ id, label }) => (
                <button key={id} type="button" aria-pressed={view === id} onClick={() => setView(id)}>
                  {label}
                </button>
              ))}
            </div>
          </div>
        ) : (
          (subscription || fixed) && <span>{views[0]?.label}</span>
        )}
      </PointPage>
    </section>
  );
}

function PointPage({
  stream,
  preview,
  canReadData,
  sampleVersion,
  subscription,
  live,
  children,
}: Props & { live?: StreamSubscription; children: React.ReactNode }) {
  const t = useTranslate();
  const outputText = useTranslate('PointOutput');
  const { nodeId, findMetadata, api } = useSourceStreamScope();
  const { activeVersion, entryId } = subscription ?? {};
  const serverPaged = !!(sampleVersion || activeVersion);
  const [query, setQuery] = useState('');
  const search = useDebounce(query.trim(), { wait: 250 });
  const typing = query.trim() !== search;
  const [notGood, setNotGood] = useState(false);
  const [page, setPage] = useState(1);
  const [size, setSize] = useState(20);
  const [reload, refresh] = useState(0);
  const [data, setData] = useState<Page>();
  const pageKey = JSON.stringify([page, size, search]);
  const [listing, setListing] = useState<{ pageKey: string; result: StreamSubscriptionPage }>();
  const subscribed = listing?.pageKey === pageKey ? listing.result : undefined;
  const [loading, setLoading] = useState(serverPaged);
  const [failed, setFailed] = useState(false);
  const [history, setHistory] = useState<{ record: AlarmPoint; collection: UnsMetadata }>();
  const [tables, setTables] = useState<Map<string, UnsMetadata>>(new Map());
  const streamId = String(stream.id);
  const configured = useMemo(() => (serverPaged ? [] : configuredPoints(preview)), [preview, serverPaged]);
  const filtered = useMemo(() => pointSearch(configured, search), [configured, search]);
  const toSampleRow = useMemo(() => (sampleVersion ? sampleRows(preview) : undefined), [preview, sampleVersion]);
  const rows = subscription
    ? (subscribed?.list?.map(subscriptionRow) ?? [])
    : toSampleRow
      ? (data?.list.map(toSampleRow) ?? [])
      : filtered.slice((page - 1) * size, page * size);
  const total = serverPaged ? (subscribed?.total ?? data?.total ?? 0) : filtered.length;
  const feed = usePageValues(streamId, live, typing ? [] : rows);
  const ids = JSON.stringify([...new Set(rows.flatMap((row) => (row.collectionId ? [row.collectionId] : [])))].sort());
  useEffect(() => {
    if (!canReadData || ids === '[]') return;
    const controller = new AbortController();
    const { signal } = controller;
    const idsToLoad: string[] = JSON.parse(ids);
    Promise.allSettled(idsToLoad.map((id) => findMetadata('collection', id, false, signal))).then((results) => {
      if (signal.aborted) return;
      const next = new Map<string, UnsMetadata>();
      for (const result of results)
        if (result.status === 'fulfilled' && result.value) next.set(result.value.id, result.value);
      setTables(next);
    });
    return () => controller.abort();
  }, [canReadData, ids, findMetadata, reload]);
  useEffect(() => {
    if ((!sampleVersion && !activeVersion) || typing) return;
    const controller = new AbortController();
    const { signal } = controller;
    let timer: ReturnType<typeof setTimeout>;
    const load = async () => {
      try {
        const result =
          activeVersion && entryId
            ? await api.streamPoints(streamId, { activeVersion, entryId, page, size, search }, signal)
            : await getAlarmPoints(
                nodeId,
                streamId,
                { activeVersion: sampleVersion, sampleStatus: notGood ? 'notGood' : 'all', page, size, search },
                signal
              );
        if (signal.aborted) return;
        const last = Math.max(1, Math.ceil(result.total / size));
        if (page > last) return setPage(last);
        if ('available' in result) setListing({ pageKey, result });
        else {
          setData(result);
          timer = setTimeout(poll, 5000);
        }
      } catch {
        if (!signal.aborted) {
          setFailed(true);
          setData(undefined);
          setListing(undefined);
        }
      } finally {
        if (!signal.aborted) setLoading(false);
      }
    };
    function poll() {
      if (document.hidden) timer = setTimeout(poll, 5000);
      else void load();
    }
    setFailed(false);
    setLoading(true);
    void load();
    return () => {
      controller.abort();
      clearTimeout(timer);
    };
  }, [
    api,
    nodeId,
    streamId,
    sampleVersion,
    activeVersion,
    entryId,
    page,
    size,
    search,
    pageKey,
    typing,
    notGood,
    reload,
  ]);
  const schema = (row: StreamPoint) =>
    row.record && sampleSchemaForRecord(tables.get(row.record.collectionId)?.data, row.record)?.properties?.value;
  const description = (row: StreamPoint) => row.description || schema(row)?.description;
  const typeLabel = (row: StreamPoint) => {
    const field = schema(row);
    const type = row.type || field?.format || field?.type;
    if (!type || type === 'unknown' || type === 'unresolved') return t('PointOutput.pending');
    const scalar = type.replace(/^ns=0;/, '');
    if (Object.hasOwn(scalarNames, scalar)) return scalarNames[scalar];
    return ['number', 'integer', 'string', 'boolean', 'object', 'array'].includes(type)
      ? t('Acquisition.type.' + type)
      : type;
  };
  const columns: TagColumn<StreamPoint>[] = [
    {
      key: 'point',
      label: t('PointOutput.point'),
      render: (row) => (
        <TagIdentity
          id={row.record?.id}
          name={row.name}
          tagCode={row.code || row.name}
          details={[row.address !== row.name ? row.address : undefined, !sampleVersion ? row.group : undefined]}
        />
      ),
    },
  ];
  if (rows.some(description))
    columns.push({
      key: 'description',
      label: t('common.description'),
      width: 170,
      render: (row) => description(row) || '—',
    });
  if (sampleVersion || live)
    columns.push(
      {
        key: 'value',
        label: t(live ? 'FlowTagTable.colValue' : 'StreamReadme.latest'),
        width: 182,
        render: (row) =>
          feed ? (
            <LiveValue feed={feed} row={row} />
          ) : (
            row.record && (
              <>
                {values(row.record, tables.get(row.record.collectionId))}
                {row.record.latestSample && (
                  <small className={styles['sample-time']}>{displayTime(row.record.latestSample.time)}</small>
                )}
              </>
            )
          ),
      },
      {
        key: 'quality',
        label: t('UnsMeta.quality'),
        width: 186,
        render: (row) =>
          feed ? (
            <LiveQuality feed={feed} pointKey={row.key} />
          ) : (
            <Quality quality={row.record?.latestSample?.quality} reported={!!row.record?.latestSample} />
          ),
      }
    );
  columns.push({
    key: 'type',
    label: t('PointOutput.type'),
    width: 112,
    render: (row) => [typeLabel(row), row.unit || schema(row)?.unit].filter(Boolean).join(' · '),
  });
  if (rows.some((row) => row.policy))
    columns.push({
      key: 'output',
      label: t('PointOutput.title'),
      width: 168,
      render: (row) => (row.policy ? policySummary(row.policy, outputText, row.unit) : '—'),
    });
  if (sampleVersion || configured.some((row) => row.collectionId || row.destination))
    columns.push({
      key: 'target',
      label: t('FlowTagTable.colTarget'),
      width: 166,
      render: (row) => {
        const name = row.collectionId ? tables.get(row.collectionId)?.data.name || row.collectionId : row.destination;
        return (
          <span className={styles['sample-target']} title={name}>
            {name || '—'}
          </span>
        );
      },
    });
  if (sampleVersion)
    columns.push({
      key: 'history',
      label: t('StreamReadme.history'),
      width: 80,
      alignEnd: true,
      render: ({ record }) => {
        const collection = record && tables.get(record.collectionId);
        return record?.latestSample && collection ? (
          <button
            type="button"
            className={styles.disclosure}
            aria-label={t('StreamReadme.history')}
            title={t('StreamReadme.history')}
            onClick={() => setHistory({ record, collection })}
          >
            <RecentlyViewed />
          </button>
        ) : (
          '—'
        );
      },
    });
  const emptyLabel =
    subscribed && !subscribed.available
      ? 'StreamReadme.subscriptionOffline'
      : subscribed && !search
        ? 'StreamReadme.subscriptionEmpty'
        : 'PointOutput.noMatch';
  return (
    <>
      <div className={tags.tagTableToolbar}>
        <div className={tags.tagFilterGroup}>
          {children}
          {sampleVersion && (
            <label className={styles['sample-filter']}>
              <input
                type="checkbox"
                checked={notGood}
                disabled={!!data && data.summary?.notGood === undefined}
                onChange={(e) => {
                  setNotGood(e.target.checked);
                  setPage(1);
                }}
              />
              {t('StreamReadme.notGood')} ({data?.summary?.notGood?.toLocaleString() ?? '—'})
            </label>
          )}
        </div>
        <div className={styles['sample-search']}>
          <TagTableSearch
            label={t(
              subscription
                ? 'StreamReadme.subscriptionSearch'
                : sampleVersion
                  ? 'StreamReadme.search'
                  : 'PointOutput.search'
            )}
            maxLength={256}
            value={query}
            onChange={(value) => {
              setQuery(value);
              setPage(1);
            }}
          />
          {serverPaged && (
            <button
              type="button"
              className={styles.disclosure}
              aria-label={t('common.refresh')}
              title={t('common.refresh')}
              disabled={loading || typing}
              onClick={() => refresh((i) => i + 1)}
            >
              <Renew />
            </button>
          )}
        </div>
      </div>
      {feed && <FeedWarning feed={feed} />}
      {failed ? (
        <Alert
          type="warning"
          message={t(subscription ? 'StreamReadme.subscriptionFailed' : 'StreamReadme.samplesFailed')}
          showIcon
        />
      ) : (
        <TagTableFrame
          simple
          label={t('SourceStream.tags')}
          page={page}
          pageSize={size}
          total={total}
          summary={t('StreamReadme.range', {
            start: ((page - 1) * size + 1).toLocaleString(),
            end: Math.min(page * size, total).toLocaleString(),
            total: total.toLocaleString(),
          })}
          onPageChange={(next, nextSize) => {
            setPage(nextSize === size ? next : Math.floor(((page - 1) * size) / nextSize) + 1);
            setSize(nextSize);
          }}
        >
          <Spin spinning={loading || typing}>
            <div className={styles['sample-list']} key={pageKey + notGood}>
              {rows.length ? (
                <TagTable
                  rows={rows}
                  rowKey={(row) => row.key}
                  columns={columns}
                  width={columns.reduce((sum, col) => sum + (col.width ?? 220), 0)}
                />
              ) : (
                <div className={tags.tagTableEmpty}>{!loading && !typing && t(emptyLabel)}</div>
              )}
            </div>
          </Spin>
        </TagTableFrame>
      )}
      {history && (
        <RecordSamplesDrawer
          record={history.record}
          collection={history.collection}
          nodeId={nodeId}
          loadSamples={nodeId ? fleetMetadata(nodeId).samples : undefined}
          onClose={() => setHistory(undefined)}
        />
      )}
    </>
  );
}

type Feed = ReturnType<typeof pointValueFeed>;

function usePageValues(streamId: string, live: StreamSubscription | undefined, rows: StreamPoint[]) {
  const { isCurrent } = useTabLifecycle();
  const { activeVersion, entryId } = live ?? {};
  const selection = live && rows.length ? JSON.stringify([...new Set(rows.map((row) => row.key))]) : '';
  const feed = useMemo(() => {
    if (!activeVersion || !entryId || !selection) return;
    const keys: string[] = JSON.parse(selection);
    return pointValueFeed(keys, (listener) =>
      subscribeStreamPoints(streamId, { activeVersion, entryId, keys }, listener)
    );
  }, [streamId, activeVersion, entryId, selection]);

  useEffect(() => {
    if (!feed || !isCurrent) return;
    let stop = document.hidden ? undefined : feed.start();
    const sync = () => {
      stop?.();
      stop = document.hidden ? undefined : feed.start();
    };
    document.addEventListener('visibilitychange', sync);
    return () => {
      document.removeEventListener('visibilitychange', sync);
      stop?.();
    };
  }, [feed, isCurrent]);
  return feed;
}

function FeedWarning({ feed }: { feed: Feed }) {
  const t = useTranslate();
  const offline = useSyncExternalStore(feed.subscribe, feed.offline);
  return offline ? <Alert showIcon type="warning" message={t('StreamReadme.subscriptionFailed')} /> : null;
}

function LiveValue({ feed, row }: { feed: Feed; row: StreamPoint }) {
  const reading = useSyncExternalStore(feed.subscribe, () => feed.read(row.key));
  if (!reading) return '—';
  return (
    <>
      <DataValue value={reading.value} unit={row.unit} badQuality={isNonGoodQuality(reading.quality)} />
      <small className={styles['sample-time']}>{displayTime(reading.sampleTime)}</small>
    </>
  );
}

function LiveQuality({ feed, pointKey }: { feed: Feed; pointKey: string }) {
  const quality = useSyncExternalStore(feed.subscribe, () => feed.read(pointKey)?.quality);
  return <Quality quality={quality} reported={quality !== undefined} />;
}

function Quality({ quality, reported }: { quality?: string; reported: boolean }) {
  const t = useTranslate();
  const label = quality?.trim();
  return (
    <span className={tags.statusOptionLabel} title={label}>
      <i className={tags.qualityDot} data-tone={sampleTone(label)} />
      {label || t(reported ? 'FlowTagTable.diag.unknownQuality' : 'StreamReadme.missing')}
    </span>
  );
}

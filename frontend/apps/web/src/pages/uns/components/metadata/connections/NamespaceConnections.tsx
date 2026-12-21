import { type RuntimeInt64, hasRuntimeID } from '../../../../../apis/core-api/runtime-int64.ts';
import { useCallback, useDeferredValue, useEffect, useId, useMemo, useRef, useState, type ReactNode } from 'react';
import { Alert, Input, Select, Spin } from 'antd';
import { ChevronDown, ChevronRight, Focus, GitBranch, ListTree, Plug, Search, Server } from 'lucide-react';
import { useNavigate } from 'react-router';
import { useFleetConnectionAccess } from '@/pages/fleet-management/fleet-permission';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { useSiteFlows, useSiteFlowTags } from './use-site-flows';
import { useTranslate } from '@/hooks';
import ComButton from '@/components/com-button';
import { useIntegrationRoute } from '../../source-stream/IntegrationTabs';
import { buildConnectModel, resourceKey, sourceKey, streamKey } from '../../source-stream/connect-model';
import { buildConnectNamespace } from '../../source-stream/connect-namespace';
import { useConnectWorkspace } from '../../source-stream/use-connect-workspace';
import type { ConnectStream } from '@/apis/core-api/connect-workspace';
import { OffscreenCollections } from './OffscreenCollections';
import { connectionPaths } from './connection-paths';
import { extractFlowTags, type FlowTagRow } from './flow-tag-table';
import { useTreeTargets } from './use-tree-targets';
import styles from './graph.module.scss';
import { LocalBrokerTopics } from './LocalBrokerTopics';
import { BrokerTopicTree } from './MqttBrokerGroup';
import { SourceTagList } from './SourceTagList';

function flowState(stream: ConnectStream) {
  switch (stream.executionState) {
    case 'source-watch-failed':
    case 'source-unhealthy':
    case 'needs-redeploy':
      return 'issue';
    case 'starting':
      return 'idle';
    case 'disabled':
    case 'source-disabled':
      return 'disabled';
    default:
      return stream.status === 'enabled' ? 'connected' : 'disabled';
  }
}
const arrowColors = {
  muted: 'var(--ui-description-card-color)',
  connected: 'var(--ui-theme-color)',
  issue: 'var(--ui-error-color)',
};

export default function NamespaceConnections({
  sourceAllowed,
  items,
  collectionId,
  metadataAllowed,
  refreshKey,
  renderTree,
  treeRowKeys,
  onRevealTarget,
  onPartialChange,
  onRetry,
}: {
  items: UnsMetadata[];
  sourceAllowed: boolean;
  collectionId?: string;
  metadataAllowed: boolean;
  refreshKey: number;
  onPartialChange: (partial: boolean) => void;
  onRetry: () => void;
  treeRowKeys: string[];
  onRevealTarget?: (key: string) => void;
  renderTree: (options: {
    onSelect: (id: string, kind: 'directory' | 'collection' | 'topic') => void;
    highlighted: ReadonlySet<string>;
    selected?: string;
    focused: boolean;
  }) => ReactNode;
}) {
  const t = useTranslate();
  const navigate = useNavigate();
  const fleet = useFleetConnectionAccess();
  const { sites, partial: sitePartial } = useSiteFlows(
    items,
    fleet.isHost && fleet.allowed && metadataAllowed,
    sourceAllowed,
    refreshKey
  );
  const { go } = useIntegrationRoute();
  const [location, setLocation] = useState<'all' | 'local'>('all');
  const [onlyRelated, setOnlyRelated] = useState(!!collectionId);
  const [collapsedLocations, setCollapsedLocations] = useState(new Set<string>());
  const [search, setSearch] = useState('');
  const [expanded, setExpanded] = useState<Set<string>>();
  const [expandedSources, setExpandedSources] = useState<Set<string>>(() => new Set());
  const [selection, setSelection] = useState<string | undefined>(
    () => collectionId && resourceKey('metadata', 'collection', collectionId)
  );
  const [revealRequest, setRevealRequest] = useState(0);
  const [revealedTarget, setRevealedTarget] = useState<string>();
  const [hover, setHover] = useState<string>();
  const canvas = useRef<HTMLDivElement>(null);
  const arrowId = useId().replaceAll(':', '');
  const { data, loading } = useConnectWorkspace(sourceAllowed, true, metadataAllowed, refreshKey);
  const model = useMemo(
    () =>
      buildConnectModel(
        {
          ...data,
          sources: sourceAllowed ? data.sources : [],
          streams: data.streams.filter((stream) => hasRuntimeID(stream.activeVersion)),
          resources: metadataAllowed ? data.resources : [],
        },
        'active'
      ),
    [data, sourceAllowed, metadataAllowed]
  );
  const allStreams = useMemo(
    () => [
      ...model.streams.map((stream) => ({ ...stream, key: streamKey(stream.id), nodeId: '' })),
      ...sites.flatMap((site) => site.streams),
    ],
    [model.streams, sites]
  );
  const failed = !loading && data.unavailable.length === 3;
  const sourceById = useMemo(() => new Map(data.sources.map((source) => [source.id, source])), [data.sources]);
  const activeStreamIdSet = useMemo(() => new Set(model.streams.map((stream) => stream.id)), [model.streams]);
  const toggleSourcePoints = useCallback((key: string) => {
    setExpandedSources((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  }, []);
  const namespace = useMemo(
    () => buildConnectNamespace(model.targets, data.resources),
    [model.targets, data.resources]
  );
  const targetKeys = useMemo(() => model.targets.map((target) => target.key), [model.targets]);
  const layout = useTreeTargets(canvas, targetKeys, namespace.parentByKey, treeRowKeys);
  const locations = useMemo(() => {
    type SourceRow = { key: string; name: string; protocol: string; id?: RuntimeInt64; builtin?: 'local-mqtt-broker' };
    const group = (scope: string, sources: SourceRow[]) => {
      const byProtocol = new Map<string, SourceRow[]>();
      for (const row of sources) {
        const rows = byProtocol.get(row.protocol);
        if (rows) rows.push(row);
        else byProtocol.set(row.protocol, [row]);
      }
      return [...byProtocol]
        .sort(([a], [b]) => a.localeCompare(b))
        .map(([protocol, rows]) => ({
          key: 'group:' + scope + '/' + protocol,
          protocol,
          rows: rows.sort((a, b) => Number(!!b.builtin) - Number(!!a.builtin) || a.name.localeCompare(b.name)),
        }));
    };
    const local: SourceRow[] = model.sources.map((s) => ({
      key: sourceKey(s.id),
      name: s.builtin && s.name === 'Local Broker' ? t('NamespaceView.localBroker') : s.name,
      builtin: s.builtin,
      id: s.id,
      protocol: s.protocol,
    }));
    if (sourceAllowed)
      local.push(...model.missingSources.map((id) => ({ key: sourceKey(id), name: id, protocol: '' })));
    return [
      { key: 'local', name: t('NamespaceView.localNode'), groups: group('local', local), site: undefined },
      ...sites.map((site) => ({ key: site.nodeId, name: site.name, groups: group(site.nodeId, site.sources), site })),
    ];
  }, [model, sites, sourceAllowed, t]);
  const groups = useMemo(() => locations.flatMap((place) => place.groups), [locations]);
  const members = useMemo(() => {
    const map = new Map<string, Set<string>>();
    for (const place of locations) {
      const all = new Set<string>();
      for (const group of place.groups) {
        const keys = group.rows.map((row) => row.key);
        map.set(group.key, new Set(keys));
        keys.forEach((key) => all.add(key));
      }
      map.set(place.key, all);
    }
    return map;
  }, [locations]);
  const lines = useMemo(() => {
    const byStream = new Map<string, typeof model.relations>();
    for (const relation of [...model.relations, ...sites.flatMap((site) => site.relations)]) {
      const id = relation.kind === 'write' ? relation.from : relation.to;
      const group = byStream.get(id) ?? [];
      group.push(relation);
      byStream.set(id, group);
    }
    return byStream;
  }, [model, sites]);
  const streamsFor = useCallback(
    (item?: string) => {
      const ids = new Set<string>();
      if (!item) return ids;
      if (item.startsWith('stream:')) return ids.add(item);
      const matches = (key: string) => {
        if (members.get(item)?.has(key)) return true;
        let cursor: string | undefined = key;
        while (cursor) {
          if (cursor === item) return true;
          cursor = namespace.parentByKey.get(cursor);
        }
        return false;
      };
      for (const [id, relations] of lines) {
        if (relations.some((r) => matches(r.kind === 'write' ? r.to : r.from))) ids.add(id);
      }
      return ids;
    },
    [lines, members, namespace.parentByKey]
  );
  const localSourceKeys = useMemo(() => new Set(model.sources.map((source) => sourceKey(source.id))), [model]);
  const inputsFor = useCallback(
    (ids: Set<string>) => {
      const inputs = new Set<string>();
      for (const id of ids) {
        for (const relation of lines.get(id) ?? []) if (relation.kind === 'dependency') inputs.add(relation.from);
      }
      return inputs;
    },
    [lines]
  );
  const protocolsFor = (inputs: Set<string>) =>
    groups.filter(({ rows }) => rows.some((row) => inputs.has(row.key))).map(({ key }) => key);
  const focus = hover ?? selection;
  const selectedStreams = useMemo(() => streamsFor(selection), [streamsFor, selection]);
  const selectedInputs = useMemo(() => inputsFor(selectedStreams), [inputsFor, selectedStreams]);
  const activeStreams = hover ? streamsFor(hover) : selectedStreams;
  // 从 Table 打开关系图时，来源列表异步返回后也要展开所选表的输入分组。
  const openProtocols =
    expanded ??
    new Set([
      ...(model.sources.some((source) => source.builtin) ? ['group:local/mqtt'] : []),
      ...(selection?.startsWith('metadata:') ? protocolsFor(selectedInputs) : []),
    ]);
  const deferredSearch = useDeferredValue(search);
  const query = deferredSearch.trim().toLocaleLowerCase();
  const requestedSites =
    location === 'local'
      ? ''
      : locations
          .filter(
            (place) =>
              place.site &&
              (query ||
                (!collapsedLocations.has(place.key) && place.groups.some((group) => openProtocols.has(group.key))))
          )
          .map((place) => place.key)
          .join(',');
  const siteTagPages = useSiteFlowTags(sites, requestedSites);
  const partial =
    !loading &&
    !failed &&
    (sitePartial ||
      (!!siteTagPages && [...siteTagPages.values()].some((page) => page.partial)) ||
      data.unavailable.includes('streams') ||
      (sourceAllowed && data.unavailable.includes('sources')) ||
      (metadataAllowed && data.unavailable.includes('resources')) ||
      model.missingSources.length > 0 ||
      model.targets.some((target) => target.space === 'metadata' && target.missing));
  useEffect(() => {
    onPartialChange(partial);
    return () => onPartialChange(false);
  }, [partial, onPartialChange]);
  const tagsBySource = useMemo(() => {
    const localTags = extractFlowTags({
      sources: sourceAllowed ? data.sources : [],
      streams: data.streams,
      resources: metadataAllowed ? data.resources : [],
    });
    const map = new Map<string, FlowTagRow[]>();
    const add = (tags: FlowTagRow[], prefix: string) => {
      for (const tag of tags) {
        if (tag.sourceId === undefined) continue;
        const key = sourceKey(prefix + tag.sourceId);
        const existing = map.get(key);
        if (existing) existing.push(tag);
        else map.set(key, [tag]);
      }
    };
    add(localTags, '');
    siteTagPages?.forEach((page, nodeId) => add(page.tags, nodeId + '/'));
    return map;
  }, [data, siteTagPages, sourceAllowed, metadataAllowed]);
  const containsQuery = useCallback(
    (value: string | number) => String(value).toLocaleLowerCase().includes(query),
    [query]
  );
  const sourceMatchedByTag = useMemo(() => {
    const matched = new Set<string>();
    if (!query) return matched;
    for (const { protocol, rows } of groups) {
      for (const row of rows) {
        const directMatch =
          containsQuery(protocol) || containsQuery(row.name) || (row.id !== undefined && containsQuery(row.id));
        if (directMatch || row.id === undefined) continue;
        const tags = tagsBySource.get(row.key);
        if (tags?.some((tag) => containsQuery(tag.tagCode) || containsQuery(tag.name) || containsQuery(tag.address))) {
          matched.add(row.key);
        }
      }
    }
    return matched;
  }, [groups, query, containsQuery, tagsBySource]);
  const matchingSources = useMemo(
    () =>
      new Set(
        groups.flatMap(({ protocol, rows }) =>
          rows
            .filter(
              (row) =>
                !query ||
                containsQuery(protocol) ||
                containsQuery(row.name) ||
                (row.id !== undefined && containsQuery(row.id)) ||
                sourceMatchedByTag.has(row.key)
            )
            .map((row) => row.key)
        )
      ),
    [groups, query, containsQuery, sourceMatchedByTag]
  );
  const matchingTargets = useMemo(() => {
    const matches = new Set<string>();
    if (query) {
      for (const target of model.targets) {
        const path = [target.name];
        let parent = namespace.parentByKey.get(target.key);
        while (parent) {
          path.push(namespace.nodes.get(parent)!.target.name);
          parent = namespace.parentByKey.get(parent);
        }
        if (containsQuery(target.id) || containsQuery(path.reverse().join('/'))) matches.add(target.key);
      }
    }
    return matches;
  }, [query, containsQuery, model.targets, namespace]);
  const visibleStreams = allStreams.filter((stream) => {
    const key = stream.key;
    if (onlyRelated && selection && !selectedStreams.has(key)) return false;
    const relations = lines.get(key) ?? [];
    if (location === 'local' && stream.nodeId) {
      return false;
    }
    return (
      !query ||
      containsQuery(stream.name) ||
      (stream.nodeId && sites.some((site) => site.nodeId === stream.nodeId && containsQuery(site.name))) ||
      containsQuery(stream.id) ||
      relations.some((r) =>
        r.kind === 'dependency' ? matchingSources.has(r.from) : matchingTargets.has(r.kind === 'write' ? r.to : r.from)
      )
    );
  });
  const visibleSourceKeys = new Set(
    visibleStreams.flatMap((stream) =>
      (lines.get(stream.key) ?? []).filter((r) => r.kind === 'dependency').map((r) => r.from)
    )
  );
  const visibleLocations = locations
    .filter((place) => location === 'all' || !place.site)
    .map((place) => ({
      ...place,
      groups: place.groups
        .map((group) => ({
          ...group,
          rows: group.rows.filter(
            (row) =>
              (location === 'all' || localSourceKeys.has(row.key)) &&
              (visibleSourceKeys.has(row.key) ||
                (!place.site && (!onlyRelated || !selection) && (!query || matchingSources.has(row.key))))
          ),
        }))
        .filter((group) => group.rows.length),
    }))
    .filter((place) => place.groups.length);
  const relatedSources = new Set<string>();
  const highlighted = new Set<string>();
  const selectedTargets = new Set<string>();
  for (const stream of visibleStreams) {
    const key = stream.key;
    const active = activeStreams.has(key);
    const selected = selectedStreams.has(key);
    for (const relation of lines.get(key) ?? []) {
      if (relation.kind === 'dependency') {
        if (active && (!focus?.startsWith('source:') || focus === relation.from)) relatedSources.add(relation.from);
        continue;
      }
      let target: string | undefined = relation.kind === 'write' ? relation.to : relation.from;
      if (selected) selectedTargets.add(target);
      if (active) {
        while (target && !highlighted.has(target)) {
          highlighted.add(target);
          target = namespace.parentByKey.get(target);
        }
      }
    }
  }
  const sourceActive = (key: string) => relatedSources.has(key) || selection === key || focus === key;
  const revealTarget = useCallback(
    (key: string) => {
      setHover(undefined);
      setRevealedTarget(key);
      onRevealTarget?.(key);
    },
    [onRevealTarget]
  );
  const select = (key: string) => {
    setHover(undefined);
    setRevealedTarget(undefined);
    const next = key.startsWith('stream:') || key !== selection ? key : undefined;
    setSelection(next);
    if (!next || next.startsWith('source:')) return;
    const inputs = inputsFor(streamsFor(next));
    const protocols = protocolsFor(inputs);
    if (protocols.length) {
      setCollapsedLocations(
        (previous) =>
          new Set([...previous].filter((place) => ![...inputs].some((input) => members.get(place)?.has(input))))
      );
      setExpanded(new Set([...openProtocols, ...protocols]));
      setRevealRequest((request) => request + 1);
    }
    if (next.startsWith('stream:') && metadataAllowed) {
      const relations = lines.get(next) ?? [];
      const available = (key: string) => {
        const target = namespace.nodes.get(key)?.target;
        return target?.space === 'metadata' && !target.missing;
      };
      const target =
        relations.find((r) => r.kind === 'write' && available(r.to))?.to ??
        relations.find((r) => r.kind === 'read' && available(r.from))?.from;
      if (target) revealTarget(target);
    }
  };
  const openStream = useCallback((id: RuntimeInt64) => go({ view: 'stream', streamId: id }), [go]);
  const openSiteResource = (nodeId: string, view: 'source' | 'stream' | 'tags', id?: RuntimeInt64) =>
    navigate(
      '/edge-connection/nodes/' +
        encodeURIComponent(nodeId) +
        '?' +
        new URLSearchParams(id === undefined ? { view } : { view, [view + 'Id']: String(id) })
    );
  const openFlowStream = (stream: (typeof allStreams)[number]) =>
    stream.nodeId ? openSiteResource(stream.nodeId, 'stream', stream.id) : openStream(stream.id);
  const openAllTags = useCallback(() => go({ view: 'tags' }), [go]);
  const handleHoverTagStream = useCallback(
    (streamId?: RuntimeInt64) => {
      if (streamId !== undefined && activeStreamIdSet.has(streamId)) {
        setHover(streamKey(streamId));
      } else {
        setHover(undefined);
      }
    },
    [activeStreamIdSet]
  );
  const handleRevealCollection = useCallback(
    (cid: string) => {
      if (!metadataAllowed) return;
      revealTarget(resourceKey('metadata', 'collection', cid));
    },
    [metadataAllowed, revealTarget]
  );
  useEffect(() => {
    if (!selection || selection.startsWith('source:') || !selectedInputs.size) return;
    const frame = requestAnimationFrame(() => {
      const list = canvas.current?.querySelector<HTMLElement>('[data-source-viewport]');
      const first =
        list &&
        [...list.querySelectorAll<HTMLElement>('[data-source-id]')].find((row) =>
          selectedInputs.has(row.dataset.sourceId!)
        );
      if (first) list.scrollTop += first.getBoundingClientRect().top - list.getBoundingClientRect().top - 44;
    });
    return () => cancelAnimationFrame(frame);
  }, [selection, selectedInputs, revealRequest]);
  return (
    <section className={styles.workspace}>
      {failed && (
        <Alert
          showIcon
          type="error"
          message={t('UnsMeta.loadFailed')}
          action={
            <ComButton size="small" onClick={onRetry}>
              {t('UnsMeta.retry')}
            </ComButton>
          }
        />
      )}
      {!!data.truncated.length && (
        <Alert showIcon type="warning" message={t('UnsConnect.truncated', { limit: 2000 })} />
      )}
      <div className={styles.scroller}>
        <div
          className={styles.canvas}
          ref={canvas}
          data-tree={metadataAllowed}
          onKeyDown={(e) => {
            if (e.key === 'Escape') {
              setSelection(undefined);
              setHover(undefined);
              setOnlyRelated(false);
              setRevealedTarget(undefined);
            }
          }}
        >
          <div className={styles.toolbar}>
            <Input
              allowClear
              prefix={<Search size={15} />}
              aria-label={t('NamespaceView.searchFlow')}
              placeholder={t('NamespaceView.searchFlow')}
              value={search}
              onChange={(e) => setSearch(e.target.value)}
            />
            <Select
              aria-label={t('NamespaceView.flowLocation')}
              value={location}
              onChange={(value) => {
                setLocation(value);
                setHover(undefined);
              }}
              options={[
                { value: 'all', label: t('NamespaceView.allLocations') },
                { value: 'local', label: t('NamespaceView.localNode') },
              ]}
            />
            <ComButton
              type="text"
              aria-label={t('UnsGraph.onlyRelated')}
              title={t('UnsGraph.onlyRelated')}
              aria-pressed={onlyRelated}
              disabled={!selection}
              icon={<Focus size={16} />}
              onClick={() => setOnlyRelated((v) => !v)}
            />
          </div>
          <section className={styles.sources}>
            <div className={styles.scrollArea} data-source-viewport>
              <header>{t('NamespaceView.sources')}</header>
              {visibleLocations.map((place) => {
                const { site } = place;
                const rows = place.groups.flatMap((group) => group.rows);
                const locationExpanded = !!query || !collapsedLocations.has(place.key);
                const locationActive = rows.some((row) => sourceActive(row.key));
                return (
                  <div
                    key={place.key}
                    className={styles.locationSection}
                    data-expanded={locationExpanded}
                    data-related={!!focus && !locationExpanded && locationActive}
                  >
                    <button
                      className={styles.locationGroup}
                      aria-expanded={locationExpanded}
                      data-dimmed={!!focus && !locationActive}
                      onMouseEnter={() => setHover(place.key)}
                      onMouseLeave={() => setHover(undefined)}
                      data-source-anchor={locationExpanded ? undefined : place.key}
                      data-source-ids={locationExpanded ? undefined : rows.map((row) => row.key).join(',')}
                      onClick={() =>
                        setCollapsedLocations((prev) => {
                          const next = new Set(prev);
                          if (next.has(place.key)) next.delete(place.key);
                          else next.add(place.key);
                          return next;
                        })
                      }
                    >
                      {locationExpanded ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
                      <Server size={15} />
                      <span>{place.name}</span>
                      {(place.site || (!loading && !data.unavailable.includes('sources'))) && (
                        <small className={styles.locationCount}>{rows.length}</small>
                      )}
                    </button>
                    {locationExpanded &&
                      place.groups.map(({ key, protocol, rows }) => {
                        const open = !!query || openProtocols.has(key);
                        const active = rows.some((row) => sourceActive(row.key));
                        return (
                          <div key={key} className={styles.protocolGroup}>
                            <button
                              className={styles.protocolHeader}
                              aria-expanded={open}
                              data-related={!!focus && !open && active}
                              data-dimmed={!!focus && !active}
                              data-source-anchor={open ? undefined : key}
                              data-source-ids={open ? undefined : rows.map((row) => row.key).join(',')}
                              onMouseEnter={() => setHover(key)}
                              onMouseLeave={() => setHover(undefined)}
                              onClick={() => {
                                const next = new Set(openProtocols);
                                if (open) next.delete(key);
                                else next.add(key);
                                setExpanded(next);
                              }}
                            >
                              {open ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
                              <span>{protocol === 'mqtt' ? 'MQTT' : protocol || t('UnsConnect.unavailableRef')}</span>
                              <small>{rows.length}</small>
                            </button>
                            {open &&
                              rows.map((row) => {
                                const sourceObj = !site && row.id !== undefined ? sourceById.get(row.id) : undefined;
                                const isMqttBroker = sourceObj?.protocol === 'mqtt' && sourceObj?.role === 'server';
                                const sourceTags = row.builtin ? [] : (tagsBySource.get(row.key) ?? []);
                                const openSource = () =>
                                  row.id &&
                                  (site
                                    ? openSiteResource(site.nodeId, 'source', row.id)
                                    : go({ view: 'source', sourceId: row.id }));
                                const localBroker = !!sourceObj?.builtin;
                                const hasPoints = localBroker || isMqttBroker || sourceTags.length > 0;
                                const pointsOpen =
                                  hasPoints && (expandedSources.has(row.key) || sourceMatchedByTag.has(row.key));
                                const activeRow = sourceActive(row.key);
                                return (
                                  <div key={row.key} className={styles.sourceItem}>
                                    <div
                                      className={styles.sourceRowWrap}
                                      data-source-anchor={row.key}
                                      data-source-ids={row.key}
                                      data-source-id={row.key}
                                      data-selected={selection === row.key}
                                      data-related={!!focus && activeRow}
                                      data-dimmed={!!focus && !activeRow}
                                    >
                                      {hasPoints ? (
                                        <button
                                          type="button"
                                          className={styles.sourceExpandBtn}
                                          aria-expanded={pointsOpen}
                                          aria-label={row.name}
                                          onClick={() => toggleSourcePoints(row.key)}
                                        >
                                          {pointsOpen ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
                                        </button>
                                      ) : (
                                        <span className={styles.sourceExpandSpacer} aria-hidden="true" />
                                      )}
                                      <button
                                        type="button"
                                        className={styles.sourceRowBtn}
                                        aria-pressed={selection === row.key}
                                        title={row.name}
                                        onMouseEnter={() => setHover(row.key)}
                                        onMouseLeave={() => setHover(undefined)}
                                        onClick={() => select(row.key)}
                                        onDoubleClick={openSource}
                                        onKeyDown={(e) => {
                                          if (e.key === 'Enter' && row.id) {
                                            e.preventDefault();
                                            if (!e.repeat) openSource();
                                          }
                                        }}
                                      >
                                        {row.builtin ? <Server size={14} /> : <Plug size={14} />}
                                        <span>{row.name}</span>
                                        {sourceTags.length > 0 ? (
                                          <small className={styles.sourceTagCount}>
                                            {sourceTags.length.toLocaleString()}
                                          </small>
                                        ) : localBroker || isMqttBroker ? (
                                          <ListTree size={12} />
                                        ) : null}
                                      </button>
                                    </div>
                                    {pointsOpen && (
                                      <div className={styles.sourcePointsBody}>
                                        {localBroker && sourceObj && <LocalBrokerTopics sourceId={sourceObj.id} />}
                                        {isMqttBroker && sourceObj && (
                                          <BrokerTopicTree key={sourceObj.id} sources={[sourceObj]} />
                                        )}
                                        {sourceTags.length > 0 && (
                                          <SourceTagList
                                            tags={sourceTags}
                                            nodeId={site?.nodeId}
                                            streams={site?.streams ?? data.streams}
                                            allowReadback={!site}
                                            externalQuery={sourceMatchedByTag.has(row.key) ? search : undefined}
                                            onHoverStream={
                                              site
                                                ? (id) =>
                                                    setHover(
                                                      id === undefined ? undefined : 'stream:' + site.nodeId + '/' + id
                                                    )
                                                : handleHoverTagStream
                                            }
                                            onOpenStream={
                                              site ? (id) => openSiteResource(site.nodeId, 'stream', id) : openStream
                                            }
                                            onRevealCollection={metadataAllowed ? handleRevealCollection : undefined}
                                            onOpenAllTags={
                                              site ? () => openSiteResource(site.nodeId, 'tags') : openAllTags
                                            }
                                          />
                                        )}
                                      </div>
                                    )}
                                  </div>
                                );
                              })}
                          </div>
                        );
                      })}
                  </div>
                );
              })}
            </div>
          </section>
          <svg
            className={styles.lines}
            viewBox={`0 0 1000 ${layout.height}`}
            preserveAspectRatio="none"
            aria-hidden="true"
          >
            <defs>
              {Object.entries(arrowColors).map(([tone, color]) => (
                <marker
                  key={tone}
                  id={`${arrowId}-${tone}`}
                  viewBox="0 0 8 8"
                  refX="7"
                  refY="4"
                  markerUnits="userSpaceOnUse"
                  markerWidth="5"
                  markerHeight="7"
                  orient="auto-start-reverse"
                >
                  <path
                    d="M 2 1 L 7 4 L 2 7"
                    fill="none"
                    stroke={color}
                    strokeWidth="1.3"
                    strokeLinecap="round"
                    strokeLinejoin="round"
                  />
                </marker>
              ))}
            </defs>
            {visibleStreams.map((stream) => {
              const key = stream.key,
                anchor = layout.streams[key];
              if (!anchor) return null;
              const active = activeStreams.has(key);
              const state = flowState(stream);
              const issue = state === 'issue';
              const connected = state === 'connected';
              const segments = connectionPaths(
                lines.get(key) ?? [],
                anchor,
                layout.sources,
                layout.targets,
                selectedStreams.has(key)
              );
              return (
                <g
                  key={key}
                  opacity={focus && !active ? 0.5 : 1}
                  onMouseEnter={() => setHover(key)}
                  onMouseLeave={() => setHover(undefined)}
                  onClick={() => select(key)}
                  onDoubleClick={() => openFlowStream(stream)}
                >
                  {segments.map(({ key: segment, path, input, read, write }) => {
                    const unrelated = input && focus?.startsWith('source:') && input !== layout.sources[focus]?.id;
                    const lit = active && !unrelated;
                    const tone = unrelated
                      ? 'muted'
                      : issue
                        ? 'issue'
                        : (!focus || lit) && connected
                          ? 'connected'
                          : 'muted';
                    return (
                      <g key={segment} color={arrowColors[tone]} opacity={unrelated ? 0.5 : 1}>
                        <path
                          d={path}
                          className={styles.line}
                          strokeDasharray={issue ? '5 4' : connected ? undefined : '3 5'}
                          opacity={lit ? 1 : !focus && connected ? 0.4 : 0.45}
                          markerStart={read ? `url(#${arrowId}-${tone})` : undefined}
                          markerEnd={write ? `url(#${arrowId}-${tone})` : undefined}
                        />
                        <path d={path} className={styles.hit} />
                      </g>
                    );
                  })}
                </g>
              );
            })}
          </svg>
          <OffscreenCollections targets={layout.targets} targetKeys={[...selectedTargets]} onReveal={revealTarget} />
          <section className={styles.streams}>
            <header>{t('NamespaceView.streams')}</header>
            <div className={styles.scrollArea} data-stream-viewport>
              {visibleStreams.map((stream) => {
                const key = stream.key;
                const state = flowState(stream);
                const statusLabel =
                  state === 'connected'
                    ? undefined
                    : t(
                        stream.executionState
                          ? 'SourceStream.execution.' + stream.executionState
                          : 'SourceStream.status.' + stream.status
                      );
                const active = activeStreams.has(key);
                return (
                  <button
                    key={key}
                    data-flow-stream={key}
                    className={styles.streamCard}
                    aria-pressed={selection === key}
                    data-related={active}
                    data-dimmed={!!focus && !active}
                    data-issue={state === 'issue'}
                    aria-label={statusLabel ? `${stream.name} · ${statusLabel}` : stream.name}
                    title={stream.name}
                    onMouseEnter={() => setHover(key)}
                    onMouseLeave={() => setHover(undefined)}
                    onClick={() => select(key)}
                    onDoubleClick={() => openFlowStream(stream)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') {
                        e.preventDefault();
                        if (!e.repeat) openFlowStream(stream);
                      }
                    }}
                  >
                    <GitBranch size={12} />
                    <span>
                      {stream.nodeId ? sites.find((site) => site.nodeId === stream.nodeId)?.name + ' · ' : ''}
                      {stream.name}
                    </span>
                    {statusLabel && (
                      <i className={styles.statusDot} data-state={state} title={statusLabel} aria-hidden="true" />
                    )}
                  </button>
                );
              })}
            </div>
          </section>
          {metadataAllowed && (
            <div
              className={styles.treePanel}
              onMouseOver={(e) =>
                setHover((e.target as Element).closest<HTMLElement>('[data-connect-anchor]')?.dataset.connectAnchor)
              }
              onMouseLeave={() => setHover(undefined)}
            >
              {renderTree({
                onSelect: (id, kind) => select(resourceKey('metadata', kind, id)),
                highlighted,
                focused: !!focus,
                selected: revealedTarget ?? (selection?.startsWith('metadata:') ? selection : undefined),
              })}
            </div>
          )}
          {loading ? (
            <div className={styles.empty}>
              <Spin />
            </div>
          ) : (
            !failed &&
            !visibleStreams.length && (
              <div className={styles.empty}>
                <span>{t('NamespaceView.emptyFlow')}</span>
              </div>
            )
          )}
        </div>
      </div>
    </section>
  );
}

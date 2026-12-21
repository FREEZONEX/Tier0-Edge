import { useEffect, useState } from 'react';
import { getCollaborationNode } from '@/apis/core-api/fleet-acquisition';
import { collectionSyncAction } from '@/apis/core-api/fleet-resources';
import { fleetNativeSources } from '@/apis/core-api/fleet-native-sources';
import {
  loadConnectPages,
  type ConnectStream,
  type ConnectSource,
  type ConnectResource,
  projectConnectSource,
  projectConnectStream,
} from '@/apis/core-api/connect-workspace';
import { extractFlowTags, type FlowTagRow } from './flow-tag-table';
import { useBaseStore } from '@/stores/base';
import { hasPermission } from '@/utils/auth';
import { ButtonPermission } from '@/common-types/button-permission';
import type { UnsMetadata } from '@/apis/core-api/uns-metadata';
import { resourceKey, type ConnectRelation } from '../../source-stream/connect-model';

type SyncTable = { id: string; targetCollectionId: string; selected: boolean; synced: boolean };
type SiteSource = ConnectSource & { key: string };
type SiteStream = ConnectStream & { key: string; nodeId: string };
type SiteFlow = {
  partial: boolean;
  nodeId: string;
  name: string;
  sources: SiteSource[];
  replicas: Map<string, ConnectResource>;
  streams: SiteStream[];
  relations: ConnectRelation[];
};

async function loadSiteFlow(
  nodeId: string,
  targetRows: Map<string, UnsMetadata>,
  sourceAllowed: boolean,
  signal: AbortSignal
): Promise<SiteFlow> {
  const [catalog, { node }] = await Promise.all([
    loadConnectPages<SyncTable>(async (page) => {
      const result = await collectionSyncAction<{ items: SyncTable[]; total: number }>('catalog', { nodeId, page });
      return { list: result.items, total: result.total };
    }, signal),
    getCollaborationNode(nodeId),
  ]);
  if (catalog.truncated) throw new Error('Incomplete synchronization catalog');
  const site: SiteFlow = {
    partial: false,
    nodeId,
    name: node.name || nodeId,
    sources: [],
    replicas: new Map(),
    streams: [],
    relations: [],
  };
  const tables = new Map(
    catalog.list
      .filter((row) => row.selected && row.synced && targetRows.has(row.targetCollectionId))
      .map((row) => [row.id, row.targetCollectionId])
  );
  if (!tables.size) return site;
  const { api } = fleetNativeSources(nodeId, { listDocuments: false });
  const [streams, sources] = await Promise.all([
    loadConnectPages((page, size) => api.streams({ page, size }, { signal }), signal),
    sourceAllowed
      ? loadConnectPages((page, size) => api.sources({ page, size }, signal), signal)
      : { list: [], truncated: false },
  ]);
  if (streams.truncated || sources.truncated) throw new Error('Incomplete site topology');
  const sourceIds = new Set<string>();
  for (const row of streams.list) {
    const stream = projectConnectStream(row);
    if (!row.activeVersion) continue;
    const flow = row.collectionFlow;
    if (!flow) {
      site.partial = true;
      continue;
    }
    const targets = new Set(flow.collectionIds.map((id) => tables.get(id)).filter((id): id is string => !!id));
    if (!targets.size) continue;
    const key = 'stream:' + nodeId + '/' + stream.id;
    site.streams.push({ ...stream, key, nodeId });
    for (const id of targets) {
      const to = resourceKey('metadata', 'collection', id);
      site.relations.push({ id: JSON.stringify([key, to]), from: key, to, kind: 'write' });
    }
    if (!sourceAllowed) continue;
    for (const id of flow.sourceIds) {
      sourceIds.add(id);
      const from = 'source:' + nodeId + '/' + id;
      site.relations.push({ id: JSON.stringify([from, key]), from, to: key, kind: 'dependency' });
    }
  }
  site.sources = sources.list
    .filter((row) => sourceIds.has(String(row.id)))
    .map((row) => ({ ...projectConnectSource(row), key: 'source:' + nodeId + '/' + row.id }));

  for (const [id, target] of tables) {
    const replica = targetRows.get(target)!;
    site.replicas.set(id, {
      id: target,
      kind: 'collection',
      name: replica.data.name || id,
      hasSamples: !!replica.data.sampleSchema,
    });
  }
  return site;
}

async function loadSiteTags(site: SiteFlow, signal: AbortSignal) {
  const { api } = fleetNativeSources(site.nodeId);
  const resources = [...site.replicas].map(([id, replica]) => ({ ...replica, id }));
  const tags: FlowTagRow[] = [];
  let partial = false;
  for (let start = 0; start < site.streams.length; start += 4) {
    signal.throwIfAborted();
    const pages = await Promise.allSettled(
      site.streams.slice(start, start + 4).map(async (stream) => {
        const detail = await api.stream(stream.id, { signal, _noMessage: true });
        const flow = detail.collectionFlow;
        if (detail.activeVersion !== stream.activeVersion || !detail.manifest || !flow)
          throw new Error('Active stream unavailable');
        const published = projectConnectStream(detail);
        const rows = extractFlowTags({ sources: site.sources, streams: [published], resources });
        return rows.flatMap((tag) => {
          if (!flow.sourceIds.includes(String(tag.sourceId))) return [];
          if (!tag.targetCollectionId) return [tag];
          const replica = site.replicas.get(tag.targetCollectionId);
          if (!replica || !flow.collectionIds.includes(tag.targetCollectionId)) return [];
          return [{ ...tag, targetCollectionId: replica.id, edgeCollectionId: tag.targetCollectionId }];
        });
      })
    );
    for (const result of pages) {
      if (result.status === 'fulfilled') tags.push(...result.value);
      else partial = true;
    }
  }
  return { tags, partial };
}

type SiteTagPage = Awaited<ReturnType<typeof loadSiteTags>>;

export function useSiteFlowTags(sites: SiteFlow[], requested: string) {
  const allowed = useBaseStore(() => hasPermission(ButtonPermission['uns.streamManage']));
  const [state, setState] = useState<{ sites: SiteFlow[]; pages: Map<string, SiteTagPage> }>();
  useEffect(() => {
    const controller = new AbortController();
    setState(undefined);
    if (!allowed || !requested) return;
    const ids = new Set(requested.split(','));
    const pending = sites.filter((site) => ids.has(site.nodeId));
    const load = async () => {
      for (let start = 0; start < pending.length; start += 4) {
        if (controller.signal.aborted) return;
        await Promise.all(
          pending.slice(start, start + 4).map(async (site) => {
            const page = await loadSiteTags(site, controller.signal);
            if (!controller.signal.aborted)
              setState((prev) => ({ sites, pages: new Map(prev?.pages).set(site.nodeId, page) }));
          })
        );
      }
    };
    void load().catch(() => {
      /* Aborted between pages. Individual requests report partial results. */
    });
    return () => controller.abort();
  }, [sites, requested, allowed]);
  return allowed && state?.sites === sites ? state.pages : undefined;
}

export function useSiteFlows(items: UnsMetadata[], enabled: boolean, sourceAllowed: boolean, refresh: number) {
  const [state, setState] = useState<{ sites: SiteFlow[]; partial: boolean }>({ sites: [], partial: false });
  useEffect(() => {
    const controller = new AbortController();
    setState({ sites: [], partial: false });
    if (!enabled) return;
    const origins = new Map<string, Map<string, UnsMetadata>>();
    for (const item of items) {
      if (item.kind !== 'collection' || item.mountId || !item.originNodeId) continue;
      const replicas = origins.get(item.originNodeId) ?? new Map<string, UnsMetadata>();
      replicas.set(item.id, item);
      origins.set(item.originNodeId, replicas);
    }
    // Bound concurrent site requests when many sites contribute to the namespace.
    const load = async () => {
      const entries = [...origins];
      const sites: SiteFlow[] = [];
      let partial = false;
      for (let start = 0; start < entries.length; start += 4) {
        controller.signal.throwIfAborted();
        const results = await Promise.allSettled(
          entries
            .slice(start, start + 4)
            .map(([nodeId, ids]) => loadSiteFlow(nodeId, ids, sourceAllowed, controller.signal))
        );
        for (const result of results) {
          if (result.status === 'fulfilled') {
            sites.push(result.value);
            partial ||= result.value.partial;
          } else partial = true;
        }
      }
      if (!controller.signal.aborted) setState({ sites, partial });
    };
    void load().catch(() => {
      if (!controller.signal.aborted) setState({ sites: [], partial: true });
    });
    return () => controller.abort();
  }, [items, enabled, sourceAllowed, refresh]);
  return state;
}

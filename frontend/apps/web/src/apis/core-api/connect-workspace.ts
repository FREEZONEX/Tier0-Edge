import { hasRuntimeID } from './runtime-int64.ts';
import { isProgramDocument, sourceStreamApi, type ProgramManifest, type Source, type Stream } from './source-stream';
import { unpackAcquisition } from '@/pages/uns/components/source-stream/opcua-saved-points';
import { workflowRecordBindings } from '@/pages/uns/components/source-stream/program-workflow';
import { metadataPage } from './uns-v2';
import type { UnsMetadata } from './uns-metadata';

export type ConnectCategory = 'industrial' | 'api' | 'business';
export type ConnectSource = Pick<Source, 'id' | 'name' | 'protocol' | 'builtin' | 'health' | 'configRevision'> & {
  healthMessage?: string;
  desiredState?: Source['desiredState'];
  lastDataAt?: number;
  category: ConnectCategory;
  role: 'client' | 'server';
};
export type ConnectStream = Pick<
  Stream,
  'id' | 'name' | 'status' | 'executionState' | 'activeVersion' | 'collectionFlow'
> & {
  editable: boolean;
  alarmEntryId?: string;
  active?: ProgramManifest;
  draft?: ProgramManifest;
  /** Redacted UI authoring metadata (tagTable / acquisition / writeback) for Data Flow Tag Table view. */
  extensions?: Record<string, unknown>;
  recordBindings?: ReturnType<typeof workflowRecordBindings>;
};
export type ConnectResource = {
  id: string;
  kind: 'directory' | 'topic' | 'collection';
  name: string;
  parentId?: string;
  hasSamples?: boolean;
  sampleSchema?: UnsMetadata['data']['sampleSchema'];
  sampleSchemaMode?: UnsMetadata['data']['sampleSchemaMode'];
};
export type ConnectWorkspaceData = {
  sources: ConnectSource[];
  streams: ConnectStream[];
  resources: ConnectResource[];
  unavailable: ('sources' | 'streams' | 'resources')[];
  truncated: ('sources' | 'streams' | 'resources')[];
};

const PAGE_SIZE = 100;
const MAX_ITEMS = 2000;

// 有界分页，遇到空页/重复页明确失败，不能把未加载对象解释为无依赖。
export async function loadConnectPages<T extends { id: string | number }>(
  fetchPage: (page: number, size: number) => Promise<{ list: T[]; total: number } | { list: T[]; hasMore: boolean }>,
  signal: AbortSignal,
  keyOf: (row: T) => string = (row) => String(row.id)
) {
  const rows = new Map<string, T>();
  for (let page = 1; ; page++) {
    signal.throwIfAborted();
    const result = await fetchPage(page, PAGE_SIZE);
    signal.throwIfAborted();
    const previous = rows.size;
    for (const row of result.list) rows.set(keyOf(row), row);
    if ('hasMore' in result ? !result.hasMore : rows.size >= result.total)
      return { list: [...rows.values()], truncated: false };
    if (rows.size === previous) throw new Error('Incomplete Connect workspace page');
    if (rows.size >= MAX_ITEMS) return { list: [...rows.values()], truncated: true };
  }
}

export function projectConnectSource(source: Source): ConnectSource {
  return {
    id: source.id,
    ...(source.builtin && { builtin: source.builtin }),
    name: source.name,
    protocol: source.protocol,
    health: source.health,
    configRevision: source.configRevision,
    ...(source.healthMessage ? { healthMessage: source.healthMessage } : {}),
    ...(source.desiredState ? { desiredState: source.desiredState } : {}),
    ...(source.lastDataAt ? { lastDataAt: source.lastDataAt } : {}),
    role: source.document?.role || 'client',
    category: source.document?.sourceType
      ? 'business'
      : ['http-api', 'oauth2'].includes(source.protocol)
        ? 'api'
        : 'industrial',
  };
}

export function projectConnectStream(stream: Stream): ConnectStream {
  const project = (manifest?: ProgramManifest) =>
    manifest && {
      sources: manifest.sources.map(({ id, resources }) => ({ id, resources: [...(resources ?? [])] })),
      topics: manifest.topics.map((reference) => ({ ...reference })),
      entries: [],
    };
  const doc = hasRuntimeID(stream.activeVersion) ? stream.activeDocument : stream.document;
  const recordBindings = isProgramDocument(doc) ? workflowRecordBindings(doc) : [];
  const rawExtensions =
    doc && isProgramDocument(doc) ? (doc.extensions as Record<string, unknown> | undefined) : undefined;
  const extensions =
    rawExtensions &&
    (rawExtensions.tagTable || rawExtensions.acquisition || rawExtensions.opcuaCollection || rawExtensions.writeback)
      ? {
          ...(rawExtensions.tagTable ? { tagTable: rawExtensions.tagTable } : {}),
          ...(rawExtensions.opcuaCollection
            ? { opcuaCollection: isProgramDocument(doc) ? unpackAcquisition(doc) : undefined }
            : {}),
          ...(rawExtensions.acquisition ? { acquisition: rawExtensions.acquisition } : {}),
          ...(rawExtensions.writeback ? { writeback: rawExtensions.writeback } : {}),
        }
      : undefined;
  return {
    id: stream.id,
    name: stream.name,
    status: stream.status,
    executionState: stream.executionState,
    activeVersion: stream.activeVersion,
    alarmEntryId: stream.manifest?.entries?.length === 1 ? stream.manifest.entries[0].id : undefined,
    editable: !!stream.document && isProgramDocument(stream.document),
    active: hasRuntimeID(stream.activeVersion) ? project(stream.manifest) : undefined,
    draft: project(stream.draftManifest),
    collectionFlow: stream.collectionFlow,
    ...(extensions ? { extensions } : {}),
    ...(recordBindings.length ? { recordBindings } : {}),
  };
}

export type WorkspaceMetadataPage = (
  page: number,
  size: number,
  signal: AbortSignal
) => Promise<{ list: UnsMetadata[]; total: number } | { list: UnsMetadata[]; hasMore: boolean }>;

export const localWorkspaceMetadata: WorkspaceMetadataPage = (page, size, signal) =>
  metadataPage<UnsMetadata>(['directory', 'topic', 'collection'], { page, size }, signal);

async function loadWorkspaceStreams(api: typeof sourceStreamApi, signal: AbortSignal, includeDocuments: boolean) {
  const result = await loadConnectPages((page, size) => api.streams({ page, size }, { signal }), signal);
  const streams = [...result.list];
  let partial = false;
  if (includeDocuments) {
    // 共享列表只返回摘要；点位需要的文档由原有对象级接口按同一节点和权限读取。
    for (let start = 0; start < streams.length; start += 4) {
      signal.throwIfAborted();
      const batch = streams.slice(start, start + 4);
      const details = await Promise.allSettled(
        batch.map((stream) => api.stream(stream.id, { signal, _noMessage: true }))
      );
      signal.throwIfAborted();
      for (let index = 0; index < details.length; index++) {
        const detail = details[index];
        if (detail.status === 'fulfilled' && String(detail.value.id) === String(batch[index].id)) {
          streams[start + index] = { ...batch[index], ...detail.value };
        } else {
          partial = true;
        }
      }
    }
  }
  return { ...result, list: streams.map(projectConnectStream), partial };
}

export async function loadConnectWorkspace(
  allowed: { sources: boolean; streams: boolean; resources: boolean },
  signal: AbortSignal,
  api = sourceStreamApi,
  resourcesPage = localWorkspaceMetadata,
  options?: { streamDocuments?: boolean }
): Promise<ConnectWorkspaceData> {
  const kinds = ['sources', 'streams', 'resources'] as const;
  const results = await Promise.allSettled([
    allowed.sources
      ? loadConnectPages((page, size) => api.sources({ page, size }, signal), signal).then((result) => ({
          ...result,
          list: result.list.map(projectConnectSource),
        }))
      : Promise.resolve({ list: [], truncated: false }),
    allowed.streams
      ? loadWorkspaceStreams(api, signal, options?.streamDocuments === true)
      : Promise.resolve({ list: [], truncated: false, partial: false }),
    allowed.resources
      ? loadConnectPages(
          async (page, size) => {
            const result = await resourcesPage(page, size, signal);
            return {
              ...result,
              list: result.list.map((row) => ({
                id: row.id,
                kind: row.kind as ConnectResource['kind'],
                name: row.data.name || row.id,
                parentId: row.data.parentId,
                ...(row.kind === 'collection' && {
                  hasSamples: !!row.data.sampleSchema,
                  sampleSchema: row.data.sampleSchema,
                  sampleSchemaMode: row.data.sampleSchemaMode,
                }),
              })),
            };
          },
          signal,
          (row) => JSON.stringify([row.kind, row.id])
        )
      : Promise.resolve({ list: [], truncated: false }),
  ]);
  signal.throwIfAborted();
  return {
    sources: results[0].status === 'fulfilled' ? (results[0].value.list as ConnectSource[]) : [],
    streams: results[1].status === 'fulfilled' ? (results[1].value.list as ConnectStream[]) : [],
    resources: results[2].status === 'fulfilled' ? (results[2].value.list as ConnectResource[]) : [],
    unavailable: kinds.filter(
      (kind, index) =>
        !allowed[kind] ||
        results[index].status === 'rejected' ||
        (kind === 'streams' && results[1].status === 'fulfilled' && results[1].value.partial)
    ),
    truncated: kinds.filter((_, index) => results[index].status === 'fulfilled' && results[index].value.truncated),
  };
}

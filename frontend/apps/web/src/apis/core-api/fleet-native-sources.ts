import { editSourceDocument } from './source-stream-view';
import { positiveRuntimeInt64, requireRuntimeInt64, type RuntimeInt64 } from './runtime-int64.ts';
import { v4 as uuid } from 'uuid';
import { coreApi } from './core-adapter';
import { sourceStreamApi, type Source, type Stream } from './source-stream';
import { editorStream, editorStreamPage, nativeProgramDocument } from './source-stream-program-codec';
import { metadataApi, type UnsMetadata } from './uns-metadata';
import { fleetMetadata } from './fleet-metadata';
import type { AxiosWrapperRequestConfig } from '@/utils/request';
import { hasPermission } from '@/utils/auth';
import { ButtonPermission } from '@/common-types/button-permission';

// Normalize only native resource envelopes. Protocol resource names and script
// manifests remain strings even when their contents look numeric.
const editorStreamStatusOperations = new Set([
  'streamProgramList',
  'streamDocumentGet',
  'streamDocumentCreate',
  'streamDocumentUpdate',
  'streamDocumentDisable',
  'streamProgramDeploy',
  'streamProgramRollback',
]);

function nativeView<T>(operation: string, value: T): T {
  if (!value || typeof value !== 'object') return value;
  const row = value as Record<string, unknown>;
  for (const key of [
    'id',
    'sourceId',
    'streamId',
    'versionId',
    'activeVersion',
    'pendingVersion',
    'revision',
    'configRevision',
    'sourceRevision',
  ]) {
    // Run IDs are opaque. Only turn older numeric envelopes into strings.
    if (typeof row[key] === 'number') row[key] = requireRuntimeInt64(row[key]);
  }
  if (operation.startsWith('source')) editSourceDocument(row);
  if (operation.startsWith('source') && row.health === 'unknown') row.health = 'unverified';
  if (editorStreamStatusOperations.has(operation) && row.status === 'active') row.status = 'enabled';
  if ((operation === 'streamRunsList' || operation === 'streamRunGet') && row.status === 'completed') {
    row.status = 'succeeded';
  }
  if (Array.isArray(row.list)) row.list = row.list.map((item) => nativeView(operation, item));
  if (operation === 'streamRunsList' && Array.isArray(row.items)) {
    row.items = row.items.map((item) => nativeView(operation, item));
  }
  return value;
}

type SourceState = NonNullable<Source['desiredState']>;
type SourceStateImpact = {
  impactRevision: string;
  counts: { activeRelease: number; draft: number; historicalRelease: number };
};

const executeFleetRuntime = <T>(
  nodeId: string,
  operation: string,
  data: object,
  options?: AxiosWrapperRequestConfig
): Promise<T> => coreApi.post('/v2/fleet/runtime/execute', { nodeId, operation, data }, options);

export type FleetNamedRuntimeKind = 'source' | 'stream';
export type FleetNamedMetadataKind = 'collection' | 'directory' | 'topic';

export async function readFleetRuntimeName(
  nodeId: string,
  kind: FleetNamedRuntimeKind,
  id: string,
  signal: AbortSignal
) {
  const { name } = await executeFleetRuntime<{ name?: string }>(
    nodeId,
    kind === 'source' ? 'sourceDocumentGet' : 'streamDocumentGet',
    { id, view: 'summary' },
    { signal, _noMessage: true }
  );
  return name;
}

export async function readFleetMetadataNames(
  nodeId: string,
  kind: FleetNamedMetadataKind,
  ids: string[],
  signal: AbortSignal
) {
  const { items } = await executeFleetRuntime<{ items: UnsMetadata[] }>(
    nodeId,
    'metadataFind',
    { kind, state: 'all', filter: { _id: { $in: ids } }, projection: { name: 1 }, limit: ids.length },
    { signal, _noMessage: true }
  );
  return items;
}

export function fleetNativeSources(nodeId: string, options?: { listDocuments?: boolean; scopedStreams?: boolean }) {
  const call = async <T>(operation: string, data: object, options?: AxiosWrapperRequestConfig) => {
    const wire = { ...data } as Record<string, unknown>;
    for (const key of ['expectedRevision', 'expectedSourceRevision', 'configRevision']) {
      if (wire[key] != null) wire[key] = requireRuntimeInt64(wire[key]);
    }
    return nativeView(operation, await executeFleetRuntime<T>(nodeId, operation, wire, options));
  };
  const write = <T>(operation: string, data: object, options?: AxiosWrapperRequestConfig) =>
    call<T>(operation, { dryRun: false, idempotencyKey: uuid(), ...data }, { timeout: 60000, ...options });
  const id = (value?: RuntimeInt64) => positiveRuntimeInt64(value);
  const fullSource = () => hasPermission(ButtonPermission['uns.sourceManage']);
  const fullStream = () => options?.scopedStreams || hasPermission(ButtonPermission['uns.streamManage']);
  const summaryLists = options?.listDocuments === false;
  const listRequestOptions = summaryLists ? { _noMessage: true } : undefined;
  const api: typeof sourceStreamApi = {
    protocols: () => call('sourceProtocolsList', {}),
    sources: (params = {}, signal) =>
      call(
        'sourceDocumentList',
        { ...params, includeDocument: !summaryLists && fullSource() },
        { signal, ...listRequestOptions }
      ),
    source: (sourceId, options) =>
      call('sourceDocumentGet', { id: id(sourceId), view: fullSource() ? 'full' : 'summary' }, options),
    createSource: (document) => write('sourceDocumentCreate', { document }),
    createSourceDocument: (document, credentials, idempotencyKey, options) =>
      write('sourceDocumentCreate', { document, credentials, idempotencyKey }, options),
    updateSource: (sourceId, document, mutation, options) =>
      write('sourceDocumentUpdate', { id: id(sourceId), document, ...mutation }, options),
    deleteSource: (sourceId, mutation) => write('sourceDocumentDelete', { id: id(sourceId), ...mutation }),
    impact: async (sourceId) => {
      const source = await api.source(sourceId);
      return call('sourceImpact', { id: id(sourceId), expectedRevision: source.revision });
    },
    probe: (sourceId, _document, mode = 'connection', options) =>
      write('sourceProbe', { id: id(sourceId), mode, timeoutMs: 10000 }, options),
    certificateStatus: (sourceId, expectedRevision, signal) =>
      coreApi.post(
        '/v2/fleet/runtime/execute',
        {
          nodeId,
          operation: 'sourceCertificateStatus',
          data: { id: id(sourceId), expectedRevision },
        },
        { signal, _noMessage: true }
      ),
    opcuaEndpoints: (endpoint, signal) => call('sourceOpcuaEndpoints', { endpoint }, { signal }),
    opcdaServers: (endpoint, username, secret, timeoutMs = 5000, signal) =>
      call('sourceOpcdaServers', { endpoint, username, secret, timeoutMs }, { signal }),
    opcdaServersForSource: (sourceId, timeoutMs = 5000, signal) =>
      call('sourceOpcdaServers', { id: id(sourceId), timeoutMs }, { signal }),
    browseOpcdaSelection: (sourceId, expectedRevision, parentResourceRef) =>
      call(
        'sourceOpcdaPointsDiscover',
        { id: id(sourceId), expectedRevision, parentResourceRef },
        { timeout: 60000 }
      ),
    resourceCatalog: (sourceId, configRevision) => call('sourceResourceCatalog', { id: id(sourceId), configRevision }),
    resourcePreview: (sourceId, configRevision, resourceRef) =>
      call('sourceResourceRead', { id: id(sourceId), configRevision, resourceRef }),
    observation: (streamId, signal) => call('streamObservationGet', { id: id(streamId) }, { signal }),
    browseOpcuaSelection: (sourceId, expectedRevision, parentResourceRef) =>
      write('sourceOpcuaPointsDiscover', {
        id: id(sourceId),
        expectedRevision,
        ...(parentResourceRef && { parentResourceRef }),
        selectionOnly: true,
      }),
    discover: (sourceId, expectedRevision, parentResourceRef = '', resourceRefs) =>
      write(parentResourceRef || resourceRefs ? 'sourceOpcuaPointsDiscover' : 'sourceDiscover', {
        id: id(sourceId),
        expectedRevision,
        ...(resourceRefs ? { resourceRefs } : parentResourceRef ? { parentResourceRef } : {}),
      }),
    credentials: (sourceId, input, options) => {
      const { expectedRevision, confirmedImpactRevision, ...credentials } = input;
      return write(
        'sourceNativeCredentialsUpdate',
        {
          id: id(sourceId),
          expectedRevision,
          confirmedImpactRevision,
          credentials,
        },
        options
      );
    },
    oauthStart: (sourceId, redirectUri) => write('sourceNativeOAuthStart', { id: id(sourceId), redirectUri }),
    oauthComplete: (sourceId, state, code) => write('sourceNativeOAuthComplete', { id: id(sourceId), state, code }),
    streams: (params = {}, options) =>
      editorStreamPage(
        call(
          'streamProgramList',
          { ...params, sourceId: id(params.sourceId) },
          { ...(options instanceof AbortSignal ? { signal: options } : options), ...listRequestOptions }
        )
      ),
    stream: (streamId, options) =>
      editorStream(call('streamDocumentGet', { id: id(streamId), view: fullStream() ? 'full' : 'summary' }, options)),
    createStream: (document) =>
      editorStream(write('streamDocumentCreate', { document: nativeProgramDocument(document) })),
    updateStream: (streamId, document, mutation) =>
      editorStream(
        write('streamDocumentUpdate', { id: id(streamId), document: nativeProgramDocument(document), ...mutation })
      ),
    deleteStream: (streamId, mutation) => write('streamProgramDelete', { id: id(streamId), ...mutation }),
    validate: (document, expectedSourceRevision, options) =>
      call('streamDocumentValidate', { program: nativeProgramDocument(document), expectedSourceRevision }, options),
    test: (document, input, expectedSourceRevision, phase, entryId) =>
      write('streamProgramTest', {
        document: nativeProgramDocument(document),
        input,
        expectedSourceRevision,
        phase,
        entryId,
      }),
    sample: () => Promise.reject(new Error('Legacy sample preview is unavailable for native programs')),
    deploy: (streamId, expectedRevision, expectedSourceRevision, options) =>
      editorStream(
        write('streamProgramDeploy', { id: id(streamId), expectedRevision, expectedSourceRevision }, options)
      ),
    disable: (streamId, { expectedRevision, expectedActiveVersion }) =>
      editorStream(
        write('streamDocumentDisable', {
          id: id(streamId),
          expectedRevision,
          expectedActiveVersion: String(expectedActiveVersion),
        })
      ),
    versions: (streamId, page = 1) => call('streamProgramVersionsList', { id: id(streamId), page, size: 20 }),
    rollback: (streamId, versionId, expectedRevision, expectedSourceRevision) =>
      editorStream(
        write('streamProgramRollback', {
          id: id(streamId),
          versionId: id(versionId),
          expectedRevision,
          expectedSourceRevision,
        })
      ),
    invoke: (streamId, expectedActiveVersion, input, idempotencyKey, entryId) =>
      write('streamProgramInvoke', {
        id: id(streamId),
        expectedActiveVersion: id(expectedActiveVersion),
        input,
        idempotencyKey,
        entryId,
        timeoutMs: 30000,
      }),
    streamPoints: () => Promise.reject(new Error('Subscription details are only available locally')),
    diagnosticGroups: (streamId, window, page, size, signal) =>
      call('streamDiagnosticRecords', { id: id(streamId), ...window, page, size }, { signal }),
    diagnosticReceipts: (streamId, window, group, page, size, signal) =>
      coreApi.post(
        '/v2/fleet/runtime/execute',
        { nodeId, operation: 'streamDiagnosticRecords', data: { id: id(streamId), ...window, group, page, size } },
        { signal }
      ),
    runs: (params = {}, signal) => {
      const { streamId, sourceId, topicId, ...rest } = params;
      return call(
        'streamRunsList',
        { ...rest, id: id(streamId), sourceId: id(sourceId), topicId: id(topicId) },
        { signal }
      );
    },
    run: (runId, signal) => call('streamRunGet', { runId }, { signal }),
    relations: () => Promise.reject(new Error('Legacy Topic relations are unavailable in Fleet')),
  };
  const metadata = fleetMetadata(nodeId);
  const findMetadata: typeof metadataApi.find = async (kind, identity, archived = false, signal) => {
    const result = await call<{ items: UnsMetadata[] }>(
      'metadataFind',
      {
        kind: kind === 'folder' ? 'directory' : kind,
        filter: { _id: identity },
        limit: 1,
        state: archived ? 'deleted' : 'active',
      },
      { signal }
    );
    return result.items[0];
  };
  const lifecycle = {
    sourceStateImpact: (source: Source, desiredState: SourceState, signal: AbortSignal) =>
      call<SourceStateImpact>(
        'sourceImpact',
        {
          id: id(source.id),
          expectedRevision: source.revision,
          action: desiredState === 'enabled' ? 'enable' : 'disable',
          size: 1,
        },
        { signal, _noMessage: true }
      ),
    setSourceState: (source: Source, desiredState: SourceState, confirmedImpactRevision: string) =>
      write<Source>(
        'sourceDocumentStateUpdate',
        { id: id(source.id), expectedRevision: source.revision, desiredState, confirmedImpactRevision },
        { _noMessage: true }
      ),
    startStream: (stream: Stream) =>
      write<Stream>(
        'streamProgramRollback',
        {
          id: id(stream.id),
          versionId: String(stream.activeVersion),
          expectedRevision: stream.revision,
          expectedActiveVersion: String(stream.activeVersion),
        },
        { _noMessage: true }
      ),
    stopStream: (stream: Stream) =>
      write<Stream>(
        'streamDocumentDisable',
        { id: id(stream.id), expectedRevision: stream.revision, expectedActiveVersion: String(stream.activeVersion) },
        { _noMessage: true }
      ),
  };
  return {
    api,
    lifecycle,
    nodeId,
    loadMetadata: metadata.load,
    workspaceMetadata: metadata.workspaceMetadata,
    dataAction: metadata.dataAction,
    saveMetadata: metadata.save,
    findMetadata,
    readOnly: false,
    engineerSite: undefined,
  };
}

export type FleetResourceLifecycle = ReturnType<typeof fleetNativeSources>['lifecycle'];

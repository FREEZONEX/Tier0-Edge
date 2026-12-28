import { editSourceDocument } from './source-stream-view';
import { legacyRuntimeInt64, positiveRuntimeInt64, requireRuntimeInt64, type RuntimeInt64 } from './runtime-int64.ts';
import { v4 as uuid } from 'uuid';
import { checkStreamPublishReadiness } from './capabilities';
import { coreApi } from './core-adapter';
import { editorStream, editorStreamPage, nativeProgramDocument } from './source-stream-program-codec';
import { ApiWrapper, type AxiosWrapperRequestConfig } from '@/utils/request';

export { isProgramDocument } from './source-stream-program-codec';
const sourceDocumentApi = new ApiWrapper('/api/core/v2/uns/sources/documents');
const sourceCheckApi = new ApiWrapper('/api/core/v2/uns/sources');
const streamObservationApi = new ApiWrapper('/api/core/v2/uns/streams');
export interface StreamObservation {
  id: RuntimeInt64;
  opcuaAcquisition?: OpcuaAcquisition[];
  revision: RuntimeInt64;
  activeVersion: RuntimeInt64;
  window: { from: number; to: number };
  activity?: {
    from: number;
    to: number;
    lastInputAt?: number;
    lastWriteAt?: number;
    lastWriteWaitMs?: number;
    minutes: { bucketStart: number; inputs: number; committedWrites: number; issueCount?: number }[];
    incidents: {
      bucketStart: number;
      entryId: string;
      status: string;
      errorCode: string;
      occurrences: number;
      firstAt: number;
      lastAt: number;
      firstRunId: string;
    }[];
  };
  diagnostics: {
    release: string;
    streamRevision: number;
    state: string;
    stage: string;
    evidence: {
      acquisitionFailures?: number;
      admittedRuns: number;
      completedRuns: number;
      failedRuns: number;
      pendingRuns: number;
      unknownRuns: number;
      droppedRuns: number;
      commitEvidenceRuns: number;
      zeroOutputRuns: number;
      committedWrites: number;
      localAcceptedRuns: number;
    };
    latestRun: {
      entryId?: string;
      diagnosticAt?: number;
      diagnosticCode?: string;
      id: string;
      status: string;
      versionId: RuntimeInt64;
      createdAt: number;
      error?: { code: string; stage: string; message: string; repair: string };
    } | null;
  };
}
export interface SourceCheckResult {
  mode: 'connection' | 'data';
  health: 'healthy' | 'unhealthy';
  stage: string;
  errorCode: string;
  message: string;
  checkedAt: number;
  latencyMs: number;
}

export type Protocol =
  | 'tcp'
  | 'kafka'
  | 'mqtt'
  | 'opcua'
  | 'opcda'
  | 'modbus-tcp'
  | 'ethercat'
  | 'io-link'
  | 'keyence-iv2'
  | 'profinet-io'
  | 'profibus-dp'
  | 'ethernet-ip'
  | 'mc-slmp'
  | 'iec104'
  | 'fins'
  | 'ads'
  | 'fanuc-focas'
  | 'dlt645'
  | 'heidenhain-lsv2'
  | 'serial-line'
  | 'mt-sics'
  | 'modbus-rtu'
  | 's7'
  | 'knxnet-ip'
  | 'bacnet-ip'
  | 'snmp'
  | 'usb-hid'
  | 'rtsp'
  | 'http-api'
  | 'oauth2'
  | 'edge-sql'
  | 'file-read'
  | 'open-protocol';
export type AccessModel = 'publish' | 'subscribe' | 'request-reply';
export type JsonObject = Record<string, unknown>;
export interface OPCUAServerNode extends JsonObject {
  id: string;
  name: string;
  nodeClass: 'Variable' | 'Method';
  dataType: 'Double' | 'Int32' | 'Boolean' | 'String';
  direction: 'ingress' | 'egress' | 'bidirectional';
}
export interface IndustrialPoint {
  writable?: boolean;
  writeType?: string;
  id: string;
  address: string;
  count?: number;
}
export interface IndustrialOptions {
  deviceMac?: string;
  controllerMac?: string;
  frameIdentifier?: number;
  masterAddress?: number;
  slaveAddress?: number;
  inputBytes?: number;
  meterAddress?: string;
  operationTimeoutMs?: number;
  destinationUnit?: number;
  commonAddress?: number;
  securityName?: string;
  framing?: 'rtu' | 'ascii';
  unitId?: number;
  baudRate?: number;
  dataBits?: number;
  stopBits?: number;
  parity?: 'none' | 'even' | 'odd';
  points?: IndustrialPoint[];
  writePoints?: { id: string; address: string; count: number; dataType: string }[];
  slot?: number;
  sourceNode?: number;
  destinationNode?: number;
  sourceNetId?: string;
  targetNetId?: string;
  sourcePort?: number;
  targetPort?: number;
}
export interface SourceDocument extends JsonObject {
  connectionCheckTimeoutMs?: number;
  fieldbusTimeoutMs?: number;
  industrial?: IndustrialOptions;
  kafka?: { fetchMaxWaitMs?: number; partitions: { topic: string; partition: number }[]; group?: string };
  camera?: {
    maxFps: number;
    maxWidth: number;
    jpegQuality: number;
    sampling: { mode: 'fixed' };
  };
  tcp?: {
    framing: 'chunk' | 'delimiter' | 'fixed';
    delimiterHex?: string;
    includeDelimiter?: boolean;
    fixedSize?: number;
    maxFrameBytes: number;
    idleTimeoutMs?: number;
  };
  extensions?: JsonObject & { influxdb18?: { database: string }; influxdb2?: { org: string; bucket: string } };
  file?: {
    connectTimeoutMs?: number;
    resources?: { id: string; path: string; tables?: string[] }[];
    directories?: { id: string; path: string; extensions: string[]; format: 'bytes' | 'edifact' }[];
    caCertificate?: string;
    sshHostKey?: string;
  } & JsonObject;
  openProtocol?: {
    controllerName: string;
    cellId: number;
    channelId: number;
    historyStartId?: number;
    historyEndId?: number;
    bufferLimit?: number;
  };
  sql?: {
    queryTimeoutMs?: number;
    insertTargets?: Record<string, { table: string; columns: string[] }>;
    updateTargets?: Record<string, { table: string; columns: string[]; keys: string[] }>;
    procedures?: Record<string, { procedure: string; parameters: string[] }>;
    queries?: Record<string, string>;
    query?: string;
    wms?: JsonObject;
    tlsMode?: string;
    caCertificate?: string;
  };
  sourceType?: string;
  name: string;
  description: string;
  protocol: Protocol;
  role?: 'client' | 'server';
  endpoint: string;
  runtimeLocation: 'local';
  credentialRef?: string;
  http?: {
    responseHeaderTimeoutMs?: number;
    authentication?: 'none' | 'basic' | 'bearer' | 'custom' | 'http';
    caCertificate?: string;
    parameters?: JsonObject;
    headers?: Record<string, string>;
    port?: number;
    anonymous?: boolean;
    oauth?: {
      grantType?: 'authorization_code' | 'client_credentials';
      authorizationUrl: string;
      tokenUrl: string;
      clientId: string;
      clientAuthentication: 'none' | 'client_secret_basic' | 'client_secret_post';
      scopes: string;
    };
  };
  mqtt?: {
    asyncPublish?: boolean;
    keepAliveSeconds?: number;
    deviceIdentity?: boolean;
    publishTopics?: string[];
    payloadFormat?: 'sparkplug-b';
    clientId: string;
    qos?: number;
    topicFilters?: string[];
    subscriptions?: Record<string, number>;
    requestTopic?: string;
    replyTopic?: string;
    replyTopicField?: string;
    correlationField?: string;
    serverSubscribeTopics?: string[];
  };
  opcda?: {
    clsid: string;
    itemIds?: string[];
    writableItemIds?: string[];
    pollIntervalMs?: number;
  };
  opcua?: {
    securityMode: string;
    securityPolicy: string;
    serverCertificate?: string;
    samplingIntervalMs?: number;
    requestTimeoutMs?: number;
    sessionTimeoutMs?: number;
    readBatchSize?: number;
    nodeIds?: string[];
    serverNodes?: OPCUAServerNode[];
  };
  modbus?: {
    unitId: number;
    registrationPacket?: string;
    pollIntervalMs?: number;
    ranges?: { id: string; table: string; address: number; quantity: number; unitId?: number; writable?: boolean }[];
  };
  s7?: {
    rack: number;
    slot: number;
    pollIntervalMs?: number;
    points?: {
      id: string;
      area: string;
      dbNumber?: number;
      start: number;
      size: number;
      dataType: string;
      writable?: boolean;
      unit?: string;
    }[];
  };
  knx?: {
    individualAddress?: string;
    pollIntervalMs?: number;
    points?: { id: string; groupAddress: string; dpt: string; writable?: boolean; unit?: string }[];
  };
  snmp?: {
    authProtocol: 'sha256' | 'sha1';
    pollIntervalMs?: number;
    points?: { id: string; oid: string; unit?: string; writeType?: string }[];
  };
  bacnet?: {
    deviceInstance?: number;
    pollIntervalMs?: number;
    points?: {
      id: string;
      objectType: number;
      instance: number;
      property: number;
      writable?: boolean;
      unit?: string;
    }[];
  };
}
export interface NativeResource {
  id: string;
  name: string;
  models: AccessModel[];
  schema?: unknown;
  metadata?: JsonObject;
}
export interface OpcuaReadBatch {
  batchNumber: number;
  total: number;
  requested: number;
  returned: number;
  good: number;
  bad: number;
  uncertain: number;
  unknown: number;
  unattempted: number;
  durationMs: number;
  cycleDurationMs: number;
  statusCode?: string;
  responseHeaderObserved?: boolean;
}
export interface OpcuaAcquisitionObservation {
  method: 'poll' | 'subscribe';
  stage: string;
  observedAt: number;
  scope: string;
  code?: string;
  message?: string;
  readBatch?: OpcuaReadBatch;
}
export interface OpcuaAcquisition {
  streamId: string;
  versionId: string;
  sourceId: string;
  entryId?: string;
  configRevision: RuntimeInt64;
  latest?: OpcuaAcquisitionObservation;
  lastFailure?: OpcuaAcquisitionObservation;
  batches?: OpcuaAcquisitionObservation[];
}
export interface Source {
  builtin?: 'local-mqtt-broker';
  catalogId?: string;
  sourceType?: string;
  oauthStatus?: 'required' | 'authorized';
  credentialKeys?: string[];
  httpServer?: {
    port: number;
    state: 'stopped' | 'starting' | 'listening' | 'failed';
    routes?: { method: string; path: string; streamId?: RuntimeInt64; streamName?: string }[];
    message?: string;
    url?: string;
  };
  id: RuntimeInt64;
  name: string;
  protocol: Protocol;
  revision: RuntimeInt64;
  configRevision: RuntimeInt64;
  desiredState?: 'enabled' | 'disabled';
  health: 'unverified' | 'healthy' | 'unhealthy';
  healthMessage: string;
  connectionCheck?: SourceCheckResult;
  dataCheck?: SourceCheckResult;
  resources: NativeResource[];
  document: SourceDocument;
  lastDataAt: number;
  checkedAt: number;
  createdAt: number;
  updatedAt: number;
  mqttServer?: {
    endpoint?: string;
    topicPrefix: string;
    usernamePrefix: string;
    clientIdPrefix: string;
    webSocketPath: string;
  };
  opcuaServer?: {
    namespaceUri: string;
    nodeIdPrefix: string;
    usernamePrefix: string;
    access: 'private-listener';
  };
}
export interface Script {
  code: string;
  timeoutMs: number;
}
export interface StreamCollection {
  mqtt?: {
    qos: number;
    requestTopic?: string;
    replyTopic?: string;
    replyTopicField?: string;
    correlationField?: string;
  };
  opcua?: { samplingIntervalMs: number };
  modbus?: {
    pollIntervalMs: number;
    ranges: { id: string; table: string; address: number; quantity: number; unitId?: number; writable?: boolean }[];
  };
}
export interface SourceDependency {
  alias: string;
  sourceId: RuntimeInt64;
  readResources: string[];
}
export interface ProgramTrigger {
  kind: 'manual' | 'interval' | 'source' | 'uns';
  intervalMs?: number;
  sourceAlias?: string;
  resourceRefs?: string[];
  qos?: number;
  topicIds?: number[];
}
export interface StreamProgram {
  sources: SourceDependency[];
  trigger: ProgramTrigger;
}
export interface StreamDocument extends JsonObject {
  collection?: StreamCollection;
  metadataTarget?: MetadataTarget;
  name: string;
  description: string;
  sourceId: RuntimeInt64;
  model: AccessModel;
  nativeResourceRef: string;
  nativeResourceRefs?: string[];
  topicIds: number[];
  script: Script;
  responseScript?: Script;
  program?: StreamProgram;
}
export interface SourceBinding {
  alias: string;
  sourceId: RuntimeInt64;
  configRevision: RuntimeInt64;
}
export interface ScriptStreamDocument extends JsonObject {
  name: string;
  description: string;
  model: 'script';
  sourceId: 0;
  sources: SourceBinding[];
  script: Script;
  topicIds: [];
  collection?: never;
  metadataTarget?: never;
  nativeResourceRef?: never;
  nativeResourceRefs?: never;
  responseScript?: never;
  program?: never;
}
export interface MetadataTarget {
  topicId: string;
  collectionId: string;
  recordId?: string;
  recordIdPath?: string;
  recordPath?: string;
  sampleEnabled?: boolean;
  samplePath?: string;
  timePath?: string;
  qualityPath?: string;
}
export interface ProgramDocument extends JsonObject {
  extensions?: JsonObject & {
    structureNotifications?: {
      sourceId: string;
      entryId: string;
      target?: string;
      outputs?: string[];
      routes?: Record<string, number>;
      folderRoutes?: Record<string, number>;
    };
  };
  name: string;
  description: string;
  script: string;
  timeoutMs: number;
  collection?: never;
  metadataTarget?: never;
  nativeResourceRef?: never;
  nativeResourceRefs?: never;
  topicIds?: never;
  responseScript?: never;
  program?: never;
  sources?: {
    alias: string;
    sourceId: string;
    configRevision: RuntimeInt64;
    resources?: string[];
    acquisition?: JsonObject;
  }[];
  sourceBindings?: { sourceId: string; configRevision: RuntimeInt64; acquisition?: JsonObject }[];
}
export interface ProgramEntry {
  id: string;
  kind: 'interval' | 'source-event' | 'uns-event' | 'request' | 'http-request';
  intervalMs?: number;
  sourceId?: string;
  sourceAlias?: string;
  resourceRefs?: string[];
  topicIds?: string[];
  qos?: number;
  method?: string;
  path?: string;
  request?: Omit<NonNullable<ProgramEntry['control']>, 'sideEffect' | 'idempotency'> & {
    sideEffect: 'read' | 'write';
    idempotency: 'none' | 'optional' | 'required';
  };
  control?: {
    code: string;
    name: string;
    description?: string;
    contractVersion: string;
    inputSchema: JsonObject;
    outputSchema: JsonObject;
    sideEffect: 'none' | 'write';
    idempotency: 'required';
    timeoutMs: number;
  };
}
export interface ProgramManifest {
  sources: { id: string; alias?: string; resources: string[] }[];
  topics: (({ topicId: string; collectionId?: never } | { collectionId: string; topicId?: never }) & {
    access?: 'read' | 'write' | 'read-write';
    space?: 'metadata' | 'legacy';
    location?: 'cloud';
  })[];
  entries: ProgramEntry[];
}
export type AnyStreamDocument = StreamDocument | ScriptStreamDocument | ProgramDocument;
export type StreamConfiguration = AnyStreamDocument;
export type LegacyStream = Omit<Stream, 'document' | 'model'> & { document: StreamDocument; model: AccessModel };
export interface StreamRecentRun {
  status: 'succeeded' | 'failed' | 'unknown' | 'dropped' | 'pending' | string;
  at: number;
  runId?: string;
  succeeded?: number;
  failed?: number;
  unknown?: number;
}
export type DiagnosticWindow = {
  scope: 'minute' | 'failures24h' | 'issues24h';
  versionId: string;
  bucket: number;
};
export type DiagnosticGroup = NonNullable<StreamObservation['activity']>['incidents'][number];
export type DiagnosticGroupKey = Pick<DiagnosticGroup, 'entryId' | 'status' | 'errorCode'>;
export interface DiagnosticReceipt {
  id: string;
  at: number;
}
export interface StreamRecentSummary {
  windowEndBucket?: number;
  granularity?: 'minute' | 'run';
  failedRuns24h: number;
  acquisitionFailures24h?: number;
  acquisitionFailuresByReason?: Record<string, number>;
  lastAcquisitionFailure?: 'timeout' | 'connection' | 'interrupted';
  recentRuns: StreamRecentRun[];
}
export interface Stream {
  runOnceEntryIds?: string[] | null;
  collectionFlow?: { sourceIds: string[]; collectionIds: string[] };
  activeDocument?: AnyStreamDocument;
  id: RuntimeInt64;
  sourceId: RuntimeInt64;
  name: string;
  model: AccessModel | 'script' | 'program';
  revision: RuntimeInt64;
  activeVersion: RuntimeInt64;
  activeRelease?: number;
  pendingVersion?: RuntimeInt64;
  manifest?: ProgramManifest;
  draftManifest?: ProgramManifest;
  pendingManifest?: ProgramManifest;
  status: 'draft' | 'enabled' | 'disabled';
  executionMode?: 'manual' | 'mqtt-subscription';
  executionState?:
    | 'draft'
    | 'disabled'
    | 'ready'
    | 'starting'
    | 'source-watch-failed'
    | 'needs-redeploy'
    | 'source-disabled'
    | 'source-unhealthy';
  recentSummary?: StreamRecentSummary;
  /** Fleet 列表和只读摘要不包含配置；需要时通过同一 scope 的 stream(id) 读取。 */
  document?: StreamConfiguration;
  createdAt: number;
  updatedAt: number;
}
export interface StreamVersion {
  id: RuntimeInt64;
  streamId: RuntimeInt64;
  sourceRevision: RuntimeInt64;
  document: StreamConfiguration;
  manifest?: ProgramManifest;
  activatedAt?: number;
  createdAt: number;
}
export type RunCodeExcerpt = { start: number; lines: string[] };
export interface StreamRun {
  callExcerpt?: RunCodeExcerpt;
  failureExcerpt?: RunCodeExcerpt;
  diagnosticAt?: number;
  diagnosticCode?: string;
  id: string;
  sourceId: RuntimeInt64;
  streamId: RuntimeInt64;
  versionId: RuntimeInt64;
  release?: number;
  model: AccessModel | 'script' | 'program';
  entryId?: string;
  status: string;
  summary: JsonObject;
  error?: { code: string; stage: string; message: string; repair: string };
  diagnostics?: {
    sourceName?: string;
    hostError?:
      | {
          code?: string;
          stage?: string;
          message?: string;
          sourceId?: string;
          operation?: string;
          callLine?: number;
          callColumn?: number;
        }
      | string;
  };
  messageId: string;
  durationMs: number;
  createdAt: number;
}
export interface Page<T> {
  list: T[];
  total: number;
  failed24hTotal?: number;
  truncated?: boolean;
}
export interface StreamSubscription {
  activeVersion: string;
  entryId: string;
}
export type StreamSubscriptionPage = Page<{
  nodeId: string;
  namespaceUri: string;
  name: string;
  dataType?: string;
  unit?: string;
}> & { activeVersion: string; available: boolean };

export interface ProtocolDefinition {
  optionsSchema?: {
    properties?: Partial<
      Record<
        | 'slot'
        | 'frameIdentifier'
        | 'masterAddress'
        | 'slaveAddress'
        | 'inputBytes'
        | 'sourceNode'
        | 'destinationNode'
        | 'destinationUnit'
        | 'sourcePort'
        | 'targetPort'
        | 'unitId'
        | 'commonAddress',
        { minimum?: number; maximum?: number }
      >
    > & {
      points?: {
        items?: {
          properties?: {
            count?: { minimum?: number; maximum?: number };
            writable?: unknown;
            writeType?: { enum?: string[] };
          };
        };
      };
    };
  };
  id: Protocol;
  endpointSchemes?: string[];
  credentialSchemes?: Record<string, string[]>;
  defaultPort?: number;
  name: string;
  runtime: 'go' | 'node';
  models: AccessModel[];
  document: SourceDocument;
  credentialKinds: string[];
  roles?: ('client' | 'server')[];
}
export interface SourceTypeDefinition {
  id: string;
  protocol: 'http-api' | 'oauth2';
  name: string;
  description: string;
  document: SourceDocument;
  credentialKinds: string[];
  credentialKeys?: string[];
  credentialAnyOf?: string[];
  parameterKeys?: string[];
  configSchema?: JsonObject;
  operations?: { id: string; name?: string; method?: string; path?: string; readOnly?: boolean }[];
}
export interface SourceProtocolCatalog extends Page<ProtocolDefinition> {
  ingress?: {
    http: { enabled: boolean; host?: string; scheme?: string; firstPort?: number; lastPort?: number };
    mqttBroker: string;
  };
  sourceTypes?: SourceTypeDefinition[];
}
export interface SourceImpact {
  sourceId: RuntimeInt64;
  count: number;
  streams: Stream[];
  topics: { streamId: RuntimeInt64; topicId: RuntimeInt64 }[];
  impactRevision: string;
}
export interface StreamTestResult {
  input?: { resourceRef: string; data: unknown; receivedAt: number };
  dryRun: true;
  sideEffects: false;
  result: {
    data: unknown;
    outputs: { topicId: number | string; data: unknown }[] | null;
    drop?: boolean;
    manifest?: ProgramManifest;
    logs: { level: string; message: string }[];
    durationMs: number;
    checkpoint?: { revision: RuntimeInt64; value: unknown };
  };
  targets:
    | {
        topicId?: number | string;
        collectionId?: string;
        data: unknown;
        preview?: {
          recordId: string;
          mode: string;
          status: 'created' | 'updated' | 'unchanged' | 'error';
          revision: RuntimeInt64;
          error?: string;
          changes: { field: string; beforeExists: boolean; afterExists: boolean; before: unknown; after: unknown }[];
        };
      }[]
    | null;
  manifest?: ProgramManifest;
}
export type SourceFilter = {
  search?: string;
  protocol?: string;
  health?: string;
  page?: number;
  size?: number;
};
export type StreamFilter = {
  sourceId?: RuntimeInt64;
  topicId?: RuntimeInt64;
  search?: string;
  model?: string;
  status?: string;
  page?: number;
  size?: number;
};
export type RunFilter = {
  sourceId?: RuntimeInt64;
  streamId?: RuntimeInt64;
  topicId?: RuntimeInt64;
  model?: string;
  status?: string;
  page?: number;
  size?: number;
};
type SourceMutation = { expectedRevision: RuntimeInt64; confirmedImpactRevision?: string };
type StreamMutation = { expectedRevision: RuntimeInt64 };

export interface SourceCertificateStatus {
  sourceId: string;
  revision: RuntimeInt64;
  configRevision: RuntimeInt64;
  securityMode?: string;
  policy?: string;
  clientCertificatePem?: string;
  entries: Array<{
    usage: 'serverTrust' | 'clientIdentity';
    fingerprint?: string;
    status: string;
    issuer?: string;
    notBefore?: number;
    notAfter?: number;
  }>;
  lastCheck: { outcome: string; checkedAt: number; reason?: string };
}

type SourceCertificateCredential = {
  kind: 'basic' | 'bearer' | 'oauth2' | 'custom';
  username?: string;
  secret?: string;
  values?: Record<string, string>;
};

export async function previewSourceCamera(
  id: RuntimeInt64,
  configRevision: RuntimeInt64,
  signal: AbortSignal
): Promise<{ image: Blob; captureMs: number } | { error: string }> {
  const parseResponse = (image: Blob, headers: Record<string, unknown>, status?: number) => ({
    image,
    captureMs: Number(headers['x-capture-ms']),
    status,
  });
  const { image, captureMs, status } = (await coreApi.post(
    `/uns/sources/${requireRuntimeInt64(id)}/camera/frame`,
    { configRevision: requireRuntimeInt64(configRevision) },
    {
      signal,
      timeout: 16000,
      responseType: 'blob',
      headers: { 'Cache-Control': 'no-store' },
      _noCode: true,
      _noMessage: true,
      validateStatus: (status: number) => [200, 403, 409, 502, 503, 504].includes(status),
      transformResponse: parseResponse,
    }
  )) as ReturnType<typeof parseResponse>;
  if (status === 403) return { error: 'SourceStream.forbidden' };
  if (status === 409) return { error: 'SourceStream.savedSourceChanged' };
  if (status === 504) return { error: 'SourceStream.check.SOURCE_TIMEOUT' };
  if (status === 502 || status === 503) {
    const { msg } = JSON.parse(await image.text());
    if (
      msg === 'SourceStream.cameraDecoderMissing' ||
      msg === 'SourceStream.credentialInvalid' ||
      msg === 'SourceStream.cameraCodecUnsupported' ||
      msg === 'SourceStream.protocolFailed'
    )
      return { error: msg };
  }
  if (status !== 200 || image.type !== 'image/jpeg' || !image.size || !Number.isSafeInteger(captureMs) || captureMs < 1)
    return { error: 'SourceStream.camera.previewFailed' };
  return { image, captureMs };
}

export const probeSourceCertificateCandidate = (
  id: RuntimeInt64,
  expectedRevision: RuntimeInt64,
  credentials: SourceCertificateCredential
) =>
  sourceCheckApi.post('/certificates/probe-candidate', {
    id: requireRuntimeInt64(id),
    expectedRevision: requireRuntimeInt64(expectedRevision),
    credentials,
  }) as Promise<{
    probeToken: string;
    fingerprint: string;
    expiresAt: number;
  }>;

export const activateSourceCertificateCandidate = (
  id: RuntimeInt64,
  mutation: SourceMutation,
  credentials: SourceCertificateCredential,
  probeToken: string
) =>
  sourceCheckApi.post('/certificates/activate', {
    id: String(id),
    ...mutation,
    expectedRevision: requireRuntimeInt64(mutation.expectedRevision),
    credentials,
    probeToken,
    idempotencyKey: uuid(),
    dryRun: false,
  }) as Promise<{ certificateStatus: SourceCertificateStatus }>;

function legacyProgramDocument(document: ProgramDocument) {
  const native = nativeProgramDocument(document);
  return {
    ...native,
    ...(native.sources && {
      sources: native.sources.map((binding) => ({
        ...binding,
        configRevision: legacyRuntimeInt64(binding.configRevision),
      })),
    }),
    ...(native.sourceBindings && {
      sourceBindings: native.sourceBindings.map((binding) => ({
        ...binding,
        configRevision: legacyRuntimeInt64(binding.configRevision),
      })),
    }),
  };
}

const editorRun = (run: StreamRun): StreamRun => (run.status === 'completed' ? { ...run, status: 'succeeded' } : run);

export const sourceStreamApi = {
  protocols: () => coreApi.get('/uns/source-protocols') as Promise<SourceProtocolCatalog>,
  sources: (params: SourceFilter = {}, signal?: AbortSignal) =>
    coreApi.get('/uns/sources', { params, signal }) as Promise<Page<Source>>,
  source: (id: RuntimeInt64, options?: AxiosWrapperRequestConfig) =>
    coreApi.get(`/uns/sources/${id}`, options) as Promise<Source>,
  createSource: (document: SourceDocument) =>
    coreApi.post('/uns/sources', { document, expectedRevision: 0 }) as Promise<Source>,
  createSourceDocument: async (
    document: SourceDocument,
    credentials:
      | {
          kind: 'basic' | 'bearer' | 'custom' | 'oauth2';
          username?: string;
          secret?: string;
          values?: Record<string, string>;
        }
      | undefined,
    idempotencyKey: string,
    options?: AxiosWrapperRequestConfig
  ) => {
    const source = (await sourceDocumentApi.post(
      '/create',
      {
        document,
        credentials,
        idempotencyKey,
        dryRun: false,
      },
      options
    )) as Omit<Source, 'id'> & { id: string };
    editSourceDocument(source as unknown as Record<string, unknown>);
    const id = positiveRuntimeInt64(source.id);
    if (!id) throw new Error('Invalid Source identity');
    return {
      ...source,
      id,
      revision: requireRuntimeInt64(source.revision),
      configRevision: requireRuntimeInt64(source.configRevision),
    };
  },
  updateSource: (
    id: RuntimeInt64,
    document: SourceDocument,
    mutation: SourceMutation,
    options?: AxiosWrapperRequestConfig
  ) =>
    coreApi.put(
      `/uns/sources/${id}`,
      { document, ...mutation, expectedRevision: legacyRuntimeInt64(mutation.expectedRevision) },
      options
    ) as Promise<Source>,
  deleteSource: (id: RuntimeInt64, mutation: SourceMutation) =>
    coreApi.delete(`/uns/sources/${id}`, {
      data: { ...mutation, expectedRevision: legacyRuntimeInt64(mutation.expectedRevision) },
    }) as Promise<{ id: RuntimeInt64 }>,
  impact: (id: RuntimeInt64) => coreApi.get(`/uns/sources/${id}/impact`) as Promise<SourceImpact>,
  probe: (
    sourceId: RuntimeInt64,
    _document?: SourceDocument,
    mode: 'connection' | 'data' = 'connection',
    options?: AxiosWrapperRequestConfig
  ) =>
    sourceCheckApi.post(
      '/probe',
      {
        id: String(sourceId),
        mode,
        dryRun: false,
        timeoutMs: 10000,
      },
      options
    ) as Promise<SourceCheckResult>,
  certificateStatus: (id: RuntimeInt64, expectedRevision: RuntimeInt64, signal?: AbortSignal) =>
    sourceCheckApi.post(
      '/certificates/status',
      { id: requireRuntimeInt64(id), expectedRevision: requireRuntimeInt64(expectedRevision) },
      { signal, _noMessage: true }
    ) as Promise<SourceCertificateStatus>,
  opcuaEndpoints: (endpoint: string, signal?: AbortSignal) =>
    sourceCheckApi.post('/opcua/endpoints', { endpoint }, { signal }) as Promise<{
      endpoint: string;
      securityMode: 'SignAndEncrypt';
      securityPolicy: 'Basic256Sha256';
    }>,
  opcdaServers: (endpoint: string, username: string, secret: string, timeoutMs = 5000, signal?: AbortSignal) =>
    sourceCheckApi.post('/opcda/servers', { endpoint, username, secret, timeoutMs }, { signal }) as Promise<{
      servers: { clsid: string; progId?: string; userType?: string }[];
    }>,
  opcdaServersForSource: (sourceId: RuntimeInt64, timeoutMs = 5000, signal?: AbortSignal) =>
    sourceCheckApi.post('/opcda/servers', { id: requireRuntimeInt64(sourceId), timeoutMs }, { signal }) as Promise<{
      servers: { clsid: string; progId?: string; userType?: string }[];
    }>,
  resourceCatalog: (sourceId: RuntimeInt64, configRevision: RuntimeInt64) =>
    sourceCheckApi.post('/resources/catalog', {
      id: requireRuntimeInt64(sourceId),
      configRevision: requireRuntimeInt64(configRevision),
    }) as Promise<{
      resources: { resourceRef: string; name: string; modes: string[]; metadata?: JsonObject }[];
    }>,
  resourcePreview: (sourceId: RuntimeInt64, configRevision: RuntimeInt64, resourceRef: string) =>
    sourceCheckApi.post('/resources/preview', {
      id: requireRuntimeInt64(sourceId),
      configRevision: requireRuntimeInt64(configRevision),
      resourceRef,
    }) as Promise<{
      resourceRef: string;
      configRevision: RuntimeInt64;
      items: Record<string, unknown>[];
    }>,
  observation: (streamId: RuntimeInt64, signal?: AbortSignal) =>
    streamObservationApi.post('/observation/get', { id: String(streamId) }, { signal }) as Promise<StreamObservation>,
  browseOpcuaSelection: (sourceId: RuntimeInt64, expectedRevision: RuntimeInt64, parentResourceRef: string) =>
    sourceCheckApi.post(
      '/opcua/points/discover',
      {
        id: requireRuntimeInt64(sourceId),
        expectedRevision: requireRuntimeInt64(expectedRevision),
        ...(parentResourceRef && { parentResourceRef }),
        selectionOnly: true,
        dryRun: false,
      },
      { timeout: 60000 }
    ) as Promise<Page<NativeResource>>,
  browseOpcdaSelection: (sourceId: RuntimeInt64, expectedRevision: RuntimeInt64, parentResourceRef: string) =>
    sourceCheckApi.post(
      '/opcda/points/discover',
      {
        id: requireRuntimeInt64(sourceId),
        expectedRevision: requireRuntimeInt64(expectedRevision),
        parentResourceRef,
      },
      { timeout: 60000 }
    ) as Promise<Page<NativeResource>>,
  discover: (sourceId: RuntimeInt64, expectedRevision: RuntimeInt64, parentResourceRef = '', resourceRefs?: string[]) =>
    coreApi.post(`/uns/sources/${sourceId}/discover`, {
      expectedRevision: legacyRuntimeInt64(expectedRevision),
      ...(resourceRefs ? { resourceRefs } : { parentResourceRef }),
    }) as Promise<Page<NativeResource>>,
  credentials: (
    id: RuntimeInt64,
    input: SourceMutation & {
      kind: 'basic' | 'bearer' | 'oauth2' | 'custom';
      username?: string;
      secret?: string;
      values?: Record<string, string>;
    },
    options?: AxiosWrapperRequestConfig
  ) =>
    coreApi.put(
      `/uns/sources/${id}/credentials`,
      { ...input, expectedRevision: legacyRuntimeInt64(input.expectedRevision) },
      options
    ) as Promise<Source>,
  oauthStart: (id: RuntimeInt64, redirectUri: string) =>
    coreApi.post(`/uns/sources/${id}/oauth/start`, { redirectUri }) as Promise<{
      authorizationUrl: string;
      state: string;
    }>,
  oauthComplete: (id: RuntimeInt64, state: string, code: string) =>
    coreApi.post(`/uns/sources/${id}/oauth/complete`, { state, code }) as Promise<Source>,
  streams: (params: StreamFilter = {}, config?: AxiosWrapperRequestConfig | AbortSignal) => {
    const options = config && 'aborted' in config ? { signal: config } : config;
    return editorStreamPage(coreApi.get('/uns/streams', { ...options, params }) as Promise<Page<Stream>>);
  },
  stream: (id: RuntimeInt64, config?: AxiosWrapperRequestConfig) =>
    editorStream(coreApi.get(`/uns/streams/${id}`, config) as Promise<Stream>),
  streamPoints: async (
    streamId: RuntimeInt64,
    params: StreamSubscription & { page: number; size: number; search?: string },
    signal: AbortSignal
  ) => {
    const result = (await coreApi.post(`/uns/streams/${requireRuntimeInt64(streamId)}/points/list`, params, {
      signal,
      _noMessage: true,
    })) as StreamSubscriptionPage;
    if (result.activeVersion !== params.activeVersion) throw new Error('Stale subscription page');
    return result;
  },
  createStream: (document: ProgramDocument) =>
    editorStream(
      coreApi.post('/uns/streams', {
        document: legacyProgramDocument(document),
        expectedRevision: 0,
      }) as Promise<Stream>
    ),
  updateStream: (id: RuntimeInt64, document: ProgramDocument, mutation: StreamMutation) =>
    editorStream(
      coreApi.put(`/uns/streams/${id}`, {
        document: legacyProgramDocument(document),
        ...mutation,
        expectedRevision: legacyRuntimeInt64(mutation.expectedRevision),
      }) as Promise<Stream>
    ),
  deleteStream: (id: RuntimeInt64, mutation: StreamMutation) =>
    coreApi.delete(`/uns/streams/${id}`, {
      data: { ...mutation, expectedRevision: legacyRuntimeInt64(mutation.expectedRevision) },
    }) as Promise<{ id: RuntimeInt64 }>,
  validate: (document: ProgramDocument, expectedSourceRevision: RuntimeInt64, options?: AxiosWrapperRequestConfig) =>
    coreApi.post(
      '/uns/streams/validate',
      { document: legacyProgramDocument(document), expectedSourceRevision: legacyRuntimeInt64(expectedSourceRevision) },
      options
    ) as Promise<{
      valid: true;
      sideEffects: false;
      manifest?: ProgramManifest;
    }>,
  test: (
    document: ProgramDocument,
    input: unknown,
    expectedSourceRevision: RuntimeInt64,
    phase: 'input' | 'request' | 'response' | 'fetch',
    entryId?: string,
    signal?: AbortSignal
  ) =>
    coreApi.post(
      '/uns/streams/test',
      {
        document: legacyProgramDocument(document),
        input,
        expectedSourceRevision: legacyRuntimeInt64(expectedSourceRevision),
        phase,
        entryId,
      },
      { timeout: 60000, signal }
    ) as Promise<StreamTestResult>,
  sample: (document: AnyStreamDocument, expectedSourceRevision: RuntimeInt64) =>
    coreApi.post('/uns/streams/test', {
      document,
      expectedSourceRevision: legacyRuntimeInt64(expectedSourceRevision),
      input: {},
      phase: 'sample',
    }) as Promise<{
      input: { resourceRef: string; data: unknown; receivedAt: number };
    }>,
  deploy: async (
    id: RuntimeInt64,
    expectedRevision: RuntimeInt64,
    expectedSourceRevision: RuntimeInt64,
    options?: AxiosWrapperRequestConfig
  ) => {
    await checkStreamPublishReadiness(options?._noMessage);
    return editorStream(
      coreApi.post(
        `/uns/streams/${id}/deploy`,
        {
          expectedRevision: legacyRuntimeInt64(expectedRevision),
          expectedSourceRevision: legacyRuntimeInt64(expectedSourceRevision),
        },
        options
      ) as Promise<Stream>
    );
  },
  disable: (id: RuntimeInt64, { expectedRevision }: StreamMutation & { expectedActiveVersion: RuntimeInt64 }) =>
    editorStream(
      coreApi.post(`/uns/streams/${id}/disable`, {
        expectedRevision: legacyRuntimeInt64(expectedRevision),
      }) as Promise<Stream>
    ),
  versions: (id: RuntimeInt64, page = 1) =>
    coreApi.get(`/uns/streams/${id}/versions`, { params: { page, size: 20 } }) as Promise<Page<StreamVersion>>,
  rollback: (
    id: RuntimeInt64,
    versionId: RuntimeInt64,
    expectedRevision: RuntimeInt64,
    expectedSourceRevision: RuntimeInt64
  ) =>
    editorStream(
      coreApi.post(`/uns/streams/${id}/versions/${versionId}/activate`, {
        expectedRevision: legacyRuntimeInt64(expectedRevision),
        expectedSourceRevision: legacyRuntimeInt64(expectedSourceRevision),
      }) as Promise<Stream>
    ),
  invoke: (
    id: RuntimeInt64,
    expectedActiveVersion: RuntimeInt64,
    input: unknown,
    idempotencyKey: string,
    entryId?: string
  ) =>
    coreApi.post(`/uns/streams/${id}/invoke`, {
      expectedActiveVersion: legacyRuntimeInt64(expectedActiveVersion),
      input,
      idempotencyKey,
      entryId,
      timeoutMs: 30000,
    }) as Promise<JsonObject>,
  diagnosticGroups: (
    streamId: RuntimeInt64,
    window: DiagnosticWindow,
    page: number,
    size: number,
    signal?: AbortSignal
  ) =>
    streamObservationApi.post(
      '/diagnostics/records',
      { id: String(streamId), ...window, page, size },
      { signal }
    ) as Promise<Page<DiagnosticGroup>>,
  diagnosticReceipts: (
    streamId: RuntimeInt64,
    window: DiagnosticWindow,
    group: DiagnosticGroupKey,
    page: number,
    size: number,
    signal?: AbortSignal
  ) =>
    streamObservationApi.post(
      '/diagnostics/records',
      { id: String(streamId), ...window, group, page, size },
      { signal }
    ) as Promise<Page<DiagnosticReceipt> & { group?: DiagnosticGroup | null }>,
  runs: async (
    { streamId, sourceId, topicId, ...params }: RunFilter = {},
    signal?: AbortSignal
  ): Promise<Page<StreamRun>> => {
    const page = (await streamObservationApi.post(
      '/runs/list',
      {
        ...params,
        id: positiveRuntimeInt64(streamId),
        sourceId: positiveRuntimeInt64(sourceId),
        topicId: positiveRuntimeInt64(topicId),
        status: params.status === 'succeeded' ? 'completed' : params.status,
      },
      { signal }
    )) as Page<StreamRun>;
    return { ...page, list: page.list.map(editorRun) };
  },
  run: async (runId: string, signal?: AbortSignal) =>
    editorRun((await streamObservationApi.post('/runs/get', { runId }, { signal })) as StreamRun),
  relations: (topicId: RuntimeInt64) => coreApi.get(`/uns/topics/${topicId}/streams`) as Promise<Page<Stream>>,
};

import http from 'node:http';
import { X509Certificate, createHash, createPrivateKey } from 'node:crypto';
import { createTypeResolver, declaredPointMetadata, declaredSample, acquisitionReading } from './sample-schema.mjs';
import { pointIdentity, discoverPoints, operationLimit, pollPoints } from './discovery-watch.mjs';
import { chmod, mkdir, lstat, unlink, mkdtemp, writeFile, rm } from 'node:fs/promises';
import { createConnection } from 'node:net';
import { dirname, isAbsolute, join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { ManagedOPCUAServer, validateManagedSource } from './managed-server.mjs';
import { SourceSessionPool } from './session-pool.mjs';
import { connectionErrorDetail, errorDetail, failure } from './diagnostics.mjs';
import { discoverEndpointSecurity } from './endpoint-discovery.mjs';
import { exploreCertificate } from 'node-opcua-crypto';
import {
  OPCUAClient, AttributeIds, NodeClass, BrowseDirection, MessageSecurityMode,
  SecurityPolicy, UserTokenType, DataType, Variant, ClientSubscription,
  ClientMonitoredItem, TimestampsToReturn, VariableIds, resolveNodeId,
  OPCUACertificateManager,
} from 'node-opcua';

const MAX_BODY = 1024 * 1024;
const MAX_RESOURCES = 1000;
const DESCRIBE_BATCH_SIZE = 8;
const WATCH_INITIALIZATION_MS = 10000;
const statusFailure = (status) => Object.assign(new Error(status.description || status.toString()), { statusCode: status });

async function readBody(request) {
  let size = 0;
  const chunks = [];
  for await (const chunk of request) {
    size += chunk.length;
    if (size > MAX_BODY) throw failure();
    chunks.push(chunk);
  }
  try { return JSON.parse(Buffer.concat(chunks).toString('utf8')); }
  catch { throw failure(); }
}

function validate(body, collection) {
  const definition = body?.definition;
  if (!Number.isSafeInteger(body?.sourceId) || body.sourceId < 0 || definition?.protocol !== 'opcua' || !definition.opcua
    || (definition.role && definition.role !== 'client')) throw failure();
  const endpoint = new URL(definition.endpoint);
  if (endpoint.protocol !== 'opc.tcp:' || !endpoint.hostname || endpoint.username || endpoint.password || endpoint.search || endpoint.hash) throw failure();
  const config = definition.opcua;
  if (collection && (!Array.isArray(config.nodeIds) || config.nodeIds.length > MAX_RESOURCES || !config.nodeIds.every((id) => typeof id === 'string' && id.length < 1024))) throw failure();
  if (!['None', 'Sign', 'SignAndEncrypt'].includes(config.securityMode) || !SecurityPolicy[config.securityPolicy]) throw failure();
  if ((config.securityMode === 'None') !== (config.securityPolicy === 'None')) throw failure();
  if (collection && (!Number.isInteger(config.samplingIntervalMs) || config.samplingIntervalMs < 100 || config.samplingIntervalMs > 3600000)) throw failure();
  if (body.credential?.kind && body.credential.kind !== 'basic' && body.credential.kind !== 'custom') throw failure('SourceStream.credentialInvalid');
  return definition;
}

function validCertificate(pem) {
  const certificate = new X509Certificate(pem);
  const now = Date.now();
  if (now < Date.parse(certificate.validFrom) || now >= Date.parse(certificate.validTo)) {
    throw failure('SourceStream.credentialInvalid');
  }
  return certificate;
}

async function connectSession(body, signal, pkiRoot, lease) {
  const definition = validate(body);
  const pem = definition.opcua.serverCertificate || '';
  let serverCertificate;
  if (pem) {
    if (typeof pem !== 'string' || pem.length > 65536 || !/^\s*-----BEGIN CERTIFICATE-----[\s\S]+-----END CERTIFICATE-----\s*$/.test(pem) || (pem.match(/-----BEGIN/g) || []).length !== 1) throw failure();
    serverCertificate = validCertificate(pem).raw;
  }
  const trustId = serverCertificate ? createHash('sha256').update(serverCertificate).digest('hex') : 'system';
  const manager = new OPCUACertificateManager({ rootFolder: join(pkiRoot, `source-${body.sourceId}-${trustId}`), automaticallyAcceptUnknownCertificate: false });
  let identityDirectory;
  let client;
  const identity = {};
  const certificatePem = body.credential?.values?.clientCertificatePem;
  const privateKeyPem = body.credential?.values?.clientPrivateKeyPem;
  if ((certificatePem || privateKeyPem) && (!certificatePem || !privateKeyPem || definition.opcua.securityMode === 'None')) throw failure('SourceStream.credentialInvalid');
  try {
    await manager.initialize();
    if (serverCertificate) await manager.trustCertificate(serverCertificate);
    if (certificatePem || privateKeyPem) {
      identityDirectory = await mkdtemp(join(pkiRoot, 'identity-'));
      await chmod(identityDirectory, 0o700);
      identity.certificateFile = join(identityDirectory, 'certificate.pem');
      identity.privateKeyFile = join(identityDirectory, 'private-key.pem');
      const certificate = validCertificate(certificatePem);
      if (!certificate.checkPrivateKey(createPrivateKey(privateKeyPem))) throw failure('SourceStream.credentialInvalid');
      const uris = exploreCertificate(certificate.raw).tbsCertificate.extensions?.subjectAltName?.uniformResourceIdentifier;
      if (!Array.isArray(uris) || uris.length !== 1 || !uris[0]) throw failure('SourceStream.credentialInvalid');
      identity.applicationUri = uris[0];
      await writeFile(identity.certificateFile, certificatePem, {mode:0o600,flag:'wx'});
      await writeFile(identity.privateKeyFile, privateKeyPem, {mode:0o600,flag:'wx'});
    }
    client = OPCUAClient.create({
      applicationName: 'Tier0-Source', endpointMustExist: true,
      clientCertificateManager: manager,
      serverCertificate,
      ...identity,
      securityMode: MessageSecurityMode[definition.opcua.securityMode],
      securityPolicy: SecurityPolicy[definition.opcua.securityPolicy],
      connectionStrategy: { maxRetry: 0, initialDelay: 100, maxDelay: 100 },
      requestedSessionTimeout: 30000, keepSessionAlive: true,
      // A quiet subscription can go a full keep-alive interval without a packet.
      // Bound individual operations separately from the lifetime of the shared socket.
      transportTimeout: 60000,
    });
  } catch (error) {
    try { await manager.dispose(); }
    finally { if (identityDirectory) await rm(identityDirectory, {recursive:true,force:true}); }
    throw failure('SourceStream.credentialInvalid', error);
  }
  let session;
  let closing;
  let sessionReady = false;
  const diagnostic = (code) => console.warn(JSON.stringify({ kind: 'source-session', sourceId: body.sourceId,
    generation: lease.generation, code }));
  const connectionLost = () => { diagnostic('connection-lost'); lease.invalidate(); };
  const sessionClosed = () => { diagnostic('session-closed'); lease.invalidate(); };
  client.on('connection_lost', connectionLost);
  client.on('close', connectionLost);
  const close = () => closing ||= (async () => {
    signal.removeEventListener('abort', abort);
    client.removeListener('connection_lost', connectionLost);
    client.removeListener('close', connectionLost);
    session?.removeListener('session_closed', sessionClosed);
    if (session) await session.close().catch(() => {});
    await client.disconnect().catch(() => {});
    try { await manager.dispose(); }
    finally { if (identityDirectory) await rm(identityDirectory, {recursive:true,force:true}); }
  })();
  // Abort may race createSession. Disconnect the transport now, but defer the
  // memoized full cleanup until connect/createSession has settled so a late
  // session is still explicitly closed.
  const abort = () => {
    if (sessionReady) void close();
    else void client.disconnect().catch(() => {});
  };
  signal.addEventListener('abort', abort, { once: true });
  let failureCode = 'SourceStream.deviceConnectFailed';
  try {
    if (signal.aborted) throw failure();
    await client.connect(definition.endpoint);
    failureCode = 'SourceStream.deviceSessionFailed';
    if (signal.aborted) throw failure();
    let sessionStatus;
    const observeSession = (response) => {
      const status = response?.responseHeader?.serviceResult;
      if (status && !status.isGood()) sessionStatus = status;
    };
    client.on('receive_response', observeSession);
    try {
      session = await client.createSession(body.credential?.kind === 'basic'
        ? { type: UserTokenType.UserName, userName: body.credential.username, password: body.credential.secret }
        : { type: UserTokenType.Anonymous });
    } catch (error) {
      throw Object.assign(error, { statusCode: sessionStatus ?? error.statusCode });
    } finally {
      client.off('receive_response', observeSession);
    }
    session.on('session_closed', sessionClosed);
    if (signal.aborted) throw failure();
    sessionReady = true;
    return { session, close };
  } catch (error) {
    diagnostic(failureCode);
    await close();
    const wrapped = failure(failureCode, error);
    wrapped.diagnostic = connectionErrorDetail(error,
      failureCode === 'SourceStream.deviceConnectFailed' ? 'connect' : 'session',
      body.credential?.kind !== 'basic');
    throw wrapped;
  }
}

const pointAttributes = (typed) => [
  AttributeIds.DisplayName, AttributeIds.NodeClass, AttributeIds.UserAccessLevel, AttributeIds.DataType, AttributeIds.ValueRank,
  ...(typed ? [AttributeIds.ArrayDimensions] : []),
];
const propertyBrowse = (nodeId) => ({ nodeId, browseDirection: BrowseDirection.Forward,
  referenceTypeId: 'HasProperty', includeSubtypes: true, resultMask: 63 });

async function describe(session, id, namespaces = [], resolveType, attributes, propertyResult) {
  const [name, nodeClass, access, dataType, valueRank, dimensions] = attributes ??
    await session.read(pointAttributes(!!resolveType).map((attributeId) => ({nodeId: id, attributeId})));
  for (const value of [name, nodeClass]) if (!value.statusCode.isGood()) throw statusFailure(value.statusCode);
  const models = [];
  if (nodeClass.value.value === NodeClass.Variable && access.statusCode.isGood()) {
    if (access.value.value & 1) models.push('publish', 'request-reply');
    if (access.value.value & 2) models.push('subscribe');
  } else if (nodeClass.value.value === NodeClass.Method) models.push('request-reply', 'subscribe');
  const nodeId = resolveNodeId(id);
  let engineeringUnit = null;
  if (nodeClass.value.value === NodeClass.Variable) {
    const properties = propertyResult ?? await session.browse(propertyBrowse(id));
    if (!properties.statusCode.isGood()) throw statusFailure(properties.statusCode);
    if (properties.continuationPoint?.length) {
      await session.browseNext(properties.continuationPoint, true);
      throw failure('SourceStream.discoveryLimit');
    }
    const localProperties = (properties.references || []).filter((ref) => !ref.nodeId.serverIndex && !ref.nodeId.namespaceUri);
    const standardUnit = localProperties.find((ref) => ref.browseName.name === 'EngineeringUnits');
    const unit = standardUnit || localProperties.find((ref) => ref.browseName.name === 'Unit');
    if (unit) {
      const info = await session.read({ nodeId: unit.nodeId, attributeId: AttributeIds.Value });
      if (info.statusCode.isGood() && info.value.value) {
        const value = info.value.value;
        if (standardUnit) {
          engineeringUnit = { unitId: value.unitId, namespaceUri: value.namespaceUri,
            symbol: value.displayName?.text || null, description: value.description?.text || null };
        } else {
          // Vendor Unit is an explicit label, not a standard unit ID. Never infer
          // a numerical unit identity or accept arbitrary objects/oversized text.
          const text = info.value.dataType === DataType.String ? value
            : info.value.dataType === DataType.LocalizedText ? value.text : null;
          if (typeof text === 'string' && text.length <= 256 && text.trim()
            && !/[\u0000-\u001f\u007f]/.test(text)) {
            engineeringUnit = { unitId: null, namespaceUri: null, symbol: text.trim(),
              description: null, sourceProperty: 'Unit', sourceNodeId: unit.nodeId.toString() };
          }
        }
      }
    }
  }
  const resource = {
    id: `opcua:${nodeId.toString()}`, name: name.value.value.text || id,
    models, metadata: { nodeId: nodeId.toString(), namespaceUri: namespaces[nodeId.namespace] || null,
      nodeClass: nodeClass.value.value, browsable: nodeClass.value.value === NodeClass.Object,
      dataType: dataType.statusCode.isGood() ? dataType.value.value.toString() : null,
      valueRank: valueRank.statusCode.isGood() ? valueRank.value.value : null, engineeringUnit },
  };
  if (resolveType && models.includes('publish')) {
    if (dimensions?.statusCode.isGood() && dimensions.value.value != null) {
      resource.metadata.arrayDimensions = Array.from(dimensions.value.value);
    }
    await resolveType(resource);
  }
  return resource;
}

// Rules keep the selection on the collector. Browser previews have a separate, smaller budget.
const MAX_RULE_POINTS = 20000;
const MAX_ITEMS_PER_SUBSCRIPTION = 5000;
async function discoverRuleResources(session, parent, typed, rule, signal, rootName) {
  const namespaces = await session.readNamespaceArray();
  const resolveType = typed ? createTypeResolver(session) : undefined;
  const folders = new Map([[parent, { id: parent, name: rootName, namespaceUri: rule.namespaceUri }]]);
  const ids = new Map();
  for (const [nodeId, folder] of folders) {
    signal.throwIfAborted();
    let page = await session.browse({nodeId, browseDirection: BrowseDirection.Forward,
      referenceTypeId: 'HierarchicalReferences', includeSubtypes: true, resultMask: 63});
    for (;;) {
      try {
        if (!page.statusCode.isGood()) throw statusFailure(page.statusCode);
        signal.throwIfAborted();
        for (const ref of page.references || []) {
          if (ref.nodeId.serverIndex || ref.nodeId.namespaceUri) continue;
          const id = ref.nodeId.toString();
          if (rule.recursive && ref.nodeClass === NodeClass.Object && !folders.has(id)) {
            folders.set(id, { id, name: ref.displayName?.text || id, namespaceUri: namespaces[ref.nodeId.namespace], parent: folder });
          }
          if (ref.nodeClass === NodeClass.Variable && !ids.has(id) && (ref.displayName?.text || id).startsWith(rule.prefix)) ids.set(id, folder);
          if (ids.size > MAX_RULE_POINTS || folders.size > MAX_RULE_POINTS) throw failure('SourceStream.opcuaRuleLimit');
        }
      } catch (error) {
        if (page.continuationPoint?.length) await session.browseNext(page.continuationPoint, true);
        throw error;
      }
      if (!page.continuationPoint?.length) break;
      page = await session.browseNext(page.continuationPoint, false);
    }
  }
  const items = [];
  const nodes = [...ids.keys()];
  const fields = pointAttributes(typed);
  const [readLimit, browseLimit] = await Promise.all([
    operationLimit(session, VariableIds.Server_ServerCapabilities_OperationLimits_MaxNodesPerRead, 16 * fields.length),
    operationLimit(session, VariableIds.Server_ServerCapabilities_OperationLimits_MaxNodesPerBrowse, 16),
  ]);
  const batchSize = Math.min(browseLimit, Math.max(1, Math.floor(readLimit / fields.length)));
  for (let i = 0; i < nodes.length; i += batchSize) {
    signal.throwIfAborted();
    const batch = nodes.slice(i, i + batchSize);
    const requested = batch.flatMap((nodeId) => fields.map((attributeId) => ({nodeId, attributeId})));
    const attributes = [];
    for (let start = 0; start < requested.length; start += readLimit) {
      attributes.push(...await session.read(requested.slice(start, start + readLimit)));
    }
    const properties = await session.browse(batch.map(propertyBrowse));
    if (attributes.length !== batch.length * fields.length || properties.length !== batch.length) throw failure();
    const resources = await Promise.all(batch.map((id, j) => describe(session, id, namespaces, resolveType,
      attributes.slice(j * fields.length, (j + 1) * fields.length), properties[j])));
    for (const resource of resources) {
      const folder = ids.get(resource.metadata.nodeId);
      if (!folder.path) {
        const path = [];
        for (let item = folder; item; item = item.parent) {
          path.push({ id: item.id, name: item.name, namespaceUri: item.namespaceUri });
        }
        folder.path = path.reverse();
      }
      resource.metadata.folderPath = folder.path;
      items.push(resource);
    }
  }
  return items;
}

async function discover(session, parent, pointSchema = false) {
  const resolveType = pointSchema ? createTypeResolver(session) : undefined;
  const namespaces = await session.readNamespaceArray();
  const nodeId = parent?.replace(/^opcua:/, '') || 'i=85';
  let result = await session.browse({ nodeId, browseDirection: BrowseDirection.Forward, includeSubtypes: true, referenceTypeId: 'HierarchicalReferences', resultMask: 63 });
  const ids = [];
  while (true) {
    if (!result.statusCode.isGood()) throw statusFailure(result.statusCode);
    for (const ref of result.references || []) {
      if (ref.nodeId.serverIndex || ref.nodeId.namespaceUri) continue;
      if (ids.length >= MAX_RESOURCES) {
        if (result.continuationPoint?.length) await session.browseNext(result.continuationPoint, true);
        throw failure('SourceStream.opcuaFolderLimit');
      }
      ids.push(ref.nodeId.toString());
    }
    if (!result.continuationPoint?.length) break;
    result = await session.browseNext(result.continuationPoint, false);
  }
  const items = [];
  for (let i = 0; i < ids.length; i += DESCRIBE_BATCH_SIZE) {
    items.push(...await Promise.all(ids.slice(i, i + DESCRIBE_BATCH_SIZE).map((id) => describe(session, id, namespaces, resolveType))));
  }
  return items;
}

function selectedNode(body, definition) {
  if (typeof body.resourceRef !== 'string' || !body.resourceRef.startsWith('opcua:')) throw failure();
  const nodeId = resolveNodeId(body.resourceRef.slice(6)).toString();
  if (!definition.opcua.nodeIds.some((id) => resolveNodeId(id).toString() === nodeId)) throw failure('SourceStream.resourceScope');
  return nodeId;
}

async function invoke(session, definition, body) {
  const nodeId = selectedNode(body, definition);
  const operation = body.input?.operation;
  if (operation === 'read') {
    // readVariableValue requests Neither and silently loses source/server timestamps.
    const value = await session.read({ nodeId, attributeId: AttributeIds.Value });
    const resource = await describe(session, nodeId, await session.readNamespaceArray());
    // A bad process value is not a failed protocol exchange. Preserve its
    // quality and timestamps so Stream can apply an explicit quality policy.
    return { value: value.value.value, sourceTimestamp: value.sourceTimestamp, serverTimestamp: value.serverTimestamp,
      statusCode: value.statusCode.name, statusMessage: value.statusCode.description, good: value.statusCode.isGood(), receipt: 'response-received', deviceExecuted: false,
      namespaceUri: resource.metadata.namespaceUri, engineeringUnit: resource.metadata.engineeringUnit };
  }
  if (operation === 'write') {
    const dataType = await session.getBuiltInDataType(nodeId);
    if (!Number.isInteger(dataType) || dataType === DataType.ExtensionObject || dataType === DataType.Null) throw failure();
    const status = await session.write({ nodeId, attributeId: AttributeIds.Value, value: { value: new Variant({ dataType, value: body.input.value }) } });
    if (!status.isGood()) throw statusFailure(status);
    return { receipt: 'operation-accepted', deviceExecuted: false, statusCode: status.name };
  }
  if (operation === 'call') {
    const parent = await session.browse({ nodeId, browseDirection: BrowseDirection.Inverse, referenceTypeId: 'HasComponent', includeSubtypes: true, resultMask: 63 });
    const objects = parent.references || [];
    if (!parent.statusCode.isGood() || objects.length !== 1 || objects[0].nodeClass !== NodeClass.Object) throw failure();
    const arguments_ = body.input.arguments || [];
    if (!Array.isArray(arguments_) || arguments_.length > 64) throw failure();
    const inputArguments = arguments_.map((arg) => {
      const dataType = typeof arg.dataType === 'string' ? DataType[arg.dataType] : arg.dataType;
      if (!Number.isInteger(dataType) || dataType < 1 || dataType > DataType.LocalizedText) throw failure();
      return new Variant({ dataType, value: arg.value });
    });
    const result = await session.call({ objectId: objects[0].nodeId, methodId: nodeId, inputArguments });
    if (!result.statusCode.isGood()) throw statusFailure(result.statusCode);
    return { receipt: 'method-returned', deviceExecuted: false, outputArguments: (result.outputArguments || []).map((value) => value.value) };
  }
  throw failure();
}

async function fixedPoints(session, definition, signal, body) {
  if (!definition.opcua.nodeIds.length) throw failure();
  const namespaces = await session.readNamespaceArray();
  const nodes = definition.opcua.nodeIds.map((declaredId) => {
    if (!body.namespaceUris) return { id: declaredId };
    const node = resolveNodeId(declaredId);
    const uri = body.namespaceUris[node.namespace];
    const index = typeof uri === 'string' && uri ? namespaces.indexOf(uri) : -1;
    if (index < 0 || (body.namespaceIndexPinned && index !== node.namespace)) {
      throw failure('SourceStream.resourceScope', new Error('Selected OPC UA namespace is unavailable in the Source scope'));
    }
    return { id: 'ns=' + index + ';' + node.toString().replace(/^ns=\d+;/, ''), resourceRef: 'opcua:' + declaredId };
  });
  const resolveType = body.pointSchema ? createTypeResolver(session) : undefined;
  const points = [];
  // Limit simultaneous metadata requests when a Stream contains a large point list.
  for (let i = 0; i < nodes.length; i += DESCRIBE_BATCH_SIZE) {
    signal.throwIfAborted();
    const batch = nodes.slice(i, i + DESCRIBE_BATCH_SIZE);
    const described = await Promise.all(batch.map(({ id }) => describe(session, id, namespaces, resolveType)));
    for (const [index, item] of described.entries()) {
      if (!item.models.includes('publish') && !body.pointIdentity) continue;
      if (!item.models.includes('publish') || (body.pointSchema && !item.metadata.sampleSchema)) throw failure();
      const identity = body.pointIdentity ? pointIdentity(body.sourceId, item) : null;
      if (body.pointIdentity && !identity) throw failure();
      points.push({ item, identity, resourceRef: batch[index].resourceRef ?? item.id });
    }
  }
  if (!points.length) throw failure();
  return points;
}

async function watch(session, definition, response, signal, body, clientSignal) {
  const loadPoints = body.discovery
    ? () => discoverPoints(session, body, (session, parent, typed, rootName) => discoverRuleResources(session, parent, typed, body.discovery, signal, rootName))
    : () => fixedPoints(session, definition, signal, body);
  const method = body.method ?? (body.discovery ? 'poll' : 'subscribe');
  if (method === 'poll') return pollPoints(session, body, response, signal, loadPoints, clientSignal);
  if (method !== 'subscribe') throw failure();
  const first = await loadPoints();
  signal.throwIfAborted();
  const perSubscription = await operationLimit(session,
    VariableIds.Server_ServerCapabilities_MaxMonitoredItemsPerSubscription, MAX_ITEMS_PER_SUBSCRIPTION);
  const pools = [];
  const pending = [];
  const pendingLimit = body.discovery ? MAX_RULE_POINTS * 2 : MAX_RESOURCES;
  let watchError;
  let wake;
  let rejectInitialization;
  let scanTimer;
  const notify = () => { wake?.(); wake = undefined; };
  const fail = (error) => {
    watchError ||= error ? failure(undefined, error) : failure();
    rejectInitialization?.(watchError);
    notify();
  };
  function availablePool() {
    const existing = pools.find((pool) => pool.count < perSubscription);
    if (existing) return existing;
    const subscription = ClientSubscription.create(session, {
      requestedPublishingInterval: definition.opcua.samplingIntervalMs,
      requestedLifetimeCount: 100, requestedMaxKeepAliveCount: 10,
      maxNotificationsPerPublish: 100, publishingEnabled: true, priority: 1,
    });
    subscription.on('error', fail);
    subscription.on('internal_error', fail);
    subscription.on('terminated', () => { if (!signal.aborted) fail(); });
    const pool = {subscription, count: 0};
    pools.push(pool);
    return pool;
  }
  const onAbort = () => fail();
  signal.addEventListener('abort', onAbort, { once: true });
  let initializationTimer;
  try {
    if (signal.aborted) throw failure();
    const monitored = new Map();
    const typed = body.pointSchema === true;
    async function reconcile(points) {
      const latest = new Map(points.map((point) => [point.item.metadata.nodeId, point]));
      for (const [id, entry] of monitored) {
        if (!latest.has(id)) {
          monitored.delete(id);
          await entry.item.terminate();
          entry.pool.count--;
        } else {
          entry.point = latest.get(id);
        }
      }
      const additions = points.filter(({ item }) => !monitored.has(item.metadata.nodeId));
      for (let offset = 0; offset < additions.length; offset += 32) {
        const initialized = [];
        for (const point of additions.slice(offset, offset + 32)) {
          if (signal.aborted || watchError) throw watchError || failure();
          const id = point.item.metadata.nodeId;
          const pool = availablePool();
          const item = ClientMonitoredItem.create(pool.subscription,
            { nodeId: id, attributeId: AttributeIds.Value },
            { samplingInterval: definition.opcua.samplingIntervalMs, discardOldest: false, queueSize: 100 },
            TimestampsToReturn.Both);
          pool.count++;
          const entry = {item, pool, point};
          monitored.set(id, entry);
          item.on('err', fail);
          // create() schedules the protocol request; it does not prove that the
          // server accepted a MonitoredItem. Attach listeners before yielding.
          initialized.push(new Promise((resolve) => {
            item.once('initialized', () => {
              if (item.statusCode?.isGood()) resolve();
              else fail(item.statusCode ? statusFailure(item.statusCode) : undefined);
            });
          }));
          item.on('changed', (value) => {
            if (monitored.get(id) !== entry) return;
            if (pending.length >= pendingLimit || (value.statusCode.value & 0x80)) {
              fail();
              return;
            }
            const {item: resource, identity, resourceRef} = entry.point;
            const reading = acquisitionReading(resource, value.value, typed || identity);
            const statusGood = value.statusCode.isGood();
            const rangeError = statusGood && reading.error;
            const good = statusGood && !rangeError;
            const meta = typed ? declaredPointMetadata(resource) : null;
            const sample = typed
              ? (good
                  ? declaredSample(resource, value.value) ?? {sampleSchemaStatus: 'incompatibleValue'}
                  : (meta ? {...meta, sample: {}} : undefined))
              : undefined;
            pending.push({
              resourceRef,
              receivedAt: Date.now(),
              data: {
                ...(identity && {
                  recordId: identity.recordId,
                  sampleTime: (value.sourceTimestamp || value.serverTimestamp)?.getTime() ?? Date.now(),
                  nodeId: resource.metadata.nodeId,
                }),
                value: rangeError ? null : reading.value,
                sourceTimestamp: value.sourceTimestamp,
                serverTimestamp: value.serverTimestamp,
                statusCode: rangeError ? 'BadOutOfRange' : value.statusCode.name,
                statusMessage: rangeError ? reading.error : value.statusCode.description,
                good,
                namespaceUri: resource.metadata.namespaceUri,
                folderPath: resource.metadata.folderPath,
                engineeringUnit: resource.metadata.engineeringUnit,
                ...sample,
              },
            });
            notify();
          });
        }
        try {
          const failed = new Promise((_, reject) => { rejectInitialization = reject; });
          initializationTimer = setTimeout(fail, WATCH_INITIALIZATION_MS);
          if (signal.aborted || watchError) throw watchError || failure();
          await Promise.race([Promise.all(initialized), failed]);
        } finally {
          clearTimeout(initializationTimer);
          rejectInitialization = undefined;
        }
      }
    }
    await reconcile(first);
    if (signal.aborted || watchError) throw watchError || failure();
    clearTimeout(initializationTimer);
    response.writeHead(200, { 'Content-Type': 'application/x-ndjson', 'Cache-Control': 'no-store', 'X-Tier0-Watch-Ready': '1' });
    response.flushHeaders();
    let scanDue = false;
    const scheduleScan = () => {
      if (body.discovery) scanTimer = setTimeout(() => { scanDue = true; notify(); }, body.discovery.intervalMs);
    };
    scheduleScan();
    const emitDisconnect = async (message) => {
      if (clientSignal?.aborted || !response.headersSent || response.destroyed || response.writableEnded || monitored.size === 0) return;
      const disconnectTime = Date.now();
      for (const entry of monitored.values()) {
        const { item: resource, identity, resourceRef } = entry.point;
        const meta = typed ? declaredPointMetadata(resource) : null;
        if (typed && !meta) continue;
        const line = JSON.stringify({
          resourceRef,
          receivedAt: disconnectTime,
          data: {
            ...(identity && {
              recordId: identity.recordId,
              sampleTime: disconnectTime,
              nodeId: resource.metadata.nodeId,
            }),
            value: null,
            statusCode: 'BadCommunicationError',
            statusMessage: message || 'OPC UA subscription interrupted',
            good: false,
            namespaceUri: resource.metadata.namespaceUri,
            folderPath: resource.metadata.folderPath,
            engineeringUnit: resource.metadata.engineeringUnit,
            ...(meta && { ...meta, sample: {} }),
          },
        });
        if (Buffer.byteLength(line) > MAX_BODY) continue;
        try {
          await new Promise((resolve, reject) => response.write(`${line}\n`, (error) => error ? reject(error) : resolve()));
        } catch {
          break;
        }
      }
    };
    while (!signal.aborted) {
      if (scanDue) {
        scanDue = false;
        await reconcile(await loadPoints());
        scheduleScan();
      }
      if (watchError) {
        await emitDisconnect(watchError?.message);
        throw watchError;
      }
      const event = pending.shift();
      if (!event) { await new Promise((resolve) => { wake = resolve; if (signal.aborted || scanDue || pending.length || watchError) notify(); }); continue; }
      const line = JSON.stringify(event);
      if (Buffer.byteLength(line) > MAX_BODY) throw failure();
      await new Promise((resolve, reject) => response.write(`${line}\n`, (error) => error ? reject(error) : resolve()));
    }
    if (signal.aborted && !clientSignal?.aborted) {
      await emitDisconnect('OPC UA connection lost');
    }
  } finally {
    clearTimeout(initializationTimer);
    rejectInitialization = undefined;
    clearTimeout(scanTimer);
    signal.removeEventListener('abort', onAbort);
    await Promise.all(pools.map(({subscription}) => subscription.terminate().catch(() => {})));
  }
}

async function probeCertificate(body, signal, pkiRoot) {
  const definition = validate(body, true);
  if (definition.opcua.securityMode !== 'SignAndEncrypt' || !definition.opcua.serverCertificate ||
      !body.credential?.values?.clientCertificatePem || !definition.opcua.nodeIds.length || body.sourceId < 1) {
    throw failure('SourceStream.credentialInvalid');
  }
  const isolated = await mkdtemp(join(pkiRoot, 'candidate-'));
  let connection;
  try {
    await chmod(isolated, 0o700);
    connection = await connectSession(body, signal, isolated, { generation: 0, invalidate: () => {} });
    const value = await connection.session.read({ nodeId: definition.opcua.nodeIds[0], attributeId: AttributeIds.Value });
    if (signal.aborted || !value?.statusCode?.isGood() || !value.value || value.value.value == null) {
      throw failure('SourceStream.certificateReadFailed');
    }
    return { verified: true };
  } finally {
    try { await connection?.close(); }
    finally { await rm(isolated, { recursive: true, force: true }); }
  }
}

async function probeFreshSession(body, definition, signal, pkiRoot) {
  // A Fleet preflight must open its own channel and session, while retaining
  // this Source's persistent client identity and configured PKI trust. A new
  // PKI root would mint another default client certificate that the device
  // may reject even while the active Source is working.
  let connection;
  try {
    connection = await connectSession(body, signal, pkiRoot, { generation: 0, invalidate: () => {} });
    if (body.resourceRef === undefined) {
      const status = await connection.session.read({ nodeId: 'i=2259', attributeId: AttributeIds.Value });
      if (!status.statusCode.isGood()) throw statusFailure(status.statusCode);
      return { health: 'healthy' };
    }

    try {
      const nodeId = selectedNode(body, definition);
      // Watch events use the canonical NodeId. A different spelling can read
      // successfully but will never match the Stream's frozen resourceRef.
      if (body.resourceRef !== `opcua:${nodeId}`) throw failure('SourceStream.pointReadFailed');
      const value = await connection.session.read({ nodeId, attributeId: AttributeIds.Value });
      if (!value.statusCode.isGood()) throw statusFailure(value.statusCode);
    } catch (error) {
      throw failure('SourceStream.pointReadFailed', error);
    }
    return { health: 'healthy', checkedResourceRef: body.resourceRef };
  } finally {
    await connection?.close();
  }
}

export function createServer({ pkiRoot = process.env.SOURCE_OPCUA_PKI || '/run/source-opcua/pki',
  managedPort = Number(process.env.SOURCE_OPCUA_SERVER_PORT || 4841), managedHostname = process.env.SOURCE_OPCUA_SERVER_HOSTNAME,
  managedLeaseMs = 30000, clientIdleMs = 60000 } = {}) {
  let active = 0;
  const watching = new Map();
  const managed = new ManagedOPCUAServer({ pkiRoot, port: managedPort, hostname: managedHostname, leaseMs: managedLeaseMs });
  const sessions = new SourceSessionPool({ idleMs: clientIdleMs, connect: (body, signal, lease) => connectSession(body, signal, pkiRoot, lease) });
  const server = http.createServer(async (request, response) => {
    if (request.method === 'GET' && request.url === '/readyz') { response.writeHead(200).end('ready'); return; }
    if (request.method !== 'POST' || !['/endpoints', '/certificates/probe', '/probe', '/discover', '/invoke', '/watch', '/release', '/managed/sync'].includes(request.url)) { response.writeHead(404).end(); return; }
    if (active >= 128) { response.writeHead(503).end(); return; }
    active++;
    const controller = new AbortController();
    const abort = () => controller.abort();
    response.on('close', abort);
    let body;
    let uncertain = false;
    let ownedWatch = false;
    let watchKey;
    controller.signal.addEventListener('abort', () => {
      // Release only this attempt's lease before slow protocol/PKI cleanup.
      // Its late finally must not remove a replacement watcher.
      if (ownedWatch && watching.get(watchKey) === controller) watching.delete(watchKey);
    }, { once: true });
    const timer = request.url === '/watch' ? undefined : setTimeout(abort, 30000);
    try {
      body = await readBody(request);
      if (request.url === '/endpoints') {
        if (typeof body.endpoint !== 'string' || body.endpoint.length > 2048) throw failure();
        const data = await discoverEndpointSecurity(body.endpoint, pkiRoot, controller.signal);
        response.writeHead(200, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' }).end(JSON.stringify({ data }));
        return;
      }
      if (request.url === '/certificates/probe') {
        const data = await probeCertificate(body, controller.signal, pkiRoot);
        response.writeHead(200, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' }).end(JSON.stringify({ data }));
        return;
      }
      if (request.url === '/release') {
        if (!Number.isSafeInteger(body.sourceId) || body.sourceId < 1) throw failure();
        await sessions.releaseSource(body.sourceId);
        response.writeHead(200, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' }).end(JSON.stringify({ data: { released: true } }));
        return;
      }
      if (request.url === '/managed/sync') {
        const status = await managed.sync(body.sources);
        response.writeHead(200, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' }).end(JSON.stringify({ data: status }));
        return;
      }
      if (request.url !== '/probe' && body.sourceId < 1) throw failure();
      if (request.url === '/watch') {
        const scope = structuredClone(body.definition);
        delete scope.name; delete scope.description;
        scope.opcua.nodeIds = [...scope.opcua.nodeIds].sort();
        watchKey = `${body.sourceId}:${body.configRevision ?? 0}:${createHash('sha256').update(JSON.stringify([scope, body.discovery, body.pointIdentity, body.pointSchema === true, body.method, body.namespaceUris, body.namespaceIndexPinned === true, body.pollOnce === true])).digest('hex')}`;
        if (watching.has(watchKey)) throw failure('SourceStream.alreadyWatching');
        watching.set(watchKey, controller); ownedWatch = true;
      }
      if (request.url === '/discover' && body.resourceRefs !== undefined) {
        if (body.definition?.role === 'server' || body.parent || !Array.isArray(body.resourceRefs) || body.resourceRefs.length < 1 ||
          body.resourceRefs.length > 100 || !body.resourceRefs.every((ref) =>
            typeof ref === 'string' && ref.startsWith('opcua:') && ref.length > 6 && Buffer.byteLength(ref) <= 1024)) throw failure();
      }
      let result;
      if (body.definition?.role === 'server') {
        validateManagedSource(body);
        if (request.url === '/probe' || request.url === '/discover') await managed.start();
        if (request.url === '/probe') result = { health: 'healthy', listenerReady: true, deviceOnline: null };
        else if (request.url === '/discover') {
          if (body.parent) throw failure('SourceStream.resourceScope');
          result = managed.resources(body);
        } else if (request.url === '/watch') result = await managed.watch(body, response, controller.signal);
        else { uncertain = true; result = managed.invoke(body); }
      } else {
        const definition = validate(body, request.url === '/watch' || request.url === '/invoke');
        result = request.url === '/probe' && body.freshSession === true
          ? await probeFreshSession(body, definition, controller.signal, pkiRoot)
          : await sessions.run(body, controller.signal, async (session, signal) => {
          if (request.url === '/probe') {
            const status = await session.read({ nodeId: 'i=2259', attributeId: AttributeIds.Value });
            if (!status.statusCode.isGood()) throw statusFailure(status.statusCode);
            return { health: 'healthy' };
          }
          if (request.url === '/discover') {
            // Existing configured Sources keep their declared discovery scope;
            // connection-only Sources browse the actual address space.
            const resolveType = createTypeResolver(session);
            if (body.resourceRefs) {
              const ids = new Set();
              for (const ref of body.resourceRefs) {
                try { ids.add(resolveNodeId(ref.slice(6)).toString()); }
                catch { /* An unresolvable import row is absent from the result. */ }
              }
              const allowed = new Set((definition.opcua.nodeIds || []).map((id) => resolveNodeId(id).toString()));
              if (allowed.size && [...ids].some((id) => !allowed.has(id))) throw failure('SourceStream.resourceScope');
              const namespaces = await session.readNamespaceArray();
              const found = [];
              for (const id of ids) {
                try {
                  const resource = await describe(session, id, namespaces, resolveType);
                  if (resource.models.includes('publish')) found.push(resource);
                } catch (error) {
                  if (!['BadNodeIdUnknown', 'BadUserAccessDenied', 'BadNotReadable'].includes(error.statusCode?.name)) throw error;
                }
              }
              return found;
            }
            if (!body.parent && definition.opcua.nodeIds?.length) {
              const namespaces = await session.readNamespaceArray();
              return Promise.all(definition.opcua.nodeIds.map((id) => describe(session, id, namespaces, resolveType)));
            }
            return discover(session, body.parent || '', true);
          }
          if (request.url === '/watch') return watch(session, definition, response, signal, body, controller.signal);
          uncertain = true;
          return invoke(session, definition, body);
          }, { watch: request.url === '/watch' });
      }
      if (!response.headersSent) response.writeHead(200, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' }).end(JSON.stringify({ data: result }));
    } catch (error) {
      const known = typeof error.code === 'string' && error.code.startsWith('SourceStream.');
      const code = known ? error.code : uncertain ? 'SourceStream.resultUnknown' : 'SourceStream.protocolFailed';
      if (request.url === '/certificates/probe') {
        response.writeHead(200, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' }).end(JSON.stringify({ error: code }));
      } else if (!response.headersSent) response.writeHead(200, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' }).end(JSON.stringify({ error: code, diagnostic: error.diagnostic || errorDetail(error) }));
      else if (!response.destroyed) response.end(`${JSON.stringify({ error: code, diagnostic: error.diagnostic || errorDetail(error) })}\n`);
    } finally {
      clearTimeout(timer);
      response.removeListener('close', abort);
      if (ownedWatch && watching.get(watchKey) === controller) watching.delete(watchKey);
      if (!response.writableEnded) response.end();
      active--;
    }
  });
  server.closeManaged = () => managed.close();
  server.closeClients = () => sessions.close();
  server.once('close', () => { void sessions.close().catch(() => {}); void managed.close().catch(() => {}); });
  return server;
}

export async function start(socket, options = {}) {
  // Node uses named pipes for Windows IPC; Go clients use go-winio.
  if (process.platform === 'win32' && socket.startsWith('\\\\.\\pipe\\Tier0-')) {
    const server = createServer(options);
    await new Promise((resolve, reject) => { server.once('error', reject); server.listen(socket, resolve); });
    return server;
  }
  if (!isAbsolute(socket)) throw failure();
  await mkdir(dirname(socket), { recursive: true, mode: 0o750 });
  try {
    const info = await lstat(socket);
    if (!info.isSocket()) throw new Error('runtime socket path occupied');
    await new Promise((resolve, reject) => {
      const connection = createConnection(socket);
      connection.setTimeout(1000, () => connection.destroy(new Error('runtime socket probe timed out')));
      connection.once('connect', () => {
        connection.destroy();
        reject(new Error('runtime already running'));
      });
      connection.once('error', (error) => {
        if (error.code === 'ECONNREFUSED' || error.code === 'ENOENT') resolve();
        else reject(error);
      });
    });
    await unlink(socket).catch((error) => { if (error.code !== 'ENOENT') throw error; });
  } catch (error) {
    if (error.code !== 'ENOENT') throw error;
  }
  const server = createServer(options);
  await new Promise((resolve, reject) => { server.once('error', reject); server.listen(socket, resolve); });
  await chmod(socket, 0o660);
  return server;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const server = await start(process.env.SOURCE_OPCUA_SOCKET || '/run/source-opcua/runtime.sock');
  const stop = () => { void server.closeClients(); server.close(); setTimeout(() => process.exit(0), 3000).unref(); };
  process.on('SIGTERM', stop); process.on('SIGINT', stop);
}

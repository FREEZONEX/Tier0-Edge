export function edgeConfigContract(schemas) {
  const string = {type: 'string'};
  const section = {...string, enum: ['collectionSync', 'uploadPolicy', 'sampleRetention']};
  const revision = {type: 'integer', minimum: 0};
  const object = (properties, required) => ({type: 'object', additionalProperties: false, properties, required});
  const collectionSync = {$ref: '#/components/schemas/EdgeCollectionSyncConfig'};
  const uploadPolicy = {$ref: '#/components/schemas/EdgeUploadPolicyConfig'};
  const sampleRetention = {$ref: '#/components/schemas/EdgeSampleRetentionConfig'};
  const config = {oneOf: [collectionSync, uploadPolicy, sampleRetention]};
  const sectionConfig = [
    {properties: {section: {enum: ['collectionSync']}, config: collectionSync}},
    {properties: {section: {enum: ['uploadPolicy']}, config: uploadPolicy},
      not: {anyOf: [{required: ['collectionId']}, {required: ['expectedCollectionRevision']}]}},
    {properties: {section: {enum: ['sampleRetention']}, config: sampleRetention},
      not: {anyOf: [{required: ['collectionId']}, {required: ['expectedCollectionRevision']}]}},
  ];
  schemas.EdgeCollectionSyncConfig = object({
    mode: {...string, enum: ['all', 'selected']},
    collectionIds: {type: 'array', maxItems: 2000, uniqueItems: true, items: {...string, minLength: 1, maxLength: 128}},
  }, ['mode', 'collectionIds']);
  schemas.EdgeUploadPolicyConfig = {
    oneOf: [
      object({mode: {...string, enum: ['immediate']}}, ['mode']),
      object({
        mode: {...string, enum: ['periodic']},
        flushIntervalMs: {type: 'integer', minimum: 1000, maximum: 3600000},
      }, ['mode', 'flushIntervalMs']),
    ],
  };
  schemas.EdgeSampleRetentionConfig = object({
    mode: {...string, enum: ['disabled', 'preview', 'enabled']},
    strategy: {...string, enum: ['rows']},
    maxAgeDays: {type: 'integer', minimum: 1, maximum: 35},
  }, ['mode', 'maxAgeDays']);
  schemas.EdgeSampleRetentionStatus = object({
    policyRevision: revision, checkedAt: revision, supported: {type: 'boolean'}, reason: string,
    runDate: {...string, format: 'date'}, scheduledAt: revision, completedAt: revision,
    scannedSamples: revision, eligibleSamples: revision, skippedSamples: revision, deletedSamples: revision,
    more: {type: 'boolean'},
  }, ['policyRevision', 'checkedAt', 'supported']);
  schemas.UnsV2EdgeConfigGetReq = object({section}, ['section']);
  schemas.UnsV2EdgeConfigUpdateReq = {
    ...object({section, expectedRevision: revision, config,
      collectionId: {...string, minLength: 1, maxLength: 128},
      expectedCollectionRevision: {type: 'integer', minimum: 1}}, ['section', 'expectedRevision', 'config']),
    oneOf: sectionConfig,
  };
  schemas.UnsV2EdgeConfigResponse = object({
    code: {type: 'integer'}, msg: string, requestId: string,
    data: {
      ...object({
        section, revision, config, effectiveAt: revision,
        status: {$ref: '#/components/schemas/EdgeSampleRetentionStatus'},
      }, ['section', 'revision', 'config']),
      oneOf: sectionConfig,
    },
  }, ['code', 'msg', 'requestId', 'data']);
  const collectionId = {...string, minLength: 1, maxLength: 128};
  schemas.UnsV2EdgeCollectionSyncValidateReq = object({collectionId}, ['collectionId']);
  schemas.UnsV2EdgeCollectionSyncValidateResponse = object({
    code: {type: 'integer'}, msg: string, requestId: string,
    data: object({
      collectionId, targetCollectionId: collectionId, centerId: collectionId,
      sourceRevision: {type: 'integer', minimum: 1}, targetRevision: {type: 'integer', minimum: 1},
    }, ['collectionId', 'targetCollectionId', 'centerId', 'sourceRevision', 'targetRevision']),
  }, ['code', 'msg', 'requestId', 'data']);
  const operations = ['get', 'update'].map(action => {
    const suffix = action[0].toUpperCase() + action.slice(1);
    const handler = 'UnsV2EdgeConfig' + suffix;
    return {
      name: 'edgeConfig' + suffix, handler, suffix: '/uns/edges/config/' + action,
      request: handler + 'Req', response: 'UnsV2EdgeConfigResponse', resource: 'edgeConfig',
      resourceId: 210, permission: 'uns.manage', minPermission: 3,
      ...(action === 'update' ? {mutation: 'runtime', runtime: true} : {}),
      summary: action === 'get' ? 'Read an Edge configuration section and its revision'
        : 'Save an Edge configuration section with revision checking. uploadPolicy sets the delivery cadence for newly queued Collection replication',
      description: 'sampleRetention previews or expires older local Samples whose delivery the Center has confirmed. Enabling deletion also requires uns.delete.',
    };
  });
  operations.push({
    name: 'edgeCollectionSyncValidate', handler: 'UnsV2EdgeCollectionSyncValidate',
    suffix: '/uns/edges/collection-sync/validate', request: 'UnsV2EdgeCollectionSyncValidateReq',
    response: 'UnsV2EdgeCollectionSyncValidateResponse', resource: 'edgeConfig',
    resourceId: 210, permission: 'uns.manage', minPermission: 3,
    summary: 'Validate this Edge Collection mapping, current center grant and target schema',
  });
  return operations;
}

export function applyEdgeDirectory(source) {
  const string = {type: 'string'};
  const integer = {type: 'integer', format: 'int64'};
  const status = {type: 'string', enum: ['unjoined', 'online', 'offline']};
  const object = (properties, required = Object.keys(properties)) => ({
    type: 'object', additionalProperties: false, properties, required,
  });
  const page = {type: 'integer', minimum: 1, maximum: 1000000, default: 1};
  const size = {type: 'integer', minimum: 1, maximum: 100, default: 20};
  const node = object({fleetNodeId: string, name: string, description: string, status, lastOnlineAt: integer, lastOfflineAt: integer});
  source.schemas.UnsV2EdgeNodesListReq = object({page, size, keyword: {...string, maxLength: 128}, status}, []);
  source.schemas.UnsV2EdgeNodesListResponse = object({
    code: integer, msg: string, requestId: string,
    data: object({list: {type: 'array', items: node}, total: integer, page: integer, size: integer}),
  });
  source.operations.push({
    name: 'edgeNodesList', handler: 'UnsV2EdgeNodesList', suffix: '/uns/edges/list',
    request: 'UnsV2EdgeNodesListReq', response: 'UnsV2EdgeNodesListResponse',
    resourceId: 170, permission: 'cluster.edge.manage', minPermission: 1, scope: 'uns:read',
    appAllowed: false, openapiOnly: true, audience: 'operations', example: {page: 1, size: 20},
    summary: '查询 Cluster 中心管理的 Fleet 节点目录',
    description: '需要 Cluster 中心能力、UNS 读取及 Fleet 节点管理授权。返回 Agent 会话状态，节点实际的 UNS 执行能力由后续操作校验。',
  });
}

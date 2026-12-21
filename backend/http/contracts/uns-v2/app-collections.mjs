// Workload bootstrap resolves installed aliases and provisions local App Collections.
export function applyAppCollections(source) {
  const catalog = source.operations.find(op => op.name === 'catalog');
  catalog.appAllowed = true;
  source.schemas.UnsV2AppCollectionsEnsureReq = {
    type: 'object', additionalProperties: false, required: ['collections'],
    properties: { appId: { type: 'string' }, dryRun: { type: 'boolean' }, collections: { type: 'array', minItems: 1, maxItems: 128, items: {
      type: 'object', additionalProperties: false, required: ['alias', 'name', 'recordSchema'],
      properties: { alias: { type: 'string' }, name: { type: 'string' }, description: { type: 'string' },
        directoryPath: { type: 'array', items: { type: 'string' } }, recordSchema: { type: 'object', additionalProperties: true },
        indexes: { type: 'array', items: { $ref: '#/components/schemas/IndexSpec' } } },
    } } },
  };
  const result = { type: 'object', required: ['appId', 'results'], properties: {
    appId: { type: 'string' }, results: { type: 'array', items: { type: 'object', required: ['alias', 'collectionId', 'status'], properties: {
      alias: { type: 'string' }, collectionId: { type: 'string', nullable: true }, status: { type: 'string', enum: ['created', 'unchanged', 'widened'] },
      revision: { type: 'integer' }, indexStatus: { type: 'array', items: { type: 'object' } },
      warnings: { type: 'array', items: { type: 'object' } }, ignored: { type: 'array', items: { type: 'object' } },
    } } },
  } };
  const envelope = data => ({ type: 'object', required: ['code', 'msg', 'requestId', 'data'], properties: {
    code: { type: 'integer' }, msg: { type: 'string' }, requestId: { type: 'string' }, data,
  } });
  source.schemas.UnsV2AppCollectionsEnsureResponse = envelope(result);
  source.operations.push({ name: 'appCollectionsEnsure', handler: 'UnsV2AppCollectionsEnsure',
    suffix: '/uns/app/collections/ensure', request: 'UnsV2AppCollectionsEnsureReq', response: 'UnsV2AppCollectionsEnsureResponse',
    resourceId: 212, permission: 'uns.read', appAllowed: true, mutation: 'collectionLifecycle',
    summary: '解析已有集合或为当前 App 创建、拓宽自有集合',
    description: '写入需要本机原生 App 的有效数据密钥和写入授权。已安装快照不会重新触发初始化。dryRun 预览新集合时 collectionId 为 null。' });
  source.schemas.UnsV2AppCollectionsListReq = { type: 'object', additionalProperties: false, required: ['appId'], properties: { appId: { type: 'string', format: 'uuid' } } };
  source.schemas.UnsV2AppCollectionsListResponse = envelope({ type: 'object', required: ['appId', 'collections'], properties: {
    appId: { type: 'string' }, collections: { type: 'array', items: { type: 'object',
      required: ['alias', 'collectionId', 'name', 'recordSchema', 'indexes', 'indexStatus', 'retired', 'revision', 'archived', 'updatedAt'],
      properties: {
        alias: { type: 'string' }, collectionId: { type: 'string' }, name: { type: 'string' }, description: { type: 'string' },
        parentId: { type: 'string', nullable: true }, recordSchema: { type: 'object', additionalProperties: true },
        indexes: { type: 'array', items: { type: 'object' } }, indexStatus: { type: 'array', items: { type: 'object' } },
        retired: { type: 'object', properties: { paths: { type: 'array', items: { type: 'string' } }, enumValues: { type: 'array', items: { type: 'object' } } } },
        revision: { type: 'integer' }, archived: { type: 'boolean' }, updatedAt: { type: 'integer', format: 'int64' },
        autoIndexes: { type: 'array', items: { type: 'object' } }, slowShapes: { type: 'array', items: { type: 'object' } }, disabledAutoIndexSpecs: { type: 'array', items: { type: 'object' } },
      },
    } },
  } });
  source.operations.push({ name: 'appCollectionsList', handler: 'UnsV2AppCollectionsList', suffix: '/uns/app/collections/list',
    request: 'UnsV2AppCollectionsListReq', response: 'UnsV2AppCollectionsListResponse', resourceId: 212, permission: 'uns.read',
    appAllowed: false, summary: 'List Collections owned by a local App, including archived Collections', example: { appId: '858c7490-a01b-4dab-8986-79c8cad531a0' } });
  const alias = {type: 'string', minLength: 1, maxLength: 128};
  source.schemas.UnsV2AppCollectionAliasReq = {
    type: 'object', additionalProperties: false, required: ['alias'], properties: {alias},
  };
  const retired = {type: 'object', required: ['paths','enumValues'], properties: {
    paths: {type: 'array', items: {type: 'string'}},
    enumValues: {type: 'array', items: {type: 'object', properties: {path: {type: 'string'}, values: {type: 'array', items: {}}}, required: ['path','values']}},
  }};
  const recordSchema = {$ref: '#/components/schemas/Schema'};
  const indexes = {type:'array', items: {$ref:'#/components/schemas/IndexSpec'}};
  source.schemas.UnsV2AppCollectionsSchemaReplaceReq = {type: 'object', additionalProperties: false,
    required: ['alias','recordSchema','indexes','expectedRevision'], properties: {
      alias, recordSchema, indexes, description: {type: 'string'},
      expectedRevision: {type: 'integer', minimum: 1}, dryRun: {type: 'boolean'},
    }};
  source.schemas.UnsV2AppCollectionsSchemaReplaceResponse = envelope({type: 'object',
    required: ['alias','collectionId','revision','status','retired','checkedRecords','warnings','indexStatus'], properties: {
      alias, collectionId: {type:'string'}, revision: {type:'integer'}, status: {type:'string', enum:['unchanged','widened','narrowed']},
      retired, checkedRecords: {type:'integer'}, warnings: {type:'array', items:{type:'object'}},
      indexStatus: {type:'array', items:{$ref:'#/components/schemas/IndexState'}},
    }});
  source.operations.push({
    name:'appCollectionsSchemaReplace', handler:'UnsV2AppCollectionsSchemaReplace', suffix:'/uns/app/collections/schema:replace',
    request:'UnsV2AppCollectionsSchemaReplaceReq', response:'UnsV2AppCollectionsSchemaReplaceResponse',
    resourceId:212, permission:'uns.write', scope:'uns:update', minPermission:2, mutation:'collectionLifecycle',
    appAllowed:true, openapiOnly:true, summary:'显式替换当前 App 自有集合的 Schema 和索引',
    description:'收窄时在有界事务中验证已有记录并标记退休路径和枚举值。dryRun 返回预检结果，不提交变更。',
    example:{alias:'orders', expectedRevision:1, dryRun:true, recordSchema:{type:'object',additionalProperties:false},indexes:[]},
  });
  source.schemas.UnsV2AppCollectionStateResponse = envelope({
    type: 'object', required: ['alias', 'collectionId', 'revision', 'archived'], properties: {
      alias, collectionId: {type: 'string'}, revision: {type: 'integer'}, archived: {type: 'boolean'},
    },
  });
  for (const [action, summary] of [
    ['archive', '归档当前 App 自有集合并撤销对应数据授权'],
    ['restore', '恢复当前 App 自有集合及本次归档撤销的数据授权'],
  ]) {
    const name = action[0].toUpperCase() + action.slice(1);
    source.operations.push({
      name: 'appCollections' + name, handler: 'UnsV2AppCollections' + name,
      suffix: '/uns/app/collections/' + action, request: 'UnsV2AppCollectionAliasReq',
      response: 'UnsV2AppCollectionStateResponse', resourceId: 212, permission: 'uns.write',
      scope: 'uns:update', minPermission: 2, mutation: 'collectionLifecycle', appAllowed: true,
      openapiOnly: true, summary, example: {alias: 'orders'},
    });
  }
  const context = source.operations.find(op => op.name === 'appContext');
  source.operations.push({ ...context, name: 'dataAppContext', handler: 'UnsV2DataAppContext', suffix: '/uns/app/context', appAllowed: true });
  if (source.schemas.AppCollectionContext?.properties?.ttl?.$ref) {
    source.schemas.AppCollectionContext.properties.ttl = {nullable:true, allOf:[source.schemas.AppCollectionContext.properties.ttl]};
  }
}

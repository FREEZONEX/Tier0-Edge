// Native Enterprise adapters for cloud Source/Stream document entrypoints.
// Upstream: Tier0-Backend 51a7dc77; keep Enterprise protocol/SDK definitions.
const text = {type:'string'};
const id = {type:'string',pattern:'^[1-9][0-9]*$',maxLength:19};
const revision = {type:'integer',minimum:1};
const ref = name => ({$ref:`#/components/schemas/${name}`});
const object = (properties,required=[]) => ({type:'object',additionalProperties:false,properties,required});
export function runtimeDocumentContract(schemas) {
  // Client credentials have no authorization URL and scopes are optional.
  // Authorization-code URL requirements remain enforced by OAuthConfig.validate.
  schemas.OAuthConfig.required=(schemas.OAuthConfig.required||[]).filter(name=>!['authorizationUrl','scopes'].includes(name));
  const ops=[];
  const page={page:{type:'integer',minimum:1},size:{type:'integer',minimum:1,maximum:200},search:text};
  const guard={id,expectedRevision:revision};
  const intent={dryRun:{type:'boolean',default:false},idempotencyKey:{type:'string',minLength:1,maxLength:128}};
  const view={type:'string',enum:['summary','full'],default:'full'};
  const source=structuredClone(schemas.SourceDefinition);
  source.properties.protocol={type:'string',enum:['http-api','oauth2','mqtt','opcua','opcda','modbus-tcp','usb-hid','file-read','edge-sql','open-protocol']};
  schemas.OPCDAOptions=object({clsid:{type:'string',format:'uuid'},itemIds:{type:'array',maxItems:1024,uniqueItems:true,items:{type:'string',minLength:1,maxLength:1024}},writableItemIds:{type:'array',maxItems:1024,uniqueItems:true,items:{type:'string',minLength:1,maxLength:1024}},pollIntervalMs:{type:'integer',minimum:1000,maximum:3600000}},['clsid']);
  source.properties.opcda=ref('OPCDAOptions');
  source.required=[...new Set([...(source.required||[]),'protocol'])];
  source.allOf=[
    {oneOf:[{properties:{protocol:{enum:['opcda']}},required:['opcda']},{properties:{protocol:{not:{enum:['opcda']}}},not:{required:['opcda']}}]},
    {oneOf:[{properties:{protocol:{enum:['file-read']}},required:['file']},{properties:{protocol:{not:{enum:['file-read']}}},not:{required:['file']}}]},
    {oneOf:[{properties:{protocol:{enum:['edge-sql']}},required:['sql']},{properties:{protocol:{not:{enum:['edge-sql']}}},not:{required:['sql']}}]},
    {oneOf:[{properties:{protocol:{enum:['open-protocol']}},required:['openProtocol']},{properties:{protocol:{not:{enum:['open-protocol']}}},not:{required:['openProtocol']}}]},
  ];
  schemas.SQLConnection.properties.query={type:'string',enum:['sql:tool-inventory','sql:tool-loans','sql:tool-sharpenings','sql:tool-suppliers','sql:quality-inspections','sql:wms-schema','sql:wms-inventory','sql:wms-movements'],description:'Select an Edge-owned read-only query with bound parameters. WMS business queries require a declared table and column mapping.'};
  Object.assign(schemas.FileSourceOptions.properties.resources,{maxItems:128});
  Object.assign(schemas.FileSourceOptions.properties.directories,{maxItems:128});
  schemas.FileSourceOptions.anyOf=[
    {required:['resources'],properties:{resources:{minItems:1}}},
    {required:['directories'],properties:{directories:{minItems:1}}},
  ];
  schemas.FileSelection.properties.tables={type:'array',items:{type:'string',enum:['T_JYD','T_JYD_MX','T_YHB']},uniqueItems:true,description:'Omit for a byte resource, or select QC2000 tables from a SQLite snapshot.'};
  schemas.FileDirectory.properties.format={type:'string',enum:['bytes','edifact']};
  Object.assign(schemas.FileDirectory.properties.extensions,{minItems:1,maxItems:16,uniqueItems:true});
  source.allOf.push(
    {if:{properties:{sourceType:{const:'teamcenter'}},required:['sourceType']},then:{properties:{http:{properties:{parameters:{properties:{fileSelections:{type:'array',minItems:1,maxItems:32,items:ref('TeamcenterFileSelection')}}}}}}}},
    {if:{properties:{sourceType:{const:'salesforce'}},required:['sourceType']},then:{properties:{http:{properties:{parameters:{properties:{salesforceQueries:{type:'array',minItems:1,maxItems:32,items:ref('SalesforceQueryDeclaration')}}}}}}}},
  );
  schemas.NativeSourceDocument=source;
  const stream=ref('RuntimeStreamDefinition');
  function add(name,path,kind,mutating,fields,required,description,extra={}) {
    const handler=`UnsV2${name[0].toUpperCase()}${name.slice(1)}`,request=handler+'Req',response=handler+'Response';
    schemas[request]=object({...mutating?intent:{},...fields},required);
    schemas[response]=object({code:{type:'integer'},msg:text,requestId:text,data:{type:'object',additionalProperties:true}},['code','msg','requestId','data']);
    ops.push({name,handler,suffix:'/uns/'+path,request,response,resource:kind,resourceId:kind==='source'?(mutating?3301:3300):(mutating?3311:3310),permission:`uns.${kind}${mutating?'.manage':''}`,mutation:mutating?'runtime':'',runtime:true,summary:description,...extra,example:mutating?{dryRun:fields.dryRun?.enum?.[0] ?? true}: {}});
  }
  add('sourceDocumentGet','sources/documents/get','source',false,{id,view},['id'],'Read native Source; full view requires Source manage permission and full-access API key. Summary omits connection and credential references.');
  add('sourceDocumentList','sources/documents/list','source',false,{...page,protocol:source.properties.protocol,health:text,includeDocument:{type:'boolean',default:false}},[],'List native Source summaries; includeDocument additionally requires Source manage permission.');
  const sourceFields={document:ref('NativeSourceDocument')};
  const catalogId={type:'string',enum:['aws-iot-core','azure-iot-hub','telegraf','sinumerik','postgresql','mysql','sqlserver','oracle'],description:'Optional display identity of a protocol preset or SQL driver.'};
  const sourceView={type:'object',additionalProperties:true,properties:{sourceType:text,catalogId}};
  schemas.UnsV2SourceDocumentGetResponse.properties.data=sourceView;
  schemas.UnsV2SourceDocumentListResponse.properties.data.properties={list:{type:'array',items:sourceView}};
  const patch=object({name:text,description:text,endpoint:text,http:ref('HTTPConnection'),mqtt:ref('MQTTOptions'),opcua:ref('OPCUAOptions'),opcda:ref('OPCDAOptions'),modbus:ref('ModbusOptions'),file:ref('FileSourceOptions'),sql:ref('SQLConnection'),openProtocol:ref('OpenProtocolOptions')});
  // Patch is shallow at the top level, merging protocol configuration maps.
  const impactRevision={type:'string',minLength:1,description:'当前依赖清单的确认令牌；无草稿、活跃版本或待部署版本依赖时可省略，历史发布不阻挡删除。仅修改名称或描述无需确认。显式提交的令牌始终校验，不接受空值。'};
  const update={...guard,...sourceFields,patch,confirmedImpactRevision:impactRevision};
  const exclusiveDocument=[{required:['document'],not:{required:['patch']}},{required:['patch'],not:{required:['document']}}];
  add('sourceDocumentCreate','sources/documents/create','source',true,{...sourceFields,credentials:{...object({kind:{type:'string',enum:['basic','bearer','custom','http']},username:{type:'string',maxLength:1024},secret:{type:'string',maxLength:65536},values:{type:'object',maxProperties:128,additionalProperties:{type:'string',maxLength:65536}}},['kind']),writeOnly:true},items:{type:'array',minItems:1,maxItems:200,items:object(sourceFields,['document'])}},[],'Create a native Source or atomic batch. Only configuration is saved; collection does not execute.');
  add('sourceDocumentUpdate','sources/documents/update','source',true,{...update,items:{type:'array',minItems:1,maxItems:200,items:{...object(update,['id','expectedRevision']),oneOf:exclusiveDocument}}},[],'Update one Source or an atomic batch with revision guards. Confirm impact only for referenced Sources.');
  schemas.UnsV2SourceDocumentCreateReq.oneOf=[{required:['document'],not:{required:['items']}},{required:['items'],not:{anyOf:[{required:['document']},{required:['credentials']}]}}];
  schemas.UnsV2SourceDocumentCreateReq.properties.credentials.description='Optional for a single http-api Source with an idempotency key. For mqtt, file-read and edge-sql, create the Source first and use sources/documents/credentials/update on the Edge.';
  schemas.UnsV2SourceDocumentCreateReq.allOf=[{oneOf:[{not:{required:['credentials']}},{required:['credentials','idempotencyKey'],properties:{document:{properties:{protocol:{enum:['http-api']},credentialRef:{maxLength:0}}}}}]}];
  schemas.UnsV2SourceDocumentUpdateReq.oneOf=[{required:['id','expectedRevision'],oneOf:exclusiveDocument,not:{required:['items']}},{required:['items'],not:{anyOf:['id','expectedRevision','document','patch','confirmedImpactRevision'].map(key=>({required:[key]}))}}];
  add('sourceDocumentDelete','sources/documents/delete','source',true,{...guard,confirmedImpactRevision:impactRevision},['id','expectedRevision'],'Delete a native Source using its current revision and dependency impact confirmation. Stops future connections and acquisition without a separate disable step; history is retained.');
  add('sourceDocumentStateUpdate','sources/documents/state/update','source',true,{...guard,desiredState:{type:'string',enum:['enabled','disabled']},confirmedImpactRevision:impactRevision},['id','expectedRevision','desiredState'],'Enable or disable Source connections with revision and dependency confirmation; configuration, Stream documents and history are retained.');
  const credentials=object({kind:{type:'string',enum:['basic','bearer','custom','oauth2']},username:text,secret:{...text,writeOnly:true,maxLength:65536},values:{type:'object',maxProperties:128,additionalProperties:{type:'string',maxLength:65536},writeOnly:true}},['kind']);
  credentials.properties.values.description='MQTT mTLS uses kind=custom with clientCertificatePem, clientPrivateKeyPem and caCertificatePem. SFTP private-key authentication uses kind=custom with username and privateKey. SQL uses kind=basic with username and secret.';
  add('sourceNativeCredentialsUpdate','sources/documents/credentials/update','source',true,{...guard,credentials,confirmedImpactRevision:impactRevision},['id','expectedRevision','credentials'],'Set or rotate encrypted credentials on the native Edge, including MQTT mTLS, file access and SQL login.',{permission:'uns.source.credentials',resourceId:3302});
  const certificateStatusAccess = {permission:'uns.source.manage',resourceId:3301,coreOnly:true,mcp:false};
  const certificateRotationAccess = {permission:'uns.source.credentials',resourceId:3302,coreOnly:true,mcp:false};
  add('sourceCertificateStatus','sources/certificates/status','source',false,guard,['id','expectedRevision'],'Read revision-guarded OPC UA application certificate status and include the public client certificate when available to a local management session',certificateStatusAccess);
  schemas.UnsV2SourceCertificateStatusResponse.properties.data.properties={clientCertificatePem:{type:'string',description:'Public client certificate in PEM format, present only for eligible local sessions and a configured or previously generated client identity.'}};
  add('sourceCertificateProbeCandidate','sources/certificates/probe-candidate','source',false,{...guard,credentials:{...credentials,writeOnly:true}},['id','expectedRevision','credentials'],'Verify an OPC UA candidate by reading a configured point in a fresh session on this Edge.',certificateRotationAccess);
  add('sourceCertificateActivate','sources/certificates/activate','source',true,{...guard,credentials:{...credentials,writeOnly:true},probeToken:{type:'string',minLength:1,maxLength:4096,writeOnly:true},confirmedImpactRevision:impactRevision,dryRun:{type:'boolean',enum:[false],default:false}},['id','expectedRevision','credentials','probeToken','idempotencyKey'],'Rotate the local OPC UA certificate after successful same-material check.',certificateRotationAccess);
  // OAuth cannot roll back one-time state or token exchange.
  const oauthIntent = {type:'boolean',enum:[false],default:false,description:'OAuth state creation and token exchange require execution. A preview is rejected.'};
  add('sourceNativeOAuthStart','sources/documents/oauth/start','source',true,{id,redirectUri:text,dryRun:oauthIntent},['id','redirectUri'],'Start native OAuth authorization; secrets remain encrypted on the Source installation.',{permission:'uns.source.credentials',resourceId:3302,mcp:false});
  add('sourceNativeOAuthComplete','sources/documents/oauth/complete','source',true,{id,state:text,dryRun:oauthIntent,code:{...text,writeOnly:true}},['id','state','code'],'Complete the native OAuth flow with its stored one-time state.',{permission:'uns.source.credentials',resourceId:3302,mcp:false});
  add('sourceImpact','sources/impact','source',false,guard,['id','expectedRevision'],'Read current Source references and the impact revision for a subsequent guarded mutation.',{permission:'uns.source.manage',resourceId:3301});
  add('sourceObservationsGet','sources/observations/get','source',false,{items:{type:'array',minItems:1,maxItems:100,items:object(guard,['id','expectedRevision'])}},['items'],'Read observations only for the requested Source revision. No connection document or secret is returned.');
  for(const action of ['create','update','validate']) {
    const mutation=action!=='validate';
    add(`streamDocument${action[0].toUpperCase()+action.slice(1)}`,`streams/documents/${action}`,'stream',mutation,{...action==='update'?guard:{},document:stream,program:stream,expectedSourceRevision:revision},action==='update'?['id','expectedRevision']:[],'Use the existing native Stream program registration and validation. Saving a draft never deploys it.',{permission:'uns.stream.manage',resourceId:3311});
    schemas[`UnsV2StreamDocument${action[0].toUpperCase()+action.slice(1)}Req`].oneOf=[{required:['document'],not:{required:['program']}},{required:['program'],not:{required:['document']}}];
  }
  add('streamDocumentGet','streams/documents/get','stream',false,{id,view},['id'],'Read a native Stream; full program requires Stream manage permission.');
  add('streamProgramList','streams/program/list','stream',false,{...page,sourceId:id,model:text,status:text,includeDocument:{type:'boolean',default:false}},[],'List native Stream summaries; includeDocument requires Stream manage permission.');
  add('streamProgramDelete','streams/program/delete','stream',true,guard,['id','expectedRevision'],'Stop and remove a native Stream using the existing lifecycle.');
  add('streamDocumentDisable','streams/documents/disable','stream',true,{...guard,expectedActiveVersion:id},['id','expectedRevision','expectedActiveVersion'],'Stop a Stream with draft and active version guards. Does not require a healthy execution worker.');
  add('streamObservationGet','streams/observation/get','stream',false,{id,view},['id'],'Read native deployment and current-release diagnostics over the last 24 hours from durable run receipts. Historical success and local acceptance do not prove target persistence. No program source is returned and no execution is triggered.');
  // Enterprise monitoring reads the same release and minute buckets as the registry.
  add('streamDiagnosticRecords','streams/diagnostics/records','stream',false,{
    id,versionId:id,bucket:{type:'integer',minimum:1},scope:{type:'string',enum:['minute','failures24h','issues24h']},
    page:page.page,size:page.size,
    group:object({entryId:text,status:text,errorCode:text},['entryId','status','errorCode']),
  },['id','versionId','bucket','scope'],'Read paginated Stream minute outcomes and their retained run receipts.',{coreOnly:true,mcp:false});
  const counter={type:'integer',minimum:0};
  const evidence=object(Object.fromEntries(['admittedRuns','completedRuns','acquisitionFailures','failedRuns','pendingRuns','unknownRuns','droppedRuns','commitEvidenceRuns','zeroOutputRuns','committedWrites','localAcceptedRuns'].map(key=>[key,counter])));
  schemas.UnsV2StreamObservationGetResponse.properties.data={type:'object',additionalProperties:true,properties:{
    window:object({from:counter,to:counter},['from','to']),
    diagnostics:object({release:{type:'string'},streamRevision:revision,state:{type:'string',enum:['noEvidence','notDeployed','outcomeUnknown','executionFailed','commitBlocked','waiting','dropped','localAccepted','writeCommitted','zeroOutput']},stage:text,evidence,latestRun:{type:['object','null'],additionalProperties:true}},['release','streamRevision','state','stage','evidence','latestRun']),
  },required:['window','diagnostics']};
  add('streamRunsList','streams/runs/list','stream',false,{id,...page,cursor:{type:'string',maxLength:1024,description:'Opaque creation-time/id continuation bound; retain the same id and native filters. Mutually exclusive with page when nonempty.'},status:text,entryId:{type:'string',minLength:1,maxLength:128},runId:{type:'string',minLength:1,maxLength:512},sourceId:id,topicId:id,model:text},[],'List native Stream run receipts. Common pagination uses id, size and either page or cursor, returning items and nextCursor. Page mode also returns page/total; list remains the native compatibility alias. Cursor continuation freezes the creation-time upper bound; page navigation sees the current list. Status changes and retention remain live. Native filters and the legacy size limit of 200 are retained; common clients use size 1–100. An accepted output is distinct from center persistence.');
  schemas.UnsV2StreamRunsListReq.not={required:['page','cursor'],properties:{cursor:{minLength:1}}};
  schemas.UnsV2StreamRunsListReq.properties.page.maximum=1000000;
  const runItem={type:'object',additionalProperties:true,required:['id','entryId','status','createdAt','durationMs'],properties:{id:text,entryId:text,status:text,createdAt:{type:'integer',minimum:0},durationMs:{type:'integer',minimum:0},release:{oneOf:[{type:'string'},{type:'integer'}],description:'Edition-native deployment identity; compare as an opaque value. Native states and diagnostics are preserved.'}}};
  schemas.UnsV2StreamRunsListResponse.properties.data=object({items:{type:'array',items:runItem},list:{type:'array',items:runItem},nextCursor:text,page:{type:'integer',minimum:1},size:{type:'integer',minimum:1,maximum:200},total:{type:'integer',minimum:0},checkedAt:{type:'integer',minimum:0}},['items','list','nextCursor','size','checkedAt']);
  add('streamRunGet','streams/runs/get','stream',false,{runId:text},['runId'],'Read a redacted native Stream run receipt.');
  add('sourceDevicesList','sources/devices/list','source',false,{kind:{type:'string',enum:['usb-hid','serial']}},[],'List currently attached physical devices on this Edge without reading input. Returns a fresh snapshot with checkedAt, revision, completeness and existing Source bindings. Serial discovery does not imply a supported serial acquisition driver.');
  add('sourceOpcuaEndpoints','sources/opcua/endpoints','source',false,{endpoint:{type:'string',minLength:1,maxLength:2048}},['endpoint'],'Discover SignAndEncrypt with Basic256Sha256 at the supplied OPC UA address. Does not create a Source or device session, accept certificates or write device data.',{permission:'uns.source.manage',resourceId:3301});
  schemas.UnsV2SourceOpcuaEndpointsResponse.properties.data=object({endpoint:text,securityMode:{type:'string',enum:['SignAndEncrypt']},securityPolicy:{type:'string',enum:['Basic256Sha256']}},['endpoint','securityMode','securityPolicy']);
  add('sourceOpcdaServers','sources/opcda/servers','source',false,{id, endpoint:{type:'string',minLength:1,maxLength:2048},username:{type:'string',minLength:1,maxLength:1024},secret:{...text,writeOnly:true,minLength:1,maxLength:65536},timeoutMs:{type:'integer',minimum:100,maximum:10000,default:5000}},[],'Enumerate OPC DA servers registered on the target Windows host through OPCEnum. Does not create a Source or connect to an OPC DA server.',{permission:'uns.source.manage',resourceId:3301});
  schemas.UnsV2SourceOpcdaServersReq.oneOf=[{required:['id'],not:{anyOf:[{required:['endpoint']},{required:['username']},{required:['secret']}]}},{required:['endpoint','username','secret'],not:{required:['id']}}];
  schemas.UnsV2SourceOpcdaServersResponse.properties.data={type:'object',additionalProperties:false,properties:{servers:{type:'array',items:object({clsid:{type:'string',format:'uuid'},progId:text,userType:text},['clsid'])}},required:['servers']};
  add('sourceOpcdaPointsDiscover','sources/opcda/points/discover','source',false,{...guard,parentResourceRef:{type:'string',minLength:1,maxLength:2048,pattern:'^opcda:'}},['id','expectedRevision','parentResourceRef'],'Browse OPC DA address-space children without persisting them. Pass opcda: for the root or opcda:<itemId> for a branch.',{permission:'uns.source.manage',resourceId:3301});
  schemas.UnsV2SourceOpcdaPointsDiscoverResponse.properties.data={type:'object',additionalProperties:false,properties:{list:{type:'array',items:{type:'object',additionalProperties:true}},total:{type:'integer',minimum:0}},required:['list','total']};
  return ops;
}
export function applySourceHistoryAndStreamSample(source) {
  const string = {type:'string'};
  const integer = {type:'integer'};
  const ref = name => ({$ref:'#/components/schemas/'+name});
  const object = (properties, required=Object.keys(properties)) => ({type:'object',additionalProperties:false,properties,required});
  const envelope = data => object({code:integer,msg:string,requestId:string,data});
  const origin = {type:'string',enum:['create','mutation','backfill_current','unknown']};
  const integrity = {type:'string',enum:['verified','unavailable']};
  source.schemas.UnsV2SourceHistoryReq = object({id:{type:'string',anyOf:[
    {type:'string',pattern:'^[1-9][0-9]*$',maxLength:19},
    {type:'string',format:'uuid',pattern:'^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'},
  ]},
    beforeRevision:{type:'integer',minimum:0},size:{type:'integer',minimum:1,maximum:200,default:20}},['id']);
  source.schemas.UnsV2SourceHistoryResponse = envelope(object({
    sourceID:string,currentRevision:integer,deleted:{type:'integer',enum:[1,2]},total:integer,missingRevisionCount:integer,
    nextBeforeRevision:integer,revisions:{type:'array',items:object({revision:integer,protocol:string,origin,createdTime:integer,integrity})},
  }));
  source.operations.push({
    name:'sourceHistory',handler:'UnsV2SourceHistory',suffix:'/uns/sources/history',
    request:'UnsV2SourceHistoryReq',response:'UnsV2SourceHistoryResponse',resourceId:3300,
    permission:'uns.source',permissionAnyOf:['uns.source','uns.source.manage'],scope:'source:read',minPermission:1,appAllowed:false,
    summary:'读取本机 Source 的持久修订历史',
    description:'只返回脱敏的修订摘要。升级前未记录的修订以缺失数量呈现。删除后的 Source 历史要求当前管理权限。',
    example:{id:'123',size:20},
  });
  source.schemas.UnsV2StreamSampleTestReq = object({
    document:ref('CloudStreamDocument'),entryId:{type:'string',minLength:1,maxLength:64},input:{nullable:true},
  });
  source.schemas.UnsV2StreamSampleTestResponse = envelope(object({
    status:{type:'string',enum:['completed','failed']},errorCode:string,snapshot:{type:'string',pattern:'^[a-f0-9]{64}$'},
    entryId:string,data:{nullable:true},writePreview:{type:'array',items:object({
      topicId:string,collectionId:string,space:string,data:{},stage:{type:'string',enum:['buffered']},
    },['topicId','data','stage'])},logs:{type:'array',items:{type:'object'}},durationMs:integer,
    mode:{type:'string',enum:['isolated-sample']},
  }));
  source.operations.push({
    name:'streamSampleTest',handler:'UnsV2StreamSampleTest',suffix:'/uns/streams/sample/test',
    request:'UnsV2StreamSampleTestReq',response:'UnsV2StreamSampleTestResponse',resourceId:3311,
    resource:'stream',runtime:true,permission:'uns.stream.manage',scope:'stream:manage',minPermission:3,appAllowed:false,
    summary:'在隔离 Worker 中测试 Stream 入口',
    description:'使用冻结的执行清单和样本输入。宿主 I/O 被拒绝，输出仅预览。HTTP 入口可在约束内回复一次。',
    example:{document:{name:'Example',script:{code:'module.exports = api => api.stream.onRequest("sample", data => data);',timeoutMs:1000}},entryId:'sample',input:{}},
  });
}

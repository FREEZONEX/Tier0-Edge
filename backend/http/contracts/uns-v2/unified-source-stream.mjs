import {readFileSync} from 'node:fs';
const read=name=>JSON.parse(readFileSync(new URL(`./shared/${name}`,import.meta.url),'utf8'));
const revisionKeys=new Set(['expectedRevision','expectedSourceRevision','expectedCredentialRevision','configRevision']);
const revisionString={type:'string',pattern:'^(0|[1-9][0-9]*)$',maxLength:19,description:'Exact decimal int64 revision.'};
export function adaptRevision(node){
 if(!node||typeof node!=='object')return;
 for(const [name,value] of Object.entries(node.properties||{})){
  if(revisionKeys.has(name)&&value?.type==='integer'){
   const exact=value.minimum>=1?{...revisionString,pattern:'^[1-9][0-9]*$'}:revisionString;
   node.properties[name]={...(value.description===undefined?{}:{description:value.description}),oneOf:[exact,value]};
  }
 }
 for(const child of Object.values(node))adaptRevision(child);
}
const opcdaOptions={type:'object',additionalProperties:false,required:['clsid'],properties:{clsid:{type:'string',format:'uuid'},itemIds:{type:'array',maxItems:1024,uniqueItems:true,items:{type:'string',minLength:1,maxLength:1024}},writableItemIds:{type:'array',maxItems:1024,uniqueItems:true,items:{type:'string',minLength:1,maxLength:1024}},pollIntervalMs:{type:'integer',minimum:1000,maximum:3600000}}};
const modbusRegistrationPacket={type:'string',maxLength:128,pattern:'^[ -~]*$',description:'Exact printable ASCII packet sent by the gateway on each new TCP connection. Empty disables the handshake.'};
// Enterprise binds custom SQL to a published Stream on connection-only Sources.
export function enterpriseSourceSchema(name,shared) {
 const schema=structuredClone(shared);
 if(name==='ModbusOptions')schema.properties.registrationPacket=modbusRegistrationPacket;
 if(name==='SQLConnection')schema.properties.queryTimeoutMs={type:'integer',minimum:0,maximum:45000,description:'SQL read timeout (ms).'};
 if(name==='FileSourceOptions')schema.properties.connectTimeoutMs={type:'integer',minimum:0,maximum:45000,description:'DNS and TCP connect timeout (ms).'};
 if(name==='MQTTOptions') {schema.properties.publishTopics={type:'array',maxItems:64,uniqueItems:true,items:{type:'string',maxLength:1024}};schema.properties.deviceIdentity={type:'boolean'};schema.properties.payloadFormat={type:'string',enum:['json','sparkplug-b']};}
 if(name==='SourceDefinition'||name==='NativeSourceDocument'){
 const doc=schema;
 const industrial=JSON.parse(readFileSync(new URL('../../../internal/industrialread/protocols.json',import.meta.url),'utf8'));
 const kafka=JSON.parse(readFileSync(new URL('../../../internal/kafkaread/options.schema.json',import.meta.url),'utf8'));
 doc.properties.kafka=kafka;doc.properties.industrial={type:'object'};
 doc.properties.opcda=structuredClone(opcdaOptions);
 doc.properties.camera={type:'object',additionalProperties:false,required:['maxFps','maxWidth','jpegQuality','sampling'],properties:{
  maxFps:{type:'number',minimum:0.01,maximum:5},maxWidth:{type:'integer',minimum:64,maximum:4096},jpegQuality:{type:'integer',minimum:1,maximum:100},
  sampling:{type:'object',additionalProperties:false,required:['mode'],properties:{mode:{const:'fixed'}}}
 }};
 doc.allOf.push({if:{required:['protocol'],properties:{protocol:{const:'rtsp'}}},then:{required:['camera'],properties:{endpoint:{pattern:'^rtsp://'},role:{const:'client'}}},else:{not:{required:['camera']}}});
 doc.allOf.push({if:{required:['protocol'],properties:{protocol:{const:'opcda'}}},then:{required:['opcda'],properties:{endpoint:{pattern:'^opcda://'},role:{const:'client'}}},else:{not:{required:['opcda']}}});
 doc.properties.tcp={type:'object',additionalProperties:false,required:['framing','maxFrameBytes'],properties:{framing:{type:'string',enum:['chunk','delimiter','fixed']},delimiterHex:{type:'string',maxLength:128,pattern:'^([0-9a-fA-F]{2})*$'},includeDelimiter:{type:'boolean'},fixedSize:{type:'integer',minimum:1,maximum:65536},maxFrameBytes:{type:'integer',minimum:1,maximum:65536},idleTimeoutMs:{type:'integer',anyOf:[{const:0},{minimum:1000,maximum:3600000}]}}};
 doc.allOf.push({if:{required:['protocol'],properties:{protocol:{const:'tcp'}}},then:{required:['tcp'],properties:{endpoint:{pattern:'^tcp://'}}},else:{not:{required:['tcp']}}});
 const compatibilityKey='enterpriseIndustrialLegacy';
 doc.properties.extensions.properties[compatibilityKey]={
  type:'object',additionalProperties:false,required:['options','endpoint'],
  properties:{options:{type:'object'},endpoint:{type:'string'}},
  description:'Round-trip only. Preserves native typed point encodings, poll defaults, and installed resource identities while exposing canonical connection fields. Migrate the points before importing into targets without this extension.'
 };
 const compatibility={required:['extensions'],properties:{extensions:{required:[compatibilityKey]}}};
 doc.properties.protocol.enum=[...new Set([...doc.properties.protocol.enum,'kafka','tcp','rtsp','opcda',...industrial.map(s=>s.protocol)])];
 doc.properties.snmp={type:'object',additionalProperties:false,required:['authProtocol'],properties:{
  authProtocol:{type:'string',enum:['sha256','sha1']},pollIntervalMs:{type:'integer',minimum:100,maximum:3600000},
  points:{type:'array',maxItems:256,items:{type:'object',additionalProperties:false,required:['id','oid'],properties:{
   id:{type:'string',minLength:1},oid:{type:'string',minLength:3,maxLength:1408},unit:{type:'string'},writeType:{type:'string',enum:['integer','gauge','octet-string']}
  }}}
 }};
 doc.properties.s7={type:'object',additionalProperties:false,required:['rack','slot'],properties:{
  rack:{type:'integer',minimum:0,maximum:7},slot:{type:'integer',minimum:0,maximum:31},
  pollIntervalMs:{type:'integer',minimum:0,maximum:3600000},
  points:{type:'array',items:{type:'object',additionalProperties:false,required:['id','area','start','size','dataType'],properties:{
   id:{type:'string',minLength:1},area:{type:'string',enum:['db','merker','input','output']},
   dbNumber:{type:'integer',minimum:0,maximum:65535},start:{type:'integer',minimum:0,maximum:65535},size:{type:'integer',minimum:1,maximum:2048},
   dataType:{type:'string',enum:['bool','byte','int16','uint16','int32','uint32','float32','float64','string']},
   writable:{type:'boolean'},unit:{type:'string'}
  }}}
 }};
 doc.properties.knx={type:'object',additionalProperties:false,properties:{
  individualAddress:{type:'string',maxLength:15},pollIntervalMs:{type:'integer',minimum:0,maximum:3600000},
  points:{type:'array',items:{type:'object',additionalProperties:false,required:['id','groupAddress','dpt'],properties:{
   id:{type:'string',minLength:1},groupAddress:{type:'string',minLength:1},dpt:{type:'string',minLength:1},
   writable:{type:'boolean'},unit:{type:'string'}
  }}}
 }};
 doc.allOf.push({if:{required:['protocol'],properties:{protocol:{const:'kafka'}}},then:{required:['kafka'],properties:{endpoint:{pattern:'^kafkas?://'},role:{const:'client'}}},else:{not:{required:['kafka']}}});
 for (const item of industrial) {
  const configured={required:['industrial'],properties:{industrial:item.schema}};
  const rule={if:{required:['protocol'],properties:{protocol:{const:item.protocol}}},then:configured};
  const legacy={'s7':'s7','snmp':'snmp','knxnet-ip':'knx'}[item.protocol];
  if(legacy){
   rule.then={oneOf:[
    {...configured,not:{anyOf:[{required:[legacy]},compatibility]}},
    {required:[legacy],not:{required:['industrial']}},
    {allOf:[compatibility,{required:['industrial'],not:{required:[legacy]}}]},
   ],properties:{role:{const:'client'}}};
   rule.else={not:{required:[legacy]}};
  }else configured.properties.role={const:'client'};
  doc.allOf.push(rule);
 }

 }

 if(name==='SourceDefinition'||name==='NativeSourceDocument'){
  schema.properties.fieldbusTimeoutMs={type:'integer',minimum:0,maximum:10000,description:'Native fieldbus device timeout (ms).'};
  schema.properties.connectionCheckTimeoutMs={type:'integer',anyOf:[{const:0},{minimum:100,maximum:10000}],description:'Connection check limit (ms).'};
 }
 if(name==='MQTTOptions'){
  schema.properties.keepAliveSeconds={type:'integer',minimum:0,maximum:65535,description:'Keepalive (seconds). Zero disables it.'};
  schema.properties.asyncPublish={type:'boolean',description:'Enable bounded, non-durable asynchronous MQTT QoS 0 publication for client Sources. The receipt distinguishes locally accepted messages from buffer-full drops; neither confirms delivery.'};
 }
 if(name==='HTTPConnection')schema.properties.responseHeaderTimeoutMs={type:'integer',minimum:0,maximum:45000,description:'Response header timeout (ms).'};
 if(name==='OPCUAOptions'){
  const uint32={type:'integer',minimum:0,maximum:4294967295};
  schema.properties.requestTimeoutMs={...uint32,description:'Client UA service request timeout in milliseconds. Zero or absent uses the 6000 ms default.'};
  schema.properties.sessionTimeoutMs={...uint32,description:'Requested client session inactivity timeout in milliseconds. Zero or absent requests 600000 ms. The server may revise the timeout.'};
  schema.properties.readBatchSize={...uint32,description:'Preferred maximum points per client Read. Zero or absent uses the server limit, or 32 if unavailable. The advertised server limit is always respected.'};
 }
 if(name==='SourceDefinition' || name==='NativeSourceDocument'){
  schema.description='Unified Source connection. Choose the matching protocol object. Query the target protocol catalog for installed execution, TLS and state capabilities.';
 }
 if(['StreamSourceAlias','StreamSourceTarget','StreamSourceBinding'].includes(name))adaptRevision(schema);
 if(name!=='SQLConnection')return schema;
 const sql=schema;
 sql.properties.insertTargets={type:'object',maxProperties:64,additionalProperties:{type:'object',required:['table','columns'],additionalProperties:false,properties:{table:{type:'string',maxLength:127},columns:{type:'array',minItems:1,maxItems:64,uniqueItems:true,items:{type:'string',maxLength:63}}}}};
 const insert=sql.properties.insertTargets.additionalProperties;
 const {columns,table}=insert.properties;
 sql.properties.updateTargets={type:'object',maxProperties:64,additionalProperties:{...insert,required:['table','columns','keys'],properties:{table,columns,keys:columns}}};
 sql.properties.procedures={type:'object',maxProperties:64,additionalProperties:{...insert,required:['procedure','parameters'],properties:{procedure:table,parameters:{...columns,minItems:0}}}};
 delete sql.oneOf;
 sql.not={required:['query','queries']};
 sql.description='Database connection. ODBC uses odbc://DSN with separate read and write Sources. Declare updates and procedures only for ODBC. A connection-only Source uses Stream acquisition.queries for SQL reads.';
 sql.properties.queries.description='Optional Source-owned named queries. A Stream may declare its own queries only when the Source has no preset or named queries.';
 return sql;
}
export function applyUnifiedSourceStream(source){
 // Retire metadata-era Source writes and the duplicate credential envelope.
 // Dedicated lifecycle operations retain impact, snapshot and permission guards.
 source.operations=source.operations.filter(op=>!['sourceArchive','sourceRestore','sourceCredentialsSave'].includes(op.name));
 const shared=read('source-stream-shared.json'), effective=read('source-stream-effective.json');
 for(const [name,schema] of Object.entries(shared.schemas))source.schemas[name]=enterpriseSourceSchema(name,schema);
 source.schemas.NativeSourceDocument=structuredClone(source.schemas.SourceDefinition);
 source.schemas.RuntimeStreamDefinition=structuredClone(shared.schemas.StreamDefinition);
 // Only common lifecycle requests are imported. Native response observations
 // retain their real target-specific fields; importing schemas never adds a driver.
 for(const operation of source.operations){
  const common=effective.operations.find(item=>item.name===operation.name);
  if(!common)continue;
  operation.request=common.request;
  operation.example=structuredClone(common.example||{});
  if(operation.name.startsWith('sourceNative'))operation.mcp=true;
  const visit=name=>{
   if(shared.schemas[name])return;
   const schema=effective.schemas[name];if(!schema)throw Error(`Missing common request schema ${name}`);
   source.schemas[name]=structuredClone(schema);
   const walk=value=>{if(!value||typeof value!=='object')return;if(value.$ref){const dependency=value.$ref.split('/').at(-1);if(!source.schemas[dependency]||effective.schemas[dependency]){if(!visited.has(dependency)){visited.add(dependency);visit(dependency);}}}for(const child of Object.values(value))walk(child);};
   walk(schema);
  };
  const visited=new Set([common.request]);visit(common.request);
  if(operation.name==='sourceProbe'){operation.response=common.response;visit(common.response);}
 }
 const patch=source.schemas.SourceDefinitionPatch.properties;
 patch.opcda=structuredClone(opcdaOptions);
 patch.camera=structuredClone(source.schemas.SourceDefinition.properties.camera);
 patch.protocol.enum=[...new Set([...patch.protocol.enum,'opcda','rtsp'])];
 patch.modbus={anyOf:[patch.modbus,{type:'object',additionalProperties:false,required:['registrationPacket'],properties:{registrationPacket:modbusRegistrationPacket}}]};
 for(const key of ['fieldbusTimeoutMs','connectionCheckTimeoutMs']){const {description,...range}=source.schemas.SourceDefinition.properties[key];patch[key]=range;}
 source.schemas.SourceCheckResult=structuredClone(effective.schemas.SourceCheckResult);
 const runtime=source.schemas.UnsV2SourceRuntimeGetResponse?.properties?.data?.properties?.state;
 if(runtime?.properties)Object.assign(runtime.properties,{connectionCheck:{$ref:'#/components/schemas/SourceCheckResult'},dataCheck:{$ref:'#/components/schemas/SourceCheckResult'}});
 for(const name of ['NativeSourceView','CloudSourceDocumentView','CloudSourceDocumentSummary'])if(source.schemas[name]?.properties)Object.assign(source.schemas[name].properties,{connectionCheck:{$ref:'#/components/schemas/SourceCheckResult'},dataCheck:{$ref:'#/components/schemas/SourceCheckResult'}});
 const id={type:'string',pattern:'^[1-9][0-9]*$',maxLength:19};
 const count={type:'integer',minimum:0};
 const counts=['batchNumber','total','requested','returned','good','bad','uncertain','unknown','unattempted','completedGood','durationMs','cycleDurationMs','observedAt'];
 source.schemas.OpcuaReadBatch={type:'object',properties:{
  ...Object.fromEntries(counts.map(key=>[key,count])),method:{type:'string',enum:['poll']},
  statusCode:{type:'string'},responseHeaderObserved:{type:'boolean'},
 },required:['method',...counts]};
 const observation={type:'object',properties:{
  sourceId:id,configRevision:count,entryId:{type:'string'},method:{type:'string',enum:['poll','subscribe']},scope:{type:'string',enum:['stream','shared']},stage:{type:'string',enum:['read','watch']},observedAt:count,
  code:{type:'string'},message:{type:'string'},readBatch:{$ref:'#/components/schemas/OpcuaReadBatch'},
 },required:['sourceId','configRevision','method','scope','stage','observedAt']};
 source.schemas.OpcuaAcquisitionObservation=observation;
 const observed={$ref:'#/components/schemas/OpcuaAcquisitionObservation'};
 source.schemas.OpcuaAcquisition={type:'object',properties:{
  streamId:id,versionId:id,entryId:{type:'string'},sourceId:id,configRevision:count,latest:observed,lastFailure:observed,batches:{type:'array',items:observed},
 },required:['streamId','versionId','entryId','sourceId','configRevision']};
 source.schemas.UnsV2StreamObservationGetResponse.properties.data.properties.opcuaAcquisition={type:'array',items:{$ref:'#/components/schemas/OpcuaAcquisition'}};
 for(const op of source.operations){
  if(op.runtime&&['source','stream'].includes(op.resource))adaptRevision(source.schemas[op.request]);
 }
 for(const name of ['StreamSourceAlias','StreamSourceTarget','StreamSourceBinding'])adaptRevision(source.schemas[name]);
 for(const name of ['NativeSourceView','CloudSourceDocumentView','CloudSourceDocumentSummary','CloudStreamProgramSummary','CloudStreamProgramView']){
  const fields=source.schemas[name]?.properties;
  for(const name of ['revision','configRevision','sourceRevision']){
   if(fields?.[name]?.type==='integer')fields[name]=revisionString;
  }
 }
 source.cloudContractRevision+='+unified-source-stream/1';
}

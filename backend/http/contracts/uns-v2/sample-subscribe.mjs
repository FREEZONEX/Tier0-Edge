const object = (properties, required = []) => ({type:'object', additionalProperties:false, properties, ...(required.length ? {required} : {})});
const text = {type:'string', minLength:1, maxLength:128};
const records = {type:'array', minItems:1, maxItems:200, uniqueItems:true, items:text};
const reference = name => ({$ref:'#/components/schemas/'+name});

export function applySampleSubscriptions(source) {
  const {schemas} = source;
  schemas.UnsV2SampleSubscriptionCreateReq = object({});
  schemas.UnsV2SampleSubscriptionIDReq = object({subscriptionId:text}, ['subscriptionId']);
  schemas.UnsV2SampleSubscriptionUpdateReq = object({subscriptionId:text, collectionId:text, recordIds:records, expectedVersion:{type:'integer', minimum:1}}, ['subscriptionId','collectionId','recordIds','expectedVersion']);
  schemas.UnsV2SampleSubscribeReq = {...object({subscriptionId:text, collectionId:text, recordIds:records, includeSnapshot:{type:'boolean', default:true}, freshnessMs:{type:'integer', minimum:1, maximum:86400000, description:'Optional freshness window measured from receivedAt; without it freshness is unknown.'}}), oneOf:[{required:['subscriptionId'], not:{anyOf:[{required:['collectionId']},{required:['recordIds']}]}},{required:['collectionId','recordIds'], not:{required:['subscriptionId']}}]};
  schemas.UnsV2SampleSubscriptionDefinition = object({subscriptionId:text, collectionId:{type:'string'}, recordIds:{type:'array', maxItems:200, uniqueItems:true, items:text}, version:{type:'integer', minimum:1}, expiresAt:{type:'string', format:'date-time'}}, ['subscriptionId','recordIds','version','expiresAt']);
  schemas.UnsV2SampleSubscriptionResponse = object({code:{type:'integer'}, msg:{type:'string'}, requestId:{type:'string'}, data:reference('UnsV2SampleSubscriptionDefinition')}, ['code','msg','requestId','data']);
  schemas.UnsV2SampleSubscriptionDeleteResponse = object({code:{type:'integer'}, msg:{type:'string'}, requestId:{type:'string'}, data:object({deleted:{type:'boolean'}}, ['deleted'])}, ['code','msg','requestId','data']);
  schemas.UnsV2SampleSubscribeResponse = {type:'string', description:'SSE change and snapshot frames carry Sample freshness (fresh, stale or unknown), time and quality. Reset frames include reason and retryable. No frame promises replay; a disconnected client may miss Samples.'};
  const common = {resource:'sample', resourceId:212, permission:'uns.read', appAllowed:true, mcp:true};
  const operations = [
    ['sampleSubscriptionCreate','UnsV2SampleSubscriptionCreate','UnsV2SampleSubscriptionCreateReq','UnsV2SampleSubscriptionResponse','/uns/sample-subscriptions','Create a temporary Sample subscription'],
    ['sampleSubscriptionGet','UnsV2SampleSubscriptionGet','UnsV2SampleSubscriptionIDReq','UnsV2SampleSubscriptionResponse','/uns/sample-subscriptions:get','Read an authorized Sample subscription'],
    ['sampleSubscriptionRegister','UnsV2SampleSubscriptionRegister','UnsV2SampleSubscriptionUpdateReq','UnsV2SampleSubscriptionResponse','/uns/sample-subscriptions:register','Add authorized Record IDs to a Sample subscription'],
    ['sampleSubscriptionUnregister','UnsV2SampleSubscriptionUnregister','UnsV2SampleSubscriptionUpdateReq','UnsV2SampleSubscriptionResponse','/uns/sample-subscriptions:unregister','Remove Record IDs from a Sample subscription'],
    ['sampleSubscriptionDelete','UnsV2SampleSubscriptionDelete','UnsV2SampleSubscriptionIDReq','UnsV2SampleSubscriptionDeleteResponse','/uns/sample-subscriptions:delete','Delete a Sample subscription'],
  ];
  for (const [name,handler,request,response,suffix,summary] of operations) source.operations.push({...common,name,handler,request,response,suffix,summary});
  source.operations.push({...common, mcp:false, name:'sampleSubscribe',handler:'UnsV2SampleSubscribe',request:'UnsV2SampleSubscribeReq',response:'UnsV2SampleSubscribeResponse',suffix:'/uns/samples:subscribe',method:'GET',transport:'sse',summary:'Subscribe to live Sample values using a temporary subscription'});
  source.cloudContractRevision += '+sample-subscribe/1';
}

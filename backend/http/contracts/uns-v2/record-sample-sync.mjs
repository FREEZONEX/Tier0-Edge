const object = (properties, required = []) => ({type:'object', additionalProperties:false, properties, required});
const envelope = data => object({code:{type:'integer'},msg:{type:'string'},requestId:{type:'string'},data},['code','msg','requestId','data']);
export function applyRecordSampleSync(source) {
  const s = source.schemas;
  s.UnsV2PipelineStage.oneOf.push({
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "$unionWith": {
      "type": "object",
      "additionalProperties": false,
      "properties": {
        "collectionId": {
          "type": "string",
          "minLength": 1,
          "maxLength": 128
        },
        "pipeline": {
          "type": "array",
          "maxItems": 32,
          "items": {
            "$ref": "#/components/schemas/UnsV2PipelineStage"
          }
        }
      },
      "required": [
        "collectionId"
      ],
      "description": "把目标集合的 records 子管线结果追加到当前结果，保留重复项，语义为 PostgreSQL UNION ALL。后续 $group 可去重，$sort/$skip/$limit/$count 作用于完整合并结果。每个目标集合独立校验既有读取权限，分支共用当前只读快照、每个分支 32 阶段、合计 64 阶段、4 层嵌套和查询/响应预算。同名字段须为兼容类型；可先投影转换。目标仅支持 records，不接受 kind/recordId，不提供 MongoDB 的完整兼容承诺。"
    }
  },
  "required": [
    "$unionWith"
  ]
});
  s.UnsV2DataFilter['x-tier0-query-limits']={maxDepth:8,maxFilterNodes:128,maxNodes:512,maxLogicalItems:64,maxInItems:0};
  for(const op of ['$and','$or','$nor']) Object.assign(s.UnsV2DataFilter.properties[op],{minItems:1,maxItems:64});
  for(const name of ['CloudRecordPage','CloudPipelinePage','CloudAggregatePage','CloudDataPage']) {
    if(s[name]?.properties) s[name].properties.total=object({count:{type:'integer'},capped:{type:'boolean'}},['count','capped']);
  }
  Object.assign(s.Fault.properties,{
    execution:{type:'string',enum:['notStarted','rolledBack','committed','unknown']},
    retry:object({safe:{type:'boolean'},afterMs:{type:'integer',minimum:0}},['safe','afterMs'])
  });
  const total = object({max:{type:'integer',minimum:1,maximum:100000,default:10000}});
  for (const name of ['UnsV2RecordFindReq','UnsV2RecordAggregatePipelineReq']) s[name].properties.count = total;
  const find = s.UnsV2RecordFindReq;
  const write = s.UnsV2RecordUpdateOneReq.properties;
  s.UnsV2SampleDeleteExactReq = object({
    collectionId:find.properties.collectionId,
    samples:{type:'array',minItems:1,maxItems:200,items:object({
      recordId:find.properties.collectionId,id:{type:'string',minLength:1,maxLength:128,description:'可选。读取返回的 Sample id；与 time 不对应时该项计入 missingCount。'},time:{type:'integer',minimum:1,maximum:253402300799999}
    },['recordId','time'])},
    dryRun:{type:'boolean',default:false},idempotencyKey:write.idempotencyKey
  },['collectionId','samples']);
  s.UnsV2SampleDeleteExactResponse = envelope(object({deletedCount:{type:'integer'},missingCount:{type:'integer'},dryRun:{type:'boolean'}},['deletedCount','missingCount','dryRun']));
  s.UnsV2RecordUpdateManyAtomicReq = object(Object.fromEntries(['collectionId','filter','update','arrayFilters','idempotencyKey','dryRun'].map(k=>[k,write[k]])),['collectionId','filter','update']);
  s.UnsV2RecordUpdateManyAtomicResponse = envelope(object({matchedCount:{type:'integer'},modifiedCount:{type:'integer'},transactionTime:{type:'integer'},replayed:{type:'boolean'},dryRun:{type:'boolean'}},['matchedCount','modifiedCount','transactionTime','replayed','dryRun']));
  for (const [name,resource,suffix,action,permission,resourceId] of [
    ['sampleDeleteExact','sample','/uns/collections/:collectionId/samples:deleteExact','sample.deleteExact','uns.delete',215],
    ['recordUpdateManyAtomic','record','/uns/records:updateManyAtomic','updateManyAtomic','uns.write',214]
  ]) {
    const handler = 'UnsV2'+name[0].toUpperCase()+name.slice(1);
    source.operations.push({name,handler,request:handler+'Req',response:handler+'Response',resource,suffix,novaAction:action,permission,resourceId,
      mutation:resource+'.'+(resource==='sample'?'delete':'update'),appAllowed:resource==='record',...(resource==='sample'?{pathParams:['collectionId'],destructive:true}:{}),
      summary:resource==='sample'?'Delete explicit Sample identities atomically':'Update all matching Records in one serializable transaction'});
  }
  for (const name of ['UnsV2FieldPredicate','UnsV2FieldComparisons']) {
    for (const op of ['$contains','$like','$ilike']) s[name].properties[op]={type:'string',minLength:op==='$contains'?1:0,maxLength:op==='$contains'?256:4096};
  }
  s.UnsV2RecordTransactionReq.properties.items.maxItems=50000;
  for (const name of ['UnsV2RecordFindResponse','UnsV2RecordAggregatePipelineResponse']) {
    const data=s[name]?.properties?.data;
    if(data?.properties) data.properties.total=object({count:{type:'integer'},capped:{type:'boolean'}},['count','capped']);
  }
  source.cloudContractRevision += '+record-sample-sync/2';
}

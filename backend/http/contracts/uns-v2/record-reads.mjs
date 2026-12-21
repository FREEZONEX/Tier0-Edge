const object=(properties,required=[])=>({type:'object',additionalProperties:false,properties,required});
const ref=name=>({$ref:'#/components/schemas/'+name});
export function applyRecordReads(source){
 const {schemas}=source;
 const queryID={type:'string',minLength:1,maxLength:64,pattern:'^[A-Za-z0-9_.-]{1,64}$'};
 const models={find:'UnsV2RecordFindReq',get:'UnsV2RecordGetReq',count:'UnsV2RecordCountReq',distinct:'UnsV2RecordDistinctReq',aggregate:'UnsV2RecordAggregatePipelineReq'};
 const variants=Object.entries(models).map(([op,name])=>{
  const model=structuredClone(schemas[name]);
  model.properties={...model.properties,id:queryID,op:{type:'string',enum:[op]}};
  model.required=[...new Set([...(model.required||[]),'id','op'])];
  return model;
 });
 const scope=object({idsFrom:queryID,requireEmpty:queryID,minIds:{type:'integer',minimum:1,maximum:200},maxIds:{type:'integer',minimum:1,maximum:200}},['idsFrom','requireEmpty','minIds','maxIds']);
 scope.description='可选。前两项为 find 探针，随后为聚合。idsFrom 返回完整 ID 页，requireEmpty 验证另一有界条件为空。后续聚合可在 $match 的字段 $in 中使用 ["$batch.recordIds"]。探针未确认时只跳过依赖项。';
 schemas.UnsV2RecordQueryBatchReq=object({queries:{type:'array',minItems:1,items:{oneOf:variants}},scope},['queries']);
 schemas.UnsV2RecordQueryBatchResponse=object({code:{type:'integer'},msg:{type:'string'},requestId:{type:'string'},data:object({results:{type:'object',additionalProperties:{oneOf:[object({ok:{type:'boolean',enum:[true]},data:{type:'object',additionalProperties:true}},['ok','data']),object({ok:{type:'boolean',enum:[false]},error:ref('Fault')},['ok','error'])]}}},['results'])},['code','msg','requestId','data']);
 source.operations.push({name:'recordQueryBatch',handler:'UnsV2RecordQueryBatch',request:'UnsV2RecordQueryBatchReq',response:'UnsV2RecordQueryBatchResponse',suffix:'/uns/records:queryBatch',resource:'record',resourceId:212,permission:'uns.read',appAllowed:true,summary:'批量查询业务记录',description:'find/count/distinct/aggregate/get 共用本地只读快照与 15 秒执行预算。普通子项错误独立返回。单项响应超过 8 MiB 或执行超时导致整批失败。远端 center 集合不参与本地快照。',example:{queries:[{id:'machines',op:'find',collectionId:'machines',limit:20}]}});
 source.cloudContractRevision+='+record-query-batch/1+record-batch-scope/1';
}

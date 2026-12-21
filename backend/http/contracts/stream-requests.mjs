import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';

// Shared by route generation and the merged public documentation. DTO fields
// come from stream-requests.api; documentation never registers runtime routes.
export const streamRequestOperations = [
  ['Discover', '/discover', 'StreamRequestDiscoverReq', 'StreamRequestDiscoverResp', 'view'],
  ['Describe', '/:requestCode/describe', 'StreamRequestDescribeReq', 'PublicStreamRequest', 'view'],
  ['Invoke', '/:requestCode/invoke', 'StreamRequestInvokeReq', 'StreamRequestInvokeResp', 'invoke'],
];

export function streamRequestOpenAPI() {
  const schemas = {};
  const source = readFileSync(new URL('./stream-requests.api', import.meta.url), 'utf8').replaceAll('\r\n', '\n');
  const ref = name => ({$ref: '#/components/schemas/' + name});
  const shape = type => {
    if (type.startsWith('[]')) return {type:'array',items:shape(type.slice(2))};
    if (type === 'map[string]interface{}') return {type:'object',additionalProperties:true};
    if (type === 'interface{}') return {nullable:true};
    if (type === 'int64') return {type:'integer',format:'int64'};
    if (type === 'bool') return {type:'boolean'};
    if (type === 'string') return {type:'string'};
    return ref(type);
  };
  for (const [, name, block] of source.matchAll(/^type (\w+) \{\n([\s\S]*?)^\}/gm)) {
    const properties = {}, required = [];
    for (const line of block.trim().split('\n')) {
      const match = line.trim().match(/^\w+\s+(\S+)\s+`(json|path):"([^",]+)([^"`]*)"`$/);
      assert.ok(match, `Unsupported Stream Request DTO field: ${line}`);
      const [, type, location, field, options] = match;
      if (location === 'path') continue;
      properties[field] = shape(type);
      if (!options.includes('optional')) required.push(field);
    }
    schemas[name] = {type:'object',additionalProperties:false,properties,...(required.length ? {required} : {})};
  }
  assert.equal(Object.keys(schemas).length, 6);
  const identity = {type:'string',minLength:1,maxLength:128,pattern:'^[a-z][a-z0-9]*(?:[._-][a-z0-9]+)*$'};
  Object.assign(schemas.StreamRequestDiscoverReq.properties, {
    page:{type:'integer',format:'int64',minimum:0,maximum:100000,default:1,description:'省略或 0 使用第 1 页。'},
    size:{type:'integer',format:'int64',minimum:0,maximum:200,default:20,description:'省略或 0 使用 20。'},
    search:{type:'string',description:'最多 256 个 UTF-8 字节。'},
  });
  Object.assign(schemas.PublicStreamRequest.properties, {
    code:identity,
    sideEffect:{type:'string',enum:['read','write']},
    idempotency:{type:'string',enum:['none','optional','required']},
    timeoutMs:{type:'integer',format:'int64',minimum:1,maximum:30000},
    status:{type:'string',enum:['active']},
  });
  schemas.StreamRequestInvokeReq.properties.input.description = '必填，任意 JSON 值须符合合同 inputSchema；无业务输入传 null。';
  schemas.StreamRequestInvokeReq.properties.idempotencyKey.description = '最多 128 个 UTF-8 字节，无首尾空白。write/required 合同必须提供非空持久键；重放保留同一键与输入。';
  schemas.StreamRequestInvokeResp.properties.result.description = '符合合同 outputSchema 的业务结果，可为 null。';
  schemas.StreamRequestInvokeResp.properties.status = {type:'string',enum:['succeeded']};
  schemas.StreamRequestError = {type:'object',additionalProperties:false,required:['errorCode','message'],properties:{errorCode:{type:'string'},message:{type:'string'}}};
  const errors = [
    [400,'STREAM_REQUEST_INVALID_INPUT','invalid stream request input'],
    [401,'INVALID_CREDENTIAL','invalid credential'],
    [403,'STREAM_REQUEST_FORBIDDEN','stream request access forbidden'],
    [404,'STREAM_REQUEST_NOT_FOUND','stream request not found'],
    [409,'STREAM_REQUEST_INACTIVE','stream request is inactive'],
    [409,'IDEMPOTENCY_CONFLICT','idempotency key conflicts with a previous request'],
    [422,'STREAM_REQUEST_OUTPUT_INVALID','stream request output does not match contract'],
    [429,'STREAM_REQUEST_RATE_LIMITED','stream request rate limit exceeded'],
    [500,'STREAM_REQUEST_INTERNAL_ERROR','internal stream request error'],
    [502,'SOURCE_PROTOCOL_ERROR','source protocol failed'],
    [503,'STREAM_REQUEST_UNAVAILABLE','stream request unavailable'],
    [504,'STREAM_REQUEST_RESULT_UNKNOWN','stream request result is unknown'],
  ];
  const responses = {};
  for (const [status,errorCode,message] of errors) {
    const response = responses[status] ||= {description:'',content:{'application/json':{schema:ref('StreamRequestError'),examples:{}}}};
    response.description += (response.description ? ' / ' : '') + errorCode;
    response.content['application/json'].examples[errorCode] = {value:{errorCode,message}};
  }
  const tag = {name:'Stream 请求',description:'以公开 Request code 发现合同并同步调用；发现权限与调用权限独立。App 还须当前 Stream policy 及冻结合同版本授权，不授予 Source/Stream 管理权限。'};
  const descriptions = {
    Discover:'需要 stream.requests.read 或 stream.requests.manage。只返回当前可见的活动 request 合同，先按 App 授权过滤再分页和计数；返回平铺的 {total,list}。',
    Describe:'需要 stream.requests.read 或 stream.requests.manage。requestCode 仅在 URL 路径；Body 传 {}。返回活动公开合同本身，不含内部 Stream 绑定。',
    Invoke:'需要 stream.requests.invoke，write 合同另需 stream.requests.write；无需发现权限。requestCode 仅在 URL 路径。input 必填，无业务输入传 null；遵循合同幂等策略。成功平铺返回，status 仅 succeeded。HTTP 504 / STREAM_REQUEST_RESULT_UNKNOWN 表示结果未知，不能视为执行失败或自动更换幂等键重试。',
  };
  const paths = Object.fromEntries(streamRequestOperations.map(([name,path,request,response]) => [
    '/stream-requests' + path.replace('/:requestCode','/{requestCode}'),
    {post:{operationId:'StreamRequest'+name,tags:[tag.name],summary:{Discover:'发现 Stream 请求',Describe:'读取 Stream 请求合同',Invoke:'调用 Stream 请求'}[name],
      description:descriptions[name]+' Content-Type: application/json；Body 为合法 UTF-8 单个对象，最多 1 MiB；不接受未知/重复字段或 Query 参数。错误平铺为 {errorCode,message}。',
      ...(name === 'Discover' ? {} : {parameters:[{name:'requestCode',in:'path',required:true,schema:identity}]}),
      requestBody:{required:true,content:{'application/json':{schema:ref(request),example:name === 'Invoke' ? {input:null,idempotencyKey:'example-persistent-intent'} : {}}}},
      responses:{200:{description:'平铺的公开结果，不使用 code/msg/requestId/data 信封。',content:{'application/json':{schema:ref(response)}}},...structuredClone(responses)},
    }},
  ]));
  return {tags:[tag],paths,schemas};
}

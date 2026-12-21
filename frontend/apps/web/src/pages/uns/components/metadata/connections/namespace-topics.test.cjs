const {test}=require('node:test');
const assert=require('node:assert/strict');
const {EventEmitter}=require('node:events');
const {readFileSync}=require('node:fs');
const {join}=require('node:path');
const {stripTypeScriptTypes}=require('node:module');
const load=async file=>import('data:text/javascript;base64,'+Buffer.from(stripTypeScriptTypes(readFileSync(file,'utf8'))).toString('base64'));
const subscriptions=load(join(__dirname,'namespace-topic-subscription.ts'));
const trees=load(join(__dirname,'topic-tree.ts'));
const json=load(join(__dirname,'../../../../../utils/json-tokens.ts'));
const wait=()=>new Promise(resolve=>setTimeout(resolve,280));
class Client extends EventEmitter {
 connected=true; ended=false; reject=false;
 subscribe(filters,options,callback){callback(null,filters.map(topic=>({topic,qos:this.reject?128:0})));}
 end(){this.ended=true;}
}
const prefix='$tier0/source/42/ref/';
test('observes only granted Source filters and limits per-topic history and payload size',async()=>{
 const {observeNamespaceTopics}=await subscriptions;const client=new Client();let snapshot;
 const stop=observeNamespaceTopics(async()=>({client,sources:[{sourceID:'42',prefix,filters:[prefix+'plant/#']}],partial:false}),data=>snapshot=data);
 await new Promise(setImmediate);
 client.emit('message','$tier0/source/43/ref/plant/value',Buffer.from('foreign'));
 client.emit('message',prefix+'other/value',Buffer.from('ungranted'));
 for(let i=0;i<8;i++)client.emit('message',prefix+'plant/value',Buffer.from(String(i)));
 client.emit('message',prefix+'plant/json',Buffer.from('温'.repeat(2000)));
 await wait();assert.equal(snapshot.status,'live');assert.equal(snapshot.topics.size,2);assert.equal(snapshot.topics.get('plant/value').length,5);assert.equal(snapshot.topics.get('plant/value')[0].payload,'7');
 assert.equal(snapshot.topics.get('plant/json')[0].truncated,true);assert.ok(!snapshot.topics.get('plant/json')[0].payload.includes('\ufffd'));
 stop();assert.equal(client.ended,true);
});
test('rejects failed subscriptions and closes sessions resolved after cleanup',async()=>{
 const {observeNamespaceTopics}=await subscriptions;const client=new Client();client.reject=true;let snapshot;
 const stop=observeNamespaceTopics(async()=>({client,sources:[{sourceID:'42',prefix,filters:[prefix+'#']}],partial:false}),data=>snapshot=data);
 await new Promise(setImmediate);assert.equal(snapshot.status,'unavailable');assert.equal(client.ended,true);stop();
 let resolve;const pending=new Promise(r=>resolve=r), late=new Client();const stopPending=observeNamespaceTopics(()=>pending,()=>{});stopPending();resolve({client:late,sources:[],partial:false});await new Promise(setImmediate);assert.equal(late.ended,true);
});
test('maps hidden activity to collapsed branches and search reveals matching topic paths',async()=>{
 const {visibleTopics}=await trees;const topics=new Map([['plant/line/value',[]],['plant/line',[]],['plant/other/value',[]]]);
 let result=visibleTopics(topics,new Set(),'');assert.deepEqual(result.rows.map(r=>r.node.path),['plant']);assert.equal(result.activityTargets.get('plant/line/value'),'plant');
 result=visibleTopics(topics,new Set(['plant']),'');assert.equal(result.activityTargets.get('plant/line/value'),'plant/line');
 result=visibleTopics(topics,new Set(),'line/value');assert.deepEqual(result.rows.map(r=>r.node.path),['plant','plant/line','plant/line/value']);
});
test('formats structured JSON without changing large numbers or string escapes',async()=>{
 const {formatStructuredJSON}=await json;const text='{"id":9007199254740993123,"value":"a\\nb","items":[1,2]}';const formatted=formatStructuredJSON(text);
 assert.match(formatted,/9007199254740993123/);assert.match(formatted,/"a\\nb"/);assert.ok(formatted.includes('\n'));
 assert.equal(formatStructuredJSON('invalid {'), 'invalid {');
});

test('latest mode keeps one complete MQTT payload, including content beyond the history preview', async () => {
 const {observeNamespaceTopics}=await subscriptions;
 const client=new Client();let snapshot;
 const stop=observeNamespaceTopics(async()=>({client,sources:[{sourceID:'42',prefix,filters:[prefix+'plant/#']}],partial:false}),data=>snapshot=data,'latest');
 try {
  await new Promise(setImmediate);
  const raw=JSON.stringify({value:[{text:'温'.repeat(5000)}, {last:true}], quality:'Good'});
  client.emit('message',prefix+'plant/json',Buffer.from('first'));
  client.emit('message',prefix+'plant/json',Buffer.from(raw));
  await wait();
  const messages=snapshot.topics.get('plant/json');
  assert.equal(messages.length,1);
  assert.equal(messages[0].payload,raw);
 } finally { stop(); }
});

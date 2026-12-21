import {writeFileSync} from 'node:fs';
import {gzipSync} from 'node:zlib';
import {acquisitionProgram,initialAcquisition} from '../../../../../../frontend/apps/web/src/pages/uns/components/source-stream/opcua-collection.ts';
import {adsTag,tagTableProgram} from '../../../../../../frontend/apps/web/src/pages/uns/components/source-stream/tag-table-acquisition.ts';
// legacy-tag-table.json.gz archives the MQTT and multi-table Modbus programs from 01ba6628c.
const files={};
const first="7a73d772-1e9a-43d0-93c3-121217025335", second="7a73d772-1e9a-43d0-93c3-121217025336";
const doc={name:'fixture',description:'',timeoutMs:5000,sources:[],extensions:{}};
const ref='opcua:ns=2;s=T',key='["urn:fixture","s=T"]';
const f={...initialAcquisition,sourceId:17,revision:3,type:'number',points:[{ref,key,name:'Temp',alias:'T',type:'number'}],target:first};
for(const [shape,spec] of Object.entries({point:{...f,storage:'pointTable'},record:{...f,storage:'recordTable'},scalar:{...f,field:'numberValue',sample:'reading'}})){
 const e=acquisitionProgram(doc,spec); files[shape]=e;
}
for(const protocol of ['mqtt','modbus-tcp','s7','knxnet-ip','bacnet-ip']){
 const tag={enabled:true,tagCode:'Temp',name:'温度',resourceRef:'mqtt:data/#',dataType:'number'};
 const multi=protocol==='modbus-tcp';
 const e=tagTableProgram(doc,{version:1,sourceId:17,revision:3,protocol,targetCollectionId:first,tags:[tag,...(multi?[{...tag,tagCode:'P',targetCollectionId:second}]:[])],...(protocol==='mqtt'?{qos:1}:{pollIntervalMs:1000})});
 files[protocol]=e;
 if(protocol==='mqtt'){
  const spec={version:1,sourceId:17,revision:3,protocol,qos:1,targetCollectionId:first,tags:[tag,{...tag,tagCode:'Pressure',jsonPath:'$.pressure',targetCollectionId:second}]};
  files['mqtt-multi']=tagTableProgram(doc,{...spec,storageMode:'sample'});
  files['mqtt-record-only']=tagTableProgram(doc,{...spec,storageMode:'record',recordIdField:'$.device'});
 }
}
writeFileSync(new URL('./editor.json.gz',import.meta.url),gzipSync(JSON.stringify(files)));
const polls = {};
for (const protocol of ['ads', 'ethercat']) {
  const tags = Array.from({length: protocol === 'ads' ? 129 : 2}, (_, i) => {
    const id = 'Speed' + i;
    if (protocol === 'ads') return adsTag({id, address:'0x4020:' + i*2, count:2, dataType:'INT'});
    return {enabled:true, tagCode:id, name:id, address:i + ':0x1000:0:uint32', dataType:'integer'};
  });
  polls[protocol] = tagTableProgram(doc, {version:1, sourceId:17, revision:3, protocol, targetCollectionId:first, tags, pollIntervalMs:3500});
}
writeFileSync(new URL('./scalar-polls.json.gz',import.meta.url),gzipSync(JSON.stringify(polls)));

import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';
import {execFileSync} from 'node:child_process';
import {linuxArchitecture,assertLinuxELF} from './platform.mjs';
const root=fs.realpathSync(process.argv[2]);
const manifest=JSON.parse(fs.readFileSync(path.join(root,'package.json'),'utf8'));
if(process.platform!=='linux')throw Error('Linux required');
const architecture=linuxArchitecture(execFileSync('uname',['-m'],{encoding:'utf8'}).trim());
if(linuxArchitecture()!==architecture)throw Error('Node architecture does not match Linux host');
if(manifest.distribution?.platform!==`linux/${architecture}`||manifest.distribution?.edition!=='edge'||manifest.distribution?.deployment!=='native')throw Error('Unsupported package identity for Linux '+architecture);
if(!Object.keys(manifest.files||{}).length)throw Error('Missing checksums');
for(const [name,hash] of Object.entries(manifest.files)){
 const file=path.resolve(root,name);
 if(!file.startsWith(root+path.sep)||!fs.realpathSync(file).startsWith(root+path.sep))throw Error('Escaping package path');
 const bytes=fs.readFileSync(file);
 if(crypto.createHash('sha256').update(bytes).digest('hex')!==hash)throw Error('Checksum mismatch: '+name);
 if(bytes.subarray(0,4).toString('hex')==='7f454c46')assertLinuxELF(bytes,architecture,name);
}
for(const name of ['native-launcher','backend/backend','backend/fleet-agent','backend/stream-executor','backend/source-runtime']){
 const id=JSON.parse(execFileSync(path.join(root,name),['--product-identity'],{encoding:'utf8',timeout:15000}));
 for(const key of ['edition','platform','deployment','productVersion','codeVersion'])if(id[key]!==manifest.distribution[key])throw Error('Compiled identity mismatch: '+name+' '+key);
}
console.log('Package integrity and compiled identity verified');

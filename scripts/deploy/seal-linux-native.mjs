import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';
import {spawnSync,execFileSync} from 'node:child_process';
import {attachDistribution} from './product-package.mjs';
import {assertLinuxELF,linuxArchitecture} from '../../deploy/linux-native/platform.mjs';
if(process.platform!=='linux')throw Error('Seal Linux packages on a matching Linux host');
const architecture=linuxArchitecture();
if(linuxArchitecture(execFileSync('uname',['-m'],{encoding:'utf8'}).trim())!==architecture)throw Error('Node architecture must match the Linux build host');
const root=fs.realpathSync(process.argv[2]);
const postgresLib=path.join(root,'postgres/lib');
const loaderEnv={...process.env,LD_LIBRARY_PATH:'',LD_PRELOAD:'',LD_AUDIT:''};
const files={};
function relocatePostgres(file) {
 const section=execFileSync('readelf',['-d',file],{encoding:'utf8'});
 if(!/\((?:NEEDED|SONAME|RPATH|RUNPATH)\)/.test(section))return;
 const relative=path.relative(path.dirname(file),postgresLib);
 // Each ELF needs its own RUNPATH. The loader does not inherit it for
 // dependencies of a shared library or for extensions loaded by PostgreSQL.
 const runpath=relative ? '$ORIGIN/'+relative : '$ORIGIN';
 execFileSync('patchelf',['--set-rpath',runpath,file]);
}
function walk(dir){for(const e of fs.readdirSync(dir,{withFileTypes:true})){
 const file=path.join(dir,e.name);
 if(e.isDirectory()){walk(file);continue;}
 if(e.isSymbolicLink())throw Error('Resolve package symlinks before sealing: '+file);
 let bytes=fs.readFileSync(file);
 const magic=bytes.subarray(0,4).toString('hex');
 if(magic==='7f454c46'){
  assertLinuxELF(bytes,architecture,file);
  const postgres=file.startsWith(path.join(root,'postgres')+path.sep);
  if(postgres){
   relocatePostgres(file);
   bytes=fs.readFileSync(file);
  }
  const result=spawnSync('ldd',[file],{encoding:'utf8',env:loaderEnv}), output=(result.stdout||'')+(result.stderr||'');
  if(result.error||output.includes('not found')||(result.status!==0&&!/not a dynamic executable|statically linked/.test(output)))throw Error('Unresolved Linux shared libraries: '+file+' '+output);
  if(postgres){
   for(const [,name,resolved] of output.matchAll(/^\s*(\S+) => (.+) \(0x[0-9a-f]+\)\s*$/gm)){
    const bundled=path.join(postgresLib,name);
    if(fs.existsSync(bundled)&&path.normalize(resolved)!==bundled)throw Error('Bundled PostgreSQL library resolved outside its package: '+file+' '+name);
   }
  }
 }
 if(['cffaedfe','cefaedfe','cafebabe','bebafeca'].includes(magic)||magic.startsWith('4d5a'))throw Error('Foreign executable: '+file);
 files[path.relative(root,file)]=crypto.createHash('sha256').update(bytes).digest('hex');
}}
walk(root);
const manifest=attachDistribution(root,{schemaVersion:1,kind:'linux-native-edge',systemRequirements:{distribution:'Ubuntu 24.04',architecture,glibc:'2.39',libraries:['libssl3t64','zlib1g','libstdc++6','libgcc-s1']},createdAt:new Date().toISOString(),postgresMajor:'17',dataFormat:1,files},'edge',`linux/${architecture}`,'native');
if(manifest.sourceDirty)throw Error('Commit before sealing deliverable');
fs.writeFileSync(path.join(root,'package.json'),JSON.stringify(manifest,null,2)+'\n');

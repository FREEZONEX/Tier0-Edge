import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';
import os from 'node:os';
import {fileURLToPath} from 'node:url';
import {spawnSync} from 'node:child_process';

function safePath(file) {
  for (let p = file; ; p = path.dirname(p)) {
    try { if (fs.lstatSync(p).isSymbolicLink()) throw Error('Refusing symlink: '+p); }
    catch (error) { if (error.code !== 'ENOENT') throw error; }
    if (path.dirname(p) === p) break;
  }
}

export function uninstallPlan(program, home = os.homedir()) {
  if (!path.isAbsolute(program) || path.normalize(program) !== program || program === '/' || program === home) throw Error('An absolute installation directory is required');
  safePath(program);
  for(const name of ['.installation.json','package.json']) safePath(path.join(program,name));
  const installation = JSON.parse(fs.readFileSync(path.join(program,'.installation.json'),'utf8'));
  const systemService = installation.systemService === true;
  if (systemService) {
    const journal='/etc/tier0-edge/upgrade/state/program-upgrade.json';
    try {
      safePath(journal);
      const info=fs.statSync(journal);
      if(info.uid!==0 || (info.mode & 0o022)!==0) throw Error('Untrusted program upgrade journal');
      const upgrade=JSON.parse(fs.readFileSync(journal,'utf8'));
      if(upgrade.programRoot===program && !['succeeded','rolledBack','failed'].includes(upgrade.status?.state)) throw Error('A program upgrade or recovery is active; wait for it before uninstalling');
    } catch(error) {if(error.code!=='ENOENT') throw error;}
  }
  const data = installation.dataRoot;
  if (typeof data !== 'string' || !path.isAbsolute(data) || path.normalize(data) !== data || data === '/' || (!systemService && data === home) || data === program || data.startsWith(program+'/') || program.startsWith(data+'/')) throw Error('Program and data must be separate absolute directories');
  safePath(data);
  const manifest = JSON.parse(fs.readFileSync(path.join(program,'package.json'),'utf8'));
  // Removal only reads the program inventory; it does not execute its binaries.
  if (manifest.kind !== 'linux-native-edge' || manifest.distribution?.edition !== 'edge' || !['linux/amd64','linux/arm64'].includes(manifest.distribution?.platform) || manifest.distribution?.deployment !== 'native' || !manifest.files || typeof manifest.files !== 'object' || Array.isArray(manifest.files)) throw Error('Not a Linux native Edge installation');
  const files = Object.keys(manifest.files);
  for (const required of ['tier0','native-launcher','node/node','backend/backend']) if (!files.includes(required)) throw Error('Incomplete program inventory');
  for (const name of files) {
    if (!name || path.isAbsolute(name) || path.normalize(name) !== name || name.startsWith('../') || name.includes('\\') || name.includes('\0') || ['data','state','logs','backups'].includes(name.split('/')[0])) throw Error('Unsafe program inventory path: '+name);
    const file = path.join(program,name); safePath(file);
    try { if (!fs.lstatSync(file).isFile()) throw Error('Program entry is not a file: '+name); }
    catch (error) { if (error.code !== 'ENOENT') throw error; }
  }
  const id=crypto.createHash('sha256').update(program).digest('hex').slice(0,12);
  const desktop=systemService ? null : path.join(home,'.local/share/applications','tier0-edge-'+id+'.desktop');
  if (desktop) safePath(desktop);
  const quote=s=>'"'+s.replace(/[\\"`$]/g,'\\$&').replace(/%/g,'%%')+'"';
  try {
    if (desktop && !fs.readFileSync(desktop,'utf8').split('\n').includes('Exec='+quote(program+'/tier0')+' start')) throw Error('Desktop entry is not owned by this installation');
  } catch (error) { if (error.code !== 'ENOENT') throw error; }
  return {program,data,files,desktop};
}

export function removeProgram(plan) {
  const dirs = new Set();
  if (plan.desktop) {
    safePath(plan.desktop);
    try { fs.unlinkSync(plan.desktop); } catch(error) { if(error.code!=='ENOENT') throw error; }
  }
  // Keep the control script, runtime and inventory until last for failure retry.
  const last = new Set(['tier0','uninstall.mjs','node/node']);
  const files = [...plan.files.filter(f=>!last.has(f)), ...plan.files.filter(f=>last.has(f)), '.installation.json','package.json'];
  for (const name of files) {
    const file=path.join(plan.program,name); safePath(file);
    try { fs.unlinkSync(file); } catch(error) { if(error.code!=='ENOENT') throw error; }
    for(let dir=path.dirname(file);dir!==plan.program;dir=path.dirname(dir)) dirs.add(dir);
  }
  for(const dir of [...dirs].sort((a,b)=>b.length-a.length).concat(plan.program)) {
    try { fs.rmdirSync(dir); } catch(error) { if(!['ENOENT','ENOTEMPTY','EEXIST'].includes(error.code)) throw error; }
  }
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  if (process.platform !== 'linux') throw Error('Linux required');
  const [mode,program,purge]=process.argv.slice(2);
  if (!['--check','--remove','--remove-system-program','--purge-system-data'].includes(mode)) throw Error('Use tier0 uninstall [--yes]');
  const plan=uninstallPlan(program);
  if (mode === '--remove-system-program') {
    if (process.getuid() !== 0 || plan.desktop !== null) throw Error('A system installation managed by root is required');
    removeProgram(plan);
    console.log(purge === '--purge-data'
      ? 'Uninstalled program.'
      : 'Uninstalled program. Persistent data and backups retained: '+plan.data);
  } else if(mode==='--remove' || mode==='--purge-system-data') {
    // The inherited descriptor must refer to this data root and own its flock.
    // An environment flag or another process holding the lock is not evidence.
    const fd=fs.fstatSync(9), lock=fs.statSync(path.join(plan.data,'state/supervisor.lock'));
    if(fd.dev!==lock.dev || fd.ino!==lock.ino) throw Error('Incorrect installation lock');
    const stdio=Array(10).fill('ignore');stdio[9]=9;
    if(spawnSync('flock',['-n','9'],{stdio}).status!==0) throw Error('Installation is still running');
    if(fs.existsSync(path.join(plan.data,'data/postgres/postmaster.pid'))) throw Error('PostgreSQL is not cleanly stopped');
    if(mode==='--purge-system-data' || purge==='--purge-data') {
      if (mode === '--purge-system-data' && (process.getuid() === 0 || plan.desktop !== null)) throw Error('Use the system service account to purge data');
      const state=path.join(plan.data,'state/install-state.json');
      safePath(state);
      const installed=JSON.parse(fs.readFileSync(state,'utf8'));
      const expected=JSON.parse(fs.readFileSync(path.join(program,'package.json'),'utf8')).distribution;
      const actual=installed.distribution;
      if(actual?.edition!==expected.edition || actual.platform!==expected.platform || actual.deployment!==expected.deployment) throw Error('Installed data identity mismatch');
      const directories=['data','backend/etc','state'].map(rel=>path.join(plan.data,rel));
      for(const directory of directories) safePath(directory);
      const mounts=fs.readFileSync('/proc/self/mountinfo','utf8').trim().split('\n')
        .map(line=>line.split(' ')[4].replace(/\\([0-7]{3})/g,(_,octal)=>String.fromCharCode(parseInt(octal,8))));
      if(mounts.some(mount=>directories.some(dir=>mount===dir || mount.startsWith(dir+'/')))) throw Error('Refusing to delete a mounted directory');
      for(const directory of directories) fs.rmSync(directory,{recursive:true,force:true});
    }
    if (mode==='--remove') removeProgram(plan);
    console.log(mode==='--purge-system-data' || purge==='--purge-data'
      ? 'Instance data deleted. Logs and backups retained: '+plan.data
      : 'Uninstalled program. Persistent data and backups retained: '+plan.data);
  } else console.log('Program: '+plan.program+'\nData directory: '+plan.data);
}

import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';
import {fileURLToPath} from 'node:url';

const source = new URL('./linux-native-dependencies.json', import.meta.url);

export function dependencyPlan(architecture) {
  if (!['amd64', 'arm64'].includes(architecture)) throw Error(`Unsupported Linux architecture: ${architecture}`);
  const lock = JSON.parse(fs.readFileSync(source, 'utf8'));
  if (lock.schemaVersion !== 1 || !Array.isArray(lock.common) || !Array.isArray(lock.architectures?.[architecture])) throw Error('Unsupported Linux dependency manifest');
  const dependencies = [...lock.common, ...lock.architectures[architecture]];
  const ids = new Set();
  for (const dep of dependencies) {
    if (!['postgres', 'timescale', 'node', 'nats'].includes(dep.id) || ids.has(dep.id) || !/^[A-Za-z0-9._-]+\.tar\.(gz|xz|bz2)$/.test(dep.name) || !/^https:\/\//.test(dep.url) || !/^[0-9a-f]{64}$/.test(dep.sha256)) throw Error(`Invalid Linux dependency: ${dep.id}`);
    ids.add(dep.id);
  }
  if (ids.size !== 4) throw Error('Incomplete Linux dependency manifest');
  if (lock.buildTarget?.distribution !== 'ubuntu' || lock.buildTarget.version !== '24.04' || lock.buildTarget.minimumGlibc !== '2.39') throw Error('Unsupported Linux dependency build baseline');
  // Use the CM4-compatible ARMv8 baseline even when the builder has a newer CPU.
  const cpuBaseline = architecture === 'arm64' ? 'armv8-a' : 'x86-64';
  const buildTarget = {...lock.buildTarget, cpuBaseline, cflags: `-O2 -march=${cpuBaseline}`};
  const plan = {schemaVersion: 1, architecture, buildTarget, dependencies};
  return {...plan, fingerprint: crypto.createHash('sha256').update(JSON.stringify(plan)).digest('hex')};
}

function readyRecord(plan) {
  const {schemaVersion, architecture, buildTarget, fingerprint} = plan;
  return {schemaVersion, architecture, buildTarget, fingerprint};
}

export function verifyReady(cache, architecture) {
  const expected = readyRecord(dependencyPlan(architecture));
  let ready;
  try { ready = JSON.parse(fs.readFileSync(path.join(cache, 'dependencies-ready.json'), 'utf8')); }
  catch { throw Error('Dependency cache metadata is missing or invalid; use a new cache'); }
  if (ready?.schemaVersion !== expected.schemaVersion || ready.architecture !== expected.architecture || ready.fingerprint !== expected.fingerprint || Object.entries(expected.buildTarget).some(([key, value]) => ready.buildTarget?.[key] !== value)) throw Error('Dependency cache has a different architecture, build baseline or dependency manifest; use a new cache');
  return expected;
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const [action, value, architecture] = process.argv.slice(2);
  if (action === 'plan' && value && !architecture) console.log(JSON.stringify(dependencyPlan(value), null, 2));
  else if (action === 'verify-ready' && value && architecture) verifyReady(value, architecture);
  else if (action === 'write-ready' && value && architecture) fs.writeFileSync(path.join(value, 'dependencies-ready.json'), JSON.stringify(readyRecord(dependencyPlan(architecture)), null, 2) + '\n', {flag: 'wx'});
  else throw Error('Usage: linux-native-dependencies.mjs plan ARCH | verify-ready CACHE ARCH | write-ready CACHE ARCH');
}

import {test} from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import {spawnSync} from 'node:child_process';
import {fileURLToPath} from 'node:url';
import {resolveProduct, resolveSiteProfile} from './product-package.mjs';
import {linuxArchitecture, assertLinuxELF} from '../../deploy/linux-native/platform.mjs';

const repo = fileURLToPath(new URL('../../', import.meta.url));

// Header fixtures exercise rejection before execution; they are not runnable packages.
function elf(arch) {
  const bytes = Buffer.alloc(64);
  bytes.set([0x7f, 0x45, 0x4c, 0x46, 2, 1, 1]);
  bytes.writeUInt16LE(arch === 'amd64' ? 62 : 183, 18);
  return bytes;
}

test('ARM64 native Edge plan retains the shared product policy and component closure', () => {
  const arm = resolveProduct('edge', 'linux/arm64', 'native');
  assert.equal(arm.packageBackend, 'linux-native');
  assert.equal(arm.activationRequired, false);
  assert.equal(arm.capabilities.includes('fleetCenter'), false);
  for (const platform of ['linux/amd64', 'darwin/arm64', 'darwin/amd64', 'windows/amd64']) {
    const other = resolveProduct('edge', platform, 'native');
    for (const key of ['productVersion', 'productName', 'activationRequired', 'components', 'capabilities', 'adapters', 'dataCompatibility']) {
      assert.deepEqual(arm[key], other[key], `${key} changed for ${platform}`);
    }
  }
  assert.deepEqual(arm.installationUnavailable, resolveProduct('edge', 'linux/amd64', 'native').installationUnavailable);
  const result = spawnSync(process.execPath, [path.join(repo, 'scripts/deploy/package.mjs'), '--edition', 'edge', '--platform', 'linux/arm64', '--deployment', 'native', '--plan'], {encoding: 'utf8'});
  assert.equal(result.status, 0, result.stderr);
  const siteProfile = resolveSiteProfile(process.env.TIER0_NATIVE_SITE_PROFILE, 'edge', 'native');
  assert.deepEqual(JSON.parse(result.stdout), {...arm, siteProfile});
});

test('adding ARM64 Edge does not authorize unsupported editions or deployment combinations', () => {
  for (const [edition, platform, deployment] of [
    ['enterprise', 'linux/arm64', 'native'],
    ['edge', 'linux/arm', 'native'],
    ['edge', 'linux/riscv64', 'native'],
    ['edge', 'linux/arm64', 'docker'],
    ['edge', 'windows/arm64', 'native'],
  ]) {
    assert.throws(() => resolveProduct(edition, platform, deployment), edition === 'enterprise' ? /Unknown edition/ : /Unsupported package combination/);
  }
});

test('Linux target normalization rejects unsupported architectures', () => {
  for (const arch of ['x64', 'x86_64', 'amd64']) assert.equal(linuxArchitecture(arch), 'amd64');
  for (const arch of ['arm64', 'aarch64']) assert.equal(linuxArchitecture(arch), 'arm64');
  for (const arch of ['arm', 'ia32', 'riscv64', '', 'linux/arm64']) {
    assert.throws(() => linuxArchitecture(arch), undefined, `accepted ${JSON.stringify(arch)}`);
  }
});

test('ELF validation rejects mixed architectures and malformed executable headers', () => {
  for (const arch of ['amd64', 'arm64']) {
    const valid = elf(arch);
    assert.doesNotThrow(() => assertLinuxELF(valid, arch, 'postgres/bin/postgres'));
    assert.throws(() => assertLinuxELF(valid, arch === 'amd64' ? 'arm64' : 'amd64', 'postgres/lib/timescaledb.so'));
    const elf32 = Buffer.from(valid); elf32[4] = 1;
    const bigEndian = Buffer.from(valid); bigEndian[5] = 2;
    const unknownMachine = Buffer.from(valid); unknownMachine.writeUInt16LE(243, 18);
    const noMagic = Buffer.from(valid); noMagic[0] = 0;
    for (const bytes of [Buffer.alloc(0), valid.subarray(0, 19), elf32, bigEndian, unknownMachine, noMagic, Buffer.from('MZ foreign executable'), Buffer.from('#!/bin/sh\nexit 0\n')]) {
      assert.throws(() => assertLinuxELF(bytes, arch, 'node/node'));
    }
  }
  assert.throws(() => assertLinuxELF(elf('arm64'), 'riscv64', 'backend/backend'));
});

function installFixture(t, hostArch, nodeBytes) {
  const base = fs.mkdtempSync(path.join(os.tmpdir(), 'tier0-arm64-preflight-'));
  t.after(() => fs.rmSync(base, {recursive: true, force: true}));
  const program = path.join(base, 'package with 空格');
  const fakeBin = path.join(base, 'host-tools');
  const target = path.join(base, 'new program');
  const data = path.join(base, 'existing data');
  const executed = path.join(base, 'bundled-program-executed');
  for (const dir of [path.join(program, 'node'), fakeBin, data]) fs.mkdirSync(dir, {recursive: true});
  fs.copyFileSync(path.join(repo, 'deploy/linux-native/install.sh'), path.join(program, 'install.sh'));
  fs.writeFileSync(path.join(program, 'node/node'), nodeBytes, {mode: 0o755});
  fs.writeFileSync(path.join(program, 'native-launcher'), '#!/bin/sh\nprintf invoked > "$ARM_PREFLIGHT_EXECUTED"\nexit 87\n', {mode: 0o755});
  fs.writeFileSync(path.join(fakeBin, 'uname'), '#!/bin/sh\ncase "$1" in\n-s) printf "Linux\\n";;\n-m) printf "%s\\n" "$ARM_PREFLIGHT_HOST_ARCH";;\n*) exit 99;;\nesac\n', {mode: 0o755});
  const retained = path.join(data, 'customer-data');
  fs.writeFileSync(retained, 'retain this data');
  const result = spawnSync('bash', [path.join(program, 'install.sh'), '--install-dir', target, '--data-dir', data, '--no-start'], {
    encoding: 'utf8',
    timeout: 10000,
    env: {...process.env, PATH: fakeBin + path.delimiter + process.env.PATH, ARM_PREFLIGHT_HOST_ARCH: hostArch, ARM_PREFLIGHT_EXECUTED: executed},
  });
  assert.ifError(result.error);
  assert.notEqual(result.status, 0, 'wrong-architecture installer succeeded');
  assert.match(result.stdout + result.stderr, /Package Node architecture does not match Linux/);
  assert.equal(fs.existsSync(executed), false, 'preflight executed a bundled program');
  assert.equal(fs.existsSync(target), false, 'preflight created the installation directory');
  assert.equal(fs.readFileSync(retained, 'utf8'), 'retain this data');
}

test('installer rejects foreign Node before package execution or installation writes', {skip: process.platform !== 'linux' || process.getuid() !== 0}, t => {
  installFixture(t, 'aarch64', elf('amd64'));
  installFixture(t, 'x86_64', elf('arm64'));
  installFixture(t, 'aarch64', Buffer.from('#!/bin/sh\nprintf invoked > "$ARM_PREFLIGHT_EXECUTED"\nexit 87\n'));
});

test('dependency plans use architecture-specific binaries and identical database sources', async () => {
  const {dependencyPlan} = await import('./linux-native-dependencies.mjs');
  const amd = dependencyPlan('amd64'), arm = dependencyPlan('arm64');
  assert.equal(arm.architecture, 'arm64');
  assert.notEqual(arm.fingerprint, amd.fingerprint);
  const sources = plan => plan.dependencies.filter(dep => /postgresql|timescaledb/.test(dep.name));
  assert.equal(sources(arm).length, 2);
  assert.deepEqual(sources(arm), sources(amd));
  for (const plan of [amd, arm]) {
    for (const dep of plan.dependencies) assert.match(dep.sha256, /^[0-9a-f]{64}$/, dep.name);
    const binaries = plan.dependencies.filter(dep => /^(node-|nats-server-)/.test(dep.name));
    assert.equal(binaries.length, 2);
    for (const dep of binaries) {
      assert.match(dep.name, plan.architecture === 'arm64' ? /linux-arm64/ : /linux-(?:amd64|x64)/);
    }
  }
  assert.throws(() => dependencyPlan('riscv64'));
});

test('dependency cache rejects other architectures and stale readiness without changing cache', async t => {
  const {dependencyPlan} = await import('./linux-native-dependencies.mjs');
  const base = fs.mkdtempSync(path.join(os.tmpdir(), 'tier0-dependency-ready-'));
  t.after(() => fs.rmSync(base, {recursive: true, force: true}));
  const helper = path.join(repo, 'scripts/deploy/linux-native-dependencies.mjs');
  const invoke = (action, cache, arch) => spawnSync(process.execPath, [helper, action, cache, arch], {encoding: 'utf8', timeout: 10000});
  for (const arch of ['amd64', 'arm64']) {
    for (const scenario of ['other-architecture', 'fingerprint', 'build-target', 'legacy-ready']) {
      const cache = path.join(base, `${arch}-${scenario}`);
      fs.mkdirSync(cache);
      const created = invoke('write-ready', cache, arch);
      assert.equal(created.status, 0, created.stderr);
      const valid = invoke('verify-ready', cache, arch);
      assert.equal(valid.status, 0, valid.stderr);
      const readyFile = path.join(cache, 'dependencies-ready.json');
      let ready = JSON.parse(fs.readFileSync(readyFile, 'utf8'));
      if (scenario === 'fingerprint') ready.fingerprint = 'invalid-fingerprint';
      if (scenario === 'build-target') ready.buildTarget = {...ready.buildTarget, version: 'different-build-host'};
      if (scenario === 'legacy-ready') ready = dependencyPlan(arch).dependencies;
      fs.writeFileSync(readyFile, JSON.stringify(ready));
      const before = fs.readFileSync(readyFile);
      const targetArch = scenario === 'other-architecture' ? (arch === 'amd64' ? 'arm64' : 'amd64') : arch;
      const rejected = invoke('verify-ready', cache, targetArch);
      assert.ifError(rejected.error);
      assert.notEqual(rejected.status, 0, `accepted ${arch} ${scenario}`);
      assert.match(rejected.stdout + rejected.stderr, /new cache/i);
      assert.deepEqual(fs.readFileSync(readyFile), before, 'verification rewrote cache evidence');
      assert.deepEqual(fs.readdirSync(cache), ['dependencies-ready.json']);
    }
  }
});

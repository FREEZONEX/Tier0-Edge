import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';

const [mode, platform, payload] = process.argv.slice(2);
if (!['trim', 'import'].includes(mode) || !['windows', 'darwin', 'linux'].includes(platform) || !payload) {
  throw Error('Usage: stage-native-postgres.mjs trim|import windows|darwin|linux PAYLOAD');
}

const root = path.join(fs.realpathSync(payload), 'postgres');
const executable = platform === 'windows' ? '.exe' : '';
const share = platform === 'windows' ? 'share' : 'share/postgresql';
const buildTools = new Set(['ecpg', 'pg_config', 'pgbench', 'pg_test_fsync', 'pg_test_timing', 'stackbuilder', 'test_cloexec']);
const buildDirectories = new Set(['include', 'lib/pgxs', 'lib/pkgconfig']);
const locales = new Set(['share/locale', 'share/postgresql/locale']);
const icuLibrary = /(?:icu(?:in|uc|dt)\d*\.dll|libicu(?:data|i18n|uc)[\d.]*\.(?:so|dylib))/i;

function inspectRuntime() {
  for (const name of ['postgres', 'initdb', 'pg_ctl', 'psql', 'createdb', 'pg_isready']) {
    if (!fs.statSync(path.join(root, 'bin', name + executable)).isFile()) throw Error('Invalid PostgreSQL binary: ' + name);
  }
  if (!fs.statSync(path.join(root, share, 'extension', 'timescaledb.control')).isFile()) {
    throw Error('Missing TimescaleDB extension in PostgreSQL runtime');
  }
}

function importRuntime() {
  const archive = process.env.TIER0_NATIVE_POSTGRES_ARCHIVE;
  const digest = process.env.TIER0_NATIVE_POSTGRES_SHA256;
  if (!archive || !/^[0-9a-f]{64}$/i.test(digest ?? '')) {
    throw Error('Set TIER0_NATIVE_POSTGRES_ARCHIVE and its SHA-256 together');
  }
  const hash = crypto.createHash('sha256').update(fs.readFileSync(archive)).digest('hex');
  if (hash !== digest.toLowerCase()) throw Error('PostgreSQL runtime archive checksum mismatch');
  const entries = execFileSync('tar', ['-tzf', archive], { encoding: 'utf8' }).trim().split('\n');
  for (const entry of entries) {
    const relative = entry.trim().replace(/^\.\//, '');
    if (relative && (!/^(bin|lib|share|licenses)(\/|$)/.test(relative) || relative.includes('\\') || relative.split('/').includes('..'))) {
      throw Error('Unexpected entry in PostgreSQL runtime archive: ' + entry);
    }
  }
  const listing = execFileSync('tar', ['-tvzf', archive], { encoding: 'utf8' }).trim().split('\n');
  if (listing.length !== entries.length || listing.some(line => !/^[-d]/.test(line))) {
    throw Error('PostgreSQL runtime archive must contain regular files and directories');
  }
  fs.mkdirSync(root);
  execFileSync('tar', ['-xzf', archive, '-C', root], { stdio: 'inherit' });
  return { archive: path.basename(archive), sha256: hash };
}

function verifyImportedRuntime() {
  const dependencies = JSON.parse(fs.readFileSync(new URL('./linux-native-dependencies.json', import.meta.url), 'utf8'));
  const postgresVersion = dependencies.common.find(dep => dep.id === 'postgres').name.match(/^postgresql-([\d.]+)\.tar/)[1];
  const timescaleVersion = dependencies.common.find(dep => dep.id === 'timescale').name.match(/^timescaledb-([\d.]+)\.tar/)[1];
  const postgres = fs.readFileSync(path.join(root, 'bin', 'postgres' + executable)).toString('latin1');
  if (!postgres.includes('postgres (PostgreSQL) ' + postgresVersion)) throw Error('Expected PostgreSQL ' + postgresVersion);
  if (icuLibrary.test(postgres)) throw Error('Imported PostgreSQL executable links to ICU');
  const timescale = fs.readFileSync(path.join(root, share, 'extension', 'timescaledb.control'), 'utf8');
  if (timescale.match(/^default_version\s*=\s*'([^']+)'/m)?.[1] !== timescaleVersion) throw Error('Expected TimescaleDB ' + timescaleVersion);
}

function trimRuntime(dir, relative = '') {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const file = path.join(dir, entry.name);
    const rel = relative ? relative + '/' + entry.name : entry.name;
    if (mode === 'import' && icuLibrary.test(entry.name)) throw Error('Imported runtime contains an ICU library: ' + rel);
    if (buildDirectories.has(rel) || locales.has(rel)) {
      fs.rmSync(file, { recursive: true });
    } else if (entry.isDirectory()) {
      trimRuntime(file, rel);
    } else if (/\.(?:a|lib)$/i.test(entry.name) ||
               (relative === 'bin' && buildTools.has(entry.name.toLowerCase().replace(/\.exe$/, ''))) ||
               (platform === 'windows' && relative === 'bin' && /^wx.*\.dll$/i.test(entry.name))) {
      fs.unlinkSync(file);
    }
  }
}

const source = mode === 'import' ? importRuntime() : undefined;
if (fs.lstatSync(root).isSymbolicLink()) throw Error('PostgreSQL payload must be a staged directory');
inspectRuntime();
if (source) verifyImportedRuntime();
trimRuntime(root);
if (source) fs.writeFileSync(path.join(root, 'runtime-source.json'), JSON.stringify(source, null, 2) + '\n');
console.log('Prepared PostgreSQL runtime for ' + platform);

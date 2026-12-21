import fs from 'node:fs';
import path from 'node:path';
import crypto from 'node:crypto';

// Run only on a newly assembled Windows payload, before FILES.txt and ZIP are
// sealed. package.json cannot hash itself; FILES.txt keeps its existing length
// inventory contract and is covered by the final installer artifact digest.
const [input] = process.argv.slice(2);
if (!input || process.argv.length !== 3) throw Error('Usage: seal-windows-file-digests.mjs WINDOWS_PAYLOAD');
const root = fs.realpathSync(input);
const manifestPath = path.join(root, 'package.json');
const manifest = JSON.parse(fs.readFileSync(manifestPath, 'utf8'));
if (manifest.kind !== 'windows-native-validation' || manifest.distribution?.platform !== 'windows/amd64' ||
    manifest.distribution?.deployment !== 'native') throw Error('Expected a Windows native payload');
for (const name of ['data','state','logs','.installing','stop.request']) {
  if (fs.existsSync(path.join(root, name))) throw Error('Runtime state must not enter a program package: ' + name);
}
const files = {};
async function walk(dir) {
  const entries = fs.readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name, 'en'));
  for (const entry of entries) {
    const file = path.join(dir, entry.name);
    if (entry.isSymbolicLink()) throw Error('Resolve payload links before sealing: ' + file);
    if (entry.isDirectory()) { await walk(file); continue; }
    if (!entry.isFile()) throw Error('Unsupported payload entry: ' + file);
    const relative = path.relative(root, file).split(path.sep).join('/');
    if (relative === 'package.json' || relative === 'FILES.txt') continue;
    const hash = crypto.createHash('sha256');
    for await (const bytes of fs.createReadStream(file)) hash.update(bytes);
    files[relative] = hash.digest('hex');
  }
}
await walk(root);
if (Object.keys(files).length === 0) throw Error('Program payload has no files');
manifest.files = files;
fs.writeFileSync(manifestPath, JSON.stringify(manifest, null, 2) + '\n');

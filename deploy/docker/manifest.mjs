import { createHash } from 'node:crypto';
import { readdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { attachDistribution } from '../../scripts/deploy/product-package.mjs';

const root = '/opt/tier0';
const files = {};
function inventory(dir) {
  for (const entry of readdirSync(join(root, dir), { withFileTypes: true })) {
    const name = join(dir, entry.name);
    // PostgreSQL belongs to the pinned base image, outside the application tree.
    if (name === 'postgres' && entry.isSymbolicLink()) continue;
    if (entry.isDirectory()) inventory(name);
    else if (entry.isFile()) files[name] = createHash('sha256').update(readFileSync(join(root, name))).digest('hex');
    else throw Error('Unexpected application link or special file: ' + name);
  }
}
inventory('');
const platform = 'linux/' + (process.arch === 'x64' ? 'amd64' : process.arch);
const manifest = attachDistribution(root, {
  schemaVersion: 1, kind: 'edge-container', createdAt: new Date().toISOString(),
  postgresMajor: '17', dataFormat: 1, files,
}, 'edge', platform, 'native', { sourceRevision: process.argv[2] });
writeFileSync(join(root, 'package.json'), JSON.stringify(manifest, null, 2) + '\n');

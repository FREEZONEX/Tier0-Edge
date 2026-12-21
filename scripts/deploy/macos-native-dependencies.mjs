import fs from 'node:fs';
import path from 'node:path';

const [arch, cache] = process.argv.slice(2);
if (!['amd64', 'arm64'].includes(arch)) throw Error('Expected macOS amd64 or arm64');
const manifest = JSON.parse(fs.readFileSync(new URL('./macos-native-dependencies.json', import.meta.url), 'utf8'));
const selected = manifest
  .filter(dep => !dep.architecture || dep.architecture === arch)
  .map(({architecture, ...dep}) => dep);
const plan = JSON.stringify(selected);
if (cache) {
  const actual = JSON.parse(fs.readFileSync(path.join(cache, 'dependencies-ready.json'), 'utf8'));
  if (JSON.stringify(actual) !== plan) throw Error('macOS dependency cache does not match this architecture; use a separate cache');
}
console.log(plan);

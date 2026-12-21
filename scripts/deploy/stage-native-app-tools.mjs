// Assemble the two CLI trees used by native App installs. Use the target Node
// distribution's npm and the same pnpm release used to build the Edge frontend.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const repo = fileURLToPath(new URL('../../', import.meta.url));
const { packageManager } = JSON.parse(fs.readFileSync(path.join(repo, 'frontend/package.json'), 'utf8'));
const [payload, platform, npmRoot, pnpmRoot = process.env.TIER0_PNPM_ROOT] = process.argv.slice(2);

function findPnpm() {
  const cache = process.env.COREPACK_HOME || path.join(process.env.XDG_CACHE_HOME || path.join(os.homedir(), '.cache'), 'node/corepack');
  const candidates = [path.join(cache, 'v1/pnpm', packageManager.split('@')[1])];
  for (const dir of process.env.PATH.split(path.delimiter)) {
    const cli = path.join(dir, 'pnpm');
    if (dir && fs.existsSync(cli)) candidates.push(path.resolve(fs.realpathSync(cli), '../..'));
  }
  return candidates.find(root => {
    if (!fs.existsSync(path.join(root, 'bin/pnpm.cjs'))) return false;
    const pkg = JSON.parse(fs.readFileSync(path.join(root, 'package.json'), 'utf8'));
    return packageManager === pkg.name + '@' + pkg.version;
  });
}

function stage(name, source, entry) {
  if (!source || !fs.statSync(path.join(source, 'bin', entry), {throwIfNoEntry: false})?.isFile()) {
    throw Error(name === 'pnpm' ? `Provide --pnpm with the unpacked ${packageManager} directory` : 'Missing npm in the target Node distribution');
  }
  const pkg = JSON.parse(fs.readFileSync(path.join(source, 'package.json'), 'utf8'));
  if (pkg.name !== name || (name === 'pnpm' && packageManager !== name + '@' + pkg.version)) {
    throw Error(`Wrong ${name} package for the Edge App runtime (expected npm and ${packageManager})`);
  }
  const target = path.join(payload, 'node/node_modules', name);
  fs.cpSync(source, target, {
    recursive: true, force: false, errorOnExist: true,
    filter(file) {
      const base = path.basename(file);
      if (['.corepack', '.npmrc', '.git'].includes(base)) return false;
      if (fs.lstatSync(file).isSymbolicLink()) throw Error('Unexpected package manager link: ' + file);
      if (name !== 'pnpm') return true;
      // pnpm embeds optional platform-specific helpers in the same tarball.
      if (base.endsWith('.exe')) return false;
      if (base.endsWith('.node')) return platform.startsWith('darwin/') &&
        base.startsWith(platform === 'darwin/arm64' ? 'reflink.darwin-arm64-' : 'reflink.darwin-x64-');
      return true;
    },
  });
}

stage('npm', npmRoot, 'npm-cli.js');
stage('pnpm', pnpmRoot || findPnpm(), 'pnpm.cjs');

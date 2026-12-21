#!/usr/bin/env node
// Project the reviewed upstream packaging scripts into the Edge source tree.
import { execFileSync } from 'node:child_process';
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const [upstream, ref, mode = '--check', ...extra] = process.argv.slice(2);
if (!upstream || !ref || extra.length || !['--check', '--write'].includes(mode)) {
  throw Error('Usage: node scripts/deploy/sync-edge-packagers.mjs UPSTREAM_CHECKOUT REF [--check|--write]');
}
const directory = path.dirname(fileURLToPath(import.meta.url));
const git = (repo, args) => execFileSync('git', ['-C', repo, ...args], { encoding: 'utf8' });
const revision = git(upstream, ['rev-parse', '--verify', '--end-of-options', ref + '^{commit}']).trim();
if (mode === '--write' && git(directory, ['status', '--porcelain']).trim()) {
  throw Error('Sync requires a clean Edge checkout');
}

function cut(source, anchor, replacement) {
  if (!anchor.test(source)) throw Error('Upstream packaging rule changed: ' + anchor);
  return source.replace(anchor, replacement);
}

const licenseManifest = "Get-Content -LiteralPath (Join-Path $PSScriptRoot 'windows-native-licenses.json') -Raw | ConvertFrom-Json -AsHashtable";
const projection = {
  'archive-linux-native.sh': (s) => s,
  'build-linux-native-binaries.sh': (s) => {
    s = cut(s, /^output=.*$/m, 'mkdir -p "${2:?Specify the binary output directory}"\noutput=$(cd "$2" && pwd)');
    s = cut(s, /^revision=.*$/m, 'revision=${3:-$(git -C "$repo" rev-parse HEAD)}\ncase "$revision" in *[!a-zA-Z0-9._-]*) echo "Invalid build revision" >&2; exit 1;; esac');
    return cut(s, /\nmkdir -p "\$output"\n/, '\n');
  },
  'compile-windows-icon.ps1': (s) => s,
  'create-macos-dmg.sh': (s) => s,
  'fetch-linux-native.sh': (s) => s,
  'fetch-macos-native.sh': (s) => s,
  'linux-native-dependencies.json': (s) => s,
  'linux-native-dependencies.mjs': (s) => s,
  'linux-native-run-header.sh': (s) => s,
  'macos-applications-alias.swift': (s) => s,
  'macos-dmg-artwork.swift': (s) => s,
  'macos-dmg-layout.py': (s) => s,
  'macos-native-dependencies.json': (s) => s,
  'macos-native-dependencies.mjs': (s) => s,
  'package-native-app-examples.ps1': (s) => s,
  'package-version.mjs': (s) => s,
  'prepare-macos-postgres.mjs': (s) => s,
  'seal-linux-native.mjs': (s) => s,
  'seal-windows-file-digests.mjs': (s) => s,
  'stage-native-postgres.mjs': (s) => s,
  'test-linux-native-platform.mjs': (s) => {
    s = cut(s, /'darwin\/arm64', 'windows\/amd64'/, "'darwin/arm64', 'darwin/amd64', 'windows/amd64'");
    return cut(s, /\/Unsupported package combination\//, "edition === 'enterprise' ? /Unknown edition/ : /Unsupported package combination/");
  },
  'test-linux-native-uninstall.mjs': (s) => s,
  'windows-native-dependencies.json': (s) => s,
  'windows-native-installer.go': (s) => s,
  'windows-native-installer_test.go': (s) => s,
  'windows-native-upgrade.go': (s) => cut(s, /nativedesktop\.DefaultSiteProfile/, 'nativedesktop.LegacySiteProfile'),
  'windows-native.manifest': (s) => s,

  'assert-windows-native-payload.ps1': (s) => s,
  'product-package.mjs': (s) => {
    s = cut(s, /'ali-prod'/, "'aws-prod'");
    s = cut(s, /\{ crossMac = false \}/, '{ crossMac = false, sourceRevision }');
    s = cut(s, /const revision=execFileSync/, `if (sourceRevision !== undefined && (manifest.kind !== 'edge-container' || !/^(local|[0-9a-f]{40})$/.test(sourceRevision))) throw Error('Invalid container source revision');
  const revision=sourceRevision ?? execFileSync`);
    return cut(s, /const dirty=Boolean/, "const dirty=sourceRevision !== undefined ? sourceRevision === 'local' : Boolean");
  },
  'test-windows-native-defender.ps1': (s) => s,
  'package.mjs': (s) => {
    s = cut(s, /^import .*package-k3s\.mjs';\n/m, '');
    s = cut(s, /\[--web DIR\]/, '[--web DIR] [--pnpm DIR]');
    s = cut(s, /^const run=/m, "if(options.pnpm)process.env.TIER0_PNPM_ROOT=path.resolve(options.pnpm);\n$&");
    s = cut(s, /--edition edge\|enterprise/, '--edition edge');
    s = cut(s, /--deployment native\|k3s/, '--deployment native');
    s = cut(s, /\\nK3s adds [^']+/, '');
    s = cut(s, /\|\|key==='--offline'/, '');
    s = cut(s, /,'--version'.*?'--ignorefile'/, '');
    return cut(s, / else if\(plan\.packageBackend==='k3s'\) \{[\s\S]*?\n\} else throw/, ' else throw');
  },
  'package-linux-native.sh': (s) => {
    return cut(s, /for pair in mqtt-native:mqtt; do/, 'node "$repo/scripts/deploy/stage-native-app-tools.mjs" "$payload" "linux/$arch" "$cache/$node_dir/lib/node_modules/npm"\n$&');
  },
  'package-macos-native.sh': (s) => {
    s = cut(s, /:-ali-prod/, ':-aws-prod');
    s = cut(s, /^# JS CLIs stay portable;.*\n/m, '');
    return cut(s, /for pair in mqtt-native:mqtt; do/, 'node "$repo/scripts/deploy/stage-native-app-tools.mjs" "$payload" "darwin/$arch" "$cache/node-v22.23.1-darwin-$node_arch/lib/node_modules/npm"\n$&');
  },
  'macos-native-app.swift': (s) => s,
  // Edge pins its own public reference DMG and SHA-256 in prepare-macos-cross-cache.sh.
  'seal-macos-native.mjs': (s) => s,
  'verify-macos-cross-dmg.sh': (s) => s,
  'macos-dmg/finder_metadata.go': (s) => s,
  'macos-dmg/go.mod': (s) => s,
  'macos-dmg/go.sum': (s) => s,
  'macos-dmg/main.go': (s) => s,
  'package-windows-native.ps1': (s) => {
    s = cut(s, /Only portable Node source App ZIPs are supported; Docker images are not executed/, 'Supports Node source and compatible prebuilt App ZIPs without a Docker runtime');
    s = cut(s, /\[ValidateSet\('enterprise','edge'\)\]\[string\]\$Edition = 'enterprise'/, "[ValidateSet('edge')][string]$Edition = 'edge'");
    s = cut(s, /^Copy-Item [^\n]*'deploy\/windows-native\/VALIDATION\.md'[^\n]*\n/m, '');
    return cut(s, /^Copy-Tree \(Join-Path \$CacheRoot 'licenses'\) \(Join-Path \$OutputRoot 'licenses'\)$/m, [
      '$licenses = ' + licenseManifest,
      "$licenseTarget = Join-Path $OutputRoot 'licenses'",
      'New-Item -ItemType Directory -Force -Path $licenseTarget | Out-Null',
      'foreach ($name in $licenses.Keys) {',
      '  Copy-Item -LiteralPath (Join-Path $CacheRoot "licenses/$name") -Destination $licenseTarget',
      '}',
    ].join('\n'));
  },
  'seal-windows-native.ps1': (s) => cut(s,
    /if \(\$manifest\.productEdition -notin @\('edge','enterprise'\)\) \{ throw 'Payload productEdition must be edge or enterprise\.' \}/,
    "if ($manifest.productEdition -ne 'edge') { throw 'Payload productEdition must be edge.' }"),
  'test-windows-native-uninstall.ps1': (s) => s,
  'fetch-windows-native.ps1': (s) => cut(s, /^\$licenses = @\{[\s\S]*?^\}$/m, '$licenses = ' + licenseManifest),
};

const updates = [];
for (const [name, project] of Object.entries(projection)) {
  const upstreamFile = git(upstream, ['show', revision + ':scripts/deploy/' + name]).replaceAll('\r\n', '\n');
  const source = project(upstreamFile).replace(/-X backend\/internal\/runtimeenv\.BuildEdition=[^\s]+[ \t]+/g, '');
  if (source.includes('runtimeenv.BuildEdition')) throw Error('Unrecognized edition override in ' + name);
  const target = path.join(directory, name);
  if (!existsSync(target) || readFileSync(target, 'utf8').replaceAll('\r\n', '\n') !== source) {
    const mode = git(upstream, ['ls-tree', revision, '--', 'scripts/deploy/' + name]).startsWith('100755') ? 0o755 : 0o644;
    updates.push({ target, source, name, mode });
  }
}
for (const { target, source, name, mode: fileMode } of updates) {
  console.log((mode === '--write' ? 'Updated ' : 'Differs ') + name);
  if (mode === '--write') {
    mkdirSync(path.dirname(target), { recursive: true });
    writeFileSync(target, source, { mode: fileMode });
  }
}
if (mode === '--check' && updates.length) process.exitCode = 1;
if (!updates.length) console.log('Edge packagers match the reviewed projection of ' + revision);

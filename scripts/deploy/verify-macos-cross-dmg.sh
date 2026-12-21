#!/usr/bin/env bash
set -euo pipefail
if [[ ${1:-} == --help || $# != 1 ]]; then
  echo 'Usage: verify-macos-cross-dmg.sh DMG (with SHA256SUMS in the same directory)'
  exit 0
fi
[[ $(uname -s) == Darwin ]] || { echo 'Verify on macOS' >&2; exit 1; }
dmg="$(cd "$(dirname "$1")" && pwd)/$(basename "$1")"
(cd "$(dirname "$dmg")"; shasum -a 256 -c SHA256SUMS)
hdiutil verify "$dmg"
mount=$(mktemp -d "${TMPDIR:-/tmp}/tier0-cross-dmg.XXXXXX")
cleanup() {
  hdiutil detach "$mount" >/dev/null 2>&1 || true
  rmdir "$mount"
}
trap cleanup EXIT
hdiutil attach -readonly -nobrowse -noautoopen -mountpoint "$mount" "$dmg" >/dev/null
[[ -s "$mount/.DS_Store" ]]
app="$mount/Tier0 Edge.app"
legacy=$(readlink "$app")
setup="$mount/${legacy%%/*}"
[[ "$legacy" == "${legacy%%/*}/Contents/Helpers/Tier0 Edge.app" && -d "$app" && ! -e "$mount/Applications" ]]
ls -ldO "$app" | grep -qw hidden
[[ $(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$setup/Contents/Info.plist") == cn.tier0.edge.native.setup ]]
codesign --verify --deep --strict "$setup"
codesign --verify --deep --strict "$app"
runtime="$app/Contents/Resources/runtime"
"$runtime/node/node" --input-type=module - "$runtime" "$setup" <<'JS'
import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import {execFileSync} from 'node:child_process';
const root = process.argv[2];
const setup = process.argv[3];
const manifest = JSON.parse(fs.readFileSync(path.join(root,'package.json'),'utf8'));
const distribution = manifest.distribution;
const layout = {'zh-CN': ['安装.app', '安装说明.txt'], en: ['Install.app', 'Read Me.txt']};
const [setupName, readmeName] = layout[manifest.defaultLanguage];
assert.equal(path.basename(setup), setupName);
assert.ok(fs.statSync(path.join(path.dirname(setup), readmeName)).size > 0);
assert.equal(distribution.edition, 'edge');
assert.equal(distribution.platform, process.arch === 'x64' ? 'darwin/amd64' : 'darwin/arm64');
assert.equal(distribution.deployment, 'native');
assert.equal(manifest.sourceDirty, false);
const run = (file, arg) => execFileSync(path.join(root,file),[arg],{encoding:'utf8',timeout:15000}).trim();
for (const file of ['native-launcher', ...distribution.components.filter(c => ['backend','fleet','executor','modbus'].includes(c.id)).map(c => c.artifact)]) {
  const actual = JSON.parse(run(file,'--product-identity'));
  for (const key of ['edition','platform','deployment','productVersion','codeVersion']) assert.equal(actual[key], distribution[key], file);
}
for (const c of distribution.components.filter(c => ['postgres','nats','node'].includes(c.id))) {
  let version = run(c.artifact, '--version');
  let expected = c.version;
  if (c.id === 'node') version = version.replace(/^v/,'');
  if (c.id === 'postgres') {
    // The bundled runtime prints a vendor suffix after the PostgreSQL version.
    const vendorSuffix = / \(Postgres\.app\)$/;
    version = version.replace(vendorSuffix, '');
    expected = expected.replace(vendorSuffix, '');
  }
  assert.equal(version, expected, c.artifact);
}
for (const [file,sha256] of Object.entries(manifest.files)) {
  assert.equal(crypto.createHash('sha256').update(fs.readFileSync(path.join(root,file))).digest('hex'),sha256,file);
}
console.log('Verified target identities and', Object.keys(manifest.files).length, 'payload files for', manifest.packageVersion);
JS

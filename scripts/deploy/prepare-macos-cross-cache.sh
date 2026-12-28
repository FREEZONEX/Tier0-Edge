#!/usr/bin/env bash
set -euo pipefail
if [[ ${1:-} == --help || $# -lt 1 || $# -gt 3 ]]; then
  echo 'Usage: prepare-macos-cross-cache.sh NEW_CACHE [TIER0_EDGE_REFERENCE_DMG] [arm64|amd64]'
  echo 'Intel requires the versioned reference DMG and its pinned TIER0_MACOS_REFERENCE_SHA256.'
  exit 0
fi
[[ $(uname -s)/$(uname -m) == Linux/x86_64 ]] || { echo 'Linux x64 required' >&2; exit 1; }
repo=$(cd "$(dirname "$0")/../.." && pwd)
cache=$1
reference=${2:-}
arch=${3:-arm64}
case $arch in arm64|amd64) ;; *) echo 'Expected arm64 or amd64' >&2; exit 1;; esac
# Pin the same v3.0.0 revision 109 payload on both mirrors.
reference_hash=ae29062835d56f41bbf44002d675210a8acbcad9cf78a64a97942b9c0823a2af
if [[ $arch == amd64 ]]; then
  name=$(basename -- "$reference")
  if [[ ! $name =~ ^Tier0-Edge-(v?[0-9]+\.[0-9]+\.[0-9]+(-r[0-9]+)?(-[0-9a-f]{6})?)-macOS-amd64\.dmg$ ]]; then
    echo 'Use a versioned Intel Tier0 Edge reference DMG' >&2
    exit 1
  fi
  reference_hash=${TIER0_MACOS_REFERENCE_SHA256:-}
  [[ $reference_hash =~ ^[0-9a-f]{64}$ ]] || { echo 'Pin the Intel reference DMG SHA-256' >&2; exit 1; }
fi
[[ ! -e "$cache" && ! -L "$cache" ]] || { echo 'Cache directory must be new' >&2; exit 1; }
mkdir -p "$(dirname "$cache")"
cache=$(realpath -m "$cache")
work=$(mktemp -d "$(dirname "$cache")/.macos-cross.XXXXXX")
trap 'rm -rf -- "$work"' EXIT
inputs="$work/inputs"
output="$work/cache"
mkdir -p "$inputs" "$output/licenses" "$output/artwork"
# The pinned native DMG supplies prebuilt PostgreSQL/TimescaleDB and design
# assets. All Tier0 executables are rebuilt from the selected source checkout.
if [[ -z $reference ]]; then
  reference="$inputs/Tier0-Edge-macOS-arm64.dmg"
  if ! curl -fL --connect-timeout 10 -o "$reference" \
    'https://tier0-edge-download.oss-cn-hangzhou.aliyuncs.com/edge/cn/prod/v3.0.0-revision-109-Tier0-Edge-macOS-arm64.dmg'; then
    curl -fL --retry 3 -H 'Accept: application/octet-stream' -o "$reference" \
      'https://api.github.com/repos/FREEZONEX/Tier0-Edge/releases/assets/826279437'
  fi
fi
printf '%s  %s\n' "$reference_hash" "$reference" | sha256sum -c
node --input-type=module - "$(node "$repo/scripts/deploy/macos-native-dependencies.mjs" "$arch")" "$inputs" <<'JS'
import fs from 'node:fs';
import crypto from 'node:crypto';
import path from 'node:path';
import {execFileSync} from 'node:child_process';
const names = new Set(['node-mac.tar.gz', 'nats-mac.tar.gz']);
for (const dep of JSON.parse(process.argv[2])) {
  if (!names.has(dep.name)) continue;
  const file = path.join(process.argv[3], dep.name);
  execFileSync('curl', ['-fL', '--retry', '3', '-o', file, dep.url.startsWith('https://github.com/') ? dep.url+'?download=1' : dep.url], {stdio: 'inherit'});
  if (crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex') !== dep.sha256) {
    throw Error('Checksum mismatch: ' + dep.name);
  }
}
JS
listing=$(7z l -slt "$reference")
mapfile -t runtimes < <(sed -nE 's@^Path = ((.*/)?Tier0 Edge\.app/Contents/Resources/runtime)/postgres/bin/postgres$@\1@p' <<<"$listing")
if (( ${#runtimes[@]} != 1 )); then
  echo 'Reference DMG must contain exactly one Tier0 Edge PostgreSQL payload' >&2
  exit 1
fi
runtime=${runtimes[0]}
resources=${runtime%/runtime}
7z x -y -sns -o"$inputs/dmg" "$reference" "$runtime/postgres/*" "$runtime/licenses/PostgresApp-Credits.rtf" \
  "$runtime/licenses/TimescaleDB-LICENSE.txt" "$runtime/licenses/TimescaleDB-TSL-LICENSE.txt" \
  "$resources/Tier0Edge.icns" "$resources/favicon.ico" >/dev/null
mv "$inputs/dmg/$runtime/postgres" "$output/postgres"
cp "$inputs/dmg/$runtime/licenses/"* "$output/licenses/"
cp "$inputs/dmg/$resources/"{Tier0Edge.icns,favicon.ico} "$output/artwork/"
for name in node-mac.tar.gz nats-mac.tar.gz; do tar -xzf "$inputs/$name" -C "$output"; done
bash "$repo/backend/camera-ffmpeg/build.sh" fetch "$output"
printf '%s\n' "$arch" > "$output/architecture"
(cd "$output"; find . -type f -print0 | sort -z | xargs -0 sha256sum > "$work/SHA256SUMS")
mv "$work/SHA256SUMS" "$output/"
mv -T --no-clobber "$output" "$cache"
[[ ! -e "$output" ]] || { echo 'Cache was created concurrently' >&2; exit 1; }
echo "Cross-build inputs ready: $cache"

#!/usr/bin/env bash
set -euo pipefail
if [[ ${1:-} == --help || $# != 1 ]]; then
  echo 'Usage: fetch-macos-native.sh CACHE (Intel or Apple Silicon Mac, Xcode and Node required)'
  exit 0
fi
[[ $(uname -s) == Darwin ]] || { echo 'macOS required' >&2; exit 1; }
cpu=$(uname -m)
case $cpu in
  arm64) arch=arm64; node_arch=arm64;;
  x86_64) arch=amd64; node_arch=x64;;
  *) echo "Unsupported macOS architecture: $cpu" >&2; exit 1;;
esac
repo=$(cd "$(dirname "$0")/../.." && pwd)
mkdir -p "$1"
cache=$(cd "$1" && pwd)
bash "$repo/backend/camera-ffmpeg/build.sh" fetch "$cache"
helper="$repo/scripts/deploy/macos-native-dependencies.mjs"
if [[ -f $cache/dependencies-ready.json ]]; then
  node "$helper" "$arch" "$cache" >/dev/null
  echo "Dependencies ready: $cache"
  exit 0
fi
plan=$(node "$helper" "$arch")
node --input-type=module - "$plan" "$cache" <<'JS'
import fs from 'node:fs';import crypto from 'node:crypto';import path from 'node:path';import {execFileSync} from 'node:child_process';
for(const dep of JSON.parse(process.argv[2])){
 const file=path.join(process.argv[3],dep.name);
 if(!fs.existsSync(file)){execFileSync('curl',['-fL','--retry','3','-o',file+'.partial',dep.url],{stdio:'inherit'});fs.renameSync(file+'.partial',file);}
 if(crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex')!==dep.sha256)throw Error('Checksum mismatch: '+dep.name);
}
JS
cd "$cache"
if [[ ! -f dependencies-ready.json ]]; then
  for target in postgres timescaledb-2.20.0 "node-v22.23.1-darwin-$node_arch" "nats-server-v2.15.2-darwin-$arch" cmake-3.31.6-macos-universal; do
    [[ ! -e $target ]] || { echo "Partial cache retained: $target; use a new cache directory or diagnose before retrying"; exit 1; }
  done
  mkdir -p pg-mount
  hdiutil attach -readonly -nobrowse -mountpoint "$cache/pg-mount" postgres-mac17.dmg
  trap 'hdiutil detach "$cache/pg-mount" >/dev/null 2>&1 || true' EXIT
  ditto pg-mount/Postgres.app/Contents/Versions/17 postgres
  cp pg-mount/Postgres.app/Contents/Resources/Credits.rtf PostgresApp-Credits.rtf
  hdiutil detach "$cache/pg-mount"
  trap - EXIT
  for archive in timescale-mac.tar.gz node-mac.tar.gz nats-mac.tar.gz cmake-mac.tar.gz; do tar xzf "$archive"; done
  export PATH="$cache/cmake-3.31.6-macos-universal/CMake.app/Contents/bin:$PATH"
  cd timescaledb-2.20.0
  ./bootstrap -DPG_CONFIG="$cache/postgres/bin/pg_config" -DREGRESS_CHECKS=OFF -DWARNINGS_AS_ERRORS=OFF \
    -DCMAKE_OSX_ARCHITECTURES="$cpu" -DCMAKE_OSX_DEPLOYMENT_TARGET=13.0 \
    -DCMAKE_C_FLAGS="-I$cache/postgres/include" -DCMAKE_MODULE_LINKER_FLAGS="-L$cache/postgres/lib"
  cmake --build build -j4
  cmake --install build
  printf '%s\n' "$plan" > "$cache/dependencies-ready.json"
fi
echo "Dependencies ready: $cache"

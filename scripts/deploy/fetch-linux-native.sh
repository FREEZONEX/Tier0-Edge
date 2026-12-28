#!/usr/bin/env bash
set -euo pipefail
if [[ ${1:-} == --help || $# -lt 1 || $# -gt 2 ]]; then
  echo 'fetch-linux-native.sh CACHE [amd64|arm64] (matching Ubuntu 24.04 build host)'
  echo 'Build dependencies: build-essential curl ca-certificates git cmake bison flex zlib1g-dev libssl-dev pkg-config xz-utils bzip2 nodejs util-linux'
  exit 0
fi
[[ $(uname -s) == Linux ]] || { echo 'Linux build host required' >&2; exit 1; }
case $(uname -m) in x86_64) host_arch=amd64;; aarch64|arm64) host_arch=arm64;; *) echo 'Linux AMD64 or ARM64 required' >&2; exit 1;; esac
arch=${2:-$host_arch}
[[ $arch == "$host_arch" ]] || { echo "Build $arch dependencies on a matching host; current host is $host_arch" >&2; exit 1; }
source /etc/os-release
[[ $ID == ubuntu && $VERSION_ID == 24.04 ]] || { echo 'Ubuntu 24.04 build host required' >&2; exit 1; }
repo=$(cd "$(dirname "$0")/../.." && pwd)
helper="$repo/scripts/deploy/linux-native-dependencies.mjs"
plan=$(node "$helper" plan "$arch")
mkdir -p "$1"
cache=$(cd "$1" && pwd)
bash "$repo/backend/camera-ffmpeg/build.sh" fetch "$cache"
exec 9>"$cache/.dependencies.lock"
flock -n 9 || { echo 'Dependency cache is already being prepared' >&2; exit 1; }
if [[ -e $cache/dependencies-ready.json ]]; then
  node "$helper" verify-ready "$cache" "$arch"
  exit 0
fi
shopt -s nullglob
for item in "$cache/postgres" "$cache"/node-v*-linux-* "$cache"/nats-server-v*-linux-*; do
  [[ ! -e $item && ! -L $item ]] || { echo "Partial or unmarked cache retained: $item; use a new cache" >&2; exit 1; }
done
shopt -u nullglob
mkdir -p "$cache/downloads"
node --input-type=module - "$plan" "$cache/downloads" <<'JS'
import fs from 'node:fs';import crypto from 'node:crypto';import path from 'node:path';import {execFileSync} from 'node:child_process';
for(const dep of JSON.parse(process.argv[2]).dependencies){
 const file=path.join(process.argv[3],dep.name);
 if(!fs.existsSync(file)){execFileSync('curl',['-fL','--retry','3','-o',file+'.partial',dep.url],{stdio:'inherit'});fs.renameSync(file+'.partial',file);}
 if(crypto.createHash('sha256').update(fs.readFileSync(file)).digest('hex')!==dep.sha256)throw Error('Checksum mismatch: '+dep.name);
}
JS
mapfile -t artifacts < <(node -e 'const p=JSON.parse(process.argv[1]);for(const id of ["postgres","timescale","node","nats"])console.log(p.dependencies.find(d=>d.id===id).name);console.log(p.buildTarget.cflags)' "$plan")
postgres_archive=${artifacts[0]}
timescale_archive=${artifacts[1]}
node_archive=${artifacts[2]}
nats_archive=${artifacts[3]}
export CFLAGS=${artifacts[4]}
export CXXFLAGS=$CFLAGS
build=$(mktemp -d)
echo "Dependency build evidence: $build"
tar -xf "$cache/downloads/$node_archive" -C "$cache"
tar -xf "$cache/downloads/$nats_archive" -C "$cache"
tar -xf "$cache/downloads/$postgres_archive" -C "$build"
tar -xf "$cache/downloads/$timescale_archive" -C "$build"
jobs=${BUILD_JOBS:-4}
(
  cd "$build/${postgres_archive%.tar.*}"
  ./configure --prefix="$cache/postgres" --datadir="$cache/postgres/share/postgresql" --without-icu --without-readline --with-ssl=openssl
  make -j"$jobs"
  make install
  make -C contrib/pg_stat_statements -j"$jobs"
  make -C contrib/pg_stat_statements install
)
(
  cd "$build/${timescale_archive%.tar.*}"
  ./bootstrap -DPG_CONFIG="$cache/postgres/bin/pg_config" -DREGRESS_CHECKS=OFF -DWARNINGS_AS_ERRORS=OFF
  cmake --build build -j"$jobs"
  cmake --install build
)
mkdir -p "$cache/licenses"
cp "$build/${postgres_archive%.tar.*}/COPYRIGHT" "$cache/licenses/PostgreSQL-COPYRIGHT.txt"
cp "$build/${timescale_archive%.tar.*}/LICENSE" "$cache/licenses/TimescaleDB-LICENSE.txt"
cp "$build/${timescale_archive%.tar.*}/tsl/LICENSE-TIMESCALE" "$cache/licenses/TimescaleDB-TSL-LICENSE.txt"
[[ $(node "$helper" plan "$arch") == "$plan" ]] || { echo 'Dependency manifest changed during the build; use a new cache' >&2; exit 1; }
node "$helper" write-ready "$cache" "$arch"
echo "Dependencies ready: $cache"

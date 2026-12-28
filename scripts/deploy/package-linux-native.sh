#!/usr/bin/env bash
set -euo pipefail
if [[ ${1:-} == --help || $# -lt 3 ]]; then
  echo 'package-linux-native.sh CACHE NEW_OUTPUT WEB_DIST [PREBUILT_BIN]'
  exit 0
fi
[[ $(uname -s) == Linux ]] || { echo 'Linux build host required' >&2; exit 1; }
case $(uname -m) in
  x86_64) arch=amd64;;
  aarch64|arm64) arch=arm64;;
  *) echo 'Linux AMD64 or ARM64 required' >&2; exit 1;;
esac
source /etc/os-release
[[ $ID == ubuntu && $VERSION_ID == 24.04 ]] || { echo 'Build this package on Ubuntu 24.04' >&2; exit 1; }
command -v patchelf >/dev/null || { echo 'Install patchelf on the Linux build host' >&2; exit 1; }
repo=$(cd "$(dirname "$0")/../.." && pwd)
cache=$(cd "$1" && pwd)
out=$2
web=$(cd "$3" && pwd)
[[ ! -e $out && ! -L $out ]] || { echo 'Output must be new' >&2; exit 1; }
node "$repo/scripts/deploy/linux-native-dependencies.mjs" verify-ready "$cache" "$arch"
dependency_plan=$(node "$repo/scripts/deploy/linux-native-dependencies.mjs" plan "$arch")
node_dir=$(printf '%s' "$dependency_plan" | node -p 'JSON.parse(require("fs").readFileSync(0,"utf8")).dependencies.find(d=>d.id==="node").name.replace(/\.tar\.xz$/,"")')
nats_dir=$(printf '%s' "$dependency_plan" | node -p 'JSON.parse(require("fs").readFileSync(0,"utf8")).dependencies.find(d=>d.id==="nats").name.replace(/\.tar\.gz$/,"")')
export PATH="$cache/$node_dir/bin:$PATH"
version=$(node "$repo/scripts/deploy/product-package.mjs" plan edge "linux/$arch" native | node -p 'JSON.parse(require("fs").readFileSync(0,"utf8")).productVersion')
mkdir -p "$out"
out=$(cd "$out" && pwd)
payload="$out/payload"
mkdir -p "$payload/backend" "$payload/node/node_modules" "$payload/nats" "$payload/licenses"
if [[ $# -gt 3 ]]; then
  bins=$(cd "$4" && pwd)
else
  bins="$out/build-bin"
  bash "$repo/scripts/deploy/build-linux-native-binaries.sh" "$arch" "$bins"
fi
for name in backend stream-executor source-runtime fleet-agent; do cp "$bins/$name" "$payload/backend/"; done
bash "$repo/backend/camera-ffmpeg/build.sh" "linux/$arch" "$payload" "$cache"
cp "$bins/native-launcher" "$payload/"
chmod 755 "$payload/native-launcher" "$payload/backend/"{backend,stream-executor,source-runtime,fleet-agent}
cp -R "$repo/backend/etc" "$payload/backend/etc"
cp "$repo/backend/etc/backend.yaml" "$payload/backend/backend.template.yaml"
cp -R "$repo/backend/http" "$payload/backend/http"
cp -R "$web" "$payload/web"
cp "$cache/$node_dir/bin/node" "$payload/node/node"
node "$repo/scripts/deploy/stage-native-app-tools.mjs" "$payload" "linux/$arch" "$cache/$node_dir/lib/node_modules/npm"
for pair in mqtt-native:mqtt; do
  source=${pair%%:*}; target=${pair#*:}; mkdir "$payload/$target"
  cp "$repo/runtime/$source/"*.mjs "$repo/runtime/$source/"*.json "$payload/$target/"
  (cd "$payload/$target"; npm ci --omit=dev --no-audit --no-fund)
done
cp "$cache/$nats_dir/nats-server" "$payload/nats/"
cp -RL "$cache/postgres" "$payload/postgres"
node "$repo/scripts/deploy/stage-native-postgres.mjs" trim linux "$payload"
# Dereference only dependencies assembled in the new payload, never customer data.
find "$payload" -type l | while IFS= read -r link; do
  resolved=$(realpath "$link")
  [[ $resolved == "$payload/"* ]] || { echo "Escaping dependency link: $link" >&2; exit 1; }
  cp --remove-destination "$resolved" "$link"
done
cp "$cache/licenses/"* "$payload/licenses/"
cp "$cache/$node_dir/LICENSE" "$payload/licenses/Node-LICENSE.txt"
cp "$cache/$nats_dir/LICENSE" "$payload/licenses/NATS-LICENSE.txt"
printf '%s\n' "$dependency_plan" > "$payload/licenses/dependency-sources.json"
cp "$repo/deploy/linux-native/"* "$payload/"
chmod 755 "$payload/install.sh" "$payload/tier0"
node "$repo/scripts/deploy/seal-linux-native.mjs" "$payload"
node "$payload/verify-package.mjs" "$payload"
if [[ ${TIER0_LINUX_NATIVE_PAYLOAD_ONLY:-0} != 1 ]]; then
  bash "$repo/scripts/deploy/archive-linux-native.sh" "$out" "$arch"
fi

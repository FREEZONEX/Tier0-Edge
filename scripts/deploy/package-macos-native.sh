#!/usr/bin/env bash
set -euo pipefail
if [[ ${1:-} == --help || $# -lt 3 ]]; then
  echo 'Usage: package-macos-native.sh CACHE NEW_OUTPUT WEB_DIST [PREBUILT_BIN]'
  echo 'Build on Intel or Apple Silicon Mac, or Linux x64 (set TIER0_MACOS_ARCH=amd64 for Intel).'
  exit 0
fi
host="$(uname -s)/$(uname -m)"
case $host in
  Darwin/arm64) arch=arm64;;
  Darwin/x86_64) arch=amd64;;
  Linux/x86_64) arch=${TIER0_MACOS_ARCH:-arm64};;
  *) echo 'Build on Intel or Apple Silicon Mac, or Linux x64' >&2; exit 1;;
esac
case $arch in
  arm64) cpu=arm64; node_arch=arm64;;
  amd64) cpu=x86_64; node_arch=x64;;
  *) echo 'Unsupported macOS target architecture' >&2; exit 1;;
esac
[[ ${TIER0_MACOS_ARCH:-$arch} == "$arch" ]] || { echo 'Requested macOS architecture does not match the build host' >&2; exit 1; }
repo=$(cd "$(dirname "$0")/../.." && pwd)
cache=$(cd "$1" && pwd)
out=$2
web=$(cd "$3" && pwd)
[[ ! -e "$out" && ! -L "$out" ]] || { echo 'Output must be new' >&2; exit 1; }
swiftc=(swiftc)
clang=(clang)
if [[ $host == Linux/x86_64 ]]; then
  [[ $# == 3 ]] || { echo 'Linux cross-build compiles its Go binaries from the current checkout' >&2; exit 1; }
  if [[ -n ${TIER0_MACOS_SDK:-} ]]; then
    sdk=$TIER0_MACOS_SDK
    swift_root=${TIER0_MACOS_SWIFT_ROOT:?Set TIER0_MACOS_SWIFT_ROOT to the Linux Swift toolchain usr directory}
    swift_resource=${TIER0_MACOS_SWIFT_RESOURCE:?Set TIER0_MACOS_SWIFT_RESOURCE to the Darwin Swift resource directory}
    linker=${TIER0_MACOS_LD64:-/usr/lib/llvm-19/bin/ld64.lld}
    shims="$sdk/usr/lib/swift/shims"
    [[ -f "$shims/module.modulemap" && -d "$swift_resource/macosx" && -x "$linker" ]] ||
      { echo 'Incomplete macOS SDK, Darwin Swift resources, or ld64 toolchain' >&2; exit 1; }
    swiftc=("$swift_root/bin/swiftc" -sdk "$sdk" -resource-dir "$swift_resource" -I "$shims"
      -Xcc "-fmodule-map-file=$shims/module.modulemap" -Xclang-linker "--ld-path=$linker" -Xclang-linker -mlinker-version=1115.7.3)
    if [[ -n ${TIER0_MACOS_SWIFT_MODULE_CACHE:-} ]]; then
      swiftc+=(-module-cache-path "$TIER0_MACOS_SWIFT_MODULE_CACHE")
    fi
    clang=("$swift_root/bin/clang" -isysroot "$sdk" "--ld-path=$linker" -mlinker-version=1115.7.3)
  else
    swiftc=("${TIER0_MACOS_SWIFTC:-$cpu-apple-macos-swiftc}")
    clang=("${TIER0_MACOS_CLANG:-$cpu-apple-macos-clang}")
  fi
  for tool in "${swiftc[0]}" "${clang[0]}" rcodesign; do
    command -v "$tool" >/dev/null || { echo "Missing macOS cross-build tool: $tool" >&2; exit 1; }
  done
  (cd "$cache"; sha256sum -c --quiet SHA256SUMS)
  if [[ -f "$cache/architecture" ]]; then
    [[ $(cat "$cache/architecture") == "$arch" ]] || { echo 'macOS cross cache architecture mismatch' >&2; exit 1; }
  elif [[ $arch != arm64 ]]; then
    echo 'Intel requires an amd64 macOS cross cache' >&2; exit 1
  fi
  dependencies=$(node "$repo/scripts/deploy/macos-native-dependencies.mjs" "$arch")
else
  export PATH="$cache/node-v22.23.1-darwin-$node_arch/bin:$PATH"
  dependencies=$(node "$repo/scripts/deploy/macos-native-dependencies.mjs" "$arch" "$cache")
fi
mkdir -p "$out"
out=$(cd "$out" && pwd)
plan=$(node "$repo/scripts/deploy/product-package.mjs" plan edge "darwin/$arch" native)
version=$(printf '%s' "$plan" | node -e 'let b="";process.stdin.on("data",d=>b+=d).on("end",()=>console.log(JSON.parse(b).productVersion))')
revision=$(node "$repo/scripts/deploy/product-package.mjs" source-revision)
policy_key=$(node "$repo/scripts/deploy/product-package.mjs" release-policy-key)
package_version=$(node "$repo/scripts/deploy/product-package.mjs" build-version)
image="$out/image"
setup="$out/setup.app"
app="$setup/Contents/Helpers/Tier0 Edge.app"
payload="$app/Contents/Resources/runtime"
mkdir -p "$payload/backend" "$app/Contents/MacOS" "$payload/licenses" "$payload/node/node_modules"
if [[ $# -gt 3 ]]; then
  bins=$(cd "$4" && pwd)
else
  bins="$out/build-bin"
  mkdir "$bins"
  (cd "$repo/backend"
    # Keep the backend and Fleet JSON dependencies on the module's Go version.
    go_version=$(awk '$1 == "go" { print $2; exit }' go.mod)
    export GOTOOLCHAIN="${GOTOOLCHAIN:-go$go_version}"
    for entry in 'backend:.' 'stream-executor:./cmd/stream-executor' 'source-runtime:./cmd/source-runtime' 'fleet-agent:./fleet-agent/cmd/fleet-agent' 'native-launcher:./cmd/native-launcher'; do
      name=${entry%%:*}; source=${entry#*:}
      CGO_ENABLED=0 GOOS=darwin GOARCH="$arch" go build -trimpath -tags ts_omit_useproxy -ldflags "-s -w -X backend/internal/runtimeenv.BuildDeployment=native -X backend/internal/runtimeenv.BuildVersion=$version -X backend/internal/runtimeenv.BuildRevision=$revision -X backend/internal/nativedesktop.SitePins=${TIER0_NATIVE_SITE_PINS:-} -X backend/internal/nativeupgrade.ReleasePolicyPublicKey=$policy_key" -o "$bins/$name" "$source"
    done)
fi
for name in backend stream-executor source-runtime fleet-agent; do cp "$bins/$name" "$payload/backend/"; done
bash "$repo/backend/camera-ffmpeg/build.sh" "darwin/$arch" "$payload" "$cache"
"${clang[@]}" -O2 -Wall -Werror -target "$cpu-apple-macosx13.0" "$repo/runtime/usb-hid-native/reader.c" \
  -framework IOKit -framework CoreFoundation -o "$payload/backend/tier0-hid-reader"
cp "$bins/native-launcher" "$payload/"
chmod 755 "$payload/native-launcher" "$payload/backend/"{backend,stream-executor,source-runtime,fleet-agent}
cp -R "$repo/backend/etc" "$payload/backend/etc"
cp "$repo/backend/etc/backend.yaml" "$payload/backend/backend.template.yaml"
cp -R "$repo/backend/http" "$payload/backend/http"
cp -R "$web" "$payload/web"
cp "$repo/frontend/apps/web/public/favicon.ico" "$payload/favicon.ico"
cp "$payload/favicon.ico" "$app/Contents/Resources/"
cp "$repo"/backend/internal/nativeui/assets/bis-{alert,arrow}.png "$app/Contents/Resources/"
cp -R "$repo/backend/internal/nativeui/assets/edge-tray" "$app/Contents/Resources/"
cp "$cache/node-v22.23.1-darwin-$node_arch/bin/node" "$payload/node/node"
cp "$cache/node-v22.23.1-darwin-$node_arch/LICENSE" "$payload/licenses/Node-LICENSE.txt"
node "$repo/scripts/deploy/stage-native-app-tools.mjs" "$payload" "darwin/$arch" "$cache/node-v22.23.1-darwin-$node_arch/lib/node_modules/npm"
for pair in mqtt-native:mqtt; do
  source=${pair%%:*}; target=${pair#*:}
  mkdir "$payload/$target"
  cp "$repo/runtime/$source/"*.mjs "$repo/runtime/$source/"*.json "$payload/$target/"
  (cd "$payload/$target"; npm ci --omit=dev --no-audit --no-fund --os=darwin --cpu="$node_arch")
done
mkdir "$payload/nats"
cp "$cache/nats-server-v2.15.2-darwin-$arch/nats-server" "$payload/nats/"
cp "$cache/nats-server-v2.15.2-darwin-$arch/LICENSE" "$payload/licenses/NATS-LICENSE.txt"
if [[ -n ${TIER0_NATIVE_POSTGRES_ARCHIVE:-}${TIER0_NATIVE_POSTGRES_SHA256:-} ]]; then
  node "$repo/scripts/deploy/stage-native-postgres.mjs" import darwin "$payload"
else
  if [[ $host == Linux/x86_64 ]]; then
    cp -R "$cache/postgres" "$payload/postgres"
  else
    node "$repo/scripts/deploy/prepare-macos-postgres.mjs" "$cache/postgres" "$payload/postgres" "$cpu"
  fi
  node "$repo/scripts/deploy/stage-native-postgres.mjs" trim darwin "$payload"
fi
if [[ $host == Linux/x86_64 ]]; then
  cp "$cache/licenses/"* "$payload/licenses/"
else
  cp "$cache/timescaledb-2.20.0/LICENSE" "$payload/licenses/TimescaleDB-LICENSE.txt"
  cp "$cache/timescaledb-2.20.0/tsl/LICENSE-TIMESCALE" "$payload/licenses/TimescaleDB-TSL-LICENSE.txt"
  cp "$cache/PostgresApp-Credits.rtf" "$payload/licenses/"
fi
printf '%s\n' "$dependencies" > "$payload/licenses/dependency-sources.json"
if [[ -f "$cache/postgres/share/doc/postgresql/COPYRIGHT" ]]; then cp "$cache/postgres/share/doc/postgresql/COPYRIGHT" "$payload/licenses/PostgreSQL-COPYRIGHT.txt"; fi
"${swiftc[@]}" -O -target "$cpu-apple-macosx13.0" "$repo/scripts/deploy/macos-native-app.swift" -o "$app/Contents/MacOS/Tier0Edge"
if [[ $host == Linux/x86_64 ]]; then
  cmp "$cache/artwork/favicon.ico" "$payload/favicon.ico"
  cp "$cache/artwork/Tier0Edge.icns" "$app/Contents/Resources/Tier0Edge.icns"
else
  swiftc -O "$repo/scripts/deploy/macos-dmg-artwork.swift" -o "$out/dmg-artwork"
  "$out/dmg-artwork" "$out/artwork" "$repo/frontend/apps/web/public/favicon.ico"
  iconutil -c icns "$out/artwork/Tier0Edge.iconset" -o "$app/Contents/Resources/Tier0Edge.icns"
fi
cat > "$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?><!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>CFBundleIdentifier</key><string>cn.tier0.edge.native</string><key>CFBundleName</key><string>Tier0 Edge</string><key>CFBundleExecutable</key><string>Tier0Edge</string><key>CFBundleVersion</key><string>${version%%-r*}</string><key>CFBundleShortVersionString</key><string>${version%%-r*}</string><key>Tier0PackageVersion</key><string>$package_version</string><key>LSMinimumSystemVersion</key><string>13.0</string><key>LSUIElement</key><true/><key>CFBundleIconFile</key><string>Tier0Edge.icns</string></dict></plist>
PLIST
SOURCE_REVISION="$revision" node "$repo/scripts/deploy/seal-macos-native.mjs" "$payload" "$app" "$arch"
# Use the sealed package's locale, the same value read by the tray at runtime.
language=$(node -p 'JSON.parse(require("node:fs").readFileSync(process.argv[1], "utf8")).defaultLanguage' "$payload/package.json")
case $language in
  zh-CN) setup_name='安装'; readme_name='安装说明.txt'; readme_source='README.txt';;
  en) setup_name='Install'; readme_name='Read Me.txt'; readme_source='README.en.txt';;
  *) echo "Unsupported installer language: $language" >&2; exit 1;;
esac
mkdir -p "$image"
cp "$repo/deploy/macos-native/$readme_source" "$image/$readme_name"
mkdir -p "$setup/Contents/MacOS" "$setup/Contents/Resources"
cp "$app/Contents/MacOS/Tier0Edge" "$setup/Contents/MacOS/Tier0Edge"
cp "$app"/Contents/Resources/{Tier0Edge.icns,bis-alert.png,bis-arrow.png} "$setup/Contents/Resources/"
sed "s|cn.tier0.edge.native</string>|cn.tier0.edge.native.setup</string>|; s|<string>Tier0 Edge</string>|<string>$setup_name</string>|" \
  "$app/Contents/Info.plist" > "$setup/Contents/Info.plist"
mv "$setup" "$image/$setup_name.app"
setup="$image/$setup_name.app"
# Older online updaters still read the disk image at this exact path.
ln -s "$setup_name.app/Contents/Helpers/Tier0 Edge.app" "$image/Tier0 Edge.app"
dmg="Tier0-Edge-v$package_version-macOS-$arch.dmg"
if [[ $host == Linux/x86_64 ]]; then
  rcodesign sign --shallow "$setup"
  (cd "$repo/scripts/deploy/macos-dmg"; go run . "$image" "$out/$dmg" "Tier0 Edge $package_version" "$setup_name.app" "$readme_name")
  (cd "$out"; sha256sum "$dmg" > SHA256SUMS)
else
  codesign --force --sign - "$setup"
  codesign --verify --deep --strict "$setup"
  bash "$repo/scripts/deploy/create-macos-dmg.sh" "$image" "$out/$dmg" "Tier0 Edge $package_version" "$cache"
  (cd "$out"; shasum -a 256 "$dmg" > SHA256SUMS)
fi
echo "Ready: $out/$dmg"

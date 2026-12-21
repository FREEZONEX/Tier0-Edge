#!/usr/bin/env bash
set -euo pipefail
out=${1:?Specify the package output directory}
arch=${2:?Specify amd64 or arm64}
header=$(dirname -- "$(realpath -- "$0")")/linux-native-run-header.sh
case "$arch" in
  amd64|arm64) ;;
  *) echo "Unsupported Linux package architecture: $arch" >&2; exit 1 ;;
esac
cd "$out"

node -e '
  const { packageVersion, distribution } = require("./payload/package.json");
  if (distribution?.platform !== "linux/" + process.argv[1] ||
      !/^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$/.test(packageVersion)) {
    throw Error("Invalid Linux package platform or version");
  }
' "$arch"
archive=$(mktemp .tier0-payload.XXXXXX)
trap 'rm -f -- "$archive"' EXIT
if command -v pigz >/dev/null; then
  tar -I pigz -cf "$archive" payload
else
  tar -czf "$archive" payload
fi
installer="Tier0-Edge-linux-$arch.run"
digest=$(sha256sum "$archive")
{
  sed -e "s/@ARCH@/$arch/g" -e "s/@SHA256@/${digest%% *}/g" "$header"
  cat -- "$archive"
} > "$installer"
chmod 0755 -- "$installer"
sha256sum "$installer" > SHA256SUMS
printf 'Ready: %s/%s\n' "$out" "$installer"

#!/usr/bin/env bash
set -euo pipefail
arch=${1:?Specify amd64 or arm64}
mkdir -p "${2:?Specify the binary output directory}"
output=$(cd "$2" && pwd)
repo=$(cd "$(dirname "$0")/../.." && pwd)
version=$(node "$repo/scripts/deploy/product-package.mjs" plan edge "linux/$arch" native | node -p 'JSON.parse(require("fs").readFileSync(0,"utf8")).productVersion')
revision=${3:-$(node "$repo/scripts/deploy/product-package.mjs" source-revision)}
case "$revision" in *[!a-zA-Z0-9._-]*) echo "Invalid build revision" >&2; exit 1;; esac
policy_key=$(node "$repo/scripts/deploy/product-package.mjs" release-policy-key)
site_profile=$(cd "$repo" && node --input-type=module -e 'import {resolveSiteProfile} from "./scripts/deploy/product-package.mjs"; process.stdout.write(resolveSiteProfile(process.env.TIER0_NATIVE_SITE_PROFILE, "edge", "native"));')
cd "$repo/backend"
go_version=$(awk '$1 == "go" { print $2; exit }' go.mod)
export GOTOOLCHAIN="${GOTOOLCHAIN:-go$go_version}"
for entry in 'backend:.' 'stream-executor:./cmd/stream-executor' 'source-runtime:./cmd/source-runtime' 'fleet-agent:./fleet-agent/cmd/fleet-agent' 'native-launcher:./cmd/native-launcher'; do
    name=${entry%%:*}
    source=${entry#*:}
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOARM64=v8.0 go build -trimpath -tags ts_omit_useproxy \
        -ldflags "-s -w -X backend/internal/runtimeenv.BuildDeployment=native -X backend/internal/runtimeenv.BuildVersion=$version -X backend/internal/runtimeenv.BuildRevision=$revision -X backend/internal/runtimeenv.BuildNativeSiteProfile=$site_profile -X backend/internal/nativeupgrade.ReleasePolicyPublicKey=$policy_key" \
        -o "$output/$name" "$source"
done

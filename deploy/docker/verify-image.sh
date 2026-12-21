#!/usr/bin/env bash
# Anonymous verification only. The digest must come from the push receipt.
set -euo pipefail
repo=${1:?Usage: verify-image.sh HOST/PATH VERSION ARCH DIGEST}
tag=${2:?Specify the version}
arch=${3:?Specify amd64 or arm64}
digest=${4:?Specify the pushed manifest digest}
[[ "$repo" == */* && "$tag" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ && "$arch" =~ ^(amd64|arm64)$ && "$digest" =~ ^sha256:[0-9a-f]{64}$ ]] ||
  { echo 'Invalid image repository, version, architecture or digest' >&2; exit 1; }
for ref in "$repo:$tag" "$repo@$digest"; do
  actual=$(skopeo inspect --no-creds --no-tags --format '{{.Os}}/{{.Architecture}} {{.Digest}}' "docker://$ref")
  [[ "$actual" == "linux/$arch $digest" ]] || { echo "Unexpected image for $ref: $actual" >&2; exit 1; }
  echo "$ref $actual"
done

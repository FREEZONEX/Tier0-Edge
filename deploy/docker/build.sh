#!/usr/bin/env bash
# Local builds never contact a registry for a finished Edge image or push outputs.
set -euo pipefail
cd "$(dirname "$0")/../.."
version=$(sed -n 's/^PRODUCT_VERSION=//p' deploy/.env.default)
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo 'Invalid product version' >&2; exit 1; }
repo=${TIER0_EDGE_LOCAL_REPOSITORY:-tier0-edge-local}
export TIER0_EDGE_REPOSITORY=$repo TIER0_EDGE_TAG=$version
image="$repo:$version"
[[ $(docker compose --env-file /dev/null -f compose.yaml config --images) == "$image" ]] ||
  { echo 'Compose and PRODUCT_VERSION must agree' >&2; exit 1; }
args=(--build-arg "SITE_PROFILE=${SITE_PROFILE:-aws-prod}")
for opt in GO_IMAGE NODE_IMAGE NATS_IMAGE DB_IMAGE GOPROXY HTTPS_PROXY HTTP_PROXY; do
  if [[ -n ${!opt:-} ]]; then args+=(--build-arg "$opt"); fi
done
if [[ -n ${TIER0_BUILD_NETWORK:-} ]]; then args+=(--network "$TIER0_BUILD_NETWORK"); fi
if [[ ${1:-} == --release ]]; then
  [[ ${SITE_PROFILE:-aws-prod} == aws-prod ]] || { echo 'Select aws-prod for a release build' >&2; exit 1; }
  [[ $(git branch --show-current) == main && -z $(git status --porcelain) ]] ||
    { echo 'Release builds require a clean main checkout' >&2; exit 1; }
  revision=$(git rev-parse HEAD)
  [[ $(git rev-parse origin/main) == "$revision" ]] ||
    { echo 'Fetch origin and check out the intended main commit first' >&2; exit 1; }
  context=$(mktemp -d)
  trap 'rm -rf -- "$context"' EXIT
  (umask 022; git archive "$revision" | tar -x -C "$context")
else
  [[ $# == 0 ]] || { echo 'Usage: bash deploy/docker/build.sh [--release]' >&2; exit 2; }
  revision=local
  context=.
fi
docker build "${args[@]}" --build-arg "REVISION=$revision" --tag "$image" "$context"
docker image inspect "$image" --format '{{.Os}}/{{.Architecture}} {{.Id}}'
docker run --rm --network none --entrypoint /opt/tier0/native-launcher "$image" --product-identity

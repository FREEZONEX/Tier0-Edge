#!/usr/bin/env bash
# Run only against a fresh, isolated Compose project. Do not use a user's installation.
set -euo pipefail
cd "$(dirname "$0")/../.."
export TIER0_EDGE_REPOSITORY=${1:?Usage: bash deploy/docker/smoke.sh LOCAL_REPOSITORY}
TIER0_EDGE_TAG=$(sed -n 's/^PRODUCT_VERSION=//p' deploy/.env.default)
export TIER0_EDGE_TAG
export TIER0_EDGE_BIND=127.0.0.1 TIER0_EDGE_PORT=0
project="edge-smoke-$(date +%s)-$$"
compose=(docker compose --env-file /dev/null -f compose.yaml -p "$project")
cleanup() { "${compose[@]}" down -v --timeout 90; }
trap cleanup EXIT
for action in write read; do
  "${compose[@]}" up --no-build --pull never -d --wait --wait-timeout 200
  "${compose[@]}" exec -T edge node/node -- node/node_modules/npm/bin/npm-cli.js --version
  "${compose[@]}" exec -T edge node/node -- node/node_modules/pnpm/bin/pnpm.cjs --version
  port=$("${compose[@]}" port edge 18080)
  # Pass the initial password through a pipe, never as an argument or log line.
  "${compose[@]}" exec -T edge cat /var/lib/postgresql/data/edge/state/LOGIN.txt |
    python3 - "http://$port" "$action" 3<&0 <<'PY'
import json, sys, urllib.error, urllib.request
base, action = sys.argv[1:]
client = urllib.request.build_opener(urllib.request.ProxyHandler({}))
headers = {'Content-Type': 'application/json', 'Origin': base}
def request(path, data=None, method='POST', expected=200):
    body = json.dumps(data).encode() if data is not None else None
    req = urllib.request.Request(base + path, body, headers, method=method)
    try:
        response = client.open(req, timeout=20)
    except urllib.error.HTTPError as e:
        response = e
    if response.status != expected:
        raise SystemExit(f'{method} {path} returned {response.status}, expected {expected}')
    if expected != 200:
        return
    obj = json.load(response)
    if obj.get('code') != 200:
        raise SystemExit(f'{path} failed with code {obj.get("code")}')
    return obj['data']
with client.open(base + '/', timeout=10) as web:
    if b'<html' not in web.read().lower():
        raise SystemExit('Web UI missing')
fleet = '/api/core/fleet/current/connection'
invalid = {'accessToken': 'invalid-test-token'}
request(fleet, invalid, 'PUT', 401)
with open(3) as login_file:
    password = next(line.removeprefix('Initial password: ').strip() for line in login_file if line.startswith('Initial password: '))
if password != 'tier0':
    raise SystemExit('Unexpected initial Edge administrator password')
login = request('/api/core/auth/login', {'username': 'tier0', 'password': password})
headers['Authorization'] = 'Bearer ' + login['token']
request(fleet, invalid, 'PUT', 400)
request('/api/core/cluster/sync-logs', method='GET')
for path in ('apps', 'business-roles', 'launchpad'):
    request('/api/core/app-runtime/' + path, method='GET')
uns = '/api/core/v2/uns/metadata'
uid = 'edge-smoke'
if action == 'write':
    request(uns, {'kind': 'directory', 'id': uid, 'data': {'name': 'Edge smoke'}})
found = request(uns + ':find', {'kinds': ['directory'], 'filter': {'_id': uid}})
if len(found['items']) != 1:
    raise SystemExit('Expected the test directory to persist')
print('Web, login, Fleet, sync logs, Apps, roles, Launchpad and UNS passed', action)
PY
  identity=$("${compose[@]}" exec -T edge cat /var/lib/postgresql/data/edge/state/machine-id)
  if [[ $action == write ]]; then
    [[ -n "$identity" ]]
    original=$identity
    "${compose[@]}" down --timeout 90
  else
    [[ "$identity" == "$original" ]] || { echo 'Node identity changed' >&2; exit 1; }
  fi
done

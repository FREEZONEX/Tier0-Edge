#!/bin/sh
set -eu
umask 077
root=/var/lib/postgresql/data/edge
mkdir -p "$root/state"
# Container IDs and network addresses change when Compose recreates the service.
# Keep one stable identity per volume and expose only the published web port.
if [ ! -e "$root/state/machine-id" ]; then
    tr -d '\n-' </proc/sys/kernel/random/uuid >"$root/state/machine-id.tmp"
    mv "$root/state/machine-id.tmp" "$root/state/machine-id"
fi
if [ ! -e "$root/state/network.json" ]; then
    ./native-launcher --network stage --root "$root" --listen-ip 0.0.0.0 --web-port 18080
fi
exec ./native-launcher --root "$root" --no-browser

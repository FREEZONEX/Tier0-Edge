#!/usr/bin/env bash
set -euo pipefail

case ${1:-} in
  --help|-h)
    printf '%s\n' "sudo bash $0 [--yes] [--no-connect] [--verbose]" \
      'For a new installation: [--install-dir DIR] [--data-dir DIR] [--listen-ip IP] [--web-port PORT] [--port-offset NUMBER] [--no-start]' \
      'Use --check to verify the embedded package.'
    exit 0;;
esac
fail() { printf 'Tier0 Edge: %s\n' "$*" >&2; exit 1; }
[[ $(uname -s) == Linux ]] || fail 'This package requires Linux.'
case $(uname -m) in
  x86_64) arch=amd64;;
  aarch64|arm64) arch=arm64;;
  *) fail 'This CPU is not supported.';;
esac
[[ $arch == @ARCH@ ]] || fail "This package is for @ARCH@. Download the Linux $arch package."
[[ ${1:-} == --check || $EUID == 0 ]] || fail "Run sudo bash $(printf '%q' "$0")."

umask 077
work=$(mktemp -d /var/tmp/tier0-edge-install.XXXXXX)
trap 'rm -rf -- "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
line=$(awk '$0 == "__TIER0_ARCHIVE__" { print NR + 1; exit }' "$0")
[[ -n $line ]] || fail 'The embedded archive is missing.'
printf '[1/3] Checking installation package…\n'
tail -n "+$line" -- "$0" > "$work/package.tar.gz"
printf '%s  %s\n' '@SHA256@' "$work/package.tar.gz" | sha256sum --check --status ||
  fail 'The installation package is damaged. Download it again.'
if [[ ${1:-} == --check ]]; then
  printf 'Tier0 Edge Linux %s package verified.\n' "$arch"
  exit 0
fi
tar --no-same-owner --no-same-permissions -xzf "$work/package.tar.gz" -C "$work" || fail 'Could not extract the installation package.'
rm -f -- "$work/package.tar.gz"
trap - INT
bash "$work/payload/install.sh" --wrapped --installer-package "$(realpath -e -- "$0")" "$@"
exit 0
__TIER0_ARCHIVE__

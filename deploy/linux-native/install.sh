#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C.UTF-8
if [[ ${1:-} == --help ]]; then
  echo 'sudo ./install.sh [--install-dir NEW_DIR] [--data-dir DIR] [--listen-ip IP] [--web-port PORT] [--port-offset 0..40000] [--no-start] [--no-connect] [--verbose] [--yes]'
  echo 'Install or upgrade the Tier0 Edge system service. The service runs as tier0-edge.'
  exit 0
fi
[[ $(uname -s) == Linux ]] || { echo 'Linux is required.' >&2; exit 1; }
(( EUID == 0 )) || { echo 'Installing Tier0 Edge requires administrator privileges to register its system service. Run sudo ./install.sh or ask your administrator.' >&2; exit 1; }
case $(uname -m) in
  x86_64) architecture=amd64; elf_machine=3e00;;
  aarch64|arm64) architecture=arm64; elf_machine=b700;;
  *) echo 'Linux AMD64 or ARM64 required' >&2; exit 1;;
esac
umask 077
package=$(cd -- "$(dirname -- "$0")" && pwd -P)
node="$package/node/node"
node_header=$(od -An -v -tx1 -N20 "$node" | tr -d '[:space:]')
if [[ ${#node_header} != 40 || $node_header != 7f454c460201*"$elf_machine" ]]; then
  echo "Package Node architecture does not match Linux $architecture" >&2
  exit 1
fi
source "$package/system.sh"
require_systemd
target=""
data=""
offset=-1
listen_ip=""
web_port=""
start=yes
confirm=no
connect=yes
verbose=no
wrapped=no
upgrade_from=""
expected_release=""
installer_package=""
while (($#)); do
  case "$1" in
    --install-dir|--data-dir|--port-offset|--upgrade-from|--expected-release|--listen-ip|--web-port|--installer-package)
      (($#>=2)) && [[ -n $2 ]] || die "Missing value: $1"
      case "$1" in
        --install-dir) target=$2;;
        --data-dir) data=$2;;
        --port-offset) offset=$2;;
        --upgrade-from) upgrade_from=$2;;
      --expected-release) expected_release=$2;;
        --listen-ip) listen_ip=$2;;
        --web-port) web_port=$2;;
        --installer-package) [[ -z $installer_package ]] || die 'Duplicate installer package.'; installer_package=$2;;
      esac
      shift 2;;
    --no-start) start=no; shift;;
    --no-connect) connect=no; shift;;
    --verbose) verbose=yes; shift;;
    --wrapped) wrapped=yes; shift;;
    --yes) confirm=yes; shift;;
    *) die "Unknown option: $1";;
  esac
done
if [[ $offset != -1 ]]; then
  [[ $offset =~ ^0*([0-9]{1,5})$ ]] || die 'Invalid port offset'
  offset=$((10#${BASH_REMATCH[1]}))
  ((offset <= 40000)) || die 'Invalid port offset'
fi
check_root_directory "$registration"
check_root_directory "$(dirname -- "$unit_file")"
install -d -m 0755 -- "$registration"
exec 8<"$registration"
flock -n 8 || die 'Another Tier0 maintenance operation is in progress'

existing=""
if [[ -L $registration/current ]]; then
  existing=$(readlink -e -- "$registration/current") || die 'Registered program directory is unavailable.'
  check_root_directory "$existing"
  [[ -f $existing/.installation.json && -x $existing/tier0 ]] || die 'Registered program is incomplete.'
elif [[ -e $registration/current ]]; then
  die 'Invalid Tier0 program registration.'
fi
if [[ -n $upgrade_from && $upgrade_from != "$existing" ]]; then
  die 'Upgrade source is not the registered system installation. Use the system installer for a new instance.'
fi
if [[ -z $existing && -z $data && -n ${SUDO_USER:-} && $SUDO_USER != root ]]; then
  legacy_home=$(getent passwd "$SUDO_USER" | cut -d: -f6)
  if [[ -n $legacy_home && -f $legacy_home/.local/state/tier0-edge/program ]]; then
    die 'An older per-user installation exists. Stop it and migrate its data before using --data-dir with the system installer.'
  fi
fi
if [[ -n $existing ]]; then
  [[ $start == yes && -z $listen_ip && -z $web_port ]] ||
    die 'Upgrade requires starting the service and retains its network configuration.'
  recorded=$("$node" -e '
const p = require(process.argv[1]);
if (p.systemService !== true || typeof p.dataRoot !== "string" || !p.dataRoot.startsWith("/") ||
    /[\r\n\t]/.test(p.dataRoot) || !Number.isInteger(p.portOffset) || p.portOffset < -1 || p.portOffset > 40000)
  throw Error("Invalid system installation settings");
console.log(p.dataRoot + "\t" + p.portOffset);
' "$existing/.installation.json")
  IFS=$'\t' read -r original_data original_offset <<<"$recorded"
  [[ -z $data || $(realpath -ms -- "$data") == "$original_data" ]] ||
    die 'Upgrade uses the existing data directory.'
  [[ $offset == -1 || $offset == "$original_offset" ]] || die 'Upgrade retains the existing port offset.'
  data=$original_data
  offset=$original_offset
fi

if [[ $wrapped == no ]]; then printf '[1/3] Checking installation package…\n'; fi
if [[ $verbose == yes ]]; then
  "$node" "$package/verify-package.mjs" "$package"
else
  "$node" "$package/verify-package.mjs" "$package" >/dev/null
fi
version=$("$node" -p 'require(process.argv[1]).packageVersion' "$package/package.json")
revision=$("$node" -p 'require(process.argv[1]).revision ?? 0' "$package/package.json")
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-r[0-9]+)?(-[0-9a-f]{6})?$ && $revision =~ ^[0-9]+$ ]] ||
  die 'Invalid package version or revision.'
if [[ -n $expected_release && ( -z $upgrade_from || $expected_release != "$version:$revision" ) ]]; then
  die 'The installer version or revision does not match the confirmed update.'
fi
if [[ -n $existing ]]; then
  # The new verified installer owns recovery from older keyless launchers.
  # Its program-only transaction retains the existing data and service identity.
  [[ -n $installer_package ]] || die 'Upgrade requires the complete official .run installer.'
  flock -u 8
  exec 8<&-
  exec "$package/native-launcher" --install-local-package "$installer_package"
fi

# Restricted remote upgrades are optional; local installation and systemd
# recovery must continue to work on hosts without sudo/visudo.
sudo_rule=""
if command -v sudo >/dev/null && command -v visudo >/dev/null; then
  check_root_directory /etc/sudoers.d
  install -d -m 0755 /etc/sudoers.d
  sudo_rule=$(mktemp /etc/sudoers.d/.tier0-edge-upgrade.XXXXXX)
  printf 'tier0-edge ALL=(root) NOPASSWD: /usr/libexec/tier0-edge-upgrade ""\n' >"$sudo_rule"
  chmod 0440 "$sudo_rule"
  visudo -cf "$sudo_rule" || die 'Restricted upgrade policy validation failed.'
fi
default_target=no
if [[ -z $target ]]; then
  default_target=yes
  target="${existing%/*}/tier0-edge-$version-revision-$revision"
  [[ -n $existing ]] || target="/opt/tier0-edge/tier0-edge-$version-revision-$revision"
fi
target=$(realpath -ms -- "$target")
if [[ $default_target == yes && ( -e $target || -L $target ) ]]; then
  # Keep previous files when reinstalling or when another site profile uses this revision.
  suffix=$("$node" -p 'require("node:crypto").randomUUID()')
  target="$target-$suffix"
fi
data=$(realpath -ms -- "${data:-/var/lib/tier0-edge}")
[[ $target != *[$'\r\n\t']* && $data != *[$'\r\n\t']* ]] || die 'Directory paths must be single-line.'
for pair in target:data target:package data:package target:registration data:registration; do
  left=${pair%:*}; right=${pair#*:}
  [[ ${!left} != / && ${!right} != / && ${!left} != "${!right}" &&
     ${!left} != "${!right}/"* && ${!right} != "${!left}/"* ]] ||
    die 'Program, package, registration and data directories must be separate.'
done
check_root_directory "$(dirname -- "$target")"
check_root_directory "$(dirname -- "$data")"
[[ ! -e $target && ! -L $target ]] || die 'Install directory must be new. Existing program files were preserved.'
[[ ! -L $data && ( ! -e $data || -d $data ) ]] || die 'Data path must be a directory without symbolic links.'
[[ ! -L $unit_file ]] || die "Refusing a symbolic link at $unit_file."
if [[ -e $unit_file && -z $existing ]] && ! cmp -s -- "$unit_file" "$package/tier0-edge.service"; then
  die "An unmanaged systemd unit already exists at $unit_file."
fi
check_root_directory "$unit_file.d"
if [[ -n $existing && $confirm == no && -z $upgrade_from ]]; then
  [[ -t 0 ]] || die 'Confirm the upgrade in a terminal or pass --yes.'
  printf 'Upgrade Tier0 Edge to v%s and retain %s? [y/N] ' "$version" "$data"
  read -r answer && [[ $answer == y || $answer == Y ]] || { echo 'Cancelled'; exit 0; }
fi

printf '[2/3] Installing Tier0 Edge v%s · rev %s…\n' "$version" "$revision"
if ! getent passwd "$service_user" >/dev/null; then
  useradd --system --user-group --home-dir /var/lib/tier0-edge --shell /usr/sbin/nologin "$service_user"
fi
service_uid=$(id -u "$service_user")
[[ $service_uid != 0 && $(id -gn "$service_user") == "$service_user" ]] ||
  die 'The tier0-edge service account must have a non-root UID and its own group.'
if [[ ! -e $data ]]; then
  (umask 022; mkdir -p -- "$(dirname -- "$data")")
  install -d -m 0700 -o "$service_user" -g "$service_user" -- "$data"
elif [[ $(stat -c '%u' -- "$data") != "$service_uid" ]]; then
  die "Data directory must already belong to $service_user: $data. Preserve existing data and migrate it before installing."
fi

(umask 022; mkdir -p -- "$(dirname -- "$target")")
staging=$(mktemp -d "$(dirname -- "$target")/.tier0-program.XXXXXX")
trap 'if [[ -n $staging ]]; then rm -rf -- "$staging"; fi' EXIT
cp -R --no-preserve=ownership -- "$package/." "$staging/"
chmod -R a+rX,go-w,u-s,g-s -- "$staging"
"$node" --input-type=module - "$staging" "$data" "$offset" <<'JS'
import fs from 'node:fs';
const [program, dataRoot, portOffset] = process.argv.slice(2);
fs.writeFileSync(program + '/.installation.json',
  JSON.stringify({dataRoot, portOffset: Number(portOffset), systemService: true}) + '\n',
  {mode: 0o644, flag: 'wx'});
JS
chmod 0644 -- "$staging/.installation.json"

show_initial_login=no
if [[ -z $existing ]] && as_service test ! -e "$data/state/install-state.json" &&
   as_service test ! -e "$data/data/postgres/PG_VERSION"; then
  show_initial_login=yes
fi

if [[ -n $existing ]]; then
  if as_service test -f "$data/state/install-state.json"; then
    as_service "$staging/native-launcher" --root "$data" --preflight-upgrade
  elif as_service test -f "$data/state/upgrade-pending.json"; then
    die 'The previous initialization did not complete. Inspect the service logs before retrying.'
  fi
elif as_service test -f "$data/state/install-state.json"; then
  [[ -z $listen_ip && -z $web_port ]] || die 'Reinstall retains the existing network configuration.'
  as_service flock -n "$data/state/supervisor.lock" true || die 'Stop the existing instance before reinstalling.'
  as_service test ! -e "$data/data/postgres/postmaster.pid" || die 'PostgreSQL is not cleanly stopped.'
  # The launcher validates retained data against the package before starting it.
else
  network_args=(--root "$data" --port-offset "$offset")
  [[ -z $listen_ip ]] || network_args+=(--listen-ip "$listen_ip")
  [[ -z $web_port ]] || network_args+=(--web-port "$web_port")
  if [[ -n $listen_ip || -n $web_port ]]; then
    as_service "$staging/native-launcher" --network stage "${network_args[@]}"
  elif [[ $start == yes ]]; then
    as_service "$staging/native-launcher" --network check "${network_args[@]}"
  fi
fi

mv -T --no-clobber -- "$staging" "$target"
[[ ! -d $staging ]] || die "The destination already exists: $target"
staging=""
if [[ -n $existing ]]; then
  systemctl stop "$service_unit"
  if as_service test -e "$data/data/postgres/postmaster.pid"; then
    die 'PostgreSQL is not cleanly stopped. Inspect the instance logs before upgrading.'
  fi
fi
staged_unit=$(mktemp "$(dirname -- "$unit_file")/.tier0.XXXXXX")
install -m 0644 -- "$target/tier0-edge.service" "$staged_unit"
mv -Tf -- "$staged_unit" "$unit_file"
upgrade_unit=$(mktemp /etc/systemd/system/.tier0-upgrade.XXXXXX)
install -m 0644 -- "$target/tier0-edge-upgrade.service" "$upgrade_unit"
mv -Tf -- "$upgrade_unit" /etc/systemd/system/tier0-edge-upgrade.service
install -d -m 0755 -- "$unit_file.d"
# Escape systemd's quoted path syntax, including specifier expansion.
escape_unit_path() {
  local value=${1//\\/\\\\}
  value=${value//\"/\\\"}
  printf '%s' "${value//%/%%}"
}
dropin=$(mktemp "$unit_file.d/.tier0.XXXXXX")
printf '[Unit]\nRequiresMountsFor="%s" "%s"\n' "$(escape_unit_path "$target")" "$(escape_unit_path "$data")" >"$dropin"
chmod 0644 "$dropin"
mv -Tf -- "$dropin" "$unit_file.d/paths.conf"
link=$(mktemp -d "$registration/.publish.XXXXXX")
ln -s -- "$target" "$link/current"
mv -Tf -- "$link/current" "$registration/current"
rmdir -- "$link"
systemctl daemon-reload
# Install a narrow program-upgrade capability. It accepts only typed requests
# on stdin, re-resolves this root-owned registration and independently verifies
# the release metadata and package checksum.
check_root_directory /usr/libexec
install -d -m 0755 /usr/libexec
install -m 0755 -- "$target/native-launcher" /usr/libexec/tier0-edge-upgrade
install -d -m 0750 -o root -g "$service_user" -- "$registration/upgrade" "$registration/upgrade/state"
install -d -m 0700 -o root -g root -- "$registration/upgrade/logs"
if [[ -n $sudo_rule ]]; then mv -Tf -- "$sudo_rule" /etc/sudoers.d/tier0-edge-upgrade; fi
if ! runuser -u "$service_user" -- /usr/bin/sudo -n -l /usr/libexec/tier0-edge-upgrade >/dev/null 2>&1; then
  echo 'Fleet online upgrade requires restricted sudo access for tier0-edge. An administrator can still upgrade using the .run installer.' >&2
fi
command_hint="sudo $registration/current/tier0"
if register_tier0_command; then
  command_hint='sudo tier0'
fi
if [[ $verbose == yes ]]; then
  printf 'Installed program: %s\nPersistent data: %s\n' "$target" "$data"
fi
if [[ $start == no ]]; then
  echo 'Prepared only. To initialize and enable at boot, run sudo systemctl enable --now tier0-edge.service.'
  exit 0
fi
printf '[3/3] Starting services…\n'
if ! systemctl start "$service_unit" || ! wait_ready "$target/node/node" "$data"; then
  systemctl stop "$service_unit"
  die "Services did not start. Run $command_hint logs. Program files, data and backups were kept."
fi
systemctl --quiet enable "$service_unit"
printf '\nTier0 Edge v%s · rev %s is ready.\n' "$version" "$revision"
if network=$(as_service "$target/native-launcher" --network show --root "$data") &&
   address=$("$node" -p 'JSON.parse(process.argv[1]).url' "$network"); then
  printf 'Platform: %s\n' "$address"
else
  printf 'Platform address unavailable. Run %s network.\n' "$command_hint" >&2
fi
if [[ $show_initial_login == yes ]]; then
  if ! as_service awk '/^Username: / || /^Initial password: / { print; fields++ } END { if (fields != 2) exit 1 }' "$data/state/LOGIN.txt"; then
    printf 'Initial login details unavailable. Run %s logs.\n' "$command_hint" >&2
  fi
else
  printf 'Sign in with your existing account and password.\n'
fi
exec 8<&-
if [[ -z $existing && $connect == yes && -t 0 && -t 1 ]]; then
  trap 'exit 0' INT
  as_service "$target/tier0" connect || printf 'Local services are ready. Retry with %s connect.\n' "$command_hint"
else
  printf 'Status: %s status\n' "$command_hint"
  if [[ -z $existing ]]; then printf 'Cloud authorization: %s connect\n' "$command_hint"; fi
fi

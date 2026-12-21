# Shared by the Linux installer and the installed control command.
service_user=tier0-edge
service_unit=tier0-edge.service
registration=/etc/tier0-edge
unit_file=/etc/systemd/system/$service_unit
tier0_command_paths=(/usr/local/bin/tier0 /usr/bin/tier0)

die() { printf '%s\n' "$*" >&2; exit 1; }

as_service() {
  runuser -u "$service_user" -- "$@"
}

# Root writes program and registration files only under directories that other users cannot replace.
check_root_directory() {
  local directory=$1 ownership mode
  while [[ $directory != / ]]; do
    [[ ! -L $directory ]] || die "Symbolic link in directory path: $directory"
    if [[ -e $directory ]]; then
      [[ -d $directory ]] || die "Expected a directory: $directory"
      read -r ownership mode < <(stat -c '%u %a' -- "$directory")
      [[ $ownership == 0 && $((8#$mode & 022)) == 0 ]] ||
        die "Directory must be owned by root and protected from other writers: $directory"
    fi
    directory=$(dirname -- "$directory")
  done
}

is_managed_tier0_command() {
  [[ -L $1 && $(readlink -- "$1") == "$registration/current/tier0" ]]
}

register_tier0_command() {
  local entry parent
  for entry in "${tier0_command_paths[@]}"; do
    parent=$(dirname -- "$entry")
    if [[ -e $entry || -L $entry ]]; then
      # A command earlier on PATH would shadow a fallback. Leave it alone.
      is_managed_tier0_command "$entry" && (check_root_directory "$parent") 2>/dev/null
      return
    fi
    if (check_root_directory "$parent"; umask 022; mkdir -p -- "$parent" &&
        ln -s -- "$registration/current/tier0" "$entry") 2>/dev/null; then
      return 0
    fi
  done
  return 1
}

unregister_tier0_commands() {
  local entry
  for entry in "${tier0_command_paths[@]}"; do
    if is_managed_tier0_command "$entry" && (check_root_directory "$(dirname -- "$entry")") 2>/dev/null; then
      rm -f -- "$entry" || return
    fi
  done
}

require_systemd() {
  [[ -d /run/systemd/system ]] && systemctl show --property=Version --value >/dev/null ||
    die 'A running systemd system manager is required to install Tier0 Edge.'
}

wait_ready() {
  local node=$1 root=$2 pid phase="" state attempt
  for ((attempt=0;attempt<240;attempt++)); do
    pid=$(systemctl show --property=MainPID --value "$service_unit") || return 1
    if [[ $pid =~ ^[1-9][0-9]*$ ]]; then
      phase=$(as_service "$node" -e '
try {
  const progress = require(process.argv[1]);
  if (progress.pid === Number(process.argv[2])) console.log(progress.phase);
} catch {}
' "$root/state/startup-progress.json" "$pid") || return 1
      if [[ $phase == ready && $(systemctl show --property=MainPID --value "$service_unit") == "$pid" ]] &&
        systemctl is-active --quiet "$service_unit"; then
        return 0
      fi
    fi
    state=$(systemctl show --property=SubState --value "$service_unit") || return 1
    [[ $state != failed && $state != dead && $state != auto-restart && $phase != failed ]] || break
    sleep 1
  done
  echo 'Tier0 Edge did not become ready. Check journalctl -u tier0-edge.service and the instance logs.' >&2
  return 1
}

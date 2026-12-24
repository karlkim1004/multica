#!/usr/bin/env bash
set -euo pipefail

# Run on nexai-server-1 as admin. Never stop a daemon until its task count is zero.
UNIT=nex4078-pilot.service
DEST=/etc/systemd/system/$UNIT
TEMPLATE=${TEMPLATE:-$(cd -- "$(dirname -- "$0")" && pwd)/pilot.service}
ACTION=${1:-check}
STARTUP_WAIT_SECONDS=${STARTUP_WAIT_SECONDS:-5}

active_tasks() {
  local status
  status=$(env -u MULTICA_TOKEN -u MULTICA_SERVER_URL multica --profile nex3430-selfhost daemon status --output json) || return 1
  python3 -c 'import json,sys; d=json.loads(sys.argv[1]); count=d.get("active_task_count");
if count is not None: print(int(count))
elif d.get("status") == "stopped": print("stopped")
else: raise SystemExit("daemon status has no active_task_count")' "$status"
}

safe_task_count() {
  local tasks
  tasks=$(active_tasks) || { echo "cannot read active task count; refusing unit replacement" >&2; return 2; }
  if [ "$tasks" = stopped ]; then
    if pgrep -af '[m]ultica daemon start.*--daemon-id nex4078-pilot' >/dev/null; then
      echo "daemon reports stopped but pilot process exists; refusing unit replacement" >&2
      return 2
    fi
    tasks=0
  fi
  [ "$tasks" = 0 ] || { echo "active tasks prevent unit replacement" >&2; return 2; }
}

check() {
  test -x /usr/local/bin/multica
  test -r "$TEMPLATE"
  test "$(id -un)" = admin
  safe_task_count || return $?
  if [ -e "$DEST" ]; then
    cmp -s "$TEMPLATE" "$DEST" || { echo "existing persistent unit differs; refusing overwrite" >&2; return 2; }
  fi
  if pgrep -af '[m]ultica daemon start.*--daemon-id nex4078-pilot' >/dev/null; then
    systemctl is-active --quiet "$UNIT" || { echo "pilot process is not owned by expected systemd unit" >&2; return 2; }
  fi
  echo "check PASS: idle; persistent unit can be installed"
}

verify_started() {
  local initial_pid current_pid status attempt
  initial_pid=$(systemctl show "$UNIT" -p MainPID --value)
  [[ "$initial_pid" =~ ^[1-9][0-9]*$ ]] || initial_pid=0
  for ((attempt = 0; attempt < STARTUP_WAIT_SECONDS; attempt++)); do
    sleep 1
    current_pid=$(systemctl show "$UNIT" -p MainPID --value)
    if [ "$initial_pid" -gt 0 ] && [ "$current_pid" = "$initial_pid" ] && systemctl is-active --quiet "$UNIT"; then
      status=$(env -u MULTICA_TOKEN -u MULTICA_SERVER_URL multica --profile nex3430-selfhost daemon status --output json) || continue
      if python3 -c 'import json,sys; raise SystemExit(0 if json.loads(sys.argv[1]).get("status") == "running" else 1)' "$status"; then
        return 0
      fi
    fi
  done
  echo "persistent unit did not remain running with daemon status running; run rollback" >&2
  return 3
}

apply() {
  check
  if [ -e "$DEST" ] && cmp -s "$TEMPLATE" "$DEST"; then
    sudo systemctl enable --now "$UNIT"
    [ "$(systemctl show "$UNIT" -p FragmentPath --value)" = "$DEST" ] || {
      echo "loaded unit is not the persistent file" >&2
      return 3
    }
    verify_started || return $?
    echo "apply PASS: unit already installed, enabled, and active"
    return
  fi
  # Keep an exact recovery copy outside /run, which is cleared on reboot.
  backup="/home/admin/nex4411-pilot.service.before"
  if [ -e "$DEST" ]; then sudo cp -p "$DEST" "$backup"; fi
  # The cutover runner stops the transient pilot before this helper is called.
  # Retain enough information to restore that runtime form if an operator rolls back.
  touch /home/admin/nex4411-pilot.transient.was-active
  sudo install -o root -g root -m 0644 "$TEMPLATE" "$DEST"
  sudo systemctl daemon-reload
  # Stop the transient instance only after the idle check; systemd owns the replacement.
  if systemctl is-active --quiet "$UNIT"; then sudo systemctl stop "$UNIT"; fi
  sudo systemctl enable --now "$UNIT"
  systemctl is-active --quiet "$UNIT" || { echo "persistent unit failed to start; run rollback" >&2; return 3; }
  verify_started || return $?
  [ "$(systemctl show "$UNIT" -p FragmentPath --value)" = "$DEST" ] || {
    echo "loaded unit is not the persistent file" >&2
    return 3
  }
  echo "apply PASS: persistent unit enabled and active"
}

rollback() {
  backup="/home/admin/nex4411-pilot.service.before"
  tasks=$(active_tasks) || { echo "cannot read active task count; refusing rollback" >&2; return 2; }
  if [ "$tasks" = stopped ]; then
    if pgrep -af '[m]ultica daemon start.*--daemon-id nex4078-pilot' >/dev/null; then
      echo "daemon reports stopped but pilot process exists; refusing rollback" >&2
      return 2
    fi
    tasks=0
  fi
  [ "$tasks" = 0 ] || { echo "active tasks prevent rollback" >&2; return 2; }
  if [ -e "$backup" ]; then
    sudo install -o root -g root -m 0644 "$backup" "$DEST"
    sudo systemctl daemon-reload
    sudo systemctl restart "$UNIT"
    echo "rollback PASS: previous persistent unit restored and restarted"
  else
    sudo systemctl disable --now "$UNIT"
    sudo rm -f "$DEST"
    sudo systemctl daemon-reload
    if [ -e /home/admin/nex4411-pilot.transient.was-active ]; then
      sudo systemd-run --unit=nex4078-pilot --uid=admin --working-directory=/home/admin \
        --setenv=HOME=/home/admin --setenv=LANG=en_US.UTF-8 \
        /usr/local/bin/multica daemon start --foreground --daemon-id nex4078-pilot \
        --device-name nex4078-linux --max-concurrent-tasks 8 --no-auto-update --profile nex3430-selfhost
      rm -f /home/admin/nex4411-pilot.transient.was-active
    fi
    echo "rollback PASS: newly installed persistent unit removed"
  fi
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  case "$ACTION" in check) check ;; apply) apply ;; rollback) rollback ;; *) echo "usage: $0 check|apply|rollback" >&2; exit 2 ;; esac
fi

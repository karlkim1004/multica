#!/usr/bin/env bash
# Reversible screen switch. Inputs are staged privately before the cutover run.
set -euo pipefail
umask 077

: "${DIR:?set DIR to the self-hosted compose directory}" \
  "${BACKUP:?set a private, per-run backup directory}"
ADMIN_ROOT=$(cd "$(dirname "$DIR")" && pwd)
STAGE_ROOT=$ADMIN_ROOT/multica-migration/stage11
SYSTEMD_DROPIN_DIR=${SYSTEMD_DROPIN_DIR:-/etc/systemd/system/nexai-workbench-preview.service.d}
ACCOUNT_INPUT=${ACCOUNT_INPUT:-$STAGE_ROOT/accounts.tsv}
SCREEN_ACCOUNTS=${SCREEN_ACCOUNTS:-$ADMIN_ROOT/.config/nexai-workbench-preview/accounts.json}
SCREEN_ACCOUNTS_INPUT=${SCREEN_ACCOUNTS_INPUT:-$STAGE_ROOT/screen-accounts.json}
SCREEN_ENV_FILE=${SCREEN_ENV_FILE:-$ADMIN_ROOT/.config/nexai-workbench-preview/google.env}
SCREEN_CONFIG=${SCREEN_CONFIG:-$SYSTEMD_DROPIN_DIR/zz-nex1957-443.conf}
SCREEN_SOURCE=${SCREEN_SOURCE:-$SYSTEMD_DROPIN_DIR/nex3784-google.conf}
SCREEN_APP_SOURCE=${SCREEN_APP_SOURCE:-$STAGE_ROOT/nexai-workbench-server.py}
SCREEN_APP_TARGET=${SCREEN_APP_TARGET:-$ADMIN_ROOT/nexai-workbench-preview/app/server.py}
SERVE_BEFORE=${SERVE_BEFORE:-$BACKUP/serve.before.json}
SERVE_CMD=${SERVE_CMD:-tailscale}
SUDO_CMD=${SUDO_CMD:-sudo}

# PR #118 (NEX-4379) is the reviewed production source. The only accepted
# prior target is the deployed NEX-3784 source observed during this cutover.
SCREEN_APP_SHA256=addfce10d5d075fa104dd4b894d683903d6b431b3cd28c7d7c2827fb5cd27b5d
SCREEN_APP_PREVIOUS_SHA256=82753ba2f578a40cffbc40a00400cefd352edcb7899bf40973529dfafc5b1aff
action=${1:-}
die() { echo "STOP: $*" >&2; exit 1; }
sudo_run() { "$SUDO_CMD" -n "$@"; }

validate_files() {
  [[ $BACKUP == /* && $ACCOUNT_INPUT == /* && $SCREEN_CONFIG == /* && $SCREEN_SOURCE == /* ]] || die "paths must be absolute"
  [[ -f $SCREEN_ACCOUNTS && -f $SCREEN_ENV_FILE && -f $SCREEN_ACCOUNTS_INPUT && -f $ACCOUNT_INPUT ]] || die "screen account files missing"
  [[ -f $SCREEN_APP_SOURCE && -f $SCREEN_APP_TARGET ]] || die "reviewed screen source or app target missing"
  [[ $(stat -c %a "$SCREEN_ACCOUNTS_INPUT") == 600 && $(stat -c %a "$ACCOUNT_INPUT") == 600 ]] || die "account input files must have mode 0600"
  [[ $(stat -c %a "$SCREEN_ACCOUNTS") == 600 && $(stat -c %a "$SCREEN_ENV_FILE") == 600 ]] || die "screen account and env files must have mode 0600"
}

validate_app_source() {
  [[ $(sha256sum "$SCREEN_APP_SOURCE" | awk '{print $1}') == "$SCREEN_APP_SHA256" ]] || die "screen app source is not the reviewed NEX-4379 PR #118 version"
  local target_hash
  target_hash=$(sha256sum "$SCREEN_APP_TARGET" | awk '{print $1}')
  [[ $target_hash == "$SCREEN_APP_SHA256" || $target_hash == "$SCREEN_APP_PREVIOUS_SHA256" ]] || die "screen app target has an unrecognized version"
}

validate_screen_source() {
  [[ -f $SCREEN_SOURCE ]] || die "screen drop-in source missing"
  python3 - "$SCREEN_SOURCE" <<'PY'
import sys
from pathlib import Path
text = Path(sys.argv[1]).read_text()
old = "--https-origin https://nexai-server-1.tail96baca.ts.net:8443"
new = "--https-origin https://nexai-server-1.tail96baca.ts.net"
old_count, new_count = text.count(old), text.count(new)
if not ((old_count == 1 and new_count == 1) or (old_count == 0 and new_count == 1)):
    raise SystemExit("STOP: unexpected screen origin in reviewed drop-in")
PY
}

validate_accounts() {
  python3 - "$SCREEN_ACCOUNTS" "$SCREEN_ACCOUNTS_INPUT" "$SCREEN_ENV_FILE" "$ACCOUNT_INPUT" <<'PY'
import json, re, sys
from pathlib import Path
target, incoming, env, db_input = map(Path, sys.argv[1:])
current, new = json.loads(target.read_text()), json.loads(incoming.read_text())
if not isinstance(current, dict) or not isinstance(new, dict) or len(new) != 2:
    raise SystemExit("STOP: accounts files must be JSON objects; input must contain exactly two accounts")
seen = set()
required = {"salt", "password_hash", "home", "profile", "server_url", "workspace_id", "token", "writes", "google_email"}
for account in new.values():
    if not isinstance(account, dict) or not required.issubset(account):
        raise SystemExit("STOP: invalid screen account")
    if not isinstance(account["writes"], bool) or not re.fullmatch(r"[^\s@]+@[^\s@]+\.[^\s@]+", account["google_email"]):
        raise SystemExit("STOP: invalid screen account settings")
    seen.add(account["google_email"].lower())
if len(seen) != 2:
    raise SystemExit("STOP: duplicate Google account")
db_emails = {line.split("\t")[0].lower() for line in db_input.read_text().splitlines() if line}
if db_emails != seen:
    raise SystemExit("STOP: screen accounts do not match the DB input")
lines = env.read_text().splitlines()
allow = next((line.partition("=")[2].strip().strip('"') for line in lines if line.startswith("NEXAI_GOOGLE_ALLOWED_EMAIL=")), None)
if allow is None or {x.strip().lower() for x in allow.split(",") if x.strip()} != seen:
    raise SystemExit("STOP: Google allowlist must match the two screen accounts")
print("screen account inputs valid (2 accounts)")
PY
}

serve_status() { sudo_run "$SERVE_CMD" serve status --json; }

validate_serve_state() {
  python3 - "$1" <<'PY'
import json, sys
data = json.load(open(sys.argv[1]))
web = data.get("Web", {})
def entries(port):
    out = []
    for key, value in web.items():
        if key.endswith(":" + str(port)):
            for path, handler in value.get("Handlers", {}).items():
                out.append((path, handler.get("Proxy")))
    return out
routes_443 = entries(443)
expected_new = {
    ("/api", "http://127.0.0.1:8080/api"), ("/ws", "http://127.0.0.1:8080/ws"),
    ("/uploads", "http://127.0.0.1:8080/uploads"), ("/auth/google", "http://127.0.0.1:8080/auth/google"),
    ("/login", "http://127.0.0.1:3000/login"), ("/auth/callback", "http://127.0.0.1:3000/auth/callback"),
    ("/_next", "http://127.0.0.1:3000/_next"), ("/auth/google/start", "http://127.0.0.1:8765/auth/google/start"),
    ("/auth/google/callback", "http://127.0.0.1:8765/auth/google/callback"), ("/", "http://127.0.0.1:8765"),
}
old_ok = routes_443 == [("/", "http://127.0.0.1:3000")]
new_ok = set(routes_443) == expected_new and len(routes_443) == len(expected_new)
port8443 = entries(8443)
if not (old_ok or new_ok) or ("/", "http://127.0.0.1:8765") not in port8443:
    raise SystemExit("STOP: unsupported current 443/8443 route; rollback baseline must be the single legacy 443 root")
PY
}

check() {
  validate_files
  validate_accounts
  validate_screen_source
  validate_app_source
  command -v "$SUDO_CMD" >/dev/null || die "sudo command unavailable"
  command -v "$SERVE_CMD" >/dev/null || die "tailscale command unavailable"
  sudo_run true || die "noninteractive sudo is unavailable"
  sudo_run systemctl is-active --quiet nexai-workbench-preview || die "screen service is not active"
  local state
  state=$(mktemp)
  serve_status > "$state" || { rm -f "$state"; die "tailscale serve status failed"; }
  validate_serve_state "$state"
  rm -f "$state"
  echo "screen check ok"
}

snapshot() {
  mkdir -p "$BACKUP"; chmod 700 "$BACKUP"
  if [[ ! -e $BACKUP/started ]]; then
    if [[ ! -e $BACKUP/serve.before.json ]]; then serve_status > "$BACKUP/serve.before.json"; chmod 600 "$BACKUP/serve.before.json"; fi
    validate_serve_state "$BACKUP/serve.before.json"
    if [[ -e $SCREEN_CONFIG ]]; then cp -p "$SCREEN_CONFIG" "$BACKUP/config.before"
    else : > "$BACKUP/config.absent"; chmod 600 "$BACKUP/config.absent"; fi
    cp -p "$SCREEN_APP_TARGET" "$BACKUP/app.before.py"
    cp -p "$SCREEN_ACCOUNTS" "$BACKUP/accounts.before.json"
    cp -p "$SCREEN_ENV_FILE" "$BACKUP/google-env.before"
    if [[ $BACKUP/serve.before.json != "$SERVE_BEFORE" ]]; then
      install -D -m 600 "$BACKUP/serve.before.json" "$SERVE_BEFORE"
    fi
    : > "$BACKUP/started"; chmod 600 "$BACKUP/started"
  fi
}

write_dropin() {
  python3 - "$SCREEN_SOURCE" "$BACKUP/screen-config.next" <<'PY'
import sys
from pathlib import Path
source, target = map(Path, sys.argv[1:])
text = source.read_text()
old = "--https-origin https://nexai-server-1.tail96baca.ts.net:8443"
new = "--https-origin https://nexai-server-1.tail96baca.ts.net"
if text.count(old) == 1:
    text = text.replace(old, new, 1)
elif text.count(new) != 1:
    raise SystemExit("STOP: expected exactly one reviewed HTTPS origin")
if ":8443" in text.split("--https-origin", 1)[1].split()[0]:
    raise SystemExit("STOP: HTTPS origin still points at 8443")
target.write_text(text)
PY
  sudo_run install -D -m 600 "$BACKUP/screen-config.next" "$SCREEN_CONFIG"
}

apply() {
  check
  snapshot
  python3 - "$SCREEN_ACCOUNTS" "$SCREEN_ACCOUNTS_INPUT" "$SCREEN_ENV_FILE" <<'PY'
import json, sys
from pathlib import Path
target, incoming, envp = map(Path, sys.argv[1:])
accounts = json.loads(incoming.read_text())
for account in accounts.values():
    account["google_email"] = account["google_email"].strip().lower()
target.write_text(json.dumps(accounts, indent=2) + "\n")
lines = envp.read_text().splitlines()
emails = [v["google_email"] for v in accounts.values()]
for i, line in enumerate(lines):
    if line.startswith("NEXAI_GOOGLE_ALLOWED_EMAIL="):
        lines[i] = "NEXAI_GOOGLE_ALLOWED_EMAIL=" + ",".join(emails)
        break
else:
    raise SystemExit("STOP: Google allowlist setting missing")
envp.write_text("\n".join(lines) + "\n")
PY
  chmod 600 "$SCREEN_ACCOUNTS" "$SCREEN_ENV_FILE"
  install -m 644 "$SCREEN_APP_SOURCE" "$SCREEN_APP_TARGET.next"
  mv -f "$SCREEN_APP_TARGET.next" "$SCREEN_APP_TARGET"
  write_dropin
  sudo_run systemctl daemon-reload
  sudo_run systemctl restart nexai-workbench-preview
  sudo_run systemctl is-active --quiet nexai-workbench-preview
  for path in /api /ws /uploads /auth/google; do sudo_run "$SERVE_CMD" serve --bg --https=443 --set-path="$path" "http://127.0.0.1:8080$path" >/dev/null; done
  for path in /login /auth/callback /_next; do sudo_run "$SERVE_CMD" serve --bg --https=443 --set-path="$path" "http://127.0.0.1:3000$path" >/dev/null; done
  for path in /auth/google/start /auth/google/callback; do sudo_run "$SERVE_CMD" serve --bg --https=443 --set-path="$path" "http://127.0.0.1:8765$path" >/dev/null; done
  sudo_run "$SERVE_CMD" serve --bg --https=443 --set-path=/ http://127.0.0.1:8765 >/dev/null
  check
  echo "screen apply ok"
}

restore_serve() {
  local state=$BACKUP/serve.before.json
  validate_serve_state "$state"
  sudo_run "$SERVE_CMD" serve --https=443 off >/dev/null
  while IFS=$'\t' read -r path target; do
    [[ -n $path && -n $target ]] || continue
    if [[ $path == / ]]; then sudo_run "$SERVE_CMD" serve --bg --https=443 "$target" >/dev/null
    else sudo_run "$SERVE_CMD" serve --bg --https=443 --set-path="$path" "$target" >/dev/null
    fi
  done < <(python3 - "$state" <<'PY'
import json, sys
data = json.load(open(sys.argv[1]))
for key, config in data.get("Web", {}).items():
    if key.endswith(":443"):
        for path, handler in config.get("Handlers", {}).items():
            print(path + "\t" + handler.get("Proxy", ""))
PY
)
  local after
  after=$(mktemp)
  serve_status > "$after" || { rm -f "$after"; die "could not verify restored tailscale state"; }
  python3 - "$state" "$after" <<'PY'
import json, sys
def routes(path):
    d = json.load(open(path))
    return {k: v for k, v in d.get("Web", {}).items() if k.endswith(":443")}
if routes(sys.argv[1]) != routes(sys.argv[2]):
    raise SystemExit("STOP: 443 route differs from saved state")
PY
  rm -f "$after"
}

rollback() {
  [[ -f $BACKUP/started ]] || { echo "screen rollback ok (nothing to restore)"; return 0; }
  restore_serve
  if [[ -f $BACKUP/config.before ]]; then sudo_run install -D -m 600 "$BACKUP/config.before" "$SCREEN_CONFIG"
  elif [[ -f $BACKUP/config.absent ]]; then sudo_run rm -f "$SCREEN_CONFIG"
  else die "screen drop-in backup is incomplete"
  fi
  install -m 644 "$BACKUP/app.before.py" "$SCREEN_APP_TARGET.rollback"
  mv -f "$SCREEN_APP_TARGET.rollback" "$SCREEN_APP_TARGET"
  cp -p "$BACKUP/accounts.before.json" "$SCREEN_ACCOUNTS"
  cp -p "$BACKUP/google-env.before" "$SCREEN_ENV_FILE"
  sudo_run systemctl daemon-reload
  sudo_run systemctl restart nexai-workbench-preview
  sudo_run systemctl is-active --quiet nexai-workbench-preview
  cmp -s "$BACKUP/accounts.before.json" "$SCREEN_ACCOUNTS" || die "accounts.json rollback verification failed"
  cmp -s "$BACKUP/google-env.before" "$SCREEN_ENV_FILE" || die "Google environment rollback verification failed"
  cmp -s "$BACKUP/app.before.py" "$SCREEN_APP_TARGET" || die "screen app rollback verification failed"
  if [[ -f $BACKUP/config.before ]]; then
    cmp -s "$BACKUP/config.before" "$SCREEN_CONFIG" || die "systemd drop-in rollback verification failed"
  elif [[ -e $SCREEN_CONFIG ]]; then
    die "systemd drop-in should be absent after rollback"
  fi
  echo "screen rollback ok"
}

case "$action" in
  check) check ;;
  apply) apply ;;
  rollback) rollback ;;
  *) die "usage: bash screen.sh check|apply|rollback" ;;
esac

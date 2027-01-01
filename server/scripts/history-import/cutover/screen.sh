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
SCREEN_APP_STAGE_DIR=${SCREEN_APP_STAGE_DIR:-$STAGE_ROOT/workbench-screen}
SCREEN_APP_DIR=${SCREEN_APP_DIR:-$ADMIN_ROOT/nexai-workbench-preview/app}
SCREEN_LIMIT_ENV=${SCREEN_LIMIT_ENV:-/etc/nexai-workbench-sub.env}
SCREEN_BACKEND_PORT=${SCREEN_BACKEND_PORT:-8080}
SCREEN_FRONTEND_PORT=${SCREEN_FRONTEND_PORT:-3000}
SERVE_BEFORE=${SERVE_BEFORE:-$BACKUP/serve.before.json}
SERVE_CMD=${SERVE_CMD:-tailscale}
SUDO_CMD=${SUDO_CMD:-sudo}

SCREEN_FILES=(server.py index.html web_auth.py)
SCREEN_SHA256=(
  93e0c5dfdb8bfb854a693817118d57b9d610acb28cb4c420affdfcf18457b446
  be7ea99c29923ce51998e32e2c3777744198cd8db78ab9cecd99bf74b786be23
  b8279ea251496ad8751a7e53926cebe286b296cbe8e10fe761a77761d431251f
)
SCREEN_PREVIOUS_SHA256=(
  addfce10d5d075fa104dd4b894d683903d6b431b3cd28c7d7c2827fb5cd27b5d
  eba8f8949f2a53cd6bc4c1ccc898058a1ec07640ad79fe9fdfd3fd2631cb00a1
  2ef557e2947a7a4953bdce6f7d85a2934c0411e77a3892efad56467f9929d86b
)
action=${1:-}
die() { echo "STOP: $*" >&2; exit 1; }
sudo_run() { "$SUDO_CMD" -n "$@"; }

validate_files() {
  [[ $BACKUP == /* && $SCREEN_CONFIG == /* && $SCREEN_SOURCE == /* && $SCREEN_APP_DIR == /* && $SCREEN_APP_STAGE_DIR == /* ]] || die "paths must be absolute"
  [[ -f $SCREEN_ACCOUNTS && -f $SCREEN_ENV_FILE ]] || die "current screen account files missing"
  [[ $(stat -c %a "$SCREEN_ACCOUNTS") == 600 && $(stat -c %a "$SCREEN_ENV_FILE") == 600 ]] || die "screen account and env files must have mode 0600"
}

file_hash() { sha256sum -- "$1" | awk '{print $1}'; }

validate_app_source() {
  local i name target_hash
  for i in "${!SCREEN_FILES[@]}"; do
    name=${SCREEN_FILES[i]}
    [[ $(file_hash "$SCREEN_APP_STAGE_DIR/$name") == "${SCREEN_SHA256[i]}" ]] || die "unrecognized staged screen file: $name"
    target_hash=$(file_hash "$SCREEN_APP_DIR/$name")
    [[ $target_hash == "${SCREEN_SHA256[i]}" || $target_hash == "${SCREEN_PREVIOUS_SHA256[i]}" ]] ||
      die "unrecognized installed screen file: $name"
  done
}

validate_limit_env() {
  [[ $SCREEN_LIMIT_ENV =~ ^/[a-zA-Z0-9_./-]+$ ]] || die "invalid screen gauge env path"
  sudo_run awk -F= '
    /^[[:space:]]*(#|$)/ { next }
    $1 == "NEXAI_LLM_LIMIT_OWNER_ID" && length($0) > length($1) + 1 { owner++; next }
    $1 == "NEXAI_LLM_LIMIT_RELAY_TOKEN" && length($0) > length($1) + 1 { relay++; next }
    { unexpected++ }
    END { exit !(owner == 1 && relay == 1 && !unexpected) }
  ' "$SCREEN_LIMIT_ENV" || die "screen gauge env must contain only the owner and relay settings"
}

validate_screen_source() {
  [[ -f $SCREEN_SOURCE ]] || die "screen drop-in source missing"
  python3 - "$SCREEN_SOURCE" <<'PY'
import sys
from pathlib import Path
text = Path(sys.argv[1]).read_text()
old = "--https-origin https://nexai-server-1.tail96baca.ts.net:8443"
new = "--https-origin https://aido.nexai.co.kr"
old_count, new_count = text.count(old), text.count(new)
if not ((old_count == 1 and new_count == 0) or (old_count == 0 and new_count == 1)):
    raise SystemExit("STOP: unexpected screen origin in reviewed drop-in")
PY
}

validate_auth_config() {
  local accounts=$1 envfile=$2 expected=$3 verify_url=${4:-} auth_dir=${5:-$SCREEN_APP_DIR}
  python3 -I -B - "$accounts" "$envfile" "$expected" "$verify_url" "$STAGE" "$STAGE_DB" "$auth_dir" <<'PY'
import json, os, subprocess, sys, urllib.request
from pathlib import Path
accounts_path, env_path, expected_path, verify_url, container, database, auth_dir = sys.argv[1:]
sys.path.insert(0, auth_dir)
def envfile(path):
    values = {}
    for raw in Path(path).read_text().splitlines():
        line = raw.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        value = value.strip()
        if len(value) >= 2 and value[0] == value[-1] and value[0] in "'\"":
            value = value[1:-1]
        values[key.strip()] = value
    return values
env = envfile(env_path)
os.environ.update(env)
if expected_path == "-":
    from web_auth import Auth, GoogleLogin
    auth = Auth.load(accounts_path)
    GoogleLogin.from_env(auth)
    print("current screen auth config ok")
    raise SystemExit(0)
accounts = json.loads(Path(accounts_path).read_text())
if not isinstance(accounts, dict) or len(accounts) != 2:
    raise SystemExit("STOP: staged screen accounts must contain exactly two identities")
emails = {str(item.get("google_email", "")).strip().lower() for item in accounts.values()}
if len(emails) != 2 or "" in emails:
    raise SystemExit("STOP: staged Google account mapping is invalid")
env["NEXAI_GOOGLE_ALLOWED_EMAIL"] = ",".join(sorted(emails))
os.environ.update(env)
from web_auth import Auth, GoogleLogin
auth = Auth.load(accounts_path)
GoogleLogin.from_env(auth)
rows = [line.split("\t") for line in Path(expected_path).read_text().splitlines()]
if len(rows) != 2 or {row[0].lower() for row in rows if len(row) == 4} != emails:
    raise SystemExit("STOP: staged screen accounts do not match staged database identities")
sql_emails = ",".join("'" + row[0].lower().replace("'", "''") + "'" for row in rows)
sql = f'SELECT lower(email) || chr(9) || id FROM "user" WHERE lower(email) IN ({sql_emails});'
result = subprocess.run(["docker", "exec", "-i", container, "psql", "-XqAt", "-U", "postgres", "-d", database],
                        input=sql, text=True, capture_output=True, check=True)
expected = dict(line.split("\t", 1) for line in result.stdout.splitlines())
if set(expected) != emails:
    raise SystemExit("STOP: staged DB does not contain both expected users")
for account in accounts.values():
    base_url = verify_url.rstrip("/") if verify_url else account["server_url"].rstrip("/")
    request = urllib.request.Request(base_url + "/api/me",
             headers={"Authorization": "Bearer " + account["token"],
                      "X-Workspace-ID": account["workspace_id"], "Accept": "application/json"})
    with urllib.request.urlopen(request, timeout=3) as response:
        me = json.loads(response.read())
    if me.get("id") != expected[str(account["google_email"]).lower()]:
        raise SystemExit("STOP: staged token resolved to an unexpected user")
print("staged Auth.load, GoogleLogin and both /api/me identities verified")
PY
}

serve_status() { sudo_run "$SERVE_CMD" serve status --json; }

validate_serve_state() {
  python3 - "$1" <<'PY'
import json, os, sys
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
def full_routes(backend, frontend):
    return {
        ("/api/dashboard", f"http://127.0.0.1:{frontend}/api/dashboard"),
        ("/api", f"http://127.0.0.1:{backend}/api"), ("/ws", f"http://127.0.0.1:{backend}/ws"),
        ("/uploads", f"http://127.0.0.1:{backend}/uploads"), ("/auth/google", f"http://127.0.0.1:{backend}/auth/google"),
        ("/login", f"http://127.0.0.1:{frontend}/login"), ("/auth/callback", f"http://127.0.0.1:{frontend}/auth/callback"),
        ("/_next", f"http://127.0.0.1:{frontend}/_next"), ("/auth/google/start", "http://127.0.0.1:8765/auth/google/start"),
        ("/auth/google/callback", "http://127.0.0.1:8765/auth/google/callback"), ("/", "http://127.0.0.1:8765"),
    }
old_ok = routes_443 == [("/", "http://127.0.0.1:3000")]
current_ok = set(routes_443) == full_routes("8080", "3000") and len(routes_443) == 11
# The gauge alone goes to the screen: the frontend cannot read the screen's session, and its 401 logs the page out.
gauge = ("/api/dashboard/llm-limit-status", "http://127.0.0.1:8765/api/dashboard/llm-limit-status")
target_ok = set(routes_443) == full_routes(os.environ.get("SCREEN_BACKEND_PORT", "8080"),
                                            os.environ.get("SCREEN_FRONTEND_PORT", "3000")) | {gauge} and len(routes_443) == 12
port8443 = entries(8443)
if not (old_ok or current_ok or target_ok) or ("/", "http://127.0.0.1:8765") not in port8443:
    raise SystemExit("STOP: unsupported current 443/8443 route; rollback baseline must be the single legacy 443 root")
PY
}

check() {
  validate_files
  validate_screen_source
  validate_app_source
  validate_limit_env
  validate_auth_config "$SCREEN_ACCOUNTS" "$SCREEN_ENV_FILE" -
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
    mkdir -p "$BACKUP/screen.before"
    local name
    for name in "${SCREEN_FILES[@]}"; do
      cp -p "$SCREEN_APP_DIR/$name" "$BACKUP/screen.before/$name"
    done
    (cd "$BACKUP/screen.before" && sha256sum -- "${SCREEN_FILES[@]}") > "$BACKUP/screen.before.sha256"
    cp -p "$SCREEN_ACCOUNTS" "$BACKUP/accounts.before.json"
    cp -p "$SCREEN_ENV_FILE" "$BACKUP/google-env.before"
    if [[ $BACKUP/serve.before.json != "$SERVE_BEFORE" ]]; then
      install -D -m 600 "$BACKUP/serve.before.json" "$SERVE_BEFORE"
    fi
    : > "$BACKUP/started"; chmod 600 "$BACKUP/started"
  fi
}

write_dropin() {
  python3 - "$SCREEN_SOURCE" "$BACKUP/screen-config.next" "$SCREEN_LIMIT_ENV" "$SCREEN_FRONTEND_PORT" <<'PY'
import sys
from pathlib import Path
source, target = map(Path, sys.argv[1:3])
limit_env, frontend = sys.argv[3:]
text = source.read_text()
old = "--https-origin https://nexai-server-1.tail96baca.ts.net:8443"
new = "--https-origin https://aido.nexai.co.kr"
if text.count(old) == 1:
    text = text.replace(old, new, 1)
elif text.count(new) != 1:
    raise SystemExit("STOP: expected exactly one reviewed HTTPS origin")
if new not in text or "--https-origin https://nexai-server-1.tail96baca.ts.net" in text:
    raise SystemExit("STOP: HTTPS origin is not the public AIDO origin")
target.write_text(text.rstrip() + "\n[Service]\n"
                  f"Environment=NEXAI_LLM_LIMIT_UPSTREAM_URL=http://127.0.0.1:{frontend}/api/dashboard/llm-limit-status\n"
                  f"EnvironmentFile={limit_env}\n")
PY
  sudo_run install -D -m 600 "$BACKUP/screen-config.next" "$SCREEN_CONFIG"
}

apply() {
  check
  [[ -f $SCREEN_ACCOUNTS_INPUT && -f $ACCOUNT_INPUT ]] || die "staged accounts or reviewed screen source is missing"
  [[ $(stat -c %a "$SCREEN_ACCOUNTS_INPUT") == 600 && $(stat -c %a "$ACCOUNT_INPUT") == 600 ]] || die "staged account input files must have mode 0600"
  validate_auth_config "$SCREEN_ACCOUNTS_INPUT" "$SCREEN_ENV_FILE" "$ACCOUNT_INPUT" "http://127.0.0.1:${VERIFY_PORT:-8080}" "$SCREEN_APP_STAGE_DIR"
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
  local i name
  for i in "${!SCREEN_FILES[@]}"; do
    name=${SCREEN_FILES[i]}
    install -m 644 "$SCREEN_APP_STAGE_DIR/$name" "$SCREEN_APP_DIR/$name.next"
    [[ $(file_hash "$SCREEN_APP_DIR/$name.next") == "${SCREEN_SHA256[i]}" ]] ||
      die "screen file changed while staging: $name"
  done
  for i in "${!SCREEN_FILES[@]}"; do
    name=${SCREEN_FILES[i]}
    mv -f "$SCREEN_APP_DIR/$name.next" "$SCREEN_APP_DIR/$name"
    [[ $(file_hash "$SCREEN_APP_DIR/$name") == "${SCREEN_SHA256[i]}" ]] ||
      die "screen file installation verification failed: $name"
  done
  write_dropin
  sudo_run systemctl daemon-reload
  sudo_run systemctl restart nexai-workbench-preview
  sudo_run systemctl is-active --quiet nexai-workbench-preview
  python3 - "${SCREEN_VERIFY_URL:-http://127.0.0.1:8765/}" <<'PY' >/dev/null 2>&1 \
    || die "screen did not return HTTP within 30 seconds before route change"
import sys, time, urllib.error, urllib.request
class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect)
deadline = time.monotonic() + 30
while True:
    remaining = deadline - time.monotonic()
    if remaining <= 0:
        raise SystemExit(1)
    try:
        request = urllib.request.Request(sys.argv[1], headers={"Host": "aido.nexai.co.kr"})
        with opener.open(request, timeout=min(1, remaining)) as response:
            status = response.status
    except urllib.error.HTTPError as response:
        status = response.code
    except OSError:  # refused or reset until the restarted service listens
        status = 0
    if 200 <= status < 400:
        raise SystemExit(0)
    else:
        time.sleep(min(0.5, max(0, deadline - time.monotonic())))
PY
  for path in /api/dashboard /api /ws /uploads /auth/google; do
    target=http://127.0.0.1:$SCREEN_BACKEND_PORT$path
    [[ $path == /api/dashboard ]] && target=http://127.0.0.1:$SCREEN_FRONTEND_PORT$path
    sudo_run "$SERVE_CMD" serve --bg --https=443 --set-path="$path" "$target" >/dev/null
  done
  for path in /login /auth/callback /_next; do sudo_run "$SERVE_CMD" serve --bg --https=443 --set-path="$path" "http://127.0.0.1:$SCREEN_FRONTEND_PORT$path" >/dev/null; done
  for path in /auth/google/start /auth/google/callback /api/dashboard/llm-limit-status; do sudo_run "$SERVE_CMD" serve --bg --https=443 --set-path="$path" "http://127.0.0.1:8765$path" >/dev/null; done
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
  (cd "$BACKUP/screen.before" && sha256sum -c "$BACKUP/screen.before.sha256") ||
    die "screen backup verification failed"
  restore_serve
  if [[ -f $BACKUP/config.before ]]; then sudo_run install -D -m 600 "$BACKUP/config.before" "$SCREEN_CONFIG"
  elif [[ -f $BACKUP/config.absent ]]; then sudo_run rm -f "$SCREEN_CONFIG"
  else die "screen drop-in backup is incomplete"
  fi
  local name
  for name in "${SCREEN_FILES[@]}"; do
    cp -p "$BACKUP/screen.before/$name" "$SCREEN_APP_DIR/$name.rollback"
  done
  for name in "${SCREEN_FILES[@]}"; do
    mv -f "$SCREEN_APP_DIR/$name.rollback" "$SCREEN_APP_DIR/$name"
  done
  (cd "$SCREEN_APP_DIR" && sha256sum -c "$BACKUP/screen.before.sha256") ||
    die "screen app rollback verification failed"
  cp -p "$BACKUP/accounts.before.json" "$SCREEN_ACCOUNTS"
  cp -p "$BACKUP/google-env.before" "$SCREEN_ENV_FILE"
  sudo_run systemctl daemon-reload
  sudo_run systemctl restart nexai-workbench-preview
  sudo_run systemctl is-active --quiet nexai-workbench-preview
  cmp -s "$BACKUP/accounts.before.json" "$SCREEN_ACCOUNTS" || die "accounts.json rollback verification failed"
  cmp -s "$BACKUP/google-env.before" "$SCREEN_ENV_FILE" || die "Google environment rollback verification failed"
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

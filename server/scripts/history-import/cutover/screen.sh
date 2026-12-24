#!/usr/bin/env bash
# Reversible screen service switch. Tailscale commands are injectable for rehearsal.
set -euo pipefail
umask 077
: "${BACKUP:?set a private, per-run backup directory}" \
  "${SCREEN_CONFIG:?set the isolated systemd drop-in path}" \
  "${SCREEN_SOURCE:?set the reviewed 443 drop-in source}" \
  "${ACCOUNT_INPUT:?set the private DB account TSV}" \
  "${SCREEN_ACCOUNTS:?set the isolated accounts.json path}" \
  "${SCREEN_ACCOUNTS_INPUT:?set a private JSON file with two complete screen accounts}" \
  "${SCREEN_ENV_FILE:?set the isolated Google environment file}" \
  "${SERVE_BEFORE:?set the saved tailscale serve JSON path}" \
  "${SERVE_CMD:=tailscale}"
action=${1:-}
die() { echo "STOP: $*" >&2; exit 1; }
[[ $SCREEN_CONFIG == /* && $SCREEN_SOURCE == /* && $SERVE_BEFORE == /* ]] || die "paths must be absolute"
[[ -f $SCREEN_ACCOUNTS && -f $SCREEN_ENV_FILE && -f $SCREEN_ACCOUNTS_INPUT && -f $ACCOUNT_INPUT ]] || die "screen account files missing"
[[ $(stat -c %a "$SCREEN_ACCOUNTS_INPUT") == 600 && $(stat -c %a "$ACCOUNT_INPUT") == 600 ]] || die "account input files must have mode 0600"
[[ $(stat -c %a "$SCREEN_ACCOUNTS") == 600 && $(stat -c %a "$SCREEN_ENV_FILE") == 600 ]] || die "screen account and env files must have mode 0600"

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
for key, account in new.items():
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
allow = next((line.partition("=")[2].strip().strip("\"") for line in lines if line.startswith("NEXAI_GOOGLE_ALLOWED_EMAIL=")), None)
if allow is None:
    raise SystemExit("STOP: Google allowlist setting missing")
if {x.strip().lower() for x in allow.split(",") if x.strip()} != seen:
    raise SystemExit("STOP: Google allowlist must match the two screen accounts")
print("screen account inputs valid (2 accounts)")
PY
}

check() {
  [[ -f $SCREEN_SOURCE ]] || die "screen source missing"
  validate_accounts
  [[ -x $(command -v "$SERVE_CMD") ]] || die "serve command unavailable"
  "$SERVE_CMD" serve status --json | python3 -c '
import json, sys
d = json.load(sys.stdin)
web = d.get("Web", {})
def has(port, target):
    return any(k.endswith(":" + str(port)) and v.get("Handlers", {}).get("/", {}).get("Proxy") == target
               for k, v in web.items())
old = has(443, "http://127.0.0.1:3000")
new_root = has(443, "http://127.0.0.1:8765")
new_paths = {
    "/api": "http://127.0.0.1:8080/api", "/ws": "http://127.0.0.1:8080/ws",
    "/uploads": "http://127.0.0.1:8080/uploads", "/auth/google": "http://127.0.0.1:8080/auth/google",
    "/login": "http://127.0.0.1:3000/login", "/auth/callback": "http://127.0.0.1:3000/auth/callback",
    "/_next": "http://127.0.0.1:3000/_next", "/auth/google/start": "http://127.0.0.1:8765/auth/google/start",
    "/auth/google/callback": "http://127.0.0.1:8765/auth/google/callback",
}
handlers = next((v.get("Handlers", {}) for k, v in web.items() if k.endswith(":443")), {})
new = new_root and all(handlers.get(path, {}).get("Proxy") == target for path, target in new_paths.items())
if (not old and not new) or not has(8443, "http://127.0.0.1:8765"):
    raise SystemExit("STOP: unexpected current 443/8443 route")
'
  echo "screen check ok"
}

apply() {
  check
  mkdir -p "$BACKUP"; chmod 700 "$BACKUP"
  if [[ ! -e $BACKUP/serve.before.json ]]; then
    "$SERVE_CMD" serve status --json > "$BACKUP/serve.before.json"
    chmod 600 "$BACKUP/serve.before.json"
    install -D -m 600 "$BACKUP/serve.before.json" "$SERVE_BEFORE"
  fi
  if [[ ! -e $BACKUP/config.absent && ! -e $BACKUP/config.before ]]; then
    if [[ -e $SCREEN_CONFIG ]]; then cp -p "$SCREEN_CONFIG" "$BACKUP/config.before"
    else : > "$BACKUP/config.absent"; chmod 600 "$BACKUP/config.absent"; fi
  fi
  if [[ ! -e $BACKUP/accounts.before.json ]]; then cp -p "$SCREEN_ACCOUNTS" "$BACKUP/accounts.before.json"; cp -p "$SCREEN_ENV_FILE" "$BACKUP/google-env.before"; fi
  python3 - "$SCREEN_ACCOUNTS" "$SCREEN_ACCOUNTS_INPUT" "$SCREEN_ENV_FILE" <<'PY'
import json, sys
from pathlib import Path
target, incoming, envp = map(Path, sys.argv[1:])
accounts = json.loads(incoming.read_text())
target.write_text(json.dumps(accounts, indent=2) + "\n")
lines = envp.read_text().splitlines()
emails = [v["google_email"] for v in accounts.values()]
for i, line in enumerate(lines):
    if line.startswith("NEXAI_GOOGLE_ALLOWED_EMAIL="):
        lines[i] = "NEXAI_GOOGLE_ALLOWED_EMAIL=" + ",".join(emails)
        break
envp.write_text("\n".join(lines) + "\n")
PY
  chmod 600 "$SCREEN_ACCOUNTS" "$SCREEN_ENV_FILE"
  install -D -m 600 "$SCREEN_SOURCE" "$SCREEN_CONFIG"
  systemctl daemon-reload
  systemctl restart nexai-workbench-preview
  systemctl is-active --quiet nexai-workbench-preview
  for path in /api /ws /uploads /auth/google; do "$SERVE_CMD" serve --bg --https=443 --set-path="$path" "http://127.0.0.1:8080$path" >/dev/null; done
  for path in /login /auth/callback /_next; do "$SERVE_CMD" serve --bg --https=443 --set-path="$path" "http://127.0.0.1:3000$path" >/dev/null; done
  for path in /auth/google/start /auth/google/callback; do "$SERVE_CMD" serve --bg --https=443 --set-path="$path" "http://127.0.0.1:8765$path" >/dev/null; done
  "$SERVE_CMD" serve --bg --https=443 --set-path=/ http://127.0.0.1:8765 >/dev/null
  echo "screen apply ok"
}

rollback() {
  if [[ ! -f $BACKUP/serve.before.json && ! -f $BACKUP/accounts.before.json ]]; then
    echo "screen rollback ok (nothing to restore)"
    return
  fi
  if [[ -f $BACKUP/accounts.before.json && -f $BACKUP/google-env.before ]]; then
    cp -p "$BACKUP/accounts.before.json" "$SCREEN_ACCOUNTS"
    cp -p "$BACKUP/google-env.before" "$SCREEN_ENV_FILE"
  fi
  if [[ -f $BACKUP/serve.before.json ]]; then
    "$SERVE_CMD" serve --https=443 off >/dev/null
    "$SERVE_CMD" serve --bg --https=443 http://127.0.0.1:3000 >/dev/null
    for path in /api /ws /uploads /auth/google /login /auth/callback /_next /auth/google/start /auth/google/callback; do
      "$SERVE_CMD" serve --https=443 --set-path="$path" off >/dev/null || true
    done
  fi
  if [[ -f $BACKUP/config.before ]]; then install -D -m 600 "$BACKUP/config.before" "$SCREEN_CONFIG"
  elif [[ -f $BACKUP/config.absent ]]; then rm -f "$SCREEN_CONFIG"; fi
  systemctl daemon-reload
  systemctl restart nexai-workbench-preview
  echo "screen rollback ok"
}

case "$action" in
  check) check ;;
  apply) apply ;;
  rollback) rollback ;;
  *) die "usage: bash screen.sh check|apply|rollback" ;;
esac

#!/usr/bin/env bash
# Prepare pre-existing identities in an isolated cutover database.
# Input is a mode-0600 TSV: email<TAB>name<TAB>workspace UUID<TAB>role.
set -euo pipefail
umask 077

: "${STAGE:?set STAGE to the isolated PostgreSQL container}" \
  "${STAGE_DB:?set STAGE_DB to the isolated database}" \
  "${BACKUP:?set a private, per-run backup directory}" \
  "${DIR:?set DIR to the self-hosted compose directory}"

ADMIN_ROOT=$(cd "$(dirname "$DIR")" && pwd)
ACCOUNT_INPUT=${ACCOUNT_INPUT:-$ADMIN_ROOT/multica-migration/stage11/accounts.tsv}
if [[ -z ${ENV_FILE:-} ]]; then
  ENV_FILE=${COMPOSE_ENV_FILE:-$DIR/.env}
fi
[[ $ENV_FILE == /* ]] || ENV_FILE="$DIR/$ENV_FILE"
SCREEN_ACCOUNTS_CURRENT=${SCREEN_ACCOUNTS_CURRENT:-$ADMIN_ROOT/.config/nexai-workbench-preview/accounts.json}
SCREEN_ACCOUNTS_INPUT=${SCREEN_ACCOUNTS_INPUT:-$ADMIN_ROOT/multica-migration/stage11/screen-accounts.json}
ACCOUNT_HOME_ROOT=${ACCOUNT_HOME_ROOT:-$ADMIN_ROOT/.local/share/nexai-workbench-preview/accounts}
STAGE_ACCOUNTS_MANIFEST=${STAGE_ACCOUNTS_MANIFEST:-$BACKUP/screen-accounts.manifest.json}
SCREEN_SERVER_URL=${SCREEN_SERVER_URL:-http://127.0.0.1:8080}

action=${1:-}
die() { echo "STOP: $*" >&2; exit 1; }
validate_files() {
  [[ $ACCOUNT_INPUT == /* && -f $ACCOUNT_INPUT ]] || die "ACCOUNT_INPUT must be an absolute file"
  [[ $(stat -c %a "$ACCOUNT_INPUT") == 600 ]] || die "ACCOUNT_INPUT must have mode 0600"
  [[ $ENV_FILE == /* && -f $ENV_FILE ]] || die "ENV_FILE must exist"
}

validate() {
  validate_files
  python3 - "$ACCOUNT_INPUT" "$ENV_FILE" <<'PY'
import re, sys, uuid
from pathlib import Path
inp, env = map(Path, sys.argv[1:])
rows = inp.read_text().splitlines()
if len(rows) != 2:
    raise SystemExit("STOP: exactly two account records are required")
emails = []
for line in rows:
    fields = line.split("\t")
    if len(fields) != 4 or not re.fullmatch(r"[^\s@]+@[^\s@]+\.[^\s@]+", fields[0]):
        raise SystemExit("STOP: input must contain two valid email addresses")
    if not fields[1] or fields[3] not in ("owner", "admin", "member"):
        raise SystemExit("STOP: invalid name or role")
    try: uuid.UUID(fields[2])
    except ValueError: raise SystemExit("STOP: invalid workspace id")
    emails.append(fields[0].lower())
if len(set(emails)) != 2:
    raise SystemExit("STOP: duplicate accounts")
if not any(line.startswith("ALLOWED_EMAILS=") for line in env.read_text().splitlines()):
    raise SystemExit("STOP: isolated .env has no ALLOWED_EMAILS setting")
print("account inputs valid (2 accounts)")
PY
}

db_check() {
  [[ $STAGE_DB == nex4149_isolated ]] || die "refusing any database other than nex4149_isolated"
  case "$STAGE" in
    nex4149-postgres|nex4406-isolated) ;;
    nex4406-rehearsal-*) [[ ${NEX4406_REHEARSAL:-} == 1 ]] || die "rehearsal container is not authorized" ;;
    *) die "refusing an unrecognized stage container" ;;
  esac
  docker exec "$STAGE" pg_isready -q -h 127.0.0.1 -U postgres -d "$STAGE_DB" || die "isolated database is not ready"
  docker exec "$STAGE" psql -XqAt -v ON_ERROR_STOP=1 -U postgres -d "$STAGE_DB" \
    -c 'select 1 from information_schema.tables where table_schema = '\''public'\'' and table_name = '\''user'\''' | grep -qx 1 \
    || die "expected Multica schema is missing"
}

apply() {
  validate; db_check
  mkdir -p "$BACKUP"; chmod 700 "$BACKUP"
  if [[ ! -e $BACKUP/env.before ]]; then
    cp -p "$ENV_FILE" "$BACKUP/env.before"
    python3 - "$ACCOUNT_INPUT" "$BACKUP/accounts.input.tsv" <<'PY'
import sys
from pathlib import Path
source, target = map(Path, sys.argv[1:])
rows = []
for line in source.read_text().splitlines():
    fields = line.split("\t")
    fields[0] = fields[0].strip().lower()
    rows.append("\t".join(fields))
target.write_text("\n".join(rows) + "\n")
PY
    chmod 600 "$BACKUP/accounts.input.tsv"
    ACCOUNT_INPUT=$BACKUP/accounts.input.tsv
    python3 - "$ACCOUNT_INPUT" "$BACKUP/emails.sql" <<'PY'
import sys
from pathlib import Path
def q(s): return "'" + s.replace("'", "''") + "'"
emails = [line.split("\t")[0] for line in Path(sys.argv[1]).read_text().splitlines()]
Path(sys.argv[2]).write_text('SELECT email FROM "user" WHERE email IN (' + ",".join(map(q, emails)) + ");\n")
PY
    chmod 600 "$BACKUP/emails.sql"
    docker exec -i "$STAGE" psql -XqAt -v ON_ERROR_STOP=1 -U postgres -d "$STAGE_DB" < "$BACKUP/emails.sql" > "$BACKUP/existing-emails"
    python3 - "$ACCOUNT_INPUT" "$BACKUP/members.sql" <<'PY'
import sys
from pathlib import Path
def q(s): return "'" + s.replace("'", "''") + "'"
rows = [line.split("\t") for line in Path(sys.argv[1]).read_text().splitlines()]
parts = [f"(email={q(email)} AND workspace_id={q(ws)}::uuid)" for email, _, ws, _ in rows]
Path(sys.argv[2]).write_text('SELECT "user".email || \'|\' || member.workspace_id::text FROM member JOIN "user" ON "user".id=member.user_id WHERE ' + " OR ".join(parts) + ";\n")
PY
    chmod 600 "$BACKUP/members.sql"
    docker exec -i "$STAGE" psql -XqAt -v ON_ERROR_STOP=1 -U postgres -d "$STAGE_DB" < "$BACKUP/members.sql" > "$BACKUP/existing-members"
    chmod 600 "$BACKUP/existing-emails"
    chmod 600 "$BACKUP/existing-members"
  else
    [[ -f $BACKUP/accounts.input.tsv ]] || die "account rollback input snapshot is missing"
    ACCOUNT_INPUT=$BACKUP/accounts.input.tsv
  fi
  python3 - "$ACCOUNT_INPUT" "$BACKUP/seed.sql" <<'PY'
import sys
from pathlib import Path
def q(s): return "'" + s.replace("'", "''") + "'"
rows = [line.split("\t") for line in Path(sys.argv[1]).read_text().splitlines()]
out = ["BEGIN;"]
for email, name, ws, role in rows:
    out += [f"INSERT INTO \"user\" (name,email) VALUES ({q(name)},{q(email)}) ON CONFLICT (email) DO NOTHING;",
            f"INSERT INTO member (workspace_id,user_id,role) SELECT {q(ws)}::uuid,id,{q(role)} FROM \"user\" WHERE email={q(email)} ON CONFLICT (workspace_id,user_id) DO NOTHING;"]
out += ["COMMIT;"]
Path(sys.argv[2]).write_text("\n".join(out)+"\n")
PY
  chmod 600 "$BACKUP/seed.sql"
  docker exec -i "$STAGE" psql -Xq -v ON_ERROR_STOP=1 -U postgres -d "$STAGE_DB" < "$BACKUP/seed.sql" >/dev/null
  python3 "$(dirname "$0")/stage_accounts.py" \
    --input "$ACCOUNT_INPUT" --current "$SCREEN_ACCOUNTS_CURRENT" \
    --output "$SCREEN_ACCOUNTS_INPUT" --manifest "$STAGE_ACCOUNTS_MANIFEST" \
    --home-root "$ACCOUNT_HOME_ROOT" --server-url "$SCREEN_SERVER_URL" \
    --container "$STAGE" --database "$STAGE_DB" apply
  python3 - "$ACCOUNT_INPUT" "$ENV_FILE" <<'PY'
import sys
from pathlib import Path
rows = [line.split("\t") for line in Path(sys.argv[1]).read_text().splitlines()]
envp = Path(sys.argv[2])
emails = [r[0] for r in rows]
lines = envp.read_text().splitlines()
for i, line in enumerate(lines):
    if line.startswith("ALLOWED_EMAILS="):
        old = line.partition("=")[2].strip().strip("\"")
        lines[i] = "ALLOWED_EMAILS=" + ",".join(dict.fromkeys([x for x in old.split(",") if x] + emails))
        break
envp.write_text("\n".join(lines) + "\n")
PY
  chmod 600 "$ENV_FILE"
  echo "accounts apply ok (2 identities)"
}

rollback() {
  local stage_running=false
  if [[ -f $BACKUP/existing-emails && -f $BACKUP/existing-members ]]; then
    if docker inspect "$STAGE" --format '{{.State.Running}}' >/dev/null 2>&1; then
      stage_running=$(docker inspect "$STAGE" --format '{{.State.Running}}')
    fi
    if [[ $stage_running == true ]]; then
      db_check
      [[ -f $BACKUP/accounts.input.tsv ]] || die "account rollback input snapshot is missing"
      python3 - "$BACKUP/accounts.input.tsv" "$BACKUP/existing-emails" "$BACKUP/existing-members" "$BACKUP/rollback.sql" <<'PY'
import sys
from pathlib import Path
def q(s): return "'" + s.replace("'", "''") + "'"
rows = [line.split("\t") for line in Path(sys.argv[1]).read_text().splitlines()]
existing = set(Path(sys.argv[2]).read_text().splitlines())
members = set(Path(sys.argv[3]).read_text().splitlines())
new = [r[0] for r in rows if r[0] not in existing]
sql = "BEGIN;\n"
for email, _, ws, _ in rows:
    if f"{email}|{ws}" not in members:
        sql += f'DELETE FROM member WHERE user_id IN (SELECT id FROM "user" WHERE email={q(email)}) AND workspace_id={q(ws)}::uuid;\n'
if new:
    emails = ",".join(map(q, new))
    sql += f'DELETE FROM "user" WHERE email IN ({emails});\n'
sql += "COMMIT;\n"
Path(sys.argv[4]).write_text(sql)
PY
      docker exec -i "$STAGE" psql -Xq -v ON_ERROR_STOP=1 -U postgres -d "$STAGE_DB" < "$BACKUP/rollback.sql" >/dev/null \
        || die "isolated database rollback failed; environment was left unchanged"
    else
      echo "accounts rollback skipped database (staging container absent or stopped)"
    fi
  elif [[ -e $BACKUP/existing-emails || -e $BACKUP/existing-members ]]; then
    # apply writes both snapshots before it can seed either table. A partial
    # snapshot therefore means no DB mutation happened; rollback is a no-op.
    [[ ! -f $BACKUP/seed.sql ]] || die "incomplete rollback snapshot after seed generation"
  fi
  python3 "$(dirname "$0")/stage_accounts.py" \
    --input "$ACCOUNT_INPUT" --current "$SCREEN_ACCOUNTS_CURRENT" \
    --output "$SCREEN_ACCOUNTS_INPUT" --manifest "$STAGE_ACCOUNTS_MANIFEST" \
    --home-root "$ACCOUNT_HOME_ROOT" --server-url "$SCREEN_SERVER_URL" \
    --container "$STAGE" --database "$STAGE_DB" rollback
  if [[ -f $BACKUP/env.before ]]; then
    cp -p "$BACKUP/env.before" "$ENV_FILE" || die "environment rollback failed"
  fi
  echo "accounts rollback ok"
}

case "$action" in
  check) validate; echo "accounts check ok" ;;
  apply) apply ;;
  rollback) rollback ;;
  *) die "usage: bash accounts.sh check|apply|rollback" ;;
esac

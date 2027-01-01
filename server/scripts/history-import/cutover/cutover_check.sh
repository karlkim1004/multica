#!/bin/sh
# NEX-4591 read-only cutover gate. Values, emails and tokens are never printed.
# usage: cutover_check.sh <postgres container> <backend URL> <cutover ISO time> <old backend> <new backend>
set -eu
PG=$1 API=$2 CUT=$3 OLD=$4 NEW=$5
fail=0
q() { docker exec "$PG" sh -c 'psql -U "$POSTGRES_USER" -d "${POSTGRES_DB:-$POSTGRES_USER}" -Atc "$0"' "$1"; }
chk() { v=$2; [ "$v" = "$3" ] && r=OK || { r=FAIL; fail=1; }; echo "$r $1: $v (expected $3)"; }
TEST="u.name IN ('NEX-728 QA','NEX-4430 sub daemon','NEX-3954 Synthetic QA') OR u.name ~* '(qa|e2e|synthetic|test)' OR u.email ~* '(@multica\.(test|ai)$|@.*\.invalid$|\+(qa|e2e|test))'"
chk "test account workspace memberships" "$(q "SELECT count(*) FROM member m JOIN \"user\" u ON u.id=m.user_id WHERE $TEST")" 0
chk "valid test account access tokens" "$(q "SELECT count(*) FROM personal_access_token p JOIN \"user\" u ON u.id=p.user_id WHERE NOT p.revoked AND (p.expires_at IS NULL OR p.expires_at>now()) AND ($TEST)")" 0
chk "valid access tokens created before cutover" "$(q "SELECT count(*) FROM personal_access_token WHERE NOT revoked AND (expires_at IS NULL OR expires_at>now()) AND created_at<'$CUT'")" 0
chk "valid task tokens created before cutover" "$(q "SELECT count(*) FROM task_token WHERE expires_at>now() AND created_at<'$CUT'")" 0
chk "valid daemon tokens created before cutover" "$(q "SELECT count(*) FROM daemon_token WHERE expires_at>now() AND created_at<'$CUT'")" 0
chk "signup allow_signup" "$(curl -fsS -m 10 "$API/api/config" | python3 -c 'import json,sys; print(str(json.load(sys.stdin).get("allow_signup")).lower())')" false
if [ -n "$NEW" ]; then
  backend_env() { docker inspect "$1" --format '{{range .Config.Env}}{{println .}}{{end}}' 2>/dev/null; }
  if ! old_env=$(backend_env "$OLD") || ! new_env=$(backend_env "$NEW"); then
    echo "FAIL backend configuration: cannot inspect both signing configurations"
    exit 1
  fi
  signing_key() { printf '%s\n' "$1" | sed -n 's/^JWT_SECRET=//p'; }
  old_key=$(signing_key "$old_env")
  new_key=$(signing_key "$new_env")
  if [ -z "$old_key" ] || [ -z "$new_key" ]; then
    echo "FAIL old login sessions: signing key is missing"
    fail=1
  elif [ "$old_key" = "$new_key" ]; then
    echo "FAIL old login sessions: signing key is unchanged"
    fail=1
  else
    echo "OK old login sessions: signing key differs"
  fi
  chk "task token enforcement (AUDIT_ONLY disabled)" "$(printf '%s\n' "$new_env" | grep -cE '^MULTICA_TASK_TOKEN_AUDIT_ONLY=(true|1|yes)$' || true)" 0
fi
exit "$fail"

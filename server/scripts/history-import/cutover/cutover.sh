#!/usr/bin/env bash
# NEX-4330: swap a self-hosted Compose project onto migrated volumes, and back.
# The old volumes are never written by this script. See RUNBOOK.md for the order.
#   PROJECT=<compose project> DIR=<compose dir> WORK=<0700 dir> cutover.sh <step>
set -euo pipefail
umask 077
: "${PROJECT:?set PROJECT}" "${DIR:?set DIR}" "${WORK:?set WORK}"
VERIFY_PORT=${VERIFY_PORT:-18099}
MIN_FREE_GB=${MIN_FREE_GB:-25}
EXPECT_TAG=${EXPECT_TAG:-nex4591-2b77c933}
PG_IMAGE=pgvector/pgvector:pg17
NEW_PG=${PROJECT}_pgdata_mig NEW_UP=${PROJECT}_uploads_mig
PGC=${PROJECT}-postgres-1 BEC=${PROJECT}-backend-1
STAGE=nex4149-postgres STAGE_VOL=${PROJECT}_stage_pg TMPC=${PROJECT}-promote
COMPOSE_BASE=$DIR/docker-compose.selfhost.yml
COMPOSE_ENV_FILE=${COMPOSE_ENV_FILE:-$DIR/.env}
[[ $COMPOSE_ENV_FILE = /* ]] || COMPOSE_ENV_FILE="$DIR/$COMPOSE_ENV_FILE"
COMPOSE_FILES=${COMPOSE_FILES:-docker-compose.selfhost.yml}
mapfile -t COMPOSE_PATHS <<< "$COMPOSE_FILES"
mkdir -p "$WORK"

# The service may already run on volumes named in its environment file. After `swap` that file names
# the new volumes, so the copy taken just before is the one that still knows the old names.
ENV_ORIG=$COMPOSE_ENV_FILE
[ ! -e "$WORK/env.orig" ] || ENV_ORIG=$WORK/env.orig
volume_of(){ [ ! -e "$ENV_ORIG" ] || sed -n "s/^$1=//p" "$ENV_ORIG" | tail -1; }
OLD_PG=$(volume_of MULTICA_PGDATA_VOLUME) OLD_UP=$(volume_of MULTICA_UPLOADS_VOLUME)
OLD_PG=${OLD_PG:-${PROJECT}_pgdata} OLD_UP=${OLD_UP:-${PROJECT}_backend_uploads}

die(){ echo "STOP: $*" >&2; exit 1; }
# The server's .env does not pin images: a bare `compose up` would pull other images.
# precheck records the running ones in images.yml and every compose call uses it.
dc(){
  [ -s "$WORK/images.yml" ] || die "no $WORK/images.yml: run precheck first"
  local args=() path
  for path in "${COMPOSE_PATHS[@]}"; do
    [ -n "$path" ] || continue
    [[ $path = /* ]] || path="$DIR/$path"
    args+=(-f "$path")
  done
  args+=(-f "$WORK/images.yml")
  if [ "${CUTOVER_VERIFY:-0}" = 1 ]; then
    args+=(-f "$WORK/verify-port.yml")
  fi
  if [ "${CUTOVER_NEW_FRONTEND:-0}" = 1 ]; then
    [ -s "$WORK/images-next.yml" ] || die "no $WORK/images-next.yml: run precheck first"
    args+=(-f "$WORK/images-next.yml")
  fi
  # Backend settings carried over from the source (runner.py, `settings`): only with the new volumes.
  if [[ -s "$WORK/settings.yml" && ( "${CUTOVER_VERIFY:-0}" = 1 || "${CUTOVER_NEW_FRONTEND:-0}" = 1 ) ]]; then
    args+=(-f "$WORK/settings.yml")
  fi
  docker compose --project-directory "$DIR" --env-file "$COMPOSE_ENV_FILE" -p "$PROJECT" "${args[@]}" "$@"
}
pin_images(){
  echo "services:" > "$WORK/images.tmp"
  for s in postgres backend frontend; do
    name=$(docker inspect "$PROJECT-$s-1" --format '{{.Config.Image}}')
    [ "$(docker inspect "$PROJECT-$s-1" --format '{{.Image}}')" = "$(docker image inspect "$name" --format '{{.Id}}')" ] \
      || die "tag $name no longer points at the running $s image"
    printf '  %s:\n    image: %s\n' "$s" "$name" >> "$WORK/images.tmp"
    if [[ $s == frontend && -n ${SCREEN_FRONTEND_PORT:-} ]]; then
      [[ $SCREEN_FRONTEND_PORT =~ ^[0-9]+$ ]] || die "invalid frontend port"
      # The workbench socket owns the tailnet listener. Compose serves loopback.
      printf '    ports: !override\n      - "127.0.0.1:%s:3000"\n' "$SCREEN_FRONTEND_PORT" >> "$WORK/images.tmp"
    fi
  done
  mv "$WORK/images.tmp" "$WORK/images.yml"
  [ -n "${TARGET_FRONTEND_IMAGE:-}" ] || die "TARGET_FRONTEND_IMAGE is required"
  docker image inspect "$TARGET_FRONTEND_IMAGE" >/dev/null || die "target frontend image is missing"
  printf 'services:\n  frontend:\n    image: %s\n' "$TARGET_FRONTEND_IMAGE" > "$WORK/images-next.tmp"
  mv "$WORK/images-next.tmp" "$WORK/images-next.yml"
}
envof(){ docker inspect "$PGC" --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n "s/^$1=//p"; }
q(){ docker exec -i -e PGOPTIONS='-c timezone=UTC' "$1" psql -XqAt -v ON_ERROR_STOP=1 -U "$2" -d "$3"; }
# One line per table: name|rows|md5 of all rows. history_import* is the tool's ledger.
fingerprint(){ # container user db
  echo "select format('select %L, count(*), md5(coalesce(string_agg(t::text, E''\n'' order by t::text),'''')) from %I.%I t;', schemaname||'.'||tablename, schemaname, tablename) from pg_tables where schemaname not in ('pg_catalog','information_schema') and tablename not like 'history\_import%' order by schemaname, tablename;" \
    | q "$@" | q "$@"
}
files(){ # volume
  docker run --rm --network none -v "$1":/u:ro "$PG_IMAGE" sh -c 'cd /u && find . -type f ! -name .history-import-v2-isolation -exec sha256sum {} + | LC_ALL=C sort -k2'
}
wait_pg(){ for _ in $(seq 90); do docker exec "$1" pg_isready -q -h 127.0.0.1 -U "$2" -d "$3" && return; sleep 1; done; die "$1 not ready"; }
wait_health(){ for _ in $(seq 180); do curl -fs -o /dev/null "http://127.0.0.1:$1/health" && return; sleep 1; done; die "backend on :$1 not healthy"; }
mounted(){ docker inspect "$1" --format '{{range .Mounts}}{{.Name}} {{end}}' | grep -qw "$2" || die "$1 does not use $2"; }
has_settings(){ # names only in messages
  [ -s "$WORK/settings.env" ] || return 0
  local line now
  now=$(docker inspect "$BEC" --format '{{range .Config.Env}}{{println .}}{{end}}')
  while IFS= read -r line; do grep -qxF -- "$line" <<< "$now" || die "the backend does not have ${line%%=*}"; done < "$WORK/settings.env"
  docker exec "$BEC" sh -c '[ -s "$PII_REDACT_MAPPING" ]' || die "the backend cannot read its redaction mapping"
}
absent_volume(){ ! docker volume inspect "$1" >/dev/null 2>&1 || die "volume $1 already exists"; }

precheck(){
  free=$(df -BG --output=avail /var/lib/docker 2>/dev/null | tail -1 | tr -dc 0-9)
  [ "$free" -ge "$MIN_FREE_GB" ] || die "free ${free}G < ${MIN_FREE_GB}G"
  img=$(docker inspect "$BEC" --format '{{.Config.Image}}')
  [[ ${img##*:} == "$EXPECT_TAG"* ]] || die "backend image $img is not $EXPECT_TAG"
  mounted "$PGC" "$OLD_PG"; mounted "$BEC" "$OLD_UP"
  absent_volume "$NEW_PG"; absent_volume "$NEW_UP"; absent_volume "$STAGE_VOL"
  ! docker inspect "$STAGE" >/dev/null 2>&1 || die "container $STAGE already exists (check owner, then rename)"
  pin_images
  echo "precheck ok: free=${free}G image=$img"
}

freeze(){
  dc stop frontend backend
  n=$(echo "select count(*) from pg_stat_activity where datname=current_database() and pid<>pg_backend_pid() and backend_type='client backend';" | q "$PGC" "$(envof POSTGRES_USER)" "$(envof POSTGRES_DB)")
  [ "$n" = 0 ] || die "$n DB client connections remain"
  echo "frozen: backend and frontend stopped, DB clients=0"
}

# An earlier import's files stay in the old volume only: the import writes them again from the source.
# previous_import.py refuses to go on if a remaining attachment still needs one.
backup(){
  u=$(envof POSTGRES_USER) d=$(envof POSTGRES_DB)
  [ ! -e "$WORK/self.dump" ] || die "$WORK/self.dump exists; use a new WORK"
  fingerprint "$PGC" "$u" "$d" > "$WORK/before.txt"
  files "$OLD_UP" > "$WORK/before-files.txt"
  docker exec "$PGC" pg_dump -Fc -U "$u" "$d" > "$WORK/self.dump"
  docker run --rm --network none -v "$OLD_UP":/u:ro "$PG_IMAGE" tar -C /u --exclude=./history-import-v2 -cf - . > "$WORK/self-uploads.tar"
  (cd "$WORK" && sha256sum self.dump self-uploads.tar > SHA256SUMS)
  echo "backup ok: tables=$(wc -l < "$WORK/before.txt") files=$(wc -l < "$WORK/before-files.txt")"
}

stage(){
  (cd "$WORK" && sha256sum -c --quiet SHA256SUMS)
  docker run -d --name "$STAGE" --network none -e POSTGRES_HOST_AUTH_METHOD=trust \
    -v "$STAGE_VOL":/var/lib/postgresql/data "$PG_IMAGE" >/dev/null
  wait_pg "$STAGE" postgres postgres
  docker exec "$STAGE" createdb -U postgres nex4149_isolated
  docker exec -i "$STAGE" pg_restore --no-owner --exit-on-error -U postgres -d nex4149_isolated < "$WORK/self.dump"
  fingerprint "$STAGE" postgres nex4149_isolated > "$WORK/staged.txt"
  diff "$WORK/before.txt" "$WORK/staged.txt" || die "staging DB differs from the backup source"
  marker=$(cat /proc/sys/kernel/random/uuid)
  echo "CREATE TABLE history_import_isolation (purpose text PRIMARY KEY); INSERT INTO history_import_isolation VALUES ('NEX-4149:$marker');" | q "$STAGE" postgres nex4149_isolated
  docker volume create "$NEW_UP" >/dev/null
  docker run --rm -i --network none -v "$NEW_UP":/u "$PG_IMAGE" tar -C /u -xf - < "$WORK/self-uploads.tar"
  echo "$marker" | docker run --rm -i --network none -v "$NEW_UP":/u "$PG_IMAGE" sh -c 'cat > /u/.history-import-v2-isolation'
  echo "stage ok: UPLOAD_ROOT=$(docker volume inspect "$NEW_UP" --format '{{.Mountpoint}}')"
}

promote(){
  u=$(envof POSTGRES_USER) d=$(envof POSTGRES_DB)
  fingerprint "$STAGE" postgres nex4149_isolated > "$WORK/migrated.txt"
  docker exec "$STAGE" pg_dump -Fc --no-owner -T 'public.history_import*' -U postgres nex4149_isolated > "$WORK/migrated.dump"
  docker volume create "$NEW_PG" >/dev/null
  POSTGRES_PASSWORD=$(envof POSTGRES_PASSWORD) docker run -d --name "$TMPC" --network none \
    -e POSTGRES_PASSWORD -e POSTGRES_USER="$u" -e POSTGRES_DB="$d" \
    -v "$NEW_PG":/var/lib/postgresql/data "$PG_IMAGE" >/dev/null || die "cannot start $TMPC"
  wait_pg "$TMPC" "$u" "$d"
  docker exec -i "$TMPC" pg_restore --no-owner --exit-on-error -U "$u" -d "$d" < "$WORK/migrated.dump"
  echo 'ANALYZE;' | q "$TMPC" "$u" "$d"
  fingerprint "$TMPC" "$u" "$d" > "$WORK/promoted.txt"
  diff "$WORK/migrated.txt" "$WORK/promoted.txt" || die "new volume DB differs from the verified staging DB"
  docker stop "$TMPC" >/dev/null; docker rm "$TMPC" >/dev/null
  docker run --rm --network none -v "$NEW_UP":/u "$PG_IMAGE" sh -c 'rm /u/.history-import-v2-isolation && ! ls -d /u/history-import-v2/.*.staging 2>/dev/null'
  files "$NEW_UP" > "$WORK/promoted-files.txt"
  [ -z "$(LC_ALL=C comm -23 <(grep -v '  \./history-import-v2/' "$WORK/before-files.txt" | LC_ALL=C sort) <(LC_ALL=C sort "$WORK/promoted-files.txt"))" ] || die "an existing upload is missing or changed"
  echo "promote ok: tables=$(wc -l < "$WORK/promoted.txt") files=$(wc -l < "$WORK/promoted-files.txt")"
}

swap(){
  docker volume inspect "$NEW_PG" "$NEW_UP" >/dev/null || die "new volumes missing"
  [ -e "$WORK/compose.orig.yml" ] || cp "$COMPOSE_BASE" "$WORK/compose.orig.yml"; [ -e "$WORK/env.orig" ] || cp "$COMPOSE_ENV_FILE" "$WORK/env.orig"
  python3 - "$COMPOSE_BASE" <<'PY'
import sys
path = sys.argv[1]
text = open(path).read()
plain = "\nvolumes:\n  pgdata:\n  backend_uploads:\n"
param = ("\nvolumes:\n"
         "  pgdata:\n    external: true\n    name: ${MULTICA_PGDATA_VOLUME:-${COMPOSE_PROJECT_NAME}_pgdata}\n"
         "  backend_uploads:\n    external: true\n    name: ${MULTICA_UPLOADS_VOLUME:-${COMPOSE_PROJECT_NAME}_backend_uploads}\n")
if param not in text:
    if text.count(plain) != 1:
        sys.exit("STOP: unexpected volumes block in the compose file")
    open(path, "w").write(text.replace(plain, param))
PY
  dc stop frontend backend postgres
  sed -i '/^MULTICA_\(PGDATA\|UPLOADS\)_VOLUME=/d' "$COMPOSE_ENV_FILE"
  [ -z "$(tail -c1 "$COMPOSE_ENV_FILE")" ] || echo >> "$COMPOSE_ENV_FILE"
  printf 'MULTICA_PGDATA_VOLUME=%s\nMULTICA_UPLOADS_VOLUME=%s\n' "$NEW_PG" "$NEW_UP" >> "$COMPOSE_ENV_FILE"
  # A temporary port keeps daemons and the public proxy away until `open`.
  cat > "$WORK/verify-port.yml" <<EOF
services:
  backend:
    ports: !override
      - "127.0.0.1:${VERIFY_PORT}:8080"
EOF
  CUTOVER_VERIFY=1 dc up -d postgres backend
  wait_health "$VERIFY_PORT"
  mounted "$PGC" "$NEW_PG"; mounted "$BEC" "$NEW_UP"
  has_settings
  echo "swap ok: new volumes mounted, backend only on 127.0.0.1:$VERIFY_PORT"
}

open_(){
  CUTOVER_NEW_FRONTEND=1 dc up -d postgres backend frontend
  mounted "$PGC" "$NEW_PG"; mounted "$BEC" "$NEW_UP"
  port=$(dc port backend 8080); wait_health "${port##*:}"
  has_settings
  echo "open ok: writes accepted on the normal port. Reverting from here loses later writes."
}

revert(){
  dc stop frontend backend postgres
  sed -i '/^MULTICA_\(PGDATA\|UPLOADS\)_VOLUME=/d' "$COMPOSE_ENV_FILE"
  printf 'MULTICA_PGDATA_VOLUME=%s\nMULTICA_UPLOADS_VOLUME=%s\n' "$OLD_PG" "$OLD_UP" >> "$COMPOSE_ENV_FILE"
  dc up -d postgres
  u=$(envof POSTGRES_USER) d=$(envof POSTGRES_DB)
  wait_pg "$PGC" "$u" "$d"; mounted "$PGC" "$OLD_PG"
  # Compare before the backend starts: it migrates and schedules on boot.
  fingerprint "$PGC" "$u" "$d" > "$WORK/reverted.txt"
  files "$OLD_UP" > "$WORK/reverted-files.txt"
  diff "$WORK/before.txt" "$WORK/reverted.txt" || die "old DB differs from before the cutover (backend still stopped)"
  diff "$WORK/before-files.txt" "$WORK/reverted-files.txt" || die "old uploads differ (backend still stopped)"
  dc up -d backend frontend
  mounted "$BEC" "$OLD_UP"
  port=$(dc port backend 8080); wait_health "${port##*:}"
  echo "revert ok: DB and uploads identical to before (tables=$(wc -l < "$WORK/reverted.txt"), diff 0)"
}

abort(){ # before `swap`: nothing was changed, just restart the service
  ! grep -qxF "MULTICA_PGDATA_VOLUME=$NEW_PG" "$COMPOSE_ENV_FILE" || die "already swapped; use revert"
  dc up -d postgres backend frontend
  echo "abort ok: old service restarted"
}

case "${1:-}" in
  precheck|freeze|backup|stage|promote|swap|revert|abort) "$1" ;;
  open) open_ ;;
  *) die "usage: cutover.sh precheck|freeze|backup|stage|promote|swap|open|revert|abort" ;;
esac

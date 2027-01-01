#!/usr/bin/env bash
# Mac-side NEX-4407 runner. Only an explicit apply/rollback mutates Oracle.
set -euo pipefail
umask 077
HERE=$(cd "$(dirname "$0")" && pwd)
HOST=${CUTOVER_HOST:-ubuntu@152.67.216.156}
KEY=${CUTOVER_KEY:-$HOME/.ssh/oracle_dashboard}
SSH=(ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -i "$KEY" "$HOST")
SCP=(scp -q -o BatchMode=yes -o StrictHostKeyChecking=yes -i "$KEY")
EXPECTED_AIDO=0a08b9d889bbfc075b79a8779fee25a3a23b27541b57ac2685f5a76c4db2f0c9
EXPECTED_MULTICA=05f12f301d596f96d169d4f65fc7c34d5c92cad39cc0269743380be28deaaba1
TARGET_AIDO=$(shasum -a 256 "$HERE/aido.nexai.co.kr" | awk '{print $1}')
TARGET_MULTICA=$(shasum -a 256 "$HERE/multica.nexai.co.kr" | awk '{print $1}')
REMOTE_DIR=/var/tmp/nex4407-cutover

usage() { echo "usage: $0 check|apply|rollback" >&2; exit 2; }
[[ $# == 1 ]] || usage
ACTION=$1
case "$ACTION" in check|apply|rollback) ;; *) usage ;; esac

remote_hashes() {
  "${SSH[@]}" "sudo sha256sum /etc/nginx/sites-enabled/aido.nexai.co.kr /etc/nginx/sites-enabled/multica.nexai.co.kr"
}
hash_of() { awk -v p="$2" '$2 == p {print $1}' <<<"$1"; }
print_hashes() {
  local actual a m
  actual=$(remote_hashes)
  a=$(hash_of "$actual" /etc/nginx/sites-enabled/aido.nexai.co.kr)
  m=$(hash_of "$actual" /etc/nginx/sites-enabled/multica.nexai.co.kr)
  printf '%s %s\n' "$a" "$m"
}
assert_expected() {
  local hashes
  hashes=$(print_hashes)
  [[ ${hashes%% *} == "$EXPECTED_AIDO" && ${hashes##* } == "$EXPECTED_MULTICA" ]] || { echo "STOP: current nginx hashes differ from reviewed source" >&2; return 1; }
}
assert_target() {
  local hashes
  hashes=$(print_hashes)
  [[ ${hashes%% *} == "$TARGET_AIDO" && ${hashes##* } == "$TARGET_MULTICA" ]] || { echo "STOP: current nginx hashes are not this cutover target" >&2; return 1; }
}

APP_PATHS='/api/aido/ /api/aido/app/latest /api/v1/ai/ /api/v1/auth/ /api/calls/ /api/location/place-name'

# These paths stay on the Mac, and some of them answer 404 or 303 when healthy. So the
# expectation is what they answered just before the switch, not a fixed list of codes.
baseline() {
  "${SSH[@]}" "sudo bash -s -- '$REMOTE_DIR' $APP_PATHS" <<'REMOTE'
set -euo pipefail
d=$1; shift
for path in "$@"; do
  status=$(curl --silent --insecure --max-time 12 --resolve aido.nexai.co.kr:443:127.0.0.1 -o /dev/null -w '%{http_code}' "https://aido.nexai.co.kr$path") || true
  printf '%s %s\n' "$path" "${status:-000}"
done > "$d/app-baseline.next"
mv "$d/app-baseline.next" "$d/app-baseline"
sed 's/^/before /' "$d/app-baseline"
REMOTE
}

smoke() {
  "${SSH[@]}" "sudo bash -s -- '$REMOTE_DIR'" <<'REMOTE'
set -euo pipefail
d=$1
A=aido.nexai.co.kr M=multica.nexai.co.kr
fail() { echo "FAIL $*" >&2; exit 1; }
get() { # host path [curl options]; prints the status, leaves the headers in $h
  local host=$1 path=$2; shift 2
  curl --silent --insecure --max-time 12 --resolve "$host:443:127.0.0.1" -D "$h" -o /dev/null -w '%{http_code}' "$@" "https://$host$path" || true
}
probe() {
  local status; status=$(get "$1" "$2")
  [[ $status == "$3" ]] || fail "$1 $2 status=$status expected=$3"
  echo "$1 $2 $status"
}
header() { grep -Eiq "$1" "$h" || fail "$2"; }
h=$(mktemp); trap 'rm -f "$h"' EXIT

[[ -s $d/app-baseline ]] || fail 'no app baseline from before the switch'
while read -r path before; do
  now=$(get $A "$path")
  # An app endpoint that was already down before the switch must not undo it.
  if [[ $before == 000 || $before == 5?? ]]; then echo "WARN $A $path was $before before the switch, now $now"; continue; fi
  [[ $now == "$before" ]] || fail "$A $path status=$now before=$before"
  echo "$A $path $now (same as before)"
done < "$d/app-baseline"
probe $A /health 200

probe $A / 302
header '^location: (https://aido\.nexai\.co\.kr)?/nexai/issues' "$A / does not lead to /nexai/issues"
probe $A /nexai/issues 200
for name in Strict-Transport-Security X-Content-Type-Options X-Frame-Options Referrer-Policy Permissions-Policy; do
  header "^$name:" "$A /nexai/issues has no $name"
done
echo "$A security headers 5"
# Proves that the new screen accepts this address as its own and sends Google back to it.
probe $A /auth/google/start 302
header '^location: https://accounts\.google\.com/.*redirect_uri=https%3A%2F%2Faido\.nexai\.co\.kr%2Fauth%2Fgoogle%2Fcallback(&|[[:space:]]|$)' "$A sign-in does not return to $A"
# Usage details are owner-only; this anonymous cutover smoke check must not receive them.
probe $A /api/dashboard/llm-limit-status 401
probe $A /api/upload-file 405
probe $A /api/aido/app/download/latest 404
probe $A /api/aido/board/ 404
probe $A '/_next/image?url=/login&w=64&q=75' 404
# The server upgrades only with a workspace; a bare /ws is a correct 400. curl then times out on
# the open socket, which is expected.
ws=$(get $A '/ws?workspace_slug=nexai' --http1.1 --max-time 3 -H 'Origin: https://aido.nexai.co.kr' -H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==')
[[ $ws == 101 ]] || fail "$A /ws websocket status=$ws expected=101"
echo "$A /ws websocket 101"
ws=$(get $A '/ws?workspace_slug=nexai' --http1.1 --max-time 3 -H 'Origin: https://example.invalid' -H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==')
[[ $ws == 403 ]] || fail "$A /ws unauthorized Origin status=$ws expected=403"
echo "$A /ws unauthorized Origin 403"

probe $M / 302
header '^location: https://nexai\.co\.kr/' "$M / missing expected Location"
for path in /api /api/health /ws /ws/; do probe $M "$path" 410; done
REMOTE
}

# A failed smoke test restores the old address, so a slow first answer must not count as one.
smoke_retry() {
  local try
  for try in 1 2 3; do
    if smoke; then return 0; fi
    echo "smoke attempt $try of 3 failed" >&2
    [[ $try == 3 ]] || sleep "${SMOKE_WAIT:-5}"
  done
  return 1
}

case "$ACTION" in
  check)
    assert_expected
    "${SSH[@]}" 'sudo nginx -t && for u in https://aido.nexai.co.kr/health https://aido.nexai.co.kr/ https://multica.nexai.co.kr/; do s=$(curl -sk --max-time 10 -o /dev/null -w "%{http_code}" "$u"); case "$s" in 2??|3??) echo "baseline $u $s";; *) echo "FAIL $u $s" >&2; exit 1;; esac; done'
    echo "CHECK PASS: reviewed source hashes match; no files changed"
    ;;
  rollback)
    hashes=$(print_hashes)
    current_aido=${hashes%% *}; current_multica=${hashes##* }
    [[ $current_aido == "$EXPECTED_AIDO" || $current_aido == "$TARGET_AIDO" ]] || { echo 'STOP: aido hash is neither original nor target' >&2; exit 1; }
    [[ $current_multica == "$EXPECTED_MULTICA" || $current_multica == "$TARGET_MULTICA" ]] || { echo 'STOP: multica hash is neither original nor target' >&2; exit 1; }
    if [[ $current_aido == "$EXPECTED_AIDO" && $current_multica == "$EXPECTED_MULTICA" ]]; then echo 'ROLLBACK PASS: already original'; exit 0; fi
    "${SSH[@]}" "sudo bash -s -- '$REMOTE_DIR' '$EXPECTED_AIDO' '$EXPECTED_MULTICA' '$TARGET_AIDO' '$TARGET_MULTICA'" <<'REMOTE'
set -euo pipefail
d=$1 ea=$2 em=$3 ta=$4 tm=$5
for f in aido multica; do
  p=/etc/nginx/sites-enabled/$f.nexai.co.kr
  if [[ -L $p ]]; then
    real=$(readlink -f -- "$p")
    [[ $real == /etc/nginx/sites-available/* ]] || { echo "STOP: $p symlink target is outside sites-available" >&2; exit 1; }
  else real=$p; fi
  [[ -s $d/$f.before ]] || { echo "STOP: missing saved $f original" >&2; exit 1; }
  expected=$ea; [[ $f == multica ]] && expected=$em
  [[ $(sha256sum "$d/$f.before" | awk '{print $1}') == "$expected" ]] || { echo "STOP: saved $f backup hash mismatch" >&2; exit 1; }
  install -o root -g root -m 644 "$d/$f.before" "$real"
done
nginx -t
systemctl reload nginx
REMOTE
    assert_expected
    echo 'ROLLBACK PASS'
    ;;
  apply)
    hashes=$(print_hashes)
    current_aido=${hashes%% *}; current_multica=${hashes##* }
    [[ $current_aido == "$EXPECTED_AIDO" || $current_aido == "$TARGET_AIDO" ]] || { echo 'STOP: aido hash is neither original nor target' >&2; exit 1; }
    [[ $current_multica == "$EXPECTED_MULTICA" || $current_multica == "$TARGET_MULTICA" ]] || { echo 'STOP: multica hash is neither original nor target' >&2; exit 1; }
    if [[ $current_aido == "$TARGET_AIDO" && $current_multica == "$TARGET_MULTICA" ]]; then
      smoke_retry
      echo 'APPLY PASS: already target'
      exit 0
    fi
    "${SSH[@]}" "sudo install -d -m 700 $REMOTE_DIR"
    # After an interrupted apply the site may already be new; keep the baseline from before it.
    if [[ $current_aido == "$EXPECTED_AIDO" ]]; then baseline; fi
    "${SCP[@]}" "$HERE/aido.nexai.co.kr" "$HOST:/tmp/nex4407-aido"
    "${SCP[@]}" "$HERE/multica.nexai.co.kr" "$HOST:/tmp/nex4407-multica"
    "${SSH[@]}" "sudo bash -s -- '$EXPECTED_AIDO' '$EXPECTED_MULTICA' '$TARGET_AIDO' '$TARGET_MULTICA' '$REMOTE_DIR'" <<'REMOTE'
set -euo pipefail
ea=$1 em=$2 ta=$3 tm=$4 d=$5
for f in aido multica; do
  p=/etc/nginx/sites-enabled/$f.nexai.co.kr
  if [[ -L $p ]]; then
    real=$(readlink -f -- "$p")
    [[ $real == /etc/nginx/sites-available/* ]] || { echo "STOP: $p symlink target is outside sites-available" >&2; exit 1; }
  else real=$p; fi
  old=$ea; target=$ta; [[ $f == multica ]] && { old=$em; target=$tm; }
  current=$(sha256sum "$p" | awk '{print $1}')
  [[ $current == "$old" || $current == "$target" ]] || { echo "STOP: $f hash is neither original nor target" >&2; exit 1; }
  if [[ $current == "$old" && ! -s $d/$f.before ]]; then cp -p "$real" "$d/$f.before"; fi
  if [[ -e $d/$f.before ]]; then
    [[ $(sha256sum "$d/$f.before" | awk '{print $1}') == "$old" ]] || { echo "STOP: saved $f backup hash mismatch" >&2; exit 1; }
  elif [[ $current == "$target" ]]; then echo "STOP: missing saved $f original" >&2; exit 1
  fi
done
install -o root -g root -m 644 /tmp/nex4407-aido "$(readlink -f /etc/nginx/sites-enabled/aido.nexai.co.kr)"
install -o root -g root -m 644 /tmp/nex4407-multica "$(readlink -f /etc/nginx/sites-enabled/multica.nexai.co.kr)"
if ! nginx -t; then
  install -o root -g root -m 644 "$d/aido.before" "$(readlink -f /etc/nginx/sites-enabled/aido.nexai.co.kr)"
  install -o root -g root -m 644 "$d/multica.before" "$(readlink -f /etc/nginx/sites-enabled/multica.nexai.co.kr)"
  nginx -t && systemctl reload nginx
  echo 'APPLY FAILED: nginx syntax; original files restored' >&2
  exit 1
fi
systemctl reload nginx
REMOTE
    if ! smoke_retry; then
      "$0" rollback
      echo 'APPLY FAILED: route smoke failed; automatic rollback completed' >&2
      exit 1
    fi
    assert_target
    echo 'APPLY PASS'
    ;;
esac

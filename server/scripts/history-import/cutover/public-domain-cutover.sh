#!/usr/bin/env bash
# Mac-side NEX-4407 runner. No command modifies Oracle unless `apply` is explicit.
set -euo pipefail
umask 077
HERE=$(cd "$(dirname "$0")" && pwd)
HOST=${CUTOVER_HOST:-ubuntu@152.67.216.156}
KEY=${CUTOVER_KEY:-$HOME/.ssh/oracle_dashboard}
SSH=(ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -i "$KEY" "$HOST")
SCP=(scp -q -o BatchMode=yes -o StrictHostKeyChecking=yes -i "$KEY")
EXPECTED_AIDO=ed8ce46ca883afa8376352041f0e927fa45966ffe5bd51d71680d0964e6ddd02
EXPECTED_MULTICA=68f4cabcca33744492551e5021f8e589683d136f95246731b0779ec56445bab3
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
assert_expected() {
  local actual
  actual=$(remote_hashes)
  grep -q "^$EXPECTED_AIDO  /etc/nginx/sites-enabled/aido.nexai.co.kr$" <<<"$actual" || { echo "STOP: current aido nginx hash differs from reviewed source" >&2; return 1; }
  grep -q "^$EXPECTED_MULTICA  /etc/nginx/sites-enabled/multica.nexai.co.kr$" <<<"$actual" || { echo "STOP: current multica nginx hash differs from reviewed source" >&2; return 1; }
}
assert_target() {
  local actual
  actual=$(remote_hashes)
  grep -q "^$TARGET_AIDO  /etc/nginx/sites-enabled/aido.nexai.co.kr$" <<<"$actual" || { echo "STOP: current aido nginx hash is not this cutover's target" >&2; return 1; }
  grep -q "^$TARGET_MULTICA  /etc/nginx/sites-enabled/multica.nexai.co.kr$" <<<"$actual" || { echo "STOP: current multica nginx hash is not this cutover's target" >&2; return 1; }
}
smoke() {
  "${SSH[@]}" 'sudo bash -s' <<'REMOTE'
set -euo pipefail
probe() {
  host=$1 path=$2 expected=$3
  status=$(curl --silent --show-error --insecure --max-time 12 --resolve "$host:443:127.0.0.1" -o /dev/null -w '%{http_code}' "https://$host$path") || return 1
  case "$expected:$status" in
    ok:2??|ok:3??|ok:4??|gone:410|redirect:302) printf '%s %s %s\n' "$host" "$path" "$status" ;;
    *) echo "FAIL $host $path status=$status expected=$expected" >&2; return 1 ;;
  esac
}
probe aido.nexai.co.kr /api/aido/ ok
probe aido.nexai.co.kr /api/v1/ai/ ok
probe aido.nexai.co.kr /api/v1/auth/ ok
probe aido.nexai.co.kr /api/calls/ ok
probe aido.nexai.co.kr /api/location/place-name ok
probe aido.nexai.co.kr /health ok
probe aido.nexai.co.kr / ok
probe aido.nexai.co.kr /api/dashboard/llm-limit-status ok
probe aido.nexai.co.kr /api/upload-file ok
probe aido.nexai.co.kr /ws ok
probe multica.nexai.co.kr / redirect
headers=$(curl --silent --show-error --insecure --max-time 12 --resolve 'multica.nexai.co.kr:443:127.0.0.1' -D - -o /dev/null https://multica.nexai.co.kr/)
grep -Eiq '^location: https://nexai\.co\.kr/' <<<"$headers" || { echo 'FAIL multica.nexai.co.kr / missing expected Location' >&2; return 1; }
echo 'multica.nexai.co.kr / Location https://nexai.co.kr/'
probe multica.nexai.co.kr /api gone
probe multica.nexai.co.kr /api/health gone
probe multica.nexai.co.kr /ws gone
probe multica.nexai.co.kr /ws/ gone
REMOTE
}

case "$ACTION" in
  check)
    assert_expected
    "${SSH[@]}" 'sudo nginx -t && for u in https://aido.nexai.co.kr/health https://aido.nexai.co.kr/ https://multica.nexai.co.kr/; do s=$(curl -sk --max-time 10 -o /dev/null -w "%{http_code}" "$u"); case "$s" in 2??|3??|4??) echo "baseline $u $s";; *) echo "FAIL $u $s" >&2; exit 1;; esac; done'
    echo "CHECK PASS: reviewed source hashes match; no files changed"
    ;;
  rollback)
    assert_target
    "${SSH[@]}" "sudo test -s $REMOTE_DIR/aido.before && sudo test -s $REMOTE_DIR/multica.before && sudo cp -p $REMOTE_DIR/aido.before /etc/nginx/sites-enabled/aido.nexai.co.kr && sudo cp -p $REMOTE_DIR/multica.before /etc/nginx/sites-enabled/multica.nexai.co.kr && sudo nginx -t && sudo systemctl reload nginx"
    assert_expected
    echo "ROLLBACK PASS"
    ;;
  apply)
    assert_expected
    "${SSH[@]}" "sudo install -d -m 700 $REMOTE_DIR"
    "${SCP[@]}" "$HERE/aido.nexai.co.kr" "$HOST:/tmp/nex4407-aido"
    "${SCP[@]}" "$HERE/multica.nexai.co.kr" "$HOST:/tmp/nex4407-multica"
    "${SSH[@]}" "sudo bash -s -- '$EXPECTED_AIDO' '$EXPECTED_MULTICA' '$REMOTE_DIR'" <<'REMOTE'
set -euo pipefail
a=$1 m=$2 d=$3
actual=$(sha256sum /etc/nginx/sites-enabled/aido.nexai.co.kr /etc/nginx/sites-enabled/multica.nexai.co.kr)
grep -q "^$a  /etc/nginx/sites-enabled/aido.nexai.co.kr$" <<<"$actual" || { echo 'STOP: aido hash changed during apply' >&2; exit 1; }
grep -q "^$m  /etc/nginx/sites-enabled/multica.nexai.co.kr$" <<<"$actual" || { echo 'STOP: multica hash changed during apply' >&2; exit 1; }
cp -p /etc/nginx/sites-enabled/aido.nexai.co.kr "$d/aido.before"
cp -p /etc/nginx/sites-enabled/multica.nexai.co.kr "$d/multica.before"
install -o root -g root -m 644 /tmp/nex4407-aido /etc/nginx/sites-enabled/aido.nexai.co.kr
install -o root -g root -m 644 /tmp/nex4407-multica /etc/nginx/sites-enabled/multica.nexai.co.kr
if ! nginx -t; then
  cp -p "$d/aido.before" /etc/nginx/sites-enabled/aido.nexai.co.kr
  cp -p "$d/multica.before" /etc/nginx/sites-enabled/multica.nexai.co.kr
  nginx -t
  systemctl reload nginx
  echo 'APPLY FAILED: nginx syntax; files restored, reload not attempted' >&2
  exit 1
fi
systemctl reload nginx
REMOTE
    if ! smoke; then
      "$0" rollback
      echo "APPLY FAILED: route smoke failed; automatic rollback completed" >&2
      exit 1
    fi
    echo "APPLY PASS"
    ;;
esac

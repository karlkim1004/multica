#!/usr/bin/env bash
# Mac-side NEX-4407 runner. Only an explicit apply/rollback mutates Oracle.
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

smoke() {
  "${SSH[@]}" 'sudo bash -s' <<'REMOTE'
set -euo pipefail
probe() {
  host=$1 path=$2 expected=$3
  status=$(curl --silent --show-error --insecure --max-time 12 --resolve "$host:443:127.0.0.1" -o /dev/null -w '%{http_code}' "https://$host$path") || return 1
  [[ ,$expected, == *,${status},* ]] || { echo "FAIL $host $path status=$status expected=${expected//,/, }" >&2; return 1; }
  printf '%s %s %s\n' "$host" "$path" "$status"
}
probe aido.nexai.co.kr /api/aido/ 200,401,405,422
probe aido.nexai.co.kr /api/v1/ai/ 200,401,405,422
probe aido.nexai.co.kr /api/v1/auth/ 200,401,405,422
probe aido.nexai.co.kr /api/calls/ 200,401,405,422
probe aido.nexai.co.kr /api/location/place-name 200,401,405,422
probe aido.nexai.co.kr /health 200
probe aido.nexai.co.kr / 200
probe aido.nexai.co.kr /api/dashboard/llm-limit-status 200
probe aido.nexai.co.kr /api/upload-file 200,401,405,422
ws_status=$(curl --silent --show-error --insecure --http1.1 --max-time 3 --resolve 'aido.nexai.co.kr:443:127.0.0.1' -H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' -o /dev/null -w '%{http_code}' https://aido.nexai.co.kr/ws) || ws_rc=$?
[[ ${ws_status:-000} == 101 ]] || { echo "FAIL aido.nexai.co.kr /ws websocket status=${ws_status:-000} curl_rc=${ws_rc:-0} expected=101" >&2; exit 1; }
echo 'aido.nexai.co.kr /ws websocket 101'
probe multica.nexai.co.kr / 302
headers=$(curl --silent --show-error --insecure --max-time 12 --resolve 'multica.nexai.co.kr:443:127.0.0.1' -D - -o /dev/null https://multica.nexai.co.kr/)
grep -Eiq '^location: https://nexai\.co\.kr/' <<<"$headers" || { echo 'FAIL multica.nexai.co.kr / missing expected Location' >&2; exit 1; }
echo 'multica.nexai.co.kr / Location https://nexai.co.kr/'
probe multica.nexai.co.kr /api 410
probe multica.nexai.co.kr /api/health 410
probe multica.nexai.co.kr /ws 410
probe multica.nexai.co.kr /ws/ 410
REMOTE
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
      smoke
      echo 'APPLY PASS: already target'
      exit 0
    fi
    "${SSH[@]}" "sudo install -d -m 700 $REMOTE_DIR"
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
    if ! smoke; then
      "$0" rollback
      echo 'APPLY FAILED: route smoke failed; automatic rollback completed' >&2
      exit 1
    fi
    assert_target
    echo 'APPLY PASS'
    ;;
esac

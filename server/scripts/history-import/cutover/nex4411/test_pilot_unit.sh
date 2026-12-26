#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd -- "$(dirname -- "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin"
cat >"$tmp/bin/systemctl" <<'MOCK'
#!/usr/bin/env bash
case "$*" in
  *"-p MainPID"*) printf '%s\n' "${MOCK_PID:-1234}" ;;
  *"is-active"*) [[ "${MOCK_ACTIVE:-yes}" == yes ]] ;;
  *) exit 0 ;;
esac
MOCK
cat >"$tmp/bin/multica" <<'MOCK'
#!/usr/bin/env bash
printf '{"status":"%s"}\n' "${MOCK_STATUS:-running}"
MOCK
cat >"$tmp/bin/sleep" <<'MOCK'
#!/usr/bin/env bash
:
MOCK
chmod +x "$tmp/bin/"*
PATH="$tmp/bin:$PATH"
export PATH
source "$script_dir/pilot_unit.sh"

MOCK_STATUS=stopped
export MOCK_STATUS
if verify_started; then
  echo "FAIL: immediate-exit daemon was accepted" >&2
  exit 1
else
  code=$?
  [[ "$code" == 3 ]] || { echo "FAIL: expected exit 3, got $code" >&2; exit 1; }
fi

MOCK_STATUS=running
MOCK_PID=1234
MOCK_ACTIVE=yes
export MOCK_STATUS MOCK_PID MOCK_ACTIVE
verify_started
echo "PASS: immediate exit rejected (exit 3); stable running daemon accepted"

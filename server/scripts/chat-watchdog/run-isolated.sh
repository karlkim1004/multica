#!/usr/bin/env bash
# Run from any directory with Docker, jq, and Python 3.
set -euo pipefail
root=$(cd "$(dirname "$0")/../../.." && pwd)
out=$(realpath -m "${1:-$(mktemp -d /tmp/nex4215.XXXXXX)}")
scenario=${2:-queued}
[[ "$scenario" == queued || "$scenario" == retry ]] || { echo 'Expected queued or retry.' >&2; exit 1; }
mkdir -p "$out"
[[ -z "$(ls -A "$out")" ]] || { echo 'Use an empty output directory.' >&2; exit 1; }
tag="nex4215-$(basename "$(mktemp -d /tmp/nex4205-id.XXXXXX)" | cut -d. -f2 | tr '[:upper:]' '[:lower:]')"
db_url='postgres://nex4205:nex4205-fixture@db:5432/nex4205?sslmode=disable'
db_image=pgvector/pgvector:pg17
go_image=golang:1.26.1
user_id=10000000-0000-4000-8000-000000000001
workspace=10000000-0000-4000-8000-000000000002
daemon_id=10000000-0000-4000-8000-000000000003
answered=10000000-0000-4000-8000-000000000004
retry=10000000-0000-4000-8000-000000000005
pat=mul_nex4205_disposable_fixture
docker image inspect "$db_image" "$go_image" --format '{{.Id}}' > "$out/images.txt"
docker network create --internal "$tag" >/dev/null
cleanup() {
    docker logs "$tag-daemon" > "$out/daemon.raw.txt" 2>&1 || true
    docker logs "$tag-server" > "$out/server.raw.txt" 2>&1 || true
    docker stop "$tag-daemon" "$tag-server" "$tag-db" >/dev/null 2>&1 || true
    docker network rm "$tag" >/dev/null 2>&1 || true
    printf 'Evidence directory %s\n' "$out"
}
trap cleanup EXIT
pg() { docker exec -i "$tag-db" psql -X -v ON_ERROR_STOP=1 -U nex4205 "$@"; }
fixture_mount="type=bind,source=$out,target=/fixture"
cli_env=(-e MULTICA_SERVER_URL=http://server:8080 -e "MULTICA_WORKSPACE_ID=$workspace" -e "MULTICA_TOKEN=$pat")
multica() { docker exec "${cli_env[@]}" "$tag-daemon" /fixture/bin/multica "$@"; }
request() {
    local method=$1 session=$2 task=$3 message=$4 credential=${5:-$pat}
    docker exec "$tag-daemon" curl -sS -X "$method"         -H "Authorization: Bearer $credential" -H "X-Workspace-ID: $workspace"         "http://server:8080/api/chat/sessions/$session/watchdog/$task/$message"
}
status_code() {
    docker exec "$tag-daemon" curl -sS -o /dev/null -w '%{http_code}' -X POST         -H "Authorization: Bearer $1" -H "X-Workspace-ID: $workspace"         "http://server:8080/api/chat/sessions/$2/watchdog/$3/$4"
}
wait_until() {
    for _ in {1..60}; do
        if "$@"; then return 0; fi
        sleep 1
    done
    echo "Timed out: $*" >&2
    return 1
}
task_answered() {
    [[ $(pg -Atc "SELECT count(*) FROM chat_message m JOIN agent_task_queue t ON t.id=m.task_id WHERE t.id='$1' AND t.status='completed' AND m.role='assistant' AND m.failure_reason IS NULL") == 1 ]]
}
provider_waiting() {
    docker exec "$tag-daemon" test -s /fixture/provider-state/first-input-two
}

mkdir -p "$out"/{bin,daemon-home/.multica,workspaces}
cp "$root/server/scripts/chat-watchdog/"{isolated_watchdog,watchdog}.py "$out/"
install -m 0755 "$root/server/scripts/chat-watchdog/fixture_claude.py" "$out/bin/claude"
printf '%s\n' NEX4205_INPUT_ONE > "$out/input-one"
printf '%s\n' NEX4205_INPUT_TWO > "$out/input-two"
printf '%s\n' NEX4215_FOLLOWUP > "$out/followup"

docker run --rm --mount "$fixture_mount" --mount "type=bind,source=$root/server,target=/src,readonly" -w /src "$go_image" \
    sh -ec 'go build -o /fixture/bin/ ./cmd/migrate ./cmd/server ./cmd/multica
        go test -c -o /fixture/bin/handler.test ./internal/handler'
docker run -d --rm --name "$tag-db" --network "$tag" --network-alias db \
    -e POSTGRES_USER=nex4205 -e POSTGRES_PASSWORD=nex4205-fixture -e POSTGRES_DB=nex4205 "$db_image" >/dev/null
wait_until docker exec "$tag-db" pg_isready -U nex4205
docker run --rm --network "$tag" --mount "$fixture_mount" \
    --mount "type=bind,source=$root/server,target=/src,readonly" -w /src -e "DATABASE_URL=$db_url" "$go_image" \
    /fixture/bin/migrate up > "$out/migrations.raw.txt"
docker run --rm --network "$tag" --mount "$fixture_mount"     -e "DATABASE_URL=$db_url" "$go_image"     /fixture/bin/handler.test -test.v -test.run '^Test(ChatWatchdogPreservesNativeRetries|SplitChatMessages|CreateRetryTask_InheritsIsLeaderTask)$'     | tee "$out/go-tests.raw.txt"
grep -q -- '--- PASS: TestChatWatchdogPreservesNativeRetries' "$out/go-tests.raw.txt"
(cd "$root/server/scripts/chat-watchdog" && PYTHONDONTWRITEBYTECODE=1 python3 -m unittest -v test_watchdog_v5)     2>&1 | tee "$out/python-tests.raw.txt"
docker run -d --rm --name "$tag-server" --network "$tag" --network-alias server --mount "$fixture_mount" \
    -e "DATABASE_URL=$db_url" -e MULTICA_CHAT_SECRET_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA= \
    -e "MULTICA_CHAT_WATCHDOG_SESSIONS=$answered $retry" -e JWT_SECRET=nex4205-isolated-fixture "$go_image" /fixture/bin/server >/dev/null

pg <<SQL
INSERT INTO "user"(id,name,email) VALUES ('$user_id','Fixture','fixture@example.test');
INSERT INTO workspace(id,name,slug) VALUES ('$workspace','Fixture','nex4205-fixture');
INSERT INTO member(user_id,workspace_id,role) VALUES ('$user_id','$workspace','owner');
INSERT INTO personal_access_token(user_id,name,token_hash,token_prefix)
VALUES ('$user_id','fixture',encode(digest('$pat','sha256'),'hex'),'mul_nex4');
INSERT INTO "user"(id,name,email) VALUES ('10000000-0000-4000-8000-000000000006','Other','other@example.test');
INSERT INTO member(user_id,workspace_id,role) VALUES ('10000000-0000-4000-8000-000000000006','$workspace','member');
INSERT INTO personal_access_token(user_id,name,token_hash,token_prefix)
VALUES ('10000000-0000-4000-8000-000000000006','other',encode(digest('mul_nex4205_other_fixture','sha256'),'hex'),'mul_nex4');
SQL
wait_until docker exec "$tag-server" sh -c 'curl -fsS http://127.0.0.1:8080/health >/dev/null'
runtime=$(docker exec "${cli_env[@]}" "$tag-server" /fixture/bin/multica daemon provision-owner \
    --workspace-id "$workspace" --daemon-id "$daemon_id" --provider claude --name 'Fixture Claude' \
    --output-file /fixture/daemon-token | awk '/^Runtime ID:/ {print $3}')
docker exec -e "NEX4205_WORKSPACE=$workspace" "$tag-server" python3 -c '
import json, os, pathlib
token_path = pathlib.Path("/fixture/daemon-token")
config = pathlib.Path("/fixture/daemon-home/.multica/config.json")
config.touch(mode=0o600, exist_ok=False)
config.write_text(json.dumps(dict(server_url="http://server:8080", workspace_id=os.environ["NEX4205_WORKSPACE"], token=token_path.read_text())))
token_path.unlink()
'
docker run -d --rm --name "$tag-daemon" --network "$tag" --mount "$fixture_mount" \
    -e HOME=/fixture/daemon-home -e MULTICA_CLAUDE_PATH=/fixture/bin/claude \
    -e MULTICA_WORKSPACES_ROOT=/fixture/workspaces -e MULTICA_GC_ENABLED=false \
    "$go_image" /fixture/bin/multica daemon start --foreground --daemon-id "$daemon_id" --no-auto-update --poll-interval 1s >/dev/null
wait_until docker exec "$tag-daemon" sh -c 'curl -fsS http://127.0.0.1:19514/health >/dev/null'
agent=$(multica agent create --name 'Fixture agent' --runtime-id "$runtime" --output json | jq -er .id)

pg <<SQL
INSERT INTO chat_session(id,workspace_id,agent_id,creator_id,title) VALUES
('$answered','$workspace','$agent','$user_id','Completed scenario'),
('$retry','$workspace','$agent','$user_id','Watchdog scenario');
SQL
multica chat send "$answered" --content-file /fixture/input-one | tee "$out/control-input.json"
control_task=$(jq -er .task_id "$out/control-input.json")
wait_until task_answered "$control_task"
control_message=$(jq -er .message_id "$out/control-input.json")
[[ $(status_code invalid "$answered" "$control_task" "$control_message") == 401 ]]
[[ $(status_code mul_nex4205_other_fixture "$answered" "$control_task" "$control_message") == 403 ]]
echo 'PASS: invalid credential 401, other session member 403'
request POST "$answered" "$control_task" "$control_message" | tee "$out/already-answered.json"
jq -e --arg message "$(jq -er .message_id "$out/control-input.json")" \
    '.status == "already_answered" and .message_id == $message and .answer_id and (has("replacement_task_id")|not)' "$out/already-answered.json" >/dev/null

multica chat send "$retry" --content-file /fixture/input-one | tee "$out/input-one.json"
first_task=$(jq -er .task_id "$out/input-one.json")
wait_until task_answered "$first_task"
multica chat send "$retry" --content-file /fixture/input-two | tee "$out/input-two.json"
second_task=$(jq -er .task_id "$out/input-two.json")
wait_until provider_waiting
if [[ "$scenario" == queued ]]; then
    multica chat send "$retry" --content-file /fixture/followup | tee "$out/followup.json"
    followup_task=$(jq -er .task_id "$out/followup.json")
    [[ "$followup_task" != "$second_task" ]]
    [[ $(pg -Atc "SELECT status FROM agent_task_queue WHERE id='$followup_task'") == queued ]]
    # The queued task owns the follow-up even if the original has no retry budget.
    pg -c "UPDATE agent_task_queue SET max_attempts=attempt WHERE id='$second_task'"

fi
# An intermediate notice does not complete the stalled task.
pg -c "INSERT INTO chat_message(chat_session_id,role,content,task_id) VALUES ('$retry','assistant','Fixture intermediate notice','$second_task')"
second_message=$(jq -er .message_id "$out/input-two.json")
request POST "$retry" "$second_task" "$second_message" | jq -e '.status == "ineligible"'
request GET "$retry" "$second_task" "$second_message" | jq -e '.status == "pending" and (has("answer_id")|not)'
echo 'Waiting 510 real seconds for the watchdog threshold'
sleep 510
docker exec "${cli_env[@]}" "$tag-daemon" \
    python3 /fixture/isolated_watchdog.py "$agent" "$retry" | tee "$out/watchdog.raw.jsonl"
event=$(jq -ces 'map(select(.event == "server_chat_recovery")) | if length == 1 then .[0] else error("expected one recovery") end' "$out/watchdog.raw.jsonl")
if [[ "$scenario" == queued ]]; then
    jq -e --arg task "$second_task" --arg message "$second_message" \
        '.status == "ineligible" and .reason == "followup_pending" and .original_task_id == $task and .message_id == $message and (has("replacement_task_id")|not)' <<< "$event"
    wait_until task_answered "$followup_task"
    jq -e --arg task "$followup_task" '.task == $task and .both_pending_inputs' "$out/provider-state/followup.json"
    [[ $(pg -Atc "SELECT status FROM agent_task_queue WHERE id='$second_task'") == failed ]]
    [[ $(pg -Atc "SELECT count(*) FROM agent_task_queue WHERE parent_task_id='$second_task'") == 0 ]]
    [[ $(pg -Atc "SELECT content FROM chat_message WHERE task_id='$followup_task' AND role='assistant'") == NEX4215_ANSWER_BOTH ]]
    jq -se '
        map(select(.event == "notification_fixture") | .message)
        | (map(select(. == "아이유 응답 지연 — 복구 중")) | length == 1)
          and all(.[]; . == "아이유 응답 지연 — 복구 중" or . == "아이유 응답 지연 — 배정 대기 (종료 조치 없음)")
    ' "$out/watchdog.raw.jsonl"
else
    child=$(jq -er .replacement_task_id <<< "$event")
    wait_until task_answered "$child"
    request POST "$retry" "$second_task" "$second_message" | tee "$out/duplicate-and-answer.json"
    jq -e --arg original "$second_task" --arg child "$child" --arg message "$second_message" \
        '.status == "recovered" and .original_task_id == $original and .message_id == $message and .replacement_task_id == $child and .answer_id' "$out/duplicate-and-answer.json" >/dev/null
    [[ $(pg -Atc "SELECT count(*) FROM agent_task_queue WHERE parent_task_id='$second_task'") == 1 ]]
    [[ $(pg -Atc "SELECT content FROM chat_message WHERE task_id='$child' AND role='assistant'") == NEX4205_ANSWER_TWO ]]
fi
pg -P pager=off -c "SELECT id, status, parent_task_id, runtime_id, created_at, started_at, completed_at FROM agent_task_queue ORDER BY created_at" \
    -c "SELECT id, role, task_id, failure_reason, btrim(content,E'\n') AS content, created_at FROM chat_message ORDER BY created_at" | tee "$out/postgres.raw.txt"
[[ $(pg -Atc "SELECT count(*) FROM agent_task_queue WHERE parent_task_id='$control_task'") == 0 ]]
docker logs "$tag-server" 2>&1 | awk -v message="$second_message" '/chat watchdog recovery/ && index($0,message) {print}' | tee "$out/audit.raw.txt"
grep -q 'outcome=ineligible' "$out/audit.raw.txt"
if [[ "$scenario" == retry ]]; then
    grep -q 'outcome=recovered' "$out/audit.raw.txt"
    echo 'PASS: exactly one recovery, duplicate ID stable, answered input skipped'
else
    grep -q 'reason=followup_pending' "$out/audit.raw.txt"
    echo 'PASS: original stalled task detected, no duplicate, queued task received both unanswered inputs, no resend notification'
fi

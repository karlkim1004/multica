# NEX-4129 격리 이력 리허설

이 도구는 NEX-4111의 승인 SQLite 표본을 같은 자체 호스팅 스키마의 폐기 가능한 PostgreSQL 사본에 적용한다. PostgreSQL 17 컨테이너 이름은 `nex4129-postgres`이고 DB 이름은 `nex4129_isolated`다. 실행 계정은 해당 컨테이너에 접근할 수 있어야 한다.

1. 자체 서버의 스키마와 `schema_migrations`만 내부 전용 네트워크의 새 PostgreSQL 인스턴스에 복원한다. 그 인스턴스에 `CREATE TABLE history_import_isolation (purpose text PRIMARY KEY); INSERT INTO history_import_isolation VALUES ('NEX-4129');`를 실행한다.
2. 복원된 DB에 합성 workspace와 멤버·에이전트를 만든다. 이슈 조회 허용 계정은 해당 workspace에, 거부 계정은 별도 workspace에 둔다. 작업자·데몬·발송 자격증명을 연결하지 않는다. 검증에 사용할 백엔드는 자체 서버와 같은 이미지를 내부 네트워크에서 실행한다.
3. NEX-4111의 `rehearsal.py` 첨부에서 `extract()`의 산출물을 JSON으로 저장한다. Python `json.dump`의 `default=bytes.hex`로 PNG를 직렬화하고, 스크립트의 `read("issue", "get", ISSUE)` 결과를 `issue_details`에 추가한다. 표본 파일은 비공개로 유지한다.
4. 매핑 JSON을 작성한다. `workspace`는 대상 workspace UUID다. `users`는 표본의 세션 소유자 가명 UUID를 대상 사용자 UUID에, `agents`는 이슈 작성자·댓글 작성자·세션 에이전트 가명 UUID를 각 대상 에이전트 UUID에 연결하는 객체다. 채팅의 assistant는 세션 에이전트로 해석한다. 표본 밖 부모 이슈는 `history_external_parent` 메타데이터에 남긴다.
5. 첨부 다운로드도 검증하려면 표본 PNG를 격리 백엔드의 로컬 업로드 디렉터리 `history-import/<첨부 UUID>.png`에 준비한다. DB의 첨부 행과 배치 원장의 원본 바이트는 한 트랜잭션에서 생성 및 제거된다. 미리 준비한 파일은 격리 백엔드를 폐기할 때 정리한다.

```sh
python3 history_import.py import --batch <UUID> --fixture <fixture.json> --mapping <mapping.json>
python3 history_import.py rollback --batch <UUID>
```

같은 배치 ID와 동일 입력의 재실행은 0행을 추가한다. 입력이 바뀐 재실행, ID 충돌, 배치 밖 참조가 걸린 롤백은 트랜잭션을 중단한다. 롤백은 첨부 → 메시지 → 세션 → 댓글 → 이슈 순으로 지우며 배치 원장을 마지막에 제거한다. 백엔드가 쓰기를 받는 환경에서는 이 리허설 도구를 사용하지 않는다.

## NEX-4149 버전 2 manifest

격리된 로컬 스토리지와 PostgreSQL에서만 실행한다. 기존 SQLite 리허설 명령은 위 절차를 사용한다. 버전 2는 `nex4149-postgres` 컨테이너의 `nex4149_isolated` DB를 사용한다. DB와 업로드 루트가 한 쌍임을 확인하기 위해 같은 UUID를 두 곳에 등록한다.

- DB의 `history_import_isolation(purpose text PRIMARY KEY)`에 `NEX-4149:<UUID>` 행을 둔다.
- 전용 로컬 업로드 루트의 `.history-import-v2-isolation` 파일에 같은 UUID를 한 줄로 저장한다.
- 앱 쓰기, 데몬 및 발송을 비활성화한 상태에서 실행하고, 종료 코드 0을 확인한 뒤에만 격리 환경에서 읽기를 검증한다. 모든 작업은 동일한 업로드 루트와 파일 잠금을 공유해야 한다.

UTF-8 JSON 최상위 키는 `version: 2`, 아래 배열(`project`·`issue_label`·연결 배열은 없으면 생략 가능), 그리고 `source_attachment_ids`와 `attachment_exceptions`다(뒤의 [첨부 예외 원장](#첨부-예외-원장) 참조). 각 배열의 객체는 표의 필드를 모두 포함한다. 선택적 관계나 설명이 없으면 JSON `null`을 사용한다. DB의 대상 UUID를 정규형 소문자로 적고, 모든 식별자 매핑은 이 파일을 만들기 전에 확정한다.

| 배열 | 객체 필드 |
| --- | --- |
| `project` | `id`, `workspace_id`, `title`, `description`, `icon`, `status`, `priority`, `lead_type`, `lead_id`, `created_at`, `updated_at` (값이 있을 때만 `start_date`, `due_date`, `visibility`, `creator_type`, `creator_id`, `archived_at`) |
| `issue_label` | `id`, `workspace_id`, `name`, `color`, `created_at`, `updated_at` (값이 있을 때만 `description`, `resource_type`) |
| `issue` | `id`, `workspace_id`, `parent_issue_id`, `creator_type`, `creator_id`, `title`, `description`, `status`, `priority`, `number`, `created_at`, `updated_at`, `metadata`, `assignee_type`, `assignee_id`, `project_id`, `stage`, `due_date`, `position`, `origin_type`, `origin_id`, `first_executed_at` |
| `comment` | `id`, `workspace_id`, `issue_id`, `parent_id`, `author_type`, `author_id`, `type`, `content`, `created_at`, `updated_at`, `verdict`, `verified_ref`, `criteria_version`, `verifier_agent_id` |
| `chat_session` | `id`, `workspace_id`, `creator_id`, `agent_id`, `title`, `status`, `created_at`, `updated_at` |
| `chat_message` | `id`, `chat_session_id`, `role`, `sender` (`{type,id}` 또는 원본 미상인 경우 `null`), `content`, `created_at` |
| `attachment` | `id`, `workspace_id`, `issue_id`, `comment_id`, `chat_session_id`, `chat_message_id`, `uploader_type`, `uploader_id`, `filename`, `content_type`, `created_at`, `source_key`, `sha256`, `size_bytes` |
| `issue_to_label` | `issue_id`, `label_id` |
| `issue_subscriber` | `issue_id`, `user_type`, `user_id`, `reason`, `created_at` (값이 있을 때만 `unsubscribed_at`, `opt_out_scope`) |

- `member`의 ID는 대상 사용자 UUID다. 현재 대상 워크스페이스 멤버십을 확인한다. `agent`는 대상 에이전트 UUID이며 워크스페이스가 일치해야 한다. 시스템 댓글은 `system`과 0 UUID를 사용한다. 매핑할 수 없는 탈퇴 계정이나 삭제된 에이전트는 이관 전에 별도로 결정한다.
- 부모 이슈와 댓글은 같은 배치 안에서 입력 순서와 무관하게 먼저 삽입한다. 다른 배치의 부모는 대상 DB에 먼저 있어야 한다. 역순 롤백 시 외부 참조가 있으면 실패한다.
- 채팅 메시지 배열은 원본 순서로 작성한다. `export`는 배열 순서를 유지한다. 사용자 발신자는 `sender_id`에, 에이전트 발신자는 manifest에 보존하며 대상 채팅 행의 에이전트는 세션에 연결된다. 앱의 시각 기반 조회에서 같은 `created_at`을 가진 메시지의 표시 순서는 별도 검증이 필요하다.
- 원본에서 어디에도 연결되지 않은 첨부(고아 행)도 연결 필드를 `null`로 두고 옮긴다. 같은 객체의 이슈/댓글 또는 세션/메시지 연결을 함께 보존한다. 원본 키는 manifest에만 남기고 대상 경로는 `history-import-v2/<batch UUID>/<attachment UUID>`로 생성한다. 첨부 본문과 다운로드 이름·MIME용 메타데이터를 같은 배치 경로에 쓴다.

```sh
python3 history_import.py import --batch <UUID> --upload-root <path> --manifest <manifest.json> --files-root <원본 uploads>
python3 history_import.py export --batch <UUID> --upload-root <path> > round-trip.json
python3 history_import.py rollback --batch <UUID> --upload-root <path>
python3 history_import.py sync --batch <UUID> --upload-root <path> --files-root <원본 uploads>
```

DB 트랜잭션에는 대상 행, 배치 원장과 manifest가 포함된다. 원장에는 첨부 바이트를 저장하지 않고 SHA-256과 크기만 남긴다. `import`는 커밋 전에, `sync`와 재실행은 파일을 다시 쓸 때 `--files-root`의 원본(`source_key`)을 이 해시·크기와 대조하고 다르면 게시하지 않는다. 따라서 원본 파일은 이관과 롤백 판단이 끝날 때까지 보존한다. 롤백에는 원본이 필요 없다. 커밋 이후 파일 쓰기가 중단되면 같은 배치로 `sync`를 실행한다. `export`는 저장된 manifest(바이트 없음)를 출력한다.

롤백은 배치가 쓴 행과 라벨 연결·구독자만 지운다. 이관 뒤에 새로 생긴 참조가 있으면 중단한다. 보관 에이전트와 같은 UUID를 에이전트 생성 전부터 가리키던 행(작성자·담당자 등 외래키 없는 참조)은 `history_import_prior_ref`에 기록해 두고 롤백을 막지 않는다. 그런 행은 고치거나 지우지 않는다.

### 첨부 예외 원장

원본에서도 404인 첨부는 `attachment`에 넣지 않고 `attachment_exceptions`에 기록한다. 가짜 바이트나 해시를 만들지 않는다. 크기만 일치하는 후보도 원본으로 보지 않고 원장에 둔다.

| 키 | 내용 |
| --- | --- |
| `source_attachment_ids` | 이 배치 범위의 원본 고유 첨부 ID 목록. manifest의 첨부·원장에서 만들지 말고 원본 인벤토리에서 따로 뽑는다. 그렇지 않으면 누락을 잡을 수 없다. |
| `attachment_exceptions` | 객체 배열. 필드는 `id`, `issue_id`, `comment_id`, `chat_session_id`, `chat_message_id`, `size_bytes`(원본 선언 바이트), `http_status`(404만 허용), `filename`(미확보면 `null`). 연결 ID는 최소 하나가 필요하고 `sha256` 등 다른 필드는 거부한다. |

가져오기 전에 `원본 ID = 이관 ID ∪ 예외 ID`, `이관 ID ∩ 예외 ID = ∅`를 ID 단위로 확인한다. 누락, 원본 밖 ID, 중복, 겹침이 있으면 DB에 아무것도 쓰지 않는다. 원장은 배치의 manifest와 함께 DB에 저장되고 `export`로 다시 나오며 배치 롤백 때 함께 지워진다. 어느 배치의 예외 ID든 첨부 행으로 존재하면 트랜잭션을 중단한다. 성공하면 `attachment_reconciliation` 수치를 출력한다.

검증은 배치 단위다. 여러 배치의 `source_attachment_ids` 합이 전체 원본 인벤토리와 같은지는 전체 이관 전에 별도로 대조해야 한다.

### 전량 배치 (`history_batches.py`)

도구는 원본 DB에 접속하지 않는다. 읽기 전용 SQL을 출력하면 실행자가 원본(`dump-sql`)과 격리 대상(`target-sql`)에서 `psql -XqAt`로 실행하고, `build`가 그 결과 파일을 읽는다. 첨부 목록은 원본 `attachment` 행 기준이라 연결 없는 첨부도 포함된다. 덤프와 배치 파일에는 본문이 들어 있으므로 0700 경로에 두고 리허설 후 지운다.

```sh
python3 history_batches.py dump-sql --workspace <원본 UUID>   # 원본에서 실행 → dump.jsonl
python3 history_batches.py target-sql --workspace <대상 UUID> # 격리 대상에서 실행 → target.json
python3 history_batches.py build --dump dump.jsonl --target target.json --mapping mapping.json \
    --exceptions <404 원장.jsonl> --files-root <원본 uploads 사본> --out <새 경로> --run <UUID>
python3 history_batches.py apply    --out <경로> --upload-root <격리 업로드> --files-root <원본 uploads 사본>
python3 history_batches.py verify   --out <경로>
python3 history_batches.py rollback --out <경로> --upload-root <격리 업로드>
```

`mapping.json`: `target_workspace`, `users`(원본→대상, 인증 이메일이 같은 계정만), `unlinked_users`(불일치 계정), `agents`(확정 매핑 원본→대상), `archive_agents`(같은 UUID의 보관 에이전트로 만들 미매핑 ID).

- 담당자·프로젝트 리드: 에이전트는 확정 매핑 또는 같은 UUID의 보관 에이전트, 사람은 확정 매핑만 연결한다. 스쿼드와 불일치 계정은 비우고 원본 ID를 `index.json`의 `assignee_exceptions`(첫 배치 manifest에도)에 남긴다. 판정 없는 사람은 `build`가 멈춘다.
- 구독자: 상태가 `done`·`cancelled`가 아닌 이슈에서 확정 매핑된 사람·에이전트만 옮긴다. 나머지는 `unmapped_subscribers`에 남긴다.
- 라벨: 이슈 라벨만 옮긴다. 대상에 같은 이름(대소문자 무시)이 있으면 만들지 않고 연결만 그 라벨로 바꾼다.
- 첨부에서 ID 단위로 빠질 수 있는 것은 404 원장과 불일치 계정의 채팅 첨부뿐이다. 그 채팅 첨부가 이슈·댓글에도 연결돼 있으면 멈춘다.

- 배치는 기본 2,000행 / 첨부 64MiB이며 ID는 `--run`에서 결정된다. `apply` 재실행은 0행을 추가한다. 중간에 실패하면 원인을 고친 뒤 같은 명령을 다시 실행한다.
- 첫 배치는 보관 에이전트(런타임·지침·환경변수 없음)를 만들고, 원본 번호와 겹치는 대상 기존 이슈를 사용 중인 최대 번호 뒤로 옮긴 뒤 `issue_counter`를 올린다. 삭제하지 않으며 롤백하면 원래 번호와 카운터로 돌아온다.
- 불일치 계정은 만들거나 연결하지 않는다. 이슈·댓글·첨부 작성자는 원본 UUID를 그대로 둔다. `chat_session.creator_id`는 NOT NULL 외래키라 그 계정의 채팅 세션·메시지·첨부는 저장하지 않고 ID 단위 예외로 남긴다. `build` 출력의 `unlinked_member_rows_kept`, `identity_exceptions`가 영향 행 수다.
- 배치 이슈 때문에 트리거가 만든 `issue_child_event`와 `issue_wakeup`(`blockers_done`, 단계 대기)은 같은 트랜잭션에서 지운다. 단계 대기는 이후 해당 이슈의 상태·단계가 바뀌면 서버가 다시 만든다.
- 옮기지 않는 것: manifest 표에 없는 컬럼과 project_resource, inbox, activity_log, 작업 큐, 사용량, 토큰·비밀값. `build` 출력의 `not_migrated_columns`는 값이 있는데 옮기지 않는 컬럼의 행 수이므로 적용 전에 확인한다.

### 합성 통합 테스트

신규 네트워크 격리 PostgreSQL 17 컨테이너에서 저장소의 마이그레이션을 적용한 후 실행한다. 테스트는 실행마다 새 합성 워크스페이스와 업로드 루트를 만든다.

```sh
docker run -d --name nex4149-postgres --network none -e POSTGRES_HOST_AUTH_METHOD=trust pgvector/pgvector:pg17
docker exec nex4149-postgres createdb -U postgres nex4149_isolated
cat server/migrations/*.up.sql | docker exec -i nex4149-postgres psql -Xq -v ON_ERROR_STOP=1 -U postgres -d nex4149_isolated
cd server/scripts/history-import
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest -v test_history_import test_history_batches
```

전체 매핑 전에는 원본 권한과 범위를 확인한다. 이슈 번호 충돌, 접근이 제한된 채팅과 미확인 소유자·작성자, 첨부 원본 키·크기·해시, 부모 및 참조 관계를 대조하고, 배치별 첨부 바이트와 메모리 사용량을 제한한다. 통합 테스트는 합성 데이터의 명령 경로와 파일 무결성을 검증한다.

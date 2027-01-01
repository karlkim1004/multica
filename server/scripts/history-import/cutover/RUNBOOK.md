# ④ 운영 교체 절차서 (NEX-4330)

자체 서버(`nexai-server-1`, compose 프로젝트 `multica`)를 이관된 새 볼륨으로 교체하고, 필요하면 되돌린다.
이 문서만으로 실행을 승인하지 않는다. 실행은 stage 11 이슈에서 한다.

## 통합 실행기 (NEX-4405)

`runner.py`가 아래 "단계"와 맥, 봇, 화면, 공개 주소까지 한 번에 실행한다. 사람 입력을 기다리는 곳은 없다. 이 절의 순서가 우선이며, 아래 수동 명령은 실행기가 멈췄을 때 참고한다.

```bash
cd server/scripts/history-import/cutover          # 맥
IDS=~/nexai/state/multica-migration/inputs-nex4405/production-ids.json
python3 runner.py launch --mode check --run <이름> --config production.json --config $IDS  # 읽기 전용 점검
python3 runner.py launch --mode apply --run <이름> --at 2026-12-26T02:00 --config production.json --config $IDS  # 예약
```

- `launch`는 이 폴더를 `~/nexai/state/multica-migration/cutover-<이름>-code/`로 복사하고 launchd 1회 작업으로 띄운다. 전환이 봇 데몬을 멈추므로 봇 런 안에서 `apply`를 직접 부르면 거부한다. 예약 취소와 수동 되돌리기 명령은 `launch`가 출력한다. 예약 뒤 시작 전에 맥이 재부팅되면 예약이 사라지므로 다시 예약한다.
- 이 저장소는 공개다. 작업 이름, 런타임·정기 실행 ID, 고칠 파일 목록은 `$IDS`(0600)에만 둔다. 실행기는 이 파일이 없으면 시작하지 않는다.
- 이름은 영문 소문자와 숫자만 쓰고 매번 새로 정한다.
- 설정을 덮어쓸 때는 `--config`를 한 번 더 준다. 예: 결과 댓글을 받을 이슈 `{"notify_issue": "<UUID>"}`.

| 순서 | 단계 | 하는 일 | 되돌리기 |
|---|---|---|---|
| 1 | `ship` | 도구와 첨부, 원본 백엔드에만 있는 설정(채팅 동작 3개, 고객명 가림 파일)을 미리 전송. 서비스는 그대로 | 사본만 남음 |
| 2 | `jobs_off` | 감시·복구와 원본을 쓰는 맥 정기 작업 정지 | 켜져 있던 것만 다시 켬 |
| 3 | `pause`, `drain` | 양쪽 봇 동시 작업 한도 0, 진행 중 0건 대기 | 한도 복원 |
| 4 | `daemons_off` | 맥 데몬 2개, 서버의 데몬·러너·브리지 정지 | 다시 켜고 응답 확인 |
| 5 | `source_stop` | 원본 백엔드 정지, DB 접속 0 확인. **여기서부터 60분** | 재시작 정책과 상태 확인 |
| 6 | `freeze`, `backup` | 자체 서버 정지, 양쪽 백업 | `.env`·compose 원문 복원 후 재시작 |
| 7 | `stage`, `accounts` | 격리 사본, `accounts.sh apply` | 이번 실행이 만든 `_mig`·`_stage_pg` 볼륨만 삭제, `accounts.sh rollback` |
| 8 | `import` | 예전 이관분 정리(`previous_import.py`), 새 첨부 전송, 이관, 대조, 봇·워크스페이스·계정 설정을 원본의 지금 값으로 맞춤, 채팅 비밀값 복호화 | 위와 같음 |
| 8 | `credentials`, `promote` | 쓰는 토큰은 1:1로 새로 발급하고 나머지는 폐기, 로그인 서명 키 교체(`credentials.py`), 새 볼륨 | `credentials.py rollback`, 위와 같음 |
| 9 | `swap` | 임시 포트로 교체, 스스로 생긴 행 0 확인 | `cutover.sh revert`(DB·첨부 전체 대조) |
| 10 | `bots` | 봇의 런타임·모델·추론 강도·한도를 원본과 같게, 대기 문단 제거 | 볼륨과 함께 돌아감 |
| 11 | `mac_config` | CLI 프로필의 주소와 새 토큰, 스크립트와 `roles.py` 안의 봇·런타임 ID, 맥 데몬 슬롯 | 파일 원문 복원 |
| 12 | `screen`, `gate` | `screen.sh apply`, 열기 직전 확인 | `screen.sh rollback` |
| 13 | `open` | 정상 포트로 열기 | 없음 |
| 14 | `daemons_on`, `public`, `verify` | 데몬, `public.sh apply`, 맥과 서버에서 확인 작업 1건씩 | 없음 |
| 15 | `jobs_on`, `autopilots`, `watch` | 맥 정기 작업, 정기 실행을 원본과 같은 일정·채팅으로 켬, 새 서버를 1분마다 보는 `nex4411/healthwatch.py`를 맥에 설치하고 켬 | 없음 |

- **`open` 전:** 실패, 60분 초과, 프로세스 종료, 맥 재부팅이면 모두 거꾸로 되돌린다. 1분마다 도는 감시 작업(`...-guard-<이름>`)이 끊긴 실행을 이어받고, 되돌리기가 실패하면 10번까지 다시 시도한다.
- **`open` 뒤:** 자동으로 되돌리지 않는다. 남은 단계 중 할 수 있는 것은 계속하고 알린다. `open` 명령 자체가 실패했고 이슈·댓글·채팅·첨부에 새 글이 없으면 연 적이 없는 것으로 보고 되돌린다.
- **알림:** 시작, 열림, 결과를 텔레그램으로 소리 없이 보낸다. Multica와 무관하다. 기록은 맥 `~/nexai/state/multica-migration/cutover-<이름>/journal.jsonl`.
- **종료 코드:** 0 완료, 1 전부 되돌림, 2 되돌리기 중단(감시 작업이 재시도), 3 시작하지 않음, 4 열렸지만 확인할 단계가 있음.
- **정지로 남는 것:** `$IDS`의 `jobs.stop`은 전환 뒤에도 꺼 둔다(`launchctl disable`, 재부팅해도 안 켜짐). `jobs.keep`은 건드리지 않는다. Multica를 쓰는데 목록에 없는 맥 작업이 생기면 사전 점검이 막는다.
- **원본의 새 autopilot:** `$IDS`의 `autopilots`에 대상 ID, `create`, `drop` 중 하나가 없으면 사전 점검이 막는다.
- **`nex4078-pilot`:** 연 뒤에는 재부팅해도 켜지는 유닛(`nex4411/pilot_unit.sh`)으로 띄운다. 그 유닛이 안 뜨면 예전 방식으로 켜고 알림에 `pilot_unit_failed`를 남긴다. 봇은 계속 일한다.
- **미리 둘 파일:** `production.json`의 `srv_needs`에 적은 서버 파일(화면 세 파일)이 없거나 해시가 다르면 사전 점검이 막는다. 화면 버전을 바꾸면 여기와 `screen.sh`의 해시를 함께 고친다.
- 서버에 Go가 없어 채팅 비밀값 검사 도구는 `launch`가 맥에서 빌드해 보낸다. 아래 5단계의 `go run`은 서버에서 실행되지 않는다.

### 봇·워크스페이스·계정 설정

- 이관 도구는 글과 첨부만 옮긴다. 자체 서버의 봇은 미리 만든 사본이라 그 뒤 원본에서 바꾼 지침이 없다. 그래서 `import`의 `mirror()`가 격리 사본에서 아래 값을 원본의 지금 값으로 덮어쓰고 봇 수를 대조한다.
  - 봇: 이름, 지침, 설명, `custom_args`, 검증자 표시, 공개 범위, 사진
  - 워크스페이스: 설명, 설정, 맥락, 저장소 목록, 사진
  - 이어진 두 계정: 이름, 언어, 시간대, 소개, 사진, 고정한 항목
- 봇의 환경 변수, MCP, 런타임 설정은 비밀값이 있어 복사하지 않는다. 원본과 다르면 사전 점검이 막는다. 스킬 내용과 봇-스킬 연결도 다르면 막는다.

### 예전에 한 번 이관된 자체 서버

자체 서버 DB에는 예전 이관분이 이미 있을 수 있다. 이관 도구는 같은 ID가 있으면 거부하므로, `previous_import.py clear`가 격리 사본에서 예전 이관분만 지우고 자체 서버에서 새로 쓴 행은 남긴다. 예전 이관의 `dump.jsonl` 경로를 `production.json`의 `previous_dumps`에 적는다. 없어진 행, 바뀐 행, 끊긴 참조가 하나라도 있으면 멈춘다. 예전 이관의 첨부 파일은 백업에서 빼고 원본에서 다시 옮긴다.

### 토큰과 로그인

- 화면 계정, 맥과 서버의 CLI 프로필은 새 토큰으로 바뀐다. 시험 계정과 예전 시험용 데몬·앱 중계의 토큰은 폐기되므로 `multica-sub-daemon`과 시험용 앱 중계는 전환 뒤 동작하지 않는다(의도한 결과).
- 서명 키가 바뀌므로 모든 사람이 한 번 다시 로그인한다.

### 연 뒤에 예전 서버로 돌아가기 (`failback.py`)

`open` 뒤에는 `rollback`을 쓸 수 없다. 대신 새 서버의 **현재** DB와 첨부를 맥으로 가져와 예전 백엔드에 넘긴다. 오래된 사본으로 덮지 않는다.

```bash
CODE=~/nexai/state/multica-migration/cutover-<이름>-code
python3 $CODE/history-import/cutover/failback.py check   --run <이름> --config $CODE/config.json   # 읽기 전용
python3 $CODE/history-import/cutover/failback.py precopy --run <이름> --config $CODE/config.json   # 서비스를 켠 채 첨부만 미리 복사
python3 $CODE/history-import/cutover/failback.py launch --mode apply --run <이름> --config $CODE/config.json
```

| 단계 | 하는 일 |
|---|---|
| `precopy` | 서비스를 켠 채 첨부를 맞춘다. 내용이 같은 파일은 맥에서 이름만 더하고, 새 파일만 받는다. 기존 파일은 덮지 않는다 |
| `bots_off`, `new_stop` | 맥 작업·데몬, 서버 데몬, 새 서버를 멈춘다. **여기서부터 쓰기 중지** |
| `copy`, `restore` | DB 전체와 남은 첨부를 가져와 모든 표의 내용과 첨부 SHA-256을 대조한다 |
| `exchange`, `old_start` | 예전 DB는 `before_cutover_<이름>`으로 이름만 바꿔 남기고, 예전 백엔드를 켠다. **여기서부터 맥이 정본** |
| `profiles`, `public`, `bots_on`, `jobs_on` | CLI 주소, 공개 주소, 봇, 정기 작업 |

- `old_start` 전에 실패하면 새 서버를 다시 켜고 계속 쓴다. 두 서버가 동시에 쓰기를 받는 순간은 없다.
- 워크스페이스·봇 ID와 토큰은 전환 뒤 것을 그대로 쓴다. 진행 중이던 봇 작업은 끊기므로 급하지 않으면 작업이 없을 때 한다.
- 맥 백엔드가 아는 DB 구조 변경이 새 서버 DB에 모두 있어야 한다. 없으면 `check`가 막는다. 새 서버만 올려 DB 구조가 바뀌었으면 맥 백엔드도 같은 커밋으로 맞춘다.
- 돌아간 뒤에는 새 서버 컨테이너를 켜지 않는다.
- `jobs.stop` 작업은 다시 켜지 않는다. 전환 전에 켜져 있던 것(`cutover-<이름>/jobs.json`) 중 예전 서버에 필요한 복구·정리 작업만 직접 켠다. 예전 봇 데몬 작업은 켜지 않는다(봇이 두 벌 돈다).

### 스크립트 규격

`accounts.sh`, `screen.sh`(서버), `public.sh`(맥)는 이 폴더에 두고 `check|apply|rollback`을 받는다. 성공은 종료 코드 0이다. `check`는 전환 전 상태에서 통과하고 아무것도 바꾸지 않는다. `rollback`은 `apply`를 하지 않았거나 중간에 끊겼어도 0이어야 한다. 환경변수는 `RUN`, `BACKUP`(0700)과 서버 쪽 `PROJECT`, `DIR`, `STAGE`, `STAGE_DB`, `VERIFY_PORT`다.

### 예상 시간과 디스크 (2027-01-02 전체 분량 실측)

운영 원본의 사본(이슈 4,751, 댓글 106,946, 채팅 메시지 11,890, 첨부 14,541)과 자체 서버 사본으로 실제 맥, 실제 서버에서 잰 값이다. 봇 작업을 기다리는 `drain`과 실제 데몬이 붙는 시간은 대역이라 빠졌다.

| 구간 | 실측 | 비고 |
|---|---|---|
| `ship` (서비스 유지) | 777초 | 첨부 약 8GB, 맥→서버 |
| `drain` (새 작업만 멈춤) | 0~40분 | 40분 안에 0건이 안 되면 되돌린다 |
| `source_stop` | 66초 | 원본이 되살아나지 않는지 65초 대기 포함 |
| `freeze`, `backup` | 223초 | 양쪽 백업과 해시 |
| `stage`, `accounts` | 15초 | |
| `import`, `credentials` | 481초 | 예전 이관분 정리, 이관, 대조 |
| `promote` | 91초 | |
| `swap` | 132초 | 스스로 생기는 행이 없는지 120초 관찰 포함 |
| `mac_config`~`open` | 20초 | |
| **접속이 끊기는 시간** (`source_stop`~`open`) | **17분 7초** | 상한 60분 |
| `failback.py precopy` (서비스 유지) | 33초 | 대부분은 맥에 있는 같은 내용을 이름만 더함 |
| **`failback.py apply`의 쓰기 중지** | **66초** | `new_stop`~`old_start` |

`ship` 777초와 `drain`을 더하면, 02:00에 시작해 봇 작업이 바로 끝날 때 02:15쯤 끊기고 02:32쯤 열린다.

디스크는 서버가 실행 중 약 20GB(시작 전 25GB 미만이면 막음), 맥이 약 10GB(시작 전 15GB 미만이면 막음)를 더 쓴다. 되돌리기는 맥에 약 1GB를 더 쓴다. 모자라면 예전 실행 폴더(`cutover-*/src/files`, `source-uploads.tar`)를 외장 디스크로 복사하고 SHA-256을 대조한 뒤 원래 자리에서 비운다.

### 리허설

```bash
# 리눅스 Docker: 정상, 단계별 실패와 강제 종료, 시간 초과 등 51가지
python3 runner_rehearsal.py --root <새 폴더> --selfhost ~/multica-selfhost --schema <schema.sql> --secret-tool <verify_chat_secrets>
# 맥: 서버의 --remote 폴더에 pkg/history-import, pkg/vcs(위 바이너리), schema.sql을 먼저 둔다
python3 runner_rehearsal_mac.py --root <새 폴더> --remote <서버의 절대 경로>
```

- `runner_rehearsal.py`: DB, 백엔드, compose, 볼륨, 이관 도구, `accounts.sh`는 실제이고 launchd, systemd, Multica CLI, ssh, `screen.sh`, `public.sh`는 대역이다. `screen.sh` 대역도 `accounts.sh`가 만든 토큰 2개로 임시 포트의 `/api/me`를 불러 각자의 계정이 나오는지 확인한다.
- `runner_rehearsal_mac.py`: `launch`, launchd(1회 작업, 1분 감시, disable), 맥 기본 Python, 맥 Docker, ssh, 운영 원본과 같은 DB 구조까지 실제다. Multica CLI와 서버의 systemd·sudo는 대역이다. 점검 → 마지막 단계 실패 → 이관 중 강제 종료 → 정상을 한 환경에서 잇달아 돌린다.
- 2026-12-25 결과: 앞의 것 46개 모두 PASS, 뒤의 것 `failed=0`. `nex4411`의 유닛 설치와 감시 점검은 대역을 썼다(각자 시험이 따로 있다). 실패와 강제 종료 뒤 양쪽 기기가 시작 전과 같았다.

### 운영에서 실제로 실행해 본 적이 없는 것

- 실제 Multica CLI로 봇 한도·런타임 변경, 정기 실행 생성과 켜기, 확인 작업 만들기. 명령과 옵션만 확인했다.
- 서버의 실제 `systemctl disable --now`와 `systemd-run`(데몬, 러너, 브리지, `nex4078-pilot`), sudo로 하는 첨부 복사.
- 실제 데몬이 새 서버에 붙어 작업을 받아 가는 것.
- 맥을 실제로 재부팅한 뒤 감시 작업이 이어받는 것. 강제 종료 뒤 이어받는 것까지 확인했다.
- 텔레그램 발송. 읽기 요청으로 대화방만 확인했다.
- `pilot_unit.sh apply`로 실제 유닛을 설치하고 켜는 것.
- `accounts.sh`, `screen.sh`, `public.sh`의 운영 `apply`. 실행기 리허설은 실제 `accounts.sh`와 나머지 둘의 대역을 썼다. 실제 `screen.sh`와 `public.sh`는 `rehearse.py`, `rehearse_public.py`에서 따로 시험했다.

### 첫 운영 실행 (2026-12-26 02:00, `apply1226t0200`)

이관과 대조(누락·초과 0), 교체, 봇 이동까지 통과했고 `screen`에서 실패해 자동으로 전부 되돌렸다. 새 서버는 열지 않았다. 원인은 `screen.sh`의 대기 루프가 재시작 직후의 연결 거부를 재시도하지 않은 것이다. `rehearse.py`는 화면을 미리 켜 두고 `apply`를 불러 이 틈을 재현하지 못했다. `test_screen_wait.py`가 이 틈을 시험한다. `gate`부터 뒤의 단계는 아직 운영에서 실행되지 않았다.

### 전환 전후에 사람이 정해 둘 것

- 실행기는 스킬을 옮기지 않는다. NEX-4410에서 미리 옮겼다. 사전 점검이 내용과 봇 연결을 대조하고, 다르면 시작하지 않는다.
- `workdir_reaper`, `task_archive_gc`, `codex_home_offload_guard`는 폴더를 지우는 도구이고 옛 작업 폴더를 가리킨다. ID를 자동으로 바꾸지 않고 전환 뒤 꺼 둔다. 새 폴더에 맞게 고치기 전까지 맥 디스크가 저절로 비워지지 않는다.
- 원본에 대기 중이던 작업은 옮기지 않는다. 건수는 기록의 `queued_tasks_left`에 남는다.

## 꼭 지킬 것

- **서버에서 `docker compose up`을 그냥 치지 않는다.** 대상은 Compose 프로젝트 `multica-sub`, 환경 파일 `.env.sub`다. 실행 중 이미지와 승인된 override 순서를 유지하고, 실제 이미지 태그는 `$WORK/images.yml`에 고정한다.
- 기존 볼륨 `multica_sub_pgdata`, `multica_sub_uploads`는 지우지 않는다. 되돌리기용이다. 이름은 전환 전 `.env.sub`의 `MULTICA_PGDATA_VOLUME`, `MULTICA_UPLOADS_VOLUME`에서 읽고, `revert`가 같은 값으로 되돌린다. 새 볼륨은 `multica-sub_pgdata_mig`, `multica-sub_uploads_mig`다.
- 원본 백엔드를 멈추면 그 백엔드를 쓰는 Multica(이슈·댓글·에이전트)도 멈춘다. 실행자는 터미널에서 끝까지 진행하고, 결과는 다시 연 뒤에 적는다.
- 덤프·배치·첨부에는 본문이 있다. 0700 경로에 두고 끝나면 지운다. 이슈에 붙이지 않는다.
- 서버를 연(8단계) 뒤에는 도구 `rollback`을 쓰지 않는다. 예전 서버로 돌아가려면 `failback.py`를 쓴다.
- 연 뒤 백엔드를 다시 만들 때는 `$WORK/images-next.yml`과 `$WORK/settings.yml`을 항상 함께 준다. 빠뜨리면 고객명 가림과 채팅 설정이 없는 백엔드가 뜬다.
- 채팅 비밀값 키는 원본과 자체 서버 `.env.sub`에 같은 값으로 보관하고, 값은 출력하지 않은 채 SHA-256만 대조한다. 자체 서버 `.env.sub`는 0600이어야 하며 compose의 백엔드 environment에 `MULTICA_CHAT_SECRET_KEY`가 연결돼 있어야 한다. 값이 컨테이너에 반영되려면 백엔드 재시작이 필요하므로 NEX-4378·NEX-4379 작업과 겹치지 않게 한다.
- `chat_secret`은 채팅 이력과 함께 옮긴다. 암호문을 복호화하거나 다시 암호화하지 않고 ciphertext 바이트와 `secret_ref`를 유지한다. 이관 대상이 아닌 채팅의 비밀값은 가져오지 않는다.

## 검증 범위

- 격리 환경(`nex4330drill`, 자체 서버 스키마 + 합성 자료)에서 실행한 것: `cutover.sh`의 `precheck`~`revert`, 도구 `target-sql`/`build`/`apply`/`verify`, `abort`.
- 2026-12-24 실자료로 만든 것(멈춤 없음): `exceptions.jsonl`(149건), `mapping.json`(원본 사람은 CLI 멤버 목록, 대상은 서버 읽기 전용 조회). `make_inputs.py`의 SQL 3종은 스키마가 같은 자체 서버에서만 실행했다. 원본 첨부 대조(`check-files`)는 단위 시험만 했다.
- **실행하지 않은 것:** 맥(원본) 쪽 명령(1·2·4단계), 서버로의 전송, 404 원장·불일치 계정이 있는 실데이터. 실행 당일 처음 도는 명령이므로 출력을 확인하며 진행한다.

## 시작 전 조건

1. 대상은 `multica-sub`이며 `.env.sub`를 사용한다. `production.json`의 Compose files가 실행 중 컨테이너 라벨의 순서와 맞아야 한다. 마지막 override는 `sub-web-nex4732-b49b3cec`이고, 바로 앞 backend override는 `sub-backend-nex4591-2b77c933`이다. preflight는 현재 정지된 frontend 기준 태그 `nex4474-71be752d`를 확인하고, 준비된 전환 태그 `nex4732-b49b3cec`가 서버에 있는지 확인한다. `cutover.sh precheck`는 원래 이미지 핀과 전환 화면 이미지 핀을 따로 기록한다. `abort`는 원래 이미지를 사용하고 `open`에서만 새 화면 이미지를 선택한다. Selfhost API는 127.0.0.1:8100에서 확인한다.
2. `.env.sub`의 AIDO 게이지 준비 값은 target owner ID, AIDO API 주소, 보호된 relay token, 기존 단일 `FRONTEND_ORIGIN`과 AIDO 도메인을 포함한 `CORS_ALLOWED_ORIGINS`다. `AIDO_API_URL`은 서버에서 `/health`까지 도달 가능한 AIDO 주소여야 한다. 실행기 check가 이 경로와 필수 설정값 존재 여부를 검사하며 값은 출력하지 않는다. 운영 컨테이너는 이 준비 과정에서 재시작하지 않는다.
2. `multica-sub-backend-1`이 `nex4591-2b77c933`로 실행 중이고, `multica-sub-daemon.service`, `nexai-runner.service`, `nexai-schedule-bridge.timer`가 active여야 한다. 실행기는 전환 중 `multica-sub-daemon.service`도 멈추고 복구 때 다시 켠다.
3. 서버 여유 25GB 이상(`precheck`가 확인).
4. 맥에서 서버로 `ssh`가 된다.
5. 사업자등록증 PDF(이슈에도 연결된 채팅 첨부)를 일반 멤버에게 보여도 되는지 정했다.
6. 서버의 `/home/admin/multica-migration/inputs/`(0700, 파일 0600)에 아래 두 파일이 있고 해시가 같다. NEX-4323의 `dump-source.sh`는 쓰지 않는다(입력 파일이 삭제됨).

   | 파일 | 내용 | SHA-256 |
   |---|---|---|
   | `exceptions.jsonl` | 승인된 404 원장 149건(`id`, `declared_bytes`) | `daf7a1d34cab5d7e5f076ff7b99b2c9b0d8f05cae792ef52dfc2e44fd1d5bcd2` |
   | `mapping-agents.json` | NEX-4332의 에이전트 매핑 31개, 보관 3개 | `a88d3b28f4de25db5227a42d6216cca41b1c8e22a4d55562217cf0240313c0d6` |

   `exceptions.jsonl`은 승인 원장 `NEX-4255-exception-ledger.jsonl`(SHA-256 `21014b75…6e11`, 같은 폴더에 사본)에서 `jq -c '{id, declared_bytes: .expected_bytes}'`로 만든다.
   NEX-4332가 매핑을 바꾸면 `~/multica-migration/nex4332/mapping-agents.json`을 다시 복사하고 이 표의 해시를 고친다.

## 디스크 필요량 (서버, 동시 보관)

| 항목 | 예상 | 근거 |
|---|---|---|
| 원본 uploads 사본 `$SRC/files` | 7.9GB | NEX-4296 원본 7.4GiB |
| 새 uploads 볼륨 | 7.9GB | 첨부 7.84GB(NEX-4323) |
| 원본 덤프 + 배치 파일 | 0.7GB | 합성 전량 0.31GB의 약 2배 |
| 격리 DB 볼륨 + 새 DB 볼륨 | 1.5GB | 합성 전량 0.45GB + 0.34GB |
| 자체 서버 백업·중간 덤프 | 0.1GB 미만 | 현재 DB 24MB, uploads 520KB |
| **합계** | **약 18GB** | |

2026-12-24 08시 여유 38GB → 최저 약 20GB. 시작 하한은 25GB다. `/var/backups/nex2748-mac-encrypted`가 하루 약 2.4GB씩 늘므로 실행 당일 다시 확인한다.
정리 뒤에는 새 볼륨 약 9GB와 기존 볼륨이 남는다.

## 단계

서버에서:

```bash
cd <저장소>/server/scripts/history-import
export PROJECT=multica DIR=/home/admin/multica-selfhost
export WORK=/home/admin/multica-migration/stage11/work SRC=/home/admin/multica-migration/stage11/src
install -d -m 700 /home/admin/multica-migration/stage11 $WORK $SRC $SRC/files
export PYTHONDONTWRITEBYTECODE=1
C=cutover/cutover.sh
```

예상 시간의 "합성"은 2026-12-24 서버 실측(이슈 4,324 / 댓글 95,717 / 메시지 10,946 / 첨부 12,971개, 단 첨부 바이트는 1GB)이다.

| # | 단계 | 예상 시간 | 중단 기준 | 중단하면 |
|---|---|---|---|---|
| 0 | 사전 확인 | 1초 | `STOP:` 출력 | 아무것도 바뀌지 않음 |
| 1 | 쓰기 중지(자체·원본) | 10초 | DB 연결이 남음 | `$C abort`, 원본 재시작 |
| 2 | 백업(자체·원본) | 1분 | 명령 실패, 해시 불일치 | 위와 같음 |
| 3 | 격리 사본 만들기 | 5초 | 사본 DB가 원본과 다름 | 위와 같음 |
| 4 | 원본 스냅샷 전송 | 2~15분(미측정) | 파일 수·바이트 불일치 | 위와 같음 |
| 5 | 이관·대조 | 합성 2분, 실제 약 5분 | `build`/`apply`/`verify` 실패, `not_migrated_columns`에 새 항목 | 위와 같음 |
| 6 | 새 볼륨 만들기 | 합성 20초, 실제 약 1분 | DB 지문 차이, 기존 업로드 누락 | 위와 같음 |
| 7 | 교체(임시 포트) | 10초 | 상태 확인 실패, 마운트·건수 이상 | `$C revert` |
| 8 | 열기 | 1초 | — | 아래 "되돌리기" |

정지 시간은 전송을 빼고 약 10분, 여유를 둬 40분을 잡는다. **1단계 시작 후 60분 안에 8단계에 못 가면 중단한다.**

### 0. 사전 확인

먼저 **아무것도 멈추지 않고** 원본 첨부 파일이 원장과 맞는지 본다. 새 404가 있으면 `build`에서 멈추므로 정지 시간 전에 알아야 한다.

```bash
# 맥 (history-import 폴더에서)
S=admin@nexai-server-1; SRC_WS=4f5aea5a-329e-402f-90a5-152e1fac78ff
umask 077; B=~/nexai/state/multica-migration/stage11; mkdir -p $B
srcq(){ docker exec -i aido-candidate-postgres sh -c 'psql -XqAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"'; }
python3 cutover/make_inputs.py sql attachments --workspace $SRC_WS | srcq > $B/attachments.jsonl
docker run --rm -v aido-candidate_aido_candidate_uploads:/u:ro pgvector/pgvector:pg17 sh -c 'cd /u && find . -type f -exec stat -c "%s %n" {} +' > $B/files.txt
ssh $S cat /home/admin/multica-migration/inputs/exceptions.jsonl > $B/exceptions.jsonl
python3 cutover/make_inputs.py check-files --attachments $B/attachments.jsonl --exceptions $B/exceptions.jsonl --file-list $B/files.txt
```

`new_missing`, `size_differs`, `ledger_*`가 모두 빈 목록이고 종료 코드 0이어야 한다. 새 404(`new_missing`)가 있으면 시작하지 않는다. 사본을 찾거나 예외 승인을 새로 받은 뒤 원장을 고친다.

```bash
# 도구가 쓰는 컨테이너 이름이 비어 있어야 한다. 서버에 지난 시험의 중지 컨테이너가 있으면 이름만 바꿔 둔다.
docker inspect -f '{{.State.Status}}' nex4149-postgres && docker rename nex4149-postgres nex4149-postgres-hold
sha256sum history_import.py history_batches.py verify_chat_secrets.go
# 578d519e0e5629fa07de1ad06df0fa6318c53783aef96ba42df9d08af585e43f  history_import.py
# da24b7c8d1e3d2981c434bd3b0ccc5c9f4c463428ebc9b2ba980f48381098cc8  history_batches.py
# 6088da6fda1efe2788016f7e3dd189df80cc5a555134aaff3eb3becc4c5a1a3b  verify_chat_secrets.go
$C precheck
```

### 1. 쓰기 중지

```bash
$C freeze                                    # 서버
# 맥: 60초 주기 자동 배포가 원본 백엔드를 다시 띄우지 않게 먼저 내린다
launchctl bootout gui/$(id -u)/co.nexai.aido-main-backend-deploy
docker stop aido-candidate-backend           # 맥(원본)
docker exec aido-candidate-postgres sh -c 'psql -XAt -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "select count(*) from pg_stat_activity where datname=current_database() and pid<>pg_backend_pid() and backend_type='\''client backend'\''"'   # 0
```

60초 뒤 `docker ps`로 원본 백엔드가 다시 뜨지 않았는지 확인한다.

### 2. 백업

```bash
$C backup                                    # 서버: 덤프, uploads, 전체 표 지문
# 맥
umask 077; B=~/nexai/state/multica-migration/stage11; mkdir -p $B; pushd $B
docker exec aido-candidate-postgres sh -c 'pg_dump -Fc -U "$POSTGRES_USER" "$POSTGRES_DB"' > source.dump
docker run --rm -v aido-candidate_aido_candidate_uploads:/u:ro pgvector/pgvector:pg17 tar -C /u -cf - . > source-uploads.tar
shasum -a 256 source.dump source-uploads.tar > SHA256SUMS && docker exec -i aido-candidate-postgres pg_restore -l < source.dump >/dev/null
popd
```

맥 디스크에 약 9GB가 더 필요하다.

### 3. 격리 사본

```bash
$C stage
export UP=$(docker volume inspect multica-sub_uploads_mig -f '{{.Mountpoint}}')
psq(){ docker exec -i nex4149-postgres psql -XqAt -v ON_ERROR_STOP=1 -U postgres -d nex4149_isolated; }
```

### 4. 원본 스냅샷 전송

원본 워크스페이스는 `4f5aea5a-329e-402f-90a5-152e1fac78ff`, 대상은 자체 서버의 `3ef848ee-0f56-4d60-acb2-60115340dd22`다.

```bash
# 맥 (history-import 폴더에서)
S=admin@nexai-server-1; D=/home/admin/multica-migration/stage11/src; B=~/nexai/state/multica-migration/stage11
python3 history_batches.py dump-sql --workspace 4f5aea5a-329e-402f-90a5-152e1fac78ff \
  | docker exec -i aido-candidate-postgres sh -c 'psql -XqAt -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
  | ssh $S "umask 077; cat > $D/dump.jsonl"
python3 cutover/make_inputs.py sql source-users --workspace 4f5aea5a-329e-402f-90a5-152e1fac78ff \
  | docker exec -i aido-candidate-postgres sh -c 'psql -XqAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
  | ssh $S "umask 077; cat > $D/source-users.jsonl"
ssh $S "tar -C $D/files -xf -" < $B/source-uploads.tar
tar -tf $B/source-uploads.tar | grep -vc '/$'     # 서버의 find $SRC/files -type f | wc -l 과 같아야 한다
```

이어서 서버에서 두 입력을 `$SRC`에 만든다.

```bash
I=/home/admin/multica-migration/inputs; TGT=3ef848ee-0f56-4d60-acb2-60115340dd22
(cd $I && printf '%s  %s\n' daf7a1d34cab5d7e5f076ff7b99b2c9b0d8f05cae792ef52dfc2e44fd1d5bcd2 exceptions.jsonl \
  a88d3b28f4de25db5227a42d6216cca41b1c8e22a4d55562217cf0240313c0d6 mapping-agents.json | sha256sum -c)
install -m 600 $I/exceptions.jsonl $SRC/exceptions.jsonl
python3 cutover/make_inputs.py sql target-users --workspace $TGT | psq > $SRC/target-users.jsonl
python3 cutover/make_inputs.py mapping --source-users $SRC/source-users.jsonl --target-users $SRC/target-users.jsonl \
  --agents $I/mapping-agents.json --target-workspace $TGT --dump $SRC/dump.jsonl --out $SRC/mapping.json
```

사람은 인증 이메일이 같은 계정만 연결한다. 2026-12-24 연습에서는 `users 1, unlinked_users 2, agents 31, archive_agents 3`이었다(실행 때는 덤프가 참조하는 사람만 센다). `users`가 0이면 명령이 멈춘다.

### 5. 이관·대조

```bash
python3 history_batches.py target-sql --workspace $TGT | psq > $SRC/target.json
python3 history_batches.py build --dump $SRC/dump.jsonl --target $SRC/target.json --mapping $SRC/mapping.json \
  --exceptions $SRC/exceptions.jsonl --files-root $SRC/files --out $SRC/out --run $(cat /proc/sys/kernel/random/uuid) | tee $SRC/build.json
# build.json 확인: attachment_404_exceptions=149, identity_exceptions.attachment=4(NEX-4323).
# chat_secret source = planned + identity_exceptions.chat_secret 이어야 한다.
# 2026-12-24 읽기 전용 원본 확인: 11행 중 9행 이동, 미연결 작성자 채팅의 2행은 채팅 제외에 따라 제외.
# verify에서 chat_secret missing/extra=0인지 확인하고, 이 프로시저로 격리 DB 암호문 전체 복호화를 검사한다.
# chat_session, chat_message 예외는 맥 nex4323/raw 의 build 출력과 대조. 다르거나 not_migrated_columns 에 새 항목이 있으면 중단
sudo env PYTHONDONTWRITEBYTECODE=1 python3 history_batches.py apply --out $SRC/out --upload-root $UP --files-root $SRC/files
python3 history_batches.py verify --out $SRC/out   # missing, extra 전부 0 (종료 코드 0)
docker exec nex4149-postgres psql -XqAt -U postgres -d nex4149_isolated -c "SELECT encode(ciphertext, 'hex') FROM chat_secret ORDER BY secret_ref" \
  | (cd ../.. && set -a && . /home/admin/multica-selfhost/.env.sub && set +a && go run ./scripts/history-import/verify_chat_secrets.go)
# decrypted 행 수가 build.json의 planned.chat_secret와 같아야 한다. 도구는 비밀값을 출력하지 않는다.
```

`apply`가 중간에 실패하면 원인을 고치고 같은 명령을 다시 실행한다. 해결이 안 되면 `$C abort`.

### 6. 새 볼륨

```bash
$C promote        # 이관 원장(history_import*)과 격리 표식은 운영으로 옮기지 않는다
```

### 7. 교체 (임시 포트 18099, 아직 아무도 못 씀)

```bash
$C swap
docker exec multica-sub-postgres-1 psql -U multica -d multica -Atc "select (select count(*) from issue),(select count(*) from comment),(select count(*) from chat_message),(select count(*) from attachment),(select count(*) from agent_task_queue)"
sleep 300   # 같은 명령을 다시 실행해 agent_task_queue 가 늘지 않았는지 확인
```

`swap`은 기본 compose 파일의 볼륨 두 줄을 변수화하고 `.env.sub`에 `MULTICA_PGDATA_VOLUME`, `MULTICA_UPLOADS_VOLUME`을 적는다. 원본은 `$WORK/compose.orig.yml`, `env.orig`에 남는다. 실행기는 기본 compose와 전체 승인 override 순서, `.env.sub`를 모든 Compose 단계에 적용한다. 검증 중에는 마지막 임시 Compose override가 backend 포트를 `127.0.0.1:18099` 하나로 바꾼다. `open`에서 이 override를 빼고 승인된 원래 bind 설정(8100)을 되살린다.
`volume ... does not match the compose file ... left untouched` 경고는 정상이다.

### 8. 열기

```bash
$C open
```

원본 백엔드와 맥 자동 배포는 멈춘 채로 둔다. 다시 켜면 두 곳에 글이 나뉜다.

## 되돌리기

| 시점 | 명령 | 자료 손실 |
|---|---|---|
| 1~6단계 | 서버 `$C abort`, 맥 원본 재시작 | 없음 |
| 7단계 (`open` 전) | 서버 `$C revert`, 맥 원본 재시작 | **없음** |
| 8단계 `open` 뒤 | 같은 명령 | **`open` 이후 자체 서버에 쓴 글·파일·작업이 보이지 않게 됨** |

- 맥 원본 재시작: `docker start aido-candidate-backend && launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/co.nexai.aido-main-backend-deploy.plist`
- **손실 없이 되돌릴 수 있는 것은 `open` 직전까지다.**
- `revert`는 DB만 먼저 띄워 179개 표와 uploads 해시를 교체 전과 대조하고, 같을 때만 백엔드를 켠다.
- `open` 뒤에 되돌려도 새 볼륨은 남는다. 지우기 전에 `open` 이후 글을 `multica-sub_pgdata_mig`에서 꺼낼 수 있다(수동).
- 다시 시도하려면 `multica-sub_pgdata_mig`, `multica-sub_uploads_mig`, `multica-sub_stage_pg` 처리를 먼저 정해야 한다. `precheck`는 남아 있으면 멈춘다.

### 연 직후 사람이 브라우저로 볼 것

자동 확인은 HTTP 요청까지다. 결과 알림을 받으면 실제 브라우저에서 아래를 눌러 본다. 하나라도 안 되면 `failback.py check`부터 본다.

1. 공개 주소를 새 창으로 열고 로그인한다. 서명 키가 바뀌어 모두 한 번 다시 로그인해야 한다.
2. 최근 이슈와 첨부 그림, 봇 사진이 보인다.
3. 예전 채팅을 열어 이어 쓰고 답을 받는다. 새 채팅도 한 번 한다.
4. 사용량 게이지에 숫자가 나온다. 로그아웃한 창에서는 나오지 않는다.
5. AIDO 앱에서 새 채팅 한 번, 예전 채팅 이어 쓰기 한 번.

## 끝난 뒤

```bash
docker rm -fv nex4149-postgres && docker volume rm multica-sub_stage_pg
docker inspect nex4149-postgres-hold >/dev/null 2>&1 && docker rename nex4149-postgres-hold nex4149-postgres
rm -rf -- "$SRC"            # 원본 본문 사본. $WORK 와 맥 백업은 되돌리기 판단이 끝날 때까지 보관
```

이후 배포는 compose 파일의 `external`/`name` 줄과 `.env.sub`의 볼륨 변수를 유지해야 한다. compose 파일을 새로 덮어쓰면 **예전 볼륨으로 조용히 돌아간다.** 배포 뒤 `docker inspect multica-sub-postgres-1 multica-sub-backend-1`로 `_mig` 마운트를 확인한다.

## 공개 주소·계정·보존·Mac 정기 작업 (NEX-4381, 실행 전 준비)

아래 변경안은 이관 작업과 별도다. **운영 nginx·DNS·Tailscale·계정·allowlist를 이 문서를 작성하면서 바꾸지 않았다.** 실제 전환은 승인된 stage 11 작업에서만 한다. 현행 설정은 2026-12-24 읽기 전용으로 Oracle의 `/etc/nginx/sites-enabled/aido.nexai.co.kr` 및 `multica.nexai.co.kr`에서 확인했다. Oracle nginx의 aido frontend upstream은 `100.112.247.102:3006` 우선, `3005`와 `3004` 백업이다.

### 공개 경로 변경안

| Host / 경로 | 전환 후 전달 | 완료 확인 |
|---|---|---|
| `aido.nexai.co.kr` `/api/aido/` | Mac `100.112.247.102:8000` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/v1/ai/` | Mac `100.112.247.102:8419` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/v1/auth/` | Mac `100.112.247.102:8000` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/calls/` | Mac `100.112.247.102:8000` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/location/place-name` | Mac `100.112.247.102:8419` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/health` | Mac `100.112.247.102:8419` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/aido/call-ingress/` | Mac `100.112.247.102:18001` | 기존 구체 경로 유지 |
| `aido.nexai.co.kr` `/api/aido/app/download/`, `/api/aido/board/` | 차단 | 각각 404 |
| `aido.nexai.co.kr` `/_next/image` | 자체 서버, `/images/` 및 `/_next/static/`만 허용 | 로그인 경로 404, 허용 자원 200 |
| `aido.nexai.co.kr` `/api/dashboard/llm-limit-status` | 자체 서버 `nexai-server-1.tail96baca.ts.net:443` | 비로그인 401, 허용된 소유자 200 |
| `aido.nexai.co.kr` `/api/upload-file` | 자체 서버 `nexai-server-1.tail96baca.ts.net:443` | 업로드 엔드포인트 응답 확인 |
| `aido.nexai.co.kr` 웹, `/_next/static/`, `/ws`, 기타 `/api` | 자체 서버 `nexai-server-1.tail96baca.ts.net:443` | 화면·정적 자원 확인, AIDO Origin WebSocket 101 및 다른 Origin 403 |
| `multica.nexai.co.kr` `/` 및 화면 경로 | `https://nexai.co.kr/`로 302 | Location 확인 |
| `multica.nexai.co.kr` `/api`, `/api/*`, `/ws`, `/ws/*` | 410 | 각 경로 410 확인 |

이 표는 동봉한 [`aido-public-domain-cutover.md`](aido-public-domain-cutover.md)와 같다. 공개 게이지는 소유자만 200을 받고 익명은 401이어야 한다. 앱이 자주 호출하는 `/api/dashboard/llm-limit-status`와 `/api/upload-file`은 자체 서버로 전달한다. 실행 파일은 `public.sh`이며, 접속 환경 변수 기본값은 `ubuntu@152.67.216.156` 및 `$HOME/.ssh/oracle_dashboard`이다.

`public.sh check`는 현행 파일이 검토한 SHA-256과 같은지, `nginx -t`와 현재 주요 URL 응답이 정상인지 확인하며 파일을 쓰지 않는다. `apply`는 파일별 원본/목표 해시를 확인한 뒤 보호된 백업을 만들고 파일 설치 → `nginx -t` → reload → 경로별 smoke 순서로 실행한다. 두 사이트 파일이 `sites-enabled` 심볼릭 링크이면 `sites-available`의 링크 대상을 갱신한다. 문법 또는 경로 확인이 실패하면 원본 파일을 자동 복구하며, 원본/목표가 아닌 해시에서는 멈춘다. `rollback`은 이미 원본이면 0으로 끝나고, 저장한 원본이 있으면 복구 후 `nginx -t`, reload, 원본 SHA-256을 확인한다. 이 스크립트는 전환 당일 NEX-4333에서만 호출하며 본 이슈에서는 운영 `check`만 수행한다.

전환 때는 aido의 앱 전용 location을 기존 frontend catch-all보다 먼저 둔다. `/api/aido/call-ingress/`처럼 더 구체적인 기존 location도 그대로 보존한다. 앱 경로가 웹 catch-all로 넘어가면 안 된다. 변경 전 백업은 서버의 보호된 설정 사본으로 만들고, 별도 임시 nginx 설정에서 `nginx -t`와 아래 host/path smoke를 통과한 뒤 운영 적용 순서를 잡는다. 적용 직후와 되돌리기 절차는 다음을 따른다.

```bash
sudo nginx -t && sudo systemctl reload nginx
curl -sS -D- -o /dev/null https://aido.nexai.co.kr/health
curl -sS -D- -o /dev/null https://aido.nexai.co.kr/
curl -sS -D- -o /dev/null https://aido.nexai.co.kr/api/upload-file
curl -sS -D- -o /dev/null https://multica.nexai.co.kr/
curl -sS -D- -o /dev/null https://multica.nexai.co.kr/api/health
curl -sS -D- -o /dev/null https://multica.nexai.co.kr/ws
```

실제 공개 URL smoke는 전환 때 실행한다. 아래 2026-12-24 격리 검증은 합성 upstream의 라우팅만 확인하며 실서비스 연결 증거가 아니다.

### 사용자 계정 사전 생성 순서

이메일 주소는 이 문서와 PR에 쓰지 않는다. 이관기는 이메일이 같은 사용자만 연결하므로 순서가 중요하다. 대상은 원본 워크스페이스의 대표님 Gmail owner와 Karen Gmail member이며, 입력 파일은 원본 멤버에서 가져온다.

계정과 CLI 토큰은 Google OAuth 전에 격리 DB에서 준비한다. `accounts.tsv`는 원본 워크스페이스 멤버를 읽기 전용으로 대조해 서버의 stage11에 이미 준비돼 있다. 이메일·이름·토큰을 Mac에서 다시 입력하지 않는다. `accounts.sh apply`가 사본 DB에 계정과 멤버십을 넣고, 현재 화면 `accounts.json`에서 대표님 계정을 그대로 옮긴 뒤 Karen용 PAT와 전용 home을 서버에서 만든다. 토큰 원문은 mode 0600 `screen-accounts.json` 안에만 저장하며 출력이나 명령행 인자에 넣지 않는다.

```bash
ssh admin@nexai-server-1 'stat -c "%a %n" /home/admin/multica-migration/stage11 /home/admin/multica-migration/stage11/accounts.tsv'
# Must show directory mode 700 and accounts.tsv mode 600. Do not cat the private file.
```

`accounts.tsv`는 두 행의 TSV(`email`, name, workspace UUID, role)다. `screen-accounts.json`은 `accounts.sh apply`가 생성하고 `web_auth.Auth.load` 필드 전체와 고유한 home/profile/token을 갖는다. 준비 전 `screen.sh check`는 현재 배포 `accounts.json`/`google.env`만 읽어 검증하며 생성될 파일을 요구하지 않는다. `screen.sh apply`는 사전 API 검증 뒤에만 서버 파일을 바꾼다.

통합 실행기는 `DIR` 상위의 `multica-migration/stage11/workbench-screen`에서
서브에서 검증한 `server.py`, `index.html`, `web_auth.py`를 읽는다.
`production.json`과 `screen.sh`는 각 SHA-256을 고정한다.

| 파일 | 배포할 SHA-256 | 기존 설치 SHA-256 |
|---|---|---|
| `server.py` | `93e0c5dfdb8bfb854a693817118d57b9d610acb28cb4c420affdfcf18457b446` | `addfce10d5d075fa104dd4b894d683903d6b431b3cd28c7d7c2827fb5cd27b5d` |
| `index.html` | `be7ea99c29923ce51998e32e2c3777744198cd8db78ab9cecd99bf74b786be23` | `eba8f8949f2a53cd6bc4c1ccc898058a1ec07640ad79fe9fdfd3fd2631cb00a1` |
| `web_auth.py` | `b8279ea251496ad8751a7e53926cebe286b296cbe8e10fe761a77761d431251f` | `2ef557e2947a7a4953bdce6f7d85a2934c0411e77a3892efad56467f9929d86b` |

`screen.sh apply`는 새 `web_auth.py`를 사용해 계정을 확인한다. 파일 세
개를 백업하고 새 파일 세 개를 준비한 뒤 설치하며, 각각의 해시를 확인한
후 화면 서비스를 재시작한다. 롤백은 세 파일을 복원하고 백업 해시와
비교한다. 443 경로는 저장한 JSON으로 되돌리며 8443은 그대로 둔다.

공개 `/api/dashboard`는 전환 프런트엔드로 가지만 `/api/dashboard/llm-limit-status`만은
화면 서버(8765)가 답한다. 프런트엔드는 화면의 로그인 쿠키를 몰라 401을 주고, 화면은
401을 받으면 로그아웃하기 때문이다. 화면 서버는 로그인한 소유자와 앱 토큰을 확인한 뒤
같은 서버의 프런트엔드(`127.0.0.1:3000`)에서 값을 읽는다.
전환 시 화면 서비스 drop-in에 이 URL과 서브의 게이지 전용
`/etc/nexai-workbench-sub.env` 참조를 함께 넣는다. 사전 점검은 값 출력
없이 소유자·relay 설정만 들어 있는지 검사한다. 롤백은 이전 drop-in을
복원하거나 원래 없었으면 제거한다.

전체 disposable 리허설은 임시 PostgreSQL 컨테이너와 실제 Go API backend 및 검증된 화면 파일 묶음을 띄워 계정·이관 데이터를 적용합니다. `screen.sh`는 systemd/Tailscale 대역으로 실행하고, 두 PAT의 `/api/me`, `Host`와 `Origin`이 `aido.nexai.co.kr`인 두 Google 로그인 시작 요청, `/`의 302와 `/nexai/issues`의 200, Google callback 주소, rollback 뒤 원래 8443 Host의 응답을 확인합니다. 종료할 때 임시 컨테이너와 파일을 지웁니다. Docker가 필요합니다. 검증본과 이전본의 기본 경로는 서버의 화면 디렉터리이며, 별도 사본은 `SCREEN_REVIEWED_DIR`와 `SCREEN_PREVIOUS_DIR`로 지정합니다.

```bash
python3 server/scripts/history-import/cutover/rehearse.py
```

```bash
export ACCOUNT_INPUT=/home/admin/multica-migration/stage11/accounts.tsv
export ENV_FILE=/home/admin/multica-selfhost/.env
export SCREEN_ACCOUNTS=/home/admin/.config/nexai-workbench-preview/accounts.json
export SCREEN_ACCOUNTS_INPUT=/home/admin/multica-migration/stage11/screen-accounts.json
export SCREEN_ENV_FILE=/home/admin/.config/nexai-workbench-preview/google.env
export SCREEN_CONFIG=/etc/systemd/system/nexai-workbench-preview.service.d/zz-nex1957-443.conf
export SCREEN_SOURCE=/etc/systemd/system/nexai-workbench-preview.service.d/nex3784-google.conf
export SCREEN_APP_STAGE_DIR=/home/admin/multica-migration/stage11/workbench-screen
export SCREEN_APP_DIR=/home/admin/nexai-workbench-preview/app
export SERVE_BEFORE=/home/admin/multica-migration/stage11/serve-before.json
export BACKUP=/home/admin/multica-migration/stage11/work/accounts-screen
bash cutover/accounts.sh check
bash cutover/screen.sh check
bash cutover/accounts.sh apply
bash cutover/screen.sh apply
```

두 `check` 명령은 읽기 전용이다. 공개 경로를 열기 전 실패하면 실행기가 역순으로 `rollback`을 부른다. `screen.sh rollback`은 계정 파일, 앱 코드, systemd drop-in과 저장해 둔 기존 443 route를 복구하며, 새 화면을 연 뒤에는 실행하지 않는다. `accounts.sh rollback`은 DB 연결과 rollback SQL 성공을 확인하기 전에는 `.env`를 복구했다고 보고하지 않는다. Google callback 등록은 미리 끝나야 하고 별도 Google 환경 허용 목록은 JSON의 두 계정과 정확히 일치해야 한다. 계정 작업은 반복 적용해도 결과가 같으며 재시도는 같은 `BACKUP` 폴더를 사용한다.

### 이관 범위 밖 자료 보존

원본의 다른 workspace 25개는 시험용(e2e/QA)이며 이슈 1건, 채팅 1건, 댓글·첨부 0건이라 이관하지 않는다. 활동 기록, 실행 이력(`task_message` 약 243만 행), 알림 등 이관하지 않는 표도 원본 전체 DB 덤프에 보존한다. 업로드 저장소 전체 사본도 함께 보존한다.

```bash
# 맥 원본에서; 단계 2가 만든 umask 077 보호 사본을 재사용
B=~/nexai/state/multica-migration/stage11
# source.dump, source-uploads.tar, SHA256SUMS는 단계 2에서 생성·검증한다.
rclone copy "$B/source.dump" google-backup:nexai-cutover/nex4381/ --immutable
rclone copy "$B/source-uploads.tar" google-backup:nexai-cutover/nex4381/ --immutable
rclone copy "$B/SHA256SUMS" google-backup:nexai-cutover/nex4381/ --immutable
```

Mac의 보호 경로 사본은 30일 둔다. `rclone` 설정은 원격 암호화가 확인된 `google-backup:`이어야 한다. 복원 리허설에서 DB 목록과 uploads 파일 수/바이트/해시를 맞추기 전에는 원본 볼륨 삭제를 검토하지 않는다. 실행하지 않은 `rclone` 보존 명령은 실제 저장소 권한·암호화를 확인한 뒤 실행한다.

### Mac LaunchAgent / cron 전환 분류

2026-12-24 읽기 전용 조사에서 `~/Library/LaunchAgents`와 `/Library/LaunchAgents`의 `.plist` 144개, crontab 1건을 확인했다. 두 개의 Wizvera symlink plist는 Python `plistlib`에서 파싱되지 않았지만 `plutil -lint`는 모두 OK였다. plist의 label/trigger와 실행 파일·인자를 읽고 실행 wrapper도 스캔했다. 아래에 적지 않은 항목의 개별 처분은 census 표에 모두 기록했다. 운영 launchd 상태는 변경하지 않았다.

| Label / 작업 | 확인된 역할·주기 | 전환 분류 | 전환 시 설정 이름 / 순서 |
|---|---|---|---|
| `co.nexai.aido-candidate` | 원본 backend runner, KeepAlive | 정지 | 원본 backend가 다시 뜨지 않게 가장 먼저 bootout |
| `co.nexai.aido-main-backend-deploy` | 원본 backend 자동 배포, 60초 | 정지 | `launchctl bootout` 후 backend 정지. 원본 복귀 때 backend 시작 후 bootstrap |
| `co.nexai.multica-daemon` | 원본 Multica CLI 데몬, KeepAlive | 정지 | `MULTICA_SERVER_URL`/CLI profile이 원본. KeepAlive 재기동 감시를 함께 차단 |
| `co.nexai.multica-log-rotate` | Multica daemon 로그, 매일 00:00 | 정지 | 원본 로그 경로를 참조하므로 daemon 중지와 같이 처리 |
| `co.nexai.offload-t5` | 6시간마다 오래된 Multica workspace 이관 | 주소 변경 후 검증 또는 정지 | `MULTICA` CLI 경로와 workspace roots 4종; 새 서버 프로필을 명시하기 전에는 정지 |
| `co.nexai.multica-nex4332-selfhost` | NEX-4332 self-host daemon, KeepAlive | 그대로 | `nex4332-selfhost` 별도 프로필. 원본 default daemon과 분리 유지 |
| `co.nexai.shadow-baseline-exporter` | QA capture 서버로 baseline export | 그대로 | `nex1979-qa` 경로. 운영 history 전환과 별도 |
| `com.nexai.memory-pull` | 자체 서버 기억 복제본 pull, 60초 | 그대로 | 서버 정본/맥 read-only replica 방향 유지; 복제본 직접 편집 금지 |
| `co.nexai.claudecodeui` | Claude Code UI, 기동 수동/비활성 | 그대로 | `claudecodeui-proxy-aido-upload.env` 파일 이름만 참조, 비밀값 출력 금지 |
| `com.nexai.daily-cloud-backup` | 원본 DB dump, 매일 04:00 | 전환 창에서 1회 정지 후 재평가 | `nex1587_daily_cloud_backup.sh`; 새 서버 백업과 중복되지 않게 검증 |
| `co.nexai.trading-bot`, `co.nexai.5ets-*`, `co.nexai.minute3980`, `co.nexai.nex2715-intraday-sampler`, `co.nexai.nex2655-kr-rebalance-check` | 5ETS 실계좌/시장 데이터 작업 | 그대로, 분리 표기 | **실계좌 경로·계정·스케줄 변경 금지**. 12/26 02:00 KST는 NY 휴장일; 평일 실행 시 장중 영향 재확인 |
| `co.nexai.task-archive-gc` | task archive GC, 매일 02:15 | 전환 창에서 1회 정지 | 전환 중 원본/신규 DB를 건드리지 않도록 launchd 정지. 다음 날 상태 확인 후 복귀 |
| `crontab`: `claude_model_catalog_sync.py` | 매일 06:17 | 그대로 | Multica 원본 의존 없음 |
| census에 개별 기재된 나머지 plist | wrapper/endpoint 참조별 판정 | census 표의 각 분류 적용 | 분류가 바뀌면 전환 당일 census와 대조하고 결정 기록 |
| `com.wizvera.delfino`, `com.wizvera.veraport` | 제3자 인증 구성, Python parser 오류 | 그대로 | `plutil -lint` 둘 다 OK, 파일 안에 Multica/original endpoint 참조 없음 |

144개 plist의 개별 파일명·Label·trigger·분류와 wrapper가 확인된 항목은 [NEX-4381-MAC-CENSUS.md](NEX-4381-MAC-CENSUS.md)에 기록했다. CLI/API wrapper를 쓰는 자동화는 전환 시간 동안 멈추고, 새 서버용 profile/endpoint가 검증된 뒤 재개한다. 여기에는 chain-controller, chat/issue watchdog, queue/review dispatcher와 기타 census에 표시된 wrapper가 포함된다. 원본의 app/daemon/자동배포는 새 서버가 열리기 전까지 재기동하지 않는다. `co.nexai.service-recovery`, `co.nexai.resource-preflight`, `co.nexai.nex1848-supervisor`, `co.nexai.autonomy-tracker`는 KeepAlive/복구를 일으킬 수 있으므로 전체 daemon freeze의 선행 정지에 넣는다. `com.nexai.weekly-cloud-backup`은 자체 서버 주간 백업이며 원본 dump와 구분해 그대로 둔다. 5ETS 분류는 해당 시스템에서 경로를 바꾸지 않는다는 뜻이다. 전환 당일 plist 개수·wrapper 경로가 바뀌었는지 다시 census한다.

자체 서버(`nexai-server-1`)에서도 2026-12-24 읽기 전용으로 `crontab -l`, 모든 systemd timer, `/etc/cron.{d,daily,hourly,weekly}`를 확인했다. 커스텀 cron 2건은 5분 shadow scheduler와 disk watch이며 원본 Multica 주소/DB를 참조하지 않아 그대로 둔다. 32개 systemd timer 중 NexAI timer는 아래처럼 분류했다. `nex1974-observe-{1..8}`은 이미 지난 2026-12-01~02의 일회성 canary이고 다음 실행이 없다. 나머지 17개는 Ubuntu 표준 관리 timer로 그대로 둔다.

| 서버 timer | 주기/역할 | 전환 분류 | 근거 |
|---|---|---|---|
| `nexai-schedule-bridge.timer` | 2분, 서버 스케줄 bridge | 그대로 | server-local runner; 원본 host/DB 참조 없음 |
| `nex2965-shadow.timer` | 5분, shadow 수집 | 그대로 | 격리 QA shadow 작업 |
| `nexai-memory-lag.timer` | 5분, 기억 복제 lag 확인 | 그대로 | 자체 서버 기억 정본 관리 |
| `nexai-memory-reindex.timer`, `nexai-memory-snapshot.timer` | 매시간 | 그대로 | 자체 서버 기억 인덱스/스냅샷 |
| `nex2748-qa-prune.timer` | 5분, QA 보존 정리 | 그대로 | 별도 QA 자료만 정리 |
| `nex2748-qa-hourly-backup.timer` | 매시간, QA 백업 | 그대로 | 별도 QA 백업 |
| `nex1974-observe-{1..8}.timer` | 12/01~02 일회성 8 slot | 변경 없음 | 모든 예약 시각 경과, 다음 실행 없음 |

server cron과 `/etc/cron.*` 파일 목록은 원본 서비스가 아닌 시스템 운영 작업으로 분류했다. 서버에서 `systemctl list-timers --all`, 사용자 `crontab -l`, `/etc/cron.*` 목록, 관련 커스텀 service의 `ExecStart` 경로와 wrapper 문자열을 확인했다. 전환 실행 당일에는 cron/timer 목록이 바뀌었는지 다시 확인하되 운영 timer는 이 절차에서 중지하지 않는다.

### 격리 nginx 검증 기록

실행 전후에 Oracle 운영 설정 파일은 바뀌지 않았다. 별도 `nginx:alpine` 컨테이너에서 합성 marker 설정으로 `nginx -t`를 실행해 `syntax is ok` 및 `test is successful`을 확인했다. 별도 격리 컨테이너에서 `Host`와 URI 기준 15개 요청을 보냈고 앱 경로 7개는 `MAC_APP_MARKER`, 웹/API/upload/WS/static 5개는 `SELFHOST_MARKER`, multica 화면은 `302 Location: https://nexai.co.kr/`, multica API와 WS는 410으로 모두 PASS했다. 외부 DNS와 실제 upstream 도달 여부는 이 격리 검증의 범위가 아니다.

## 격리 QA 사본의 인증 교체

`rotate_qa_auth.py`는 QA PostgreSQL을 직접 다룬다. 백엔드, 화면, daemon,
예약 작업은 모두 멈추고 외부 발송 경로를 차단한다. DB는 포트를 외부에
게시하지 않은 QA 컨테이너 하나만 남긴다. 승인된 QA 프로젝트의
`<project>_pg`, `<project>_uploads` 볼륨과 DB 컨테이너 이름을 함께 준다.
업로드 내용은 읽거나 바꾸지 않는다.

연습용 입력 사본이 없으면 `apply`에 `--seed-workspace "$QA_WORKSPACE_ID"`를
추가한다. UUID는 QA PostgreSQL 사본의 연습 대상 워크스페이스에서 확인한다.
이 모드에서는 `QA_INPUT_DIR`과 `QA_ROTATED_DIR` 모두 아직 존재하지 않는
비공개 경로여야 한다. 스크립트가 입력 파일을 0600, 디렉터리를 0700으로
만들고, 그 실행에서 생성한 계정·토큰만 QA DB에 등록한다. 등록과 기존
자격증명 폐기는 같은 DB 트랜잭션으로 커밋된다. 새 토큰의 유효 기간은
24시간이다.

화면 로그인 계정명은 `rehearsal`이다. 비밀번호는 `QA_INPUT_DIR/screen-password`
에서 로그인 폼에 직접 입력한다. 토큰과 화면 설정은 `READY`가 있는 회전
출력의 파일을 사용한다. daemon을 검증할 때는 회전된 daemon 프로필의
`daemon_id`를 daemon 실행에도 지정한다. 환경 파일은 JWT와 인증 관련
설정만 포함하므로 QA 스택의 나머지 격리 설정은 별도로 적용한다.
실패해 `READY`가 없으면 출력 사본을 서비스에 연결하지 않는다.

기존 QA 입력을 사용하는 경우, 입력 디렉터리에 0600인 `backend.env`, `screen.json`, 그리고 전용 CLI와
daemon의 `*.profile.json` 사본을 준비한다. `backend.env`는 가입 허용,
토큰 감사 모드 및 JWT 설정을 스크립트가 다시 쓰는 QA 설정이다. 외부 연동
비밀과 운영용 서비스 주소가 없는 격리 설정을 사용한다. `screen.json`은
계정 이름을 키로 하는 맵이며 프로필 JSON은 각 자격 증명의 `token` 필드를
가진다. 교체 대상 소비처는 모두 포함한다. 이전 토큰과 맞는 유효한 DB
레코드가 없거나, 시험 계정 PAT 또는 외부 relay PAT로 새 권한을
만들려 하면 중단한다.

```sh
python3 rotate_qa_auth.py apply \
  --pg "${QA_PROJECT}_pg" --uploads "${QA_PROJECT}_uploads" \
  --postgres "$QA_POSTGRES" --inputs "$QA_INPUT_DIR" --output "$QA_ROTATED_DIR" \
  --server-url http://127.0.0.1:18100 --app-url http://127.0.0.1:13100
```

`QA_ROTATED_DIR`는 아직 없는 경로여야 한다. `QA rotation OK`와 `READY`가
둘 다 있으면 새 설정 사본을 QA 스택에 전달한다. CLI는 별도 HOME에,
daemon은 별도 설정 사본에 연결한다. 실제 CLI 홈이나 daemon 설정으로
복사하지 않는다. 기존 시험 계정 소속은 게이트 확인 시 0건이어야 한다.
QA 로그인 시험에는 이전 시험 계정과 분리한 격리 전용 로그인을 사용한다.
본인 계정과 운영 채팅은 사용하지 않는다.

전환 게이트를 실행할 경우 자격 증명 교체 **전** 시각을 기준으로 준다.
롤백을 시험하려면 QA 앱과 daemon을 정지하고 같은 QA Postgres 컨테이너
및 출력 디렉터리를 사용한다.

```sh
python3 rotate_qa_auth.py rollback \
  --pg "${QA_PROJECT}_pg" --uploads "${QA_PROJECT}_uploads" \
  --postgres "$QA_POSTGRES" --output "$QA_ROTATED_DIR"
```

`QA rollback OK`가 나오면 기존 입력 방식에서는 원래 설정 사본을 사용한다.
새 입력 방식의 롤백은 생성한 계정 및 토큰까지 제거한다. 화면에서 채팅을
쓰거나 daemon이 작업을 수행하기 전에 이 인증 롤백을 시험한다. 전체 분량
쓰기 시험 뒤에는 전체 QA 복원 절차를 사용한다. PAT 사용 시각을
제외한 인증 테이블의 변경이 교체 후 생겼으면 롤백을 중단한다. 예를
들어 시험용 멤버십이나 새 task token을 만든 후라면 별도 QA 복구본으로
검증한다. 원래 설정 파일과 이전 출력은 그대로 보관하며 비밀값을 로그,
이슈 또는 PR에 적지 않는다.

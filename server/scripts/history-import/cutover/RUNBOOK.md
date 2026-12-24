# ④ 운영 교체 절차서 (NEX-4330)

자체 서버(`nexai-server-1`, compose 프로젝트 `multica`)를 이관된 새 볼륨으로 교체하고, 필요하면 되돌린다.
이 문서만으로 실행을 승인하지 않는다. 실행은 stage 11 이슈에서 한다.

## 꼭 지킬 것

- **서버에서 `docker compose up`을 그냥 치지 않는다.** 서버 `.env`에는 이미지 지정이 없어 `ghcr.io/multica-ai/*:latest`로 바뀐다. `cutover.sh`는 실행 중인 이미지를 `$WORK/images.yml`에 고정해 쓴다.
- 기존 볼륨 `multica_pgdata`, `multica_backend_uploads`는 지우지 않는다. 되돌리기용이다.
- 원본 백엔드를 멈추면 그 백엔드를 쓰는 Multica(이슈·댓글·에이전트)도 멈춘다. 실행자는 터미널에서 끝까지 진행하고, 결과는 다시 연 뒤에 적는다.
- 덤프·배치·첨부에는 본문이 있다. 0700 경로에 두고 끝나면 지운다. 이슈에 붙이지 않는다.
- 서버를 연(8단계) 뒤에는 도구 `rollback`을 쓰지 않는다.
- 채팅 비밀값 키는 원본과 자체 서버 `.env`에 같은 값으로 보관하고, 값은 출력하지 않은 채 SHA-256만 대조한다. 자체 서버 `.env`는 0600이어야 하며 compose의 백엔드 environment에 `MULTICA_CHAT_SECRET_KEY`가 연결돼 있어야 한다. 값이 컨테이너에 반영되려면 백엔드 재시작이 필요하므로 NEX-4378·NEX-4379 작업과 겹치지 않게 한다.
- `chat_secret`은 채팅 이력과 함께 옮긴다. 암호문을 복호화하거나 다시 암호화하지 않고 ciphertext 바이트와 `secret_ref`를 유지한다. 이관 대상이 아닌 채팅의 비밀값은 가져오지 않는다.

## 검증 범위

- 격리 환경(`nex4330drill`, 자체 서버 스키마 + 합성 자료)에서 실행한 것: `cutover.sh`의 `precheck`~`revert`, 도구 `target-sql`/`build`/`apply`/`verify`, `abort`.
- 2026-12-24 실자료로 만든 것(멈춤 없음): `exceptions.jsonl`(149건), `mapping.json`(원본 사람은 CLI 멤버 목록, 대상은 서버 읽기 전용 조회). `make_inputs.py`의 SQL 3종은 스키마가 같은 자체 서버에서만 실행했다. 원본 첨부 대조(`check-files`)는 단위 시험만 했다.
- **실행하지 않은 것:** 맥(원본) 쪽 명령(1·2·4단계), 서버로의 전송, 404 원장·불일치 계정이 있는 실데이터. 실행 당일 처음 도는 명령이므로 출력을 확인하며 진행한다.

## 시작 전 조건

1. 자체 서버 백엔드 태그가 `3792c765…`다. 다른 버전이면 NEX-4323 조건 4·5를 먼저 다시 시험하고 `EXPECT_TAG`를 바꾼다.
2. 서버 여유 25GB 이상(`precheck`가 확인).
3. 맥에서 서버로 `ssh`가 된다.
4. 사업자등록증 PDF(이슈에도 연결된 채팅 첨부)를 일반 멤버에게 보여도 되는지 정했다.
5. 서버의 `/home/admin/multica-migration/inputs/`(0700, 파일 0600)에 아래 두 파일이 있고 해시가 같다. NEX-4323의 `dump-source.sh`는 쓰지 않는다(입력 파일이 삭제됨).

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
# 4a803cef05513b03039706c7a1707990dab0423c739c5e2490bc3062b05d28d6  history_import.py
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
export UP=$(docker volume inspect multica_uploads_mig -f '{{.Mountpoint}}')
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
  | (cd ../.. && set -a && . /home/admin/multica-selfhost/.env && set +a && go run ./scripts/history-import/verify_chat_secrets.go)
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
docker exec multica-postgres-1 psql -U multica -d multica -Atc "select (select count(*) from issue),(select count(*) from comment),(select count(*) from chat_message),(select count(*) from attachment),(select count(*) from agent_task_queue)"
sleep 300   # 같은 명령을 다시 실행해 agent_task_queue 가 늘지 않았는지 확인
```

`swap`은 compose 파일의 볼륨 두 줄을 변수화하고 `.env`에 `MULTICA_PGDATA_VOLUME`, `MULTICA_UPLOADS_VOLUME`을 적는다. 원본은 `$WORK/compose.orig.yml`, `env.orig`에 남는다.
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
- `open` 뒤에 되돌려도 새 볼륨은 남는다. 지우기 전에 `open` 이후 글을 `multica_pgdata_mig`에서 꺼낼 수 있다(수동).
- 다시 시도하려면 `multica_pgdata_mig`, `multica_uploads_mig`, `multica_stage_pg` 처리를 먼저 정해야 한다. `precheck`는 남아 있으면 멈춘다.

## 끝난 뒤

```bash
docker rm -fv nex4149-postgres && docker volume rm multica_stage_pg
docker inspect nex4149-postgres-hold >/dev/null 2>&1 && docker rename nex4149-postgres-hold nex4149-postgres
rm -rf -- "$SRC"            # 원본 본문 사본. $WORK 와 맥 백업은 되돌리기 판단이 끝날 때까지 보관
```

이후 배포는 compose 파일의 `external`/`name` 줄과 `.env`의 볼륨 변수를 유지해야 한다. compose 파일을 새로 덮어쓰면 **예전 볼륨으로 조용히 돌아간다.** 배포 뒤 `docker inspect multica-postgres-1 multica-backend-1`로 `_mig` 마운트를 확인한다.

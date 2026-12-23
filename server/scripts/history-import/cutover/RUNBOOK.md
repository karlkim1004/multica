# ④ 운영 교체 절차서 (NEX-4330)

자체 서버(`nexai-server-1`, compose 프로젝트 `multica`)를 이관된 새 볼륨으로 교체하고, 필요하면 되돌린다.
이 문서만으로 실행을 승인하지 않는다. 실행은 stage 11 이슈에서 한다.

## 꼭 지킬 것

- **서버에서 `docker compose up`을 그냥 치지 않는다.** 서버 `.env`에는 이미지 지정이 없어 `ghcr.io/multica-ai/*:latest`로 바뀐다. `cutover.sh`는 실행 중인 이미지를 `$WORK/images.yml`에 고정해 쓴다.
- 기존 볼륨 `multica_pgdata`, `multica_backend_uploads`는 지우지 않는다. 되돌리기용이다.
- 원본 백엔드를 멈추면 그 백엔드를 쓰는 Multica(이슈·댓글·에이전트)도 멈춘다. 실행자는 터미널에서 끝까지 진행하고, 결과는 다시 연 뒤에 적는다.
- 덤프·배치·첨부에는 본문이 있다. 0700 경로에 두고 끝나면 지운다. 이슈에 붙이지 않는다.
- 서버를 연(8단계) 뒤에는 도구 `rollback`을 쓰지 않는다.

## 검증 범위

- 격리 환경(`nex4330drill`, 자체 서버 스키마 + 합성 자료)에서 실행한 것: `cutover.sh`의 `precheck`~`revert`, 도구 `target-sql`/`build`/`apply`/`verify`, `abort`.
- **실행하지 않은 것:** 맥(원본) 쪽 명령(1·2·4단계), 서버로의 전송, 404 원장·불일치 계정이 있는 실데이터. 실행 당일 처음 도는 명령이므로 출력을 확인하며 진행한다.

## 시작 전 조건

1. 자체 서버 백엔드 태그가 `3792c765…`다. 다른 버전이면 NEX-4323 조건 4·5를 먼저 다시 시험하고 `EXPECT_TAG`를 바꾼다.
2. 서버 여유 25GB 이상(`precheck`가 확인).
3. 맥에서 서버로 `ssh`가 된다.
4. 사업자등록증 PDF(이슈에도 연결된 채팅 첨부)를 일반 멤버에게 보여도 되는지 정했다.
5. 매핑(`mapping.json`)과 404 원장(`exceptions.jsonl`)을 만드는 NEX-4323 스크립트(맥미니 `~/nexai/state/multica-migration/nex4323/`)가 있다. 두 파일은 새 스냅샷 기준으로 다시 만든다.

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

```bash
# 도구가 쓰는 컨테이너 이름이 비어 있어야 한다. 서버에 지난 시험의 중지 컨테이너가 있으면 이름만 바꿔 둔다.
docker inspect -f '{{.State.Status}}' nex4149-postgres && docker rename nex4149-postgres nex4149-postgres-hold
sha256sum history_import.py history_batches.py
# efefe9dcffc48d314057f2adc0c0a99d8e03d51b91c1101cff5258dae503665c  history_import.py
# b61b721a89159ae31cb90cf89d3a823f534fde5cc1b8c95cdeb9e4f5e2c0e386  history_batches.py
$C precheck
```

### 1. 쓰기 중지

```bash
$C freeze                                    # 서버
docker stop aido-candidate-backend           # 맥(원본)
docker exec aido-candidate-postgres sh -c 'psql -XAt -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "select count(*) from pg_stat_activity where datname=current_database() and pid<>pg_backend_pid() and backend_type='\''client backend'\''"'   # 0
```

60초 뒤 `docker ps`로 원본 백엔드가 다시 뜨지 않았는지 확인한다.

### 2. 백업

```bash
$C backup                                    # 서버: 덤프, uploads, 전체 표 지문
# 맥
umask 077; B=~/nexai/state/multica-migration/stage11; mkdir -p $B; cd $B
docker exec aido-candidate-postgres sh -c 'pg_dump -Fc -U "$POSTGRES_USER" "$POSTGRES_DB"' > source.dump
docker run --rm -v aido-candidate_aido_candidate_uploads:/u:ro pgvector/pgvector:pg17 tar -C /u -cf - . > source-uploads.tar
shasum -a 256 source.dump source-uploads.tar > SHA256SUMS && docker exec -i aido-candidate-postgres pg_restore -l < source.dump >/dev/null
```

맥 디스크에 약 9GB가 더 필요하다.

### 3. 격리 사본

```bash
$C stage
export UP=$(docker volume inspect multica_uploads_mig -f '{{.Mountpoint}}')
psq(){ docker exec -i nex4149-postgres psql -XqAt -v ON_ERROR_STOP=1 -U postgres -d nex4149_isolated; }
```

### 4. 원본 스냅샷 전송

원본 워크스페이스 `4f5aea5a-329e-402f-90a5-152e1fac78ff`, 대상은 자체 서버의 `3ef848ee-…`다. 전체 UUID와 NEX-4323 스크립트의 값이 같은지 확인한다.

```bash
# 맥 (history-import 폴더에서)
S=admin@nexai-server-1; D=/home/admin/multica-migration/stage11/src; B=~/nexai/state/multica-migration/stage11
python3 history_batches.py dump-sql --workspace 4f5aea5a-329e-402f-90a5-152e1fac78ff \
  | docker exec -i aido-candidate-postgres sh -c 'psql -XqAt -U "$POSTGRES_USER" -d "$POSTGRES_DB"' \
  | ssh $S "umask 077; cat > $D/dump.jsonl"
ssh $S "tar -C $D/files -xf -" < $B/source-uploads.tar
tar -tf $B/source-uploads.tar | grep -vc '/$'     # 서버의 find $SRC/files -type f | wc -l 과 같아야 한다
# mapping.json, exceptions.jsonl 을 새 스냅샷 기준으로 만들어 $D 로 보낸다.
```

### 5. 이관·대조

```bash
python3 history_batches.py target-sql --workspace <대상 UUID> | psq > $SRC/target.json
python3 history_batches.py build --dump $SRC/dump.jsonl --target $SRC/target.json --mapping $SRC/mapping.json \
  --exceptions $SRC/exceptions.jsonl --files-root $SRC/files --out $SRC/out --run $(cat /proc/sys/kernel/random/uuid) | tee $SRC/build.json
# build.json 의 not_migrated_columns, 예외 건수를 NEX-4323 결과와 대조한 뒤 진행
sudo env PYTHONDONTWRITEBYTECODE=1 python3 history_batches.py apply --out $SRC/out --upload-root $UP --files-root $SRC/files
python3 history_batches.py verify --out $SRC/out   # missing, extra 전부 0 (종료 코드 0)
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

원본 백엔드는 멈춘 채로 둔다. 다시 켜면 두 곳에 글이 나뉜다.

## 되돌리기

| 시점 | 명령 | 자료 손실 |
|---|---|---|
| 1~6단계 | 서버 `$C abort`, 맥 `docker start aido-candidate-backend` | 없음 |
| 7단계 (`open` 전) | 서버 `$C revert`, 맥 `docker start aido-candidate-backend` | **없음** |
| 8단계 `open` 뒤 | 같은 명령 | **`open` 이후 자체 서버에 쓴 글·파일·작업이 보이지 않게 됨** |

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

# 채팅 watchdog 복구 후보

감시기는 서버가 반환한 시간 순서를 유지하며 실행 중인 task에 연결된 첫 사용자 입력으로 경과 시간을 계산합니다. 후속 입력이 있더라도 해당 task의 최종 답변을 조회하고 기존 프로세스 식별과 종료 직전 재검증을 수행합니다.

서버는 task 완료 이후 저장한 최종 답변과 기존 복구 이력을 확인합니다. 복구 요청이 중복되면 같은 재처리 task ID를 반환합니다. 새 입력이 이미 처리 대기 중이면 `ineligible`과 `followup_pending`을 반환하며, 감시기는 재전송 요청 알림을 생략합니다. daemon은 중간 안내와 실패 안내를 대화 이력에 유지하고 그 앞의 미응답 입력을 다음 task의 사용자 프롬프트에 포함합니다. 사용자 취소와 기존 서버 재시도 정책은 그대로 적용됩니다.

최종 답변 조회 API는 일시 오류 시 5초 타임아웃으로 최대 3회 호출하며, 재시도 간격은 1초와 2초입니다. 최종 답변 조회가 실패하면 종료를 보류하고 입력별 장애 알림을 중복 억제합니다. 메시지 목록 CLI는 20초 타임아웃에 한해 5초 한도로 한 번 더 실행합니다. 한 scan에서 목록 조회가 최종 실패하면 상태 파일에 실패를 한 번 기록합니다. 3회 연속 실패 후 한 번 알리고, 정상 조회로 scan을 마칠 때까지 중복 전송을 억제합니다.

## 격리 검증

```sh
bash server/scripts/chat-watchdog/run-isolated.sh /tmp/nex4215-queued queued
bash server/scripts/chat-watchdog/run-isolated.sh /tmp/nex4215-retry retry
```

Docker, jq, Python 3과 로컬의 `golang:1.26.1`, `pgvector/pgvector:pg17` 이미지가 필요합니다. 두 출력 경로는 비어 있어야 합니다. 각 시험은 내부 Docker 네트워크에 전용 DB, 서버, daemon을 기동합니다. 실제 510초를 기다리며 모델 및 알림 전송만 대역으로 실행합니다. `queued`는 후속 입력과 중간 안내 뒤 원 task를 종료하고 대기 task가 두 미응답 입력을 처리하는지 확인합니다. `retry`는 후속 입력이 없는 곳에서 복구 1건, 중복 요청 동일 ID와 완료 입력의 복제 0건을 확인합니다.

## 운영 승인 후 서버부터 배포

1. 운영 인벤토리에서 Compose 파일과 서버 서비스, macOS 사용자 UID와 감시기 LaunchAgent 경로를 확인합니다. 현재 서버 이미지의 저장소 digest 또는 로컬 이미지 ID, Compose 설정, 감시기 파일과 plist를 접근 제한된 백업 경로에 보존합니다. plist는 `plutil -lint "$backup_plist"`로 검사합니다.
2. 승인된 서버 이미지에 `MULTICA_CHAT_WATCHDOG_SESSIONS`를 주입합니다. 승인 대상 세션 UUID만 공백으로 구분합니다. Compose 관리 환경에서는 승인된 이미지 참조와 allowlist를 override 파일로 전달할 수 있습니다. 서버를 먼저 교체하고 health 및 권한을 승인된 비운영 세션에서 확인합니다. 이 변경에는 DB 마이그레이션이 없습니다.
3. 감시기 LaunchAgent의 실행 래퍼에 HTTPS `MULTICA_SERVER_URL`과 `MULTICA_WORKSPACE_ID`를 설정합니다. 감시기를 실행하는 사용자에게만 읽기 권한을 준 Keychain 항목에서 세션 생성자의 PAT를 실행 시점에 주입합니다. plist, 파일, 명령 인자, 로그에 PAT 평문을 남기지 않습니다. 셸 트레이싱 없이 다음과 같이 실행합니다.

   ```sh
   MULTICA_TOKEN="$(security find-generic-password -a "$watchdog_account" -s "$watchdog_keychain_service" -w)" || exit 1
   test -n "$MULTICA_TOKEN" || exit 1
   export MULTICA_SERVER_URL MULTICA_WORKSPACE_ID MULTICA_TOKEN
   exec /usr/bin/python3 "$watchdog_script" --apply
   ```

4. 승인된 파일과 plist를 설치하고 기존 스케줄에 등록합니다. 첫 3번의 예정 scan과 그 뒤 30분의 서버 감사 로그를 확인합니다. 승인 목록 밖 호출 성공, 같은 원 task의 중복 재처리, 완료 입력 복제 또는 후속 입력 유실·재전송 오알림이 1건이라도 있으면 즉시 롤백합니다. 메시지 목록 조회가 3 scan 연속 실패하거나 watchdog API 인증·인가 또는 5xx 오류가 3 scan 연속 이어지거나, 배포 후 2분 내 서버 health가 회복되지 않아도 롤백합니다.

## 롤백

아래 변수는 배포 전 확보한 운영 인벤토리와 백업 절대 경로로 지정합니다. `rollback_override`는 이전 이미지 digest 또는 보존된 로컬 이미지 태그를 지정하고 기존 서버 환경을 복원합니다. 복구 작업이 등록된 경우 해당 task의 종료 상태를 확인한 뒤 서버 이미지를 되돌립니다. 감시기 상태와 서버 감사 로그를 보존합니다.

```sh
launchctl bootout "gui/$watchdog_uid" "$watchdog_plist"
install -m 0755 "$backup_watchdog" "$watchdog_script"
install -m 0644 "$backup_plist" "$watchdog_plist"
plutil -lint "$watchdog_plist"
launchctl bootstrap "gui/$watchdog_uid" "$watchdog_plist"

docker image inspect "$rollback_image"
docker compose -f "$compose_file" -f "$rollback_override" up -d --no-deps --pull never "$server_service"
docker compose -f "$compose_file" -f "$rollback_override" ps "$server_service"
```

NEX-4217 독립 검증 및 별도 운영 승인을 완료한 뒤에 운영 절차를 실행합니다.

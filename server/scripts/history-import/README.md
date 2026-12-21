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

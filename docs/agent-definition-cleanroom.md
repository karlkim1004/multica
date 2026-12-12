# NEX-3114 — 모듈 4 에이전트 정의 클린룸 명세

기준: `9630b134bfb93c83a15a3639215a69bb40ed336a`. 제품 코드 변경 없이 독립 구현의 계약과 회귀 시험을 정의한다.

## 정본 및 필드별 경로

| 필드 | CLI → API | 저장 정본 | 조회 및 실행 |
|---|---|---|---|
| name | --name → name (필수) | agent.name, workspace 내 이름 unique | AgentResponse.Name; claim Name |
| instructions | --instructions → instructions | agent.instructions TEXT NOT NULL DEFAULT '' (021) | AgentResponse.Instructions; claim Instructions |
| model | --model → model | agent.model nullable TEXT (050) | AgentResponse.Model, NULL은 빈 문자열; claim Model |
| skills | create에는 없음; skills add → POST /api/agents/{id}/skills/add | agent_skill(agent_id, skill_id), skill 및 지원 파일 (008) | GET agent.skills 요약(id/name/description), skills list; claim SkillRefs 또는 Skills + built-in |
| MCP | --mcp-config-file / stdin → mcp_config | agent.mcp_config nullable JSONB (046) | AgentResponse.McpConfig; 권한에 따른 redaction; claim McpConfig |

공통 코드 근거(기준 SHA):
- `server/cmd/multica/cmd_agent.go:387–490`: GET JSON 및 create body; 1078–1163 MCP 입력 검증.
- `server/internal/handler/agent.go:32–145,642–895`: 응답 매핑, 권한 검사, create 유효성 및 DB 매핑. 모델은 알려진 provider 불일치 거부(1014); 모델별 실행 지원까지 보장하지 않음.
- `server/pkg/db/queries/agent.sql:11–25`: SELECT 및 INSERT RETURNING. `skill.sql:80–108`: join 조회 및 멱등 add.
- `server/internal/handler/skill.go:2109–2255`: list, set(교체), add(추가), workspace 검사. `agent.go:1292–1312`: 요약 첨부.
- `server/internal/handler/daemon.go:1450–1482`, `server/internal/service/task.go:2051`: claim payload 및 workspace skill 로딩.
- `server/cmd/server/router.go:873–895`: HTTP 경로 등록.

## 독립 데이터 계약

정의는 workspace/runtime에 귀속된 name, instructions, model, skill ID 집합,
MCP 구성(별도 보안 저장소 참조 권장)으로 표현한다. runtime_id 필수,
description은 카탈로그용이며 instructions와 구별한다. 기본 visibility private,
max_concurrent_tasks 6, model 미지정은 runtime 기본값. 빈/미지정 MCP는 SQL NULL
(create의 null은 미설정), MCP 객체는 JSON 의미 동등성으로 비교한다.
ID는 서버 발급이며 기존 ID로 덮어쓰지 않는다.

안전 생성 순서: 권한/동일 workspace runtime/입력 확인 → agent create →
동일 workspace skill ID 확인 → additive bind → GET 비교. create와 bind는
원자적이지 않으므로 bind 실패 시 부분 생성으로 기록하고 재시도/정리를 별도
권한 아래 수행한다. 이름 충돌 409를 성공으로 간주하지 않는다. 읽기 전에는
workspace 및 private 접근권한을 확인한다.

조회 시 agent actor 또는 workspace 강제 redaction이면 MCP 구성 존재 시
mcp_config=null, mcp_config_redacted=true. 미설정 null과 다르다.
멤버는 owner/admin 또는 해당 agent 소유자만 구성 열람 가능.
WS broadcast도 MCP 마스킹. custom_env 평문은 일반 AgentResponse에 없다.
runtime_config.gateway.token은 마스크로 치환된다. 조회 응답 전체를
create/update 입력으로 재사용하지 않는다. 비밀을 로그/fixture/PR에 포함하지 않는다.
독립 구현은 구성 내용을 신뢰하지 않고 등록된 MCP만 허용하며 자동 실행하지 않는다.

## 미지원 및 후속

- 단일 create로 skills 바인딩 불가; cross-workspace skill ID 재매핑 필요.
- MCP raw JSON API에는 CLI의 객체 검증과 같은 구조 검증이 없음; 독립 구현은 객체만 허용.
- MCP redacted read는 값을 복원할 수 없음. 승인된 별도 비밀 주입 필요.
- model별 추론 수준/가용성, provider별 MCP 지원은 실행 단계에서 별도 검증 필요.
- built-in skills는 저장된 사용자 정의 binding과 구별한다. runtime 자격증명/세션은 이관 대상 아님.
- 조회 응답에 skill 본문은 포함되지 않으므로 export/import의 완전한 복원 계약은 후속 범위.
- 운영 배포, 운영 agent/runtime 수정, 실제 MCP 실행은 범위 밖.

## 독립 검증

추가 시험 `TestAgentDefinitionCreateGetRoundTrip`은 합성 name/instructions/model/MCP와
등록 skill ID를 실제 handler + SQL fixture에서 생성한 뒤 조회한다. MCP 구성은
빈 서버 목록(비밀/실행 없음)으로 검증한다. 생성 201, binding 200, 조회 200,
필드 동등, skill ID 일치, MCP redaction 표시 false가 기대 결과다.

Go 1.26.1과 **격리된 빈 테스트 PostgreSQL(pg17 + pgvector, 전체 마이그레이션 적용)** 환경에서:
```sh
cd server
# DATABASE_URL은 반드시 독립 테스트 DB로 지정한다. 운영 DB 금지.
test -n "$DATABASE_URL" || exit 1
go test ./internal/handler -run '^TestAgentDefinitionCreateGetRoundTrip$' -count=1 -v
go test ./cmd/multica -run 'Test(ParseMcpConfig|ResolveMcpConfig|AgentSkillsAddCallsAdditiveEndpoint|AgentCreateSendsThinkingLevel)$' -count=1 -v
```
첫 명령은 실제 `--- PASS: TestAgentDefinitionCreateGetRoundTrip`을 확인한다.
TestMain은 DB 불통 시 exit 0으로 건너뛸 수 있으므로 단순 종료코드 0은 PASS 근거가 아니다.

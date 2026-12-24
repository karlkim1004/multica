# 공개 주소 경로 기준표 (NEX-4407)

이 표는 [`RUNBOOK.md`](RUNBOOK.md)의 공개 경로 변경안과 함께 유지한다. 전환은 NEX-4333 실행기에서만 수행한다. 현재 Oracle 파일 해시가 검토한 값과 다르면 `public-domain-cutover.sh apply`는 중단한다.

| Host / 경로 | 전환 후 전달 | 완료 확인 |
|---|---|---|
| `aido.nexai.co.kr` `/api/aido/` | Mac `100.112.247.102:8000` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/v1/ai/` | Mac `100.112.247.102:8419` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/v1/auth/` | Mac `100.112.247.102:8000` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/calls/` | Mac `100.112.247.102:8000` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/location/place-name` | Mac `100.112.247.102:8419` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/health` | Mac `100.112.247.102:8419` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/aido/call-ingress/` | Mac `100.112.247.102:18001` | 기존 구체 경로 유지 |
| `aido.nexai.co.kr` `/api/dashboard/llm-limit-status` | 자체 서버 `nexai-server-1.tail96baca.ts.net:443` | 앱 호출 경로 응답 확인 |
| `aido.nexai.co.kr` `/api/upload-file` | 자체 서버 `nexai-server-1.tail96baca.ts.net:443` | 업로드 엔드포인트 응답 확인 |
| `aido.nexai.co.kr` 웹, `/_next/static/`, `/ws`, 기타 `/api` | 자체 서버 `nexai-server-1.tail96baca.ts.net:443` | 화면·정적 자원·웹소켓 응답 확인 |
| `multica.nexai.co.kr` `/` 및 화면 경로 | `https://nexai.co.kr/`로 302 | Location 확인 |
| `multica.nexai.co.kr` `/api`, `/api/*`, `/ws`, `/ws/*` | 410 | 각 경로 410 확인 |

`/api/aido/call-ingress/`는 `/api/aido/`보다 구체적인 기존 location이라 별도 upstream을 유지한다. 공개 upstream은 Tailscale이 없는 PC와 아이폰에서 접근할 수 있는 자체 서버의 Tailscale 주소로 설정한다.

## 실행 파일

맥에서 `./public-domain-cutover.sh check|apply|rollback`을 호출한다. `check`는 읽기 전용이다. `apply`와 `rollback`은 운영 변경 명령이며 본 이슈에서는 실행하지 않는다. `apply`는 현재 두 사이트 파일의 SHA-256이 각각 `ed8ce46ca883afa8376352041f0e927fa45966ffe5bd51d71680d0964e6ddd02` 및 `68f4cabcca33744492551e5021f8e589683d136f95246731b0779ec56445bab3`일 때만 진행한다.

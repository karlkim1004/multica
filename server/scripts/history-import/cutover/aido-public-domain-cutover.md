# 공개 주소 경로 기준표 (NEX-4407)

이 표는 [`RUNBOOK.md`](RUNBOOK.md)의 공개 경로 변경안과 함께 유지한다. 전환은 NEX-4333 실행기에서만 수행한다. 현재 Oracle 파일 해시가 검토한 값과 다르면 `public.sh apply`는 중단한다.

| Host / 경로 | 전환 후 전달 | 완료 확인 |
|---|---|---|
| `aido.nexai.co.kr` `/api/aido/` | Mac `100.112.247.102:8000` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/v1/ai/` | Mac `100.112.247.102:8419` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/v1/auth/` | Mac `100.112.247.102:8000` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/calls/` | Mac `100.112.247.102:8000` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/location/place-name` | Mac `100.112.247.102:8419` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/health` | Mac `100.112.247.102:8419` | Mac 앱 경로 확인 |
| `aido.nexai.co.kr` `/api/aido/call-ingress/` | Mac `100.112.247.102:18001` | 기존 구체 경로 유지 |
| `aido.nexai.co.kr` `/api/aido/app/download/`, `/api/aido/board/` | 차단 | 모두 404 |
| `aido.nexai.co.kr` `/_next/image` | 자체 서버 `nexai-server-1.tail96baca.ts.net:443`, `/images/` 및 `/_next/static/` 자원만 허용 | `/login` 404, 허용 자원 200 |
| `aido.nexai.co.kr` `/api/dashboard/llm-limit-status` | 자체 서버 `nexai-server-1.tail96baca.ts.net:443` | 비로그인 401, 허용된 소유자 200 |
| `aido.nexai.co.kr` `/api/upload-file` | 자체 서버 `nexai-server-1.tail96baca.ts.net:443` | 업로드 엔드포인트 응답 확인 |
| `aido.nexai.co.kr` 웹, `/_next/static/`, `/ws`, 기타 `/api` | 자체 서버 `nexai-server-1.tail96baca.ts.net:443` | 화면·정적 자원 확인, AIDO Origin WebSocket 101 및 다른 Origin 403 |
| `multica.nexai.co.kr` `/` 및 화면 경로 | `https://nexai.co.kr/`로 302 | Location 확인 |
| `multica.nexai.co.kr` `/api`, `/api/*`, `/ws`, `/ws/*` | 410 | 각 경로 410 확인 |

`/api/aido/call-ingress/`는 `/api/aido/`보다 구체적인 기존 location이라 별도 upstream을 유지한다. 공개 upstream은 Tailscale이 없는 PC와 아이폰에서 접근할 수 있는 자체 서버의 Tailscale 주소로 설정한다.

## 실행 파일

맥에서 `./public.sh check|apply|rollback`을 호출한다. `check`는 읽기 전용이다. `apply`와 `rollback`은 운영 변경 명령이며 본 이슈에서는 실행하지 않는다. `apply`는 현행 원본 두 사이트 파일의 SHA-256이 각각 `0a08b9d889bbfc075b79a8779fee25a3a23b27541b57ac2685f5a76c4db2f0c9` 및 `05f12f301d596f96d169d4f65fc7c34d5c92cad39cc0269743380be28deaaba1`일 때만 진행한다.

### 전환 뒤 확인 기준 (NEX-4379)

로그인 시도 제한(`/auth/google/start`, 주소별 분당 5회와 burst 5)과 보안 헤더 5개는 `aido.nexai.co.kr` 파일에 들어 있다. 따로 덧붙이지 않는다. 손으로 고치면 해시가 달라져 `rollback`이 멈춘다.

`apply`가 확인하는 것:

- **맥 앱 경로 6개:** 교체 직전 응답 코드와 같아야 한다. 정상일 때도 404나 303을 주는 경로가 있어 정해진 코드와 비교하지 않는다. 교체 전부터 5xx이던 경로는 경고만 한다.
- **새 화면:** `/`는 302로 `/nexai/issues`에 가고, `/nexai/issues`는 200이며 보안 헤더 5개가 있다.
- **로그인 주소:** `/auth/google/start`가 Google로 가고 돌아올 주소가 `https://aido.nexai.co.kr/auth/google/callback`이다. 화면 서버의 `--https-origin`이 `https://aido.nexai.co.kr`이 아니면 화면이 403을 주므로 여기서 멈춘다.
- **웹소켓:** `/ws?workspace_slug=nexai`가 101이다. 워크스페이스 없는 `/ws`는 400이 정상이다.
- **권한 제한:** APK 다운로드·보드 경로 및 로그인 화면을 이미지 optimizer에 요청한 경로는 404다. 공개 게이지는 비로그인 401, 허용된 소유자 200이어야 한다. AIDO Origin WebSocket은 101, 허용되지 않은 Origin은 403이다.

실패하면 5초 간격으로 세 번까지 다시 확인하고, 그래도 실패하면 원본으로 되돌린다.

리허설(운영에 닿지 않음, Docker 필요): `python3 rehearse_public.py --original <현행 두 파일 폴더> --workbench <nexai 저장소의 platform/nexai-workbench>`

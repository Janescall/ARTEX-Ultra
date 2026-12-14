# 04 — API Spec(Phase 1 적용 완료)

통일 접두사 `/api/v1/security`, 모두 기존 JWT 인증(`server.requireAuth`)을 거친다. 쓰기 작업의 actor 는 `X-Artex-Actor` 헤더에서 가져오며 기본값은 `admin`.

| 메서드 | 경로 | 설명 |
|---|---|---|
| GET | `/sources` | 인텔리전스 소스 목록 |
| POST | `/sources` | 인텔리전스 소스 등록(이름 충돌 시 409) |
| POST | `/sources/{id}/enabled` | 활성화/비활성화 |
| POST | `/sources/{id}/sync` | 조작자가 제공한 문서 묶음으로 동기화 실행 1회 시작 |
| GET | `/sources/{id}/sync-runs` | 동기화 실행 이력 |
| POST | `/rules/import` | Sigma 문서 한 건을 격리 구역으로 가져오기 |
| GET | `/imports?status=` | 격리 구역 목록(`pending`/`promoted`/`rejected`) |
| POST | `/imports/{id}/promote` | 규칙 버전으로 승격(재검증, 1회성) |
| POST | `/imports/{id}/reject` | 거부(사유 필수) |
| GET | `/rules?status=` | 규칙 목록 |
| GET | `/rules/{id}` | 규칙 상세 + 버전 목록 |
| GET | `/rules/{id}/versions/{version}` | 단일 버전 본문 |
| POST | `/rules/{id}/transition` | 상태 전이(부적법 전이 시 409) |
| POST | `/rules/{id}/rollback` | 지정 버전으로 롤백(새 버전 추가) |
| GET | `/indicators?type=` | IOC 목록 |
| POST | `/indicators/import` | IOC 일괄 가져오기/갱신 |
| POST | `/stix/import` | STIX 2.1 bundle 가져오기(객체 단위 격리 + IOC 정규화) |
| GET | `/stix/objects?status=` | STIX 객체 격리 구역(`accepted`/`rejected`) |
| GET | `/releases/{id}/package` | 서명된 배포 묶음, 노드가 서명 검증 후 로드 |
| POST | `/validation/runs/{id}/import` | CSV / JSONL / Syslog 내보내기 가져오기(행별 거부 사유 반환) |
| POST | `/validation/runs/{id}/cancel` | 실행 중단(사유 필수, 중복 중단 시 409) |

## 오류 의미

| 상태 코드 | 상황 |
|---|---|
| 400 | 요청 본문 부적합, 알 수 없는 열거 값, 내용 크기 초과, IOC 정규화 실패 |
| 404 | 소스 / 가져오기 / 규칙 / 버전이 존재하지 않음 |
| 409 | 소스 이름 중복, 부적법 상태 전이, 중복 승격 |
| 500 | 데이터베이스 장애(오류를 삼키지 않고 그대로 반환) |

## 보안 제약

- Sigma 문서 크기 상한 `security/intel.MaxSigmaBytes`(256 KiB), handler 와 파서 두 계층에서 검증.
- STIX bundle 상한 `security/intel.MaxStixBytes`(2 MiB) / 객체 5000개. 객체 단위 실패는 해당 객체만 격리하고
  거부 사유를 보존하며, 묶음 전체를 버리지 않는다.
- 격리 구역 목록은 본문을 돌려주지 않으며, 상세 경로에서만 내용을 읽는다.
- "active 로 직접 쓰는" 진입점은 어디에도 없다: `active` 는 `validated → approved → active` 를 거쳐야만 된다.

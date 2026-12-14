# 03 — Data Model(Phase 1 적용 완료)

- 버전: Phase 1, 2026-12-06
- 위치: `db/schema.sql` 제 N 장(`N. Security Intelligence Hub (C01)`)
- 원칙: 모든 `sec_` 테이블은 `tenant_id` 를 갖는다(1차는 `default` 고정, ADR-0005 참조). 외부에서 가져온 콘텐츠는 먼저 격리 구역에 들어간다. 규칙 본문은 불변 버전 행으로만 저장한다.

## 1. sec_sources — 인텔리전스 소스 등록

| 필드 | 타입 | 설명 |
|---|---|---|
| `id` | BIGSERIAL | 기본 키 |
| `tenant_id` | TEXT | 기본값 `default` |
| `name` | TEXT | 테넌트별 유일(`UNIQUE (tenant_id, name)`) |
| `source_type` | TEXT | `git` / `http` / `file` / `manual`, CHECK 제약 |
| `source_uri` | TEXT | 절대 URL(DB 계층은 검증하지 않고 Go 계층이 검증) |
| `license` / `license_url` | TEXT | 라이선스 식별자와 링크 |
| `trust_level` | TEXT | `unverified` / `community` / `verified` / `internal` |
| `enabled` | BOOLEAN | 비활성화해도 이력 보존 |
| `notes` | TEXT | 비고 |
| `created_at` / `updated_at` | TIMESTAMPTZ | `updated_at` 은 `set_updated_at()` 트리거가 관리 |

## 2. sec_source_sync_runs — 동기화 감사

`status ∈ running | succeeded | failed | partial`. `finished_at` 은 `FinishSourceSyncRun` 전까지 NULL 로 남으므로, 크래시한 실행은 성공으로 위장되지 않고 계속 `running` 으로 표시된다. `imported` / `rejected` 건수와 첫 번째 오류를 기록한다.

## 3. sec_rule_imports — 격리 구역

외부 문서의 유일한 진입점.

| 필드 | 설명 |
|---|---|
| `status` | `pending`(검토 대기) / `promoted`(규칙에 병합됨) / `rejected`(부적합 또는 사람이 거부) |
| `content` | 원본 문서(상세 조회에서만 반환, 목록에는 포함하지 않음) |
| `content_hash` | SHA-256. `uq_sec_imports_pending_hash` 가 같은 문서의 중복 대기열 진입을 막는다 |
| `reject_reason` | 파싱 오류 또는 사람의 거부 사유 |
| `created_by` / `reviewed_by` / `reviewed_at` | 조작자와 시간 |

## 4. sec_detection_rules — 규칙 주 테이블

| 필드 | 설명 |
|---|---|
| `external_id` | 규칙 자체 ID. `UNIQUE (tenant_id, format, external_id)` |
| `status` | `draft` / `quarantined` / `validated` / `approved` / `active` / `disabled` / `revoked` |
| `confidence` | 0–1, 분석가 신뢰도 |
| `current_version` | `sec_rule_versions.version` 을 가리킴 |
| `tags` / `logsource` | JSONB |
| `license` | 출처에서 복사해 감사하기 쉽게 함 |
| `approved_by` / `approved_at` | 승인 흔적 |

## 5. sec_rule_versions — 불변 버전

`UNIQUE (rule_id, version)`. 롤백은 이력을 고쳐 쓰는 대신 새 버전을 **추가**하므로, 롤백 자체도 감사할 수 있다. 내용 해시가 같은 재가져오기는 새 버전을 만들지 않는다.

## 6. sec_threat_indicators — IOC

`UNIQUE (tenant_id, type, value_hash)`. 중복 제거는 평문이 아니라 정규화된 값의 해시를 기준으로 한다. `type ∈ ipv4 | ipv6 | domain | url | file_hash`(Go 계층 열거형 검증). `valid_until` 이 지나면 목록 API 가 파생 상태 `expired` 를 돌려준다.

## 7. 상태 기계(Go 계층에서 강제, `db/security_intel.go`)

```
draft       → validated | quarantined | revoked
quarantined → draft | revoked
validated   → approved | quarantined | revoked
approved    → active | revoked
active      → disabled | revoked
disabled    → active | revoked
revoked     → (종료 상태)
```

새 내용이 기존 규칙에 들어올 때(버전 +1), 규칙이 이전에 `active`/`approved`/`disabled`/`revoked` 였다면 상태가 `validated` 로 내려가고 승인자가 지워진다 — "가져오기≠활성화, 내용 변경은 재승인 필요"를 충족한다.

## 8. 이전과 호환

- 모든 DDL 은 `CREATE TABLE IF NOT EXISTS` / `ADD COLUMN IF NOT EXISTS` 로, 기존 멱등 이전 스타일과 같으며 업그레이드 경로는 순수 증분이다.
- 기존 업무 테이블을 가리키는 외래 키가 없으므로(`source_id` 제외) 기존 작업/취약점 데이터에 영향을 주지 않는다.

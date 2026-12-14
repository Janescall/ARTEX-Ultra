# 01 — Architecture Decision Records(아키텍처 결정 기록)

- Phase 0 산출물, 2026-12-06. 각 ADR 은 상태 / 배경 / 결정 / 대안 / 결과를 담는다.
- 이 파일은 Phase 0 단계에서 확정할 수 있는 결정만 기록한다. 나머지는 "후보안" 형태로 나열해 Phase 1+ 검토를 기다린다.

---

## ADR-0001: 보안 기능은 프로세스 내 모듈로 시작하고, API 는 독립 Security Service 형태를 예약한다

- 상태: **제안(승인 대기)**
- 배경: 과업 지시서 §2.1 은 "로컬 핵심 보안 모듈 + 독립 Security Service" 혼합 아키텍처를 선택했다. 현황은 단일 Go 모놀리스 + 단일 PG 이며, 큐/객체 저장소도 다중 노드도 없다.
- 결정: Phase 1–3 의 보안 모듈(인텔리전스, 정책 결정, 감사)은 **같은 Go 프로세스 안의 독립 package**(최상위 패키지 `security/` 제안)로 두고 내부 인터페이스로 호출한다. HTTP 계층은 통일된 접두사 `/api/v1/security` 아래에 두며, handler 는 그 테이블에 직접 접근하지 않고 `security/` 가 노출한 인터페이스에만 의존한다. 테이블 구조는 독립적이다(tasks/findings 참조를 제외하면 새 테이블과 기존 테이블 사이에 FK 를 걸지 않는다).
- 대안: (a) 즉시 독립 서비스로 분리 — 기각: 현재 단일 관리자·단일 노드이며, 서비스 분리는 배포/운영 비용만 늘리고 소비자가 없다. (b) `server/`/`db/` 에 그대로 넣기 — 기각: 향후 분리와 충돌하고 경계가 썩을 위험이 크다.
- 결과: 분리 비용은 없어지는 것이 아니라 미뤄진다. 인터페이스 규율(handler 는 테이블을 건드리지 않음)은 code review 로 지켜야 한다. 단일 장애 도메인은 그대로다.

## ADR-0002: 보안 메타데이터 주 DB 로 PostgreSQL 을 계속 쓴다

- 상태: **제안(승인 대기)**
- 배경: 과업 지시서 §4 는 "기존 기술 스택에 따라 결정"을 허용한다. 현황에서 PG 가 이미 주 DB 이고, 성숙한 이전 방식이 있다(schema.sql 순차 실행 + `IF NOT EXISTS`/`ADD COLUMN IF NOT EXISTS` 멱등 업그레이드, `db/db.go`).
- 결정: C01–C06 의 메타데이터 테이블은 모두 같은 PG DB 에 독립 schema 접두사(테이블 이름 접두사 `sec_` 제안)로 만들고, 기존 멱등 이전 스타일을 따른다.
- 대안: (a) 독립 DB — 기각: 단일 노드 배포에서 운영만 늘어난다. 테넌트 격리는 물리적 DB 분리가 아니라 `tenant_id` 열 + 행 수준 제약으로 한다(ADR-0005 참조). (b) SQLite — 기각: 기존 PG 배포 형태와 충돌한다.
- 결과: 이전 스크립트는 `db/schema.sql` 같은 파일 끝의 새 절에 넣는다. 업그레이드 경로는 기존 버전과 호환된다(순수 증분).

## ADR-0003: 유인 방지/정책 결정은 guard + intercept 연결 지점을 재사용하고 새 실행 훅을 만들지 않는다

- 상태: **제안(승인 대기)**
- 배경: 과업 지시서 §2.4 는 유인 방지 판단을 "도구 호출 전 Policy Decision 흐름에 연결"할 것을 요구한다. 현황에서 모든 도구 호출은 이미 norma `hook.PreToolUse`(`guard/guard.go:57`) → `intercept.Match`(`intercept/intercept.go:531`)로 수렴하고, ask 승인 원시 기능도 있다.
- 결정: 새 "위험 평가 Decision 출처"를 기존 차단 체인에 끼워 넣는다(규칙 판정 뒤, LLM judge 앞 또는 그 대체로). 과업 지시서 §2.4.2 의 위험 결론 구조를 산출하고, 처리 동작은 기존 allow/deny/ask + 새 quarantine(작업 수준 일시 정지)에 매핑한다. 두 번째 훅 세트는 만들지 않는다.
- 대안: (a) norma SDK 계층에 독립 hook 을 하나 더 등록 — 기각: 두 판정이 공존하면 우선순위와 감사가 갈라진다. (b) norma 소스 수정 — 기각: 상류 접근 불가(ADR-0006 참조).
- 결과: risk 결론을 영속화해야 한다(새 테이블 `sec_policy_decisions`). 기존 차단 규칙의 의미는 바뀌지 않으며 하위 호환된다.

## ADR-0004: 샌드박스 실행은 "어댑터 계층 + 단계적 적용"으로 하고, 1차에는 강한 격리를 구현하지 않는다

- 상태: **제안(승인 대기)**
- 배경: 과업 지시서 C02 는 신뢰할 수 없는 코드를 샌드박스에서 실행할 것을 요구한다. 현황은 Bash 가 호스트에서 그대로 실행된다(`agent/worker.go:453`). 강한 격리(작업별 컨테이너/gVisor/Firecracker)는 배포 형태 수준의 변경이라 Phase 0 에서 바로 확정할 수 없다.
- 결정: `Executor` 인터페이스(execute in workdir with env allowlist)를 정의하고, 현재 구현은 현황(host executor)을 유지한다. 동시에 비용이 들지 않는 강화 두 가지를 한다: (1) worker Bash 환경 변수 화이트리스트화 — `ANTHROPIC_API_KEY`/`OPENAI_API_KEY`/`ARTEX_PG_DSN` 등 민감 변수를 걷어낸 뒤 프록시 변수를 주입한다. (2) workDir 를 작업별 독립 하위 디렉터리로 한다. 강한 격리 구현(docker executor)은 Phase 2+ 의 플러그인형 백엔드로 둔다.
- 대안: (a) 즉시 작업별 컨테이너 도입 — 기각: 변경 범위가 Dockerfile, dev 흐름, 도구 가용성 매트릭스까지 걸쳐 한 Phase 를 넘는다. (b) 아무것도 하지 않음 — 기각: 자격 증명 유출이 현재 가장 큰 현실 위험이다(대상 콘텐츠가 `env`/`cat ~/.ssh` 를 유도하기만 하면 외부로 샌다).
- 결과: env 화이트리스트가 암묵적 환경 변수에 의존하는 사용자 워크플로를 깨뜨릴 수 있으므로 설정 스위치와 이전 안내가 필요하다.

## ADR-0005: 테넌트 모델은 tenant_id 열로 예약하고, 1차는 단일 테넌트

- 상태: **제안(승인 대기)**
- 배경: 과업 지시서 §4.2 는 테넌트 격리를 요구한다. 현황에는 테넌트 개념이 없고, 전면 개조는 침습적이다.
- 결정: 새로 만드는 `sec_` 테이블은 모두 `tenant_id`(기본값 `'default'`)를 갖고, tenant_id 를 포함한 복합 유일 제약을 둔다. 쿼리 계층은 tenant 필터 인자를 강제한다. 기존 업무 테이블(tasks/findings 등)에는 이번에 열을 추가하지 않는다.
- 대안: (a) 모든 테이블에 즉시 tenant_id 추가 — 기각: 침습적이고 소비자가 없다. (b) 전혀 예약하지 않음 — 기각: 나중에 열을 보충하는 비용이 크다.
- 결과: 단일 테넌트 의미가 명시적으로 코드화되며, 향후 멀티 테넌트는 기본값 제약만 풀면 된다.

## ADR-0006: norma SDK 는 vendor + 최소 패치 전략을 취한다

- 상태: **제안(승인 대기)**
- 배경: `github.com/Autumn-27/norma v0.4.4` 상류 저장소에 접근할 수 없다(README 자술, 2026-10 확인). 보안 진화에는 hook/permission 계층 의미의 확정성이 반드시 필요하다.
- 결정: norma v0.4.4 를 저장소에 vendor 하고(`vendor/` 또는 `third_party/norma`), 패치는 독립 commit 으로 관리하며 패치 목록을 기록한다. 중기적으로 자체 org 로 fork 하는 것을 평가한다.
- 대안: (a) module proxy 에 계속 의존 — 위험: proxy 가 통제 밖에서 내려가면 빌드할 수 없고, 보안 패치를 상류에 제출할 곳도 없다. (b) SDK 를 자체 개발로 다시 작성 — 기각: Phase 0 은 핵심 엔진 재작성을 명시적으로 금지한다.
- 결과: vendor 는 AGPL 호환성 확인 사항을 가져온다(norma 라이선스 미상, **확인 필요** — §외부 의존성 라이선스 목록 참조).

## ADR-0007: 감사 이벤트는 통합 sec_security_events 테이블을 쓰고, 과거 데이터는 이전하지 않는다

- 상태: **제안(승인 대기)**
- 배경: 과업 지시서 C03 은 통합 이벤트 Schema 와 trace 연결을 요구한다. 현황에서 이벤트는 여러 테이블에 흩어져 있다.
- 결정: 통합 이벤트 테이블(trace_id/span_id/event_type/severity/payload_redacted/integrity_hash 체인)을 새로 만들고, 새 계측은 모두 새 테이블에 쓴다. 기존 테이블(activity 등)은 원래 용도를 유지하며 과거 데이터는 백필하지 않는다.
- 대안: (a) 과거 데이터 백필 — 기각: 비용은 크고 이득은 작다. 옛 데이터는 읽기 전용으로 보존하면 된다. (b) OTel collector 직접 사용 — 기각: 기존 OTel 인프라가 없으므로, 1차에는 테이블 내 JSONB 에 OTel 의미의 필드 명명만 유지하면 된다.
- 결과: 쿼리 계층에서 "신구 두 출처"의 타임라인 병합을 하거나, 타임라인을 활성화일부터 세는 것을 받아들여야 한다.

## ADR-0008: 트래픽 기록에 마스킹 설정을 추가하고 기본값은 현황(평문)을 유지하며, Phase 3 에서 기본값을 바꾼다

- 상태: **제안(승인 대기)**
- 배경: 과업 지시서는 민감 필드 마스킹을 요구한다. 현황의 `traffic/` 평문 전량 기록은 침투 포렌식 특성이라, 바로 바꾸면 기존 사용자 기대를 깨뜨린다.
- 결정: `traffic.redact_headers` 설정을 추가한다(기본 꺼짐 = 현황). 켜면 Authorization/Cookie 등 헤더를 해시화한다. 기본값 전환은 Phase 3 에서 감사 체계와 함께 배포하고 이전 안내를 붙인다.
- 대안: 즉시 기본 마스킹 — 기각: 포렌식 무결성 약속을 깬다(README 가 full capture 를 명시).
- 결과: 기본 꺼짐 기간에는 "자격 증명이 일반 로그에 들어가지 않는다"는 인수 조건이 새로 추가된 sec_security_events 에만 적용된다.

---

## 후보안 등록(Phase 1+ 결정)

| 주제 | 후보 | 기울기 | 결정 시점 |
|---|---|---|---|
| Sigma 파싱 | 자체 YAML 부분집합 파싱 vs github.com/br0-space/sigma 등 서드파티 라이브러리 도입 | 우선 최소 부분집합(title/id/status/logsource/detection)을 자체 개발해 무거운 의존성을 피한다 | Phase 1 |
| STIX 2.1 | 자체 JSON 구조 vs TAXII 클라이언트 라이브러리 도입 | 최소 객체 가져오기(indicator/observed-data)를 자체 개발, TAXII 는 Phase 6 으로 | Phase 1 |
| 서명 방식 | ed25519 정적 공개 키 내장 vs Sigstore/cosign | ed25519 + 내장 공개 키(selfupdate 의 검증 방식과 일치) | Phase 5 |
| 큐 | PG SKIP LOCKED vs NATS/Redis 도입 | PG SKIP LOCKED(단일 노드, 새 의존성 없음) | Phase 4 |
| 객체 저장소 | 로컬 파일 트리(traffic/ 방식 계승) | 로컬 파일 트리 + content_hash 인덱스 | Phase 1 |
| 프런트엔드 | Next.js + 다섯 언어 messages 계승 | Security 영역 페이지를 새로 추가하고 기존 i18n 재사용 | Phase 1 |

---

## 외부 의존성 라이선스 목록(확인 필요 항목)

| 의존성 | 라이선스 | 상태 |
|---|---|---|
| 이 저장소 artex-global | AGPL-3.0 | 확인됨(`LICENSE`) |
| norma v0.4.4 | **미상** | 확인 필요(module cache 안의 `LICENSE` 파일로 확인 가능) |
| ArtexPot(과업 지시서가 지목한 연구 출처) | 미확인 | Phase 1 선행 작업, 메타데이터만 확인하고 내용은 복제하지 않음 |
| beelzebub | 미확인 | 위와 같음 |
| agentic-attack-detections | 미확인 | 위와 같음 |
| go.mod 전체 직접 의존성 | 개별 감사 안 됨 | Phase 1 에서 `go-licenses` 로 보고서 작성 |

---

## Phase 1 최소 인도 범위(과업 지시서 §14 제9항 대응)

**목표**: C01 인텔리전스 센터 MVP 의 수직 슬라이스 — "소스 등록 → Sigma 격리 가져오기 → 정규화 → 버전 → 승인 → 활성화", 그리고 외부 저장소 라이선스 확인 보고서.

**파일 변경 계획(추정)**:

- `security/intel/` 추가: source registry, import quarantine, Sigma 파싱 검증, 정규화/중복 제거, 버전과 상태 기계.
- `db/schema.sql` 절 추가: `sec_sources`, `sec_source_sync_runs`, `sec_detection_rules`, `sec_rule_versions`, `sec_threat_indicators`(모두 tenant_id 포함, ADR-0005).
- `server/security_intel.go` 추가: `/api/v1/security/sources|rules|rules/{id}/approve` 등 handler(`security/intel` 인터페이스만 호출).
- `web/src/app/...security/` 최소 페이지 추가: 소스 목록 + 규칙 목록 + 승인 버튼(다섯 언어 문구).
- 테스트: `security/intel/` 단위 테스트(파싱/중복 제거/상태 전이/승인) + API 통합 테스트(기존 `server/*_test.go` 방식 계승).
- 문서: `docs/security-evolution/03-data-model.md`, `04-api-spec.md`, `phases/phase-1-intelligence-hub.md`.

**인수 테스트**:
1. Sigma 파일 가져오기 → 격리 구역 → 검증 통과 → 버전 v1 → 승인 → active. 같은 내용을 다시 가져오면 새 버전이 생기지 않는다(해시 중복 제거).
2. 규격에 맞지 않는 콘텐츠는 격리 구역에 남고 정식 저장소에 영향을 주지 않는다.
3. 규칙을 비활성화할 수 있고, 이전 버전으로 롤백할 수 있다.
4. 모든 기록에서 source/license/version/승인자/시간을 추적할 수 있다.
5. 라이선스 확인 보고서가 과업 지시서가 지목한 외부 저장소 세 곳 + norma 를 포괄한다.

**명시적으로 하지 않음(Phase 1)**: STIX 가져오기, IOC 고급 연관, TAXII/MISP, 런타임 규칙 소비(C02 연동은 Phase 2 소관), 멀티 테넌트 개방.

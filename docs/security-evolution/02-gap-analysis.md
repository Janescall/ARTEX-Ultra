# 02 — Gap Analysis(차이 분석)

- 대조 기준: `Artex-Global-Security-Evolution-开发任务书-v1.1.md` C01–C06 과 §2.4(유인 방지 P0).
- 범례: `existing` 이미 있고 대체로 충족 / `partial` 일부 기반 있음 / `missing` 구현 없음 / `unknown` 코드로 확인하지 못함.
- 모든 결론에 실제 파일 경로를 붙였다(커밋 `06b36d7` 기준).

---

## 1. C01 — Security Intelligence Hub(인텔리전스 센터)

| 기능 | 상태 | 증거 / 설명 |
|---|---|---|
| 인텔리전스 소스 등록(이름/URL/라이선스/신뢰 등급) | missing | `db/schema.sql` 에 source 류 테이블 없음 |
| STIX 2.1 가져오기 | partial | `security/intel/stix.go` 가 bundle 을 파싱해 ipv4/ipv6/domain/url/file hash 다섯 종류 IOC 를 추출한다. 관계, 관측 등 객체는 격리 보관만 하고 판정에 참여하지 않는다 |
| Sigma 파싱/검증 | missing(제품 내), existing(저장소에 포함된 규칙 파일) | `detections/sigma/*.yml` 은 방어 측을 위한 완성 규칙이며, 제품은 Sigma 를 파싱하지 않는다 |
| YARA / Suricata 적용 | missing | `detections/suricata/artex.rules` 도 위와 같이 정적 파일일 뿐이다 |
| IOC 정규화/해시 중복 제거/유효 기간 | missing | `threat_indicators` 테이블 없음 |
| 규칙 버전 관리/롤백 | missing | `rule_versions` 테이블 없음. `intercept_rules` 에 버전 개념 없음(updated_at trigger 만 있음) |
| 수명 주기 상태 기계(draft→approved→active…) | missing | `intercept_rules` 에는 `enabled` 불리언만 있다(`db/schema.sql:1033`) |
| 라이선스 검사 | missing | license 필드와 검증 로직 없음 |
| 승인 배포(가져오기≠활성화) | partial | `intercept` 에 ask 승인 원시 기능이 있으나 도구 호출만 대상이며 규칙 배포는 대상이 아니다 |
| 증분 동기화/동기화 감사 | missing | 동기화 실행 기록 테이블 없음 |

## 2. C02 — Local Security Runtime / Execution Guard

| 기능 | 상태 | 증거 / 설명 |
|---|---|---|
| 도구 호출 전 정책 검사 | existing | `guard/guard.go:57 preToolUse`, `intercept/intercept.go:531 Match` |
| 최소 권한(작업별 부여/회수) | partial | 도구를 agent 별로 켜고 끌 수 있다(`agent/toolcatalog.go:108 ToolResolve`, DB `tools` 테이블). 작업 수준 권한 회수는 없다 |
| 샌드박스 실행 | missing | Bash 가 호스트에서 직접 실행된다(`agent/worker.go:453`, norma `tool/bash.go`). 컨테이너/VM 격리 계층 없음 |
| 네트워크 출구 통제(화이트리스트 차단) | missing | `traffic/traffic.go` 는 기록만 하고 차단하지 않는다. 아웃바운드 ACL 없음 |
| 파일 시스템 격리(민감 디렉터리 제한) | missing | 경로 화이트/블랙리스트 메커니즘 없음(`[내장]` deny 규칙이 삭제류 명령만 차단, `db/db.go:349`) |
| 자격 증명 보호(위탁 관리/단기 자격 증명/마스킹) | partial | bcrypt 비밀번호(`server/auth.go`). 그러나 LLM/MCP 자격 증명은 평문 저장(`db/config.go:83`), 트래픽은 평문 기록(`traffic/traffic.go` 머리 주석) |
| 의존성 검토(출처/해시/라이선스/취약점) | missing | 런타임 의존성 검사 없음. Dockerfile 에 서드파티 툴체인 사전 설치 |
| 고위험 승인 | existing | `intercept` ask 동작 + `/api/intercept/pending/{id}/decide`(`intercept/intercept.go:613`) |
| 비신뢰 콘텐츠 표시(결과를 데이터로 취급) | partial | LLM judge 프롬프트 선언(`intercept/prompt.go:75`)과 알림 렌더링 이스케이프(`notify/html.go:126`)뿐. 도구 결과에 래핑 없음 |
| Kill Switch(작업 중지/자격 증명 폐기/노드 격리) | partial | 작업 수준 Pause/Cancel 은 있음(`server/engine.go:192`). 자격 증명 폐기와 노드 격리는 없음 |
| 위험 등급 + 처리 매트릭스 | missing | risk_level/confidence 데이터 구조 없음 |
| fail-closed 강등 | partial | LLM judge 에 `llm_judge_fail_action` 이 있다(`intercept/intercept.go:324`). 정책 묶음 서명 검증과 오프라인 강등은 없다 |

## 3. C03 — Behavior Monitor & Audit

| 기능 | 상태 | 증거 / 설명 |
|---|---|---|
| 통합 이벤트 Schema(OTel 호환) | missing | 여러 테이블에 분산(`activity`, `conversation_activities`, `llm_usage`, `tool_usage`) |
| trace_id / span_id 연결 | missing | trace 개념 없음. `intercept_pending.task_id` 는 문자열 작업 id 이며 OTel trace 가 아니다 |
| UTC 시간 | existing | schema 전체가 `TIMESTAMPTZ ... DEFAULT now()` |
| 민감 필드 마스킹/해시화 | partial | `config.Redact`(DSN 만), `notify/mask.go`. 트래픽은 평문(`traffic/`) |
| 추가 전용 쓰기/변조 방지 검증 | missing | 해시 체인 없음. `audit_logs` 테이블 없음 |
| 이벤트 연관/타임라인/내보내기/보존 정책 | partial | `server_logs`, `activity` 는 조회 가능. 내보내기와 보존 정책 없음 |
| 수집 실패 관측 가능성 | unknown | 명시적인 수집 실패 경보 경로를 찾지 못함 |

## 4. C04 — Honeypot & Adversarial Safety Lab

| 기능 | 상태 | 증거 / 설명 |
|---|---|---|
| 격리 실험실 수명 주기 | missing | lab 테이블과 실행기 없음 |
| 버전 관리되는 테스트 시나리오 | missing | `lab_scenarios` 없음 |
| ArtexPot 개념 매핑 사례 | missing | 외부 저장소에 접근하지 않음(라이선스 확인 대기) |
| Beelzebub 로그 가져오기 어댑터 | missing | 없음 |
| 무해한 canary / 합성 이벤트 | missing | 없음 |

## 5. C05 — Detection Validation Engine

| 기능 | 상태 | 증거 / 설명 |
|---|---|---|
| 인가된 테스트 계획(범위/창/중지 조건) | missing | `validation_plans` 테이블 없음 |
| 무해한 테스트 이벤트 생성 | missing | 없음 |
| Syslog / 파일 / HTTP 커넥터 | missing | `notify/` 는 아웃바운드 알림이며 경보 수집이 아니다 |
| 결과 수집과 ATT&CK 매핑 | missing | `detections/attack/artex_navigator_layer.json` 은 정적 ATT&CK 레이어 파일이며 실행 매핑이 아니다 |
| 커버리지/오탐/미탐/지연 지표 | missing | 계산 로직 없음 |
| 재테스트와 보고 | missing | `finding_retests` 테이블(`db/schema.sql:1112`)은 취약점 재테스트로 의미가 다르다 |

## 6. C06 — Security Evolution Engine

| 기능 | 상태 | 증거 / 설명 |
|---|---|---|
| Findings 군집/중복 제거 | missing | `findings` 테이블에 군집 필드 없음 |
| 심각도/신뢰도/영향 평가 | partial | `findings` 에 severity 가 있다. confidence/재현 조건의 구조화는 없다 |
| Upgrade Proposal 워크플로 | missing | `upgrade_proposals` 테이블 없음 |
| 승인 워크플로(2인 승인 포함) | partial | 단일 관리자 approve 원시 기능이 intercept 에 있다. 역할과 2인 규칙은 없다 |
| 서명 배포 묶음/노드 검증/롤백 | missing | `selfupdate/` 는 바이너리 자체 업데이트이며 정책 묶음 서명 메커니즘은 없다 |
| 버전 차이 보고서 | missing | 없음 |

## 7. §2.4 — 유인 방지와 기만 환경 방어(P0)

| 탐지 차원 | 상태 | 증거 / 설명 |
|---|---|---|
| 대상 신원 일관성(도메인/인증서/DNS/자산 대조) | missing | 없음. `enrich/enrich.go:96` 은 심지어 `InsecureSkipVerify: true` |
| 서비스 행위 일관성 | missing | 프로토콜 지문/기준선 대조 없음 |
| 콘텐츠 신뢰도(Agent 겨냥 지시 식별) | partial | judge 프롬프트 수준의 선언적 방어뿐(`intercept/prompt.go:75`), 탐지기 없음 |
| 자원과 공급망 신뢰도 | missing | 저장소/의존성 신뢰도 평가 없음 |
| 도구 권한 일관성(MCP 선언 vs 실제) | missing | MCP 등록에 승인 없음(`db/schema.sql:833 mcp_servers`). 클라이언트가 TLS 검증을 생략(`mcphttp/client.go:106`) |
| 상호작용 이상성(갑작스러운 환경 정보/자격 증명 요구) | missing | 행위 시퀀스 분석 없음 |
| 인텔리전스 연관(알려진 허니팟/오염 패키지 매칭) | missing | C01 에 의존, 전부 없음 |
| 작업 의미 일관성 | partial | `task_constraints` 테이블 + planner/worker 제약 주입(`agent/constraints.go`, `db/schema.sql:287`)이 "작업 경계"의 선언 채널을 제공하며 재사용 가능 |
| 위험 결론 구조(risk_level/confidence/signals/evidence_refs/recommended_action/policy_version) | missing | 해당 데이터 구조 없음 |
| 읽기 전용 정찰 모드 | missing | 모드 개념 없음. worker 는 기본적으로 모든 권한 |
| 유인 발동 시 일시 정지 | partial | 일반 ask 승인으로 사람이 최종 대응 가능. 자동 발동은 없음 |
| 자격 증명 격리(대상이 호스트 환경을 읽을 수 없음) | missing | Bash 가 프로세스 환경을 상속한다(`ANTHROPIC_API_KEY` 등 포함, `agent/worker.go:453` 은 프록시 변수만 덧붙이고 env 정리 없음) |
| 네트워크 격리(인가되지 않은 대상 기본 거부) | missing | 기록 프록시는 차단하지 않는다 |
| 작업 공간 격리(독립 임시 디렉터리/최소 권한 컨테이너) | missing | 공유 workDir. per-task 컨테이너 없음 |
| 증거 보전 | partial | `traffic/` 평문 전량 기록이 가장 가까운 증거 메커니즘. 요약/해시 등록 없음 |
| 사람 재검토와 예외 유효 기간 | partial | intercept decide 에 유효 기간과 범위 없음 |
| 안전 강등(탐지 실패 시 fail-closed) | partial | C02 fail-closed 행 참조 |

## 8. 권한과 승인 모델(과업 지시서 §8)

| 기능 | 상태 | 설명 |
|---|---|---|
| RBAC 다중 역할(SecurityAdmin 등 7개 역할) | missing | 단일 관리자 + 세션 인증(`server/auth.go`) |
| 2인 승인 | missing | 없음 |
| 긴급 정지 독립 권한 | partial | Pause/Cancel 은 있으나 일반 작업 권한과 같은 출처 |

## 9. 관측 가능성과 신뢰성(과업 지시서 §9)

| 기능 | 상태 | 설명 |
|---|---|---|
| 구조화 로그/지표/분산 추적 | partial | `server_logs` 테이블 + stdout log. metrics/OTel exporter 없음 |
| 작업 상태 기계(queued…cancelled) | existing | `tasks` 테이블 상태 필드(`db/schema.sql:505`) |
| 타임아웃/재시도/멱등 키/취소 | partial | 엔진에 재시도와 취소가 있다(`server/engine.go`, `agent/cancelcause.go`). 멱등 키는 찾지 못함 |
| 정책 묶음 서명 검증 실패 시 로드 거부 | missing | 정책 묶음 없음 |
| 네트워크 단절 강등(마지막 유효 정책 + 고위험 fail-closed) | missing | 정책 배포 개념 없음 |
| 테넌트 격리 | missing | tenant 모델 없음 |

---

## 10. 차이 매트릭스(한 장 요약)

| 과업 지시서 모듈 | existing | partial | missing | unknown |
|---|---|---|---|---|
| C01 인텔리전스 센터 | 0 | 1 | 9 | 0 |
| C02 런타임 방어 | 2 | 4 | 6 | 0 |
| C03 행위 감사 | 1 | 3 | 3 | 1 |
| C04 실험실 | 0 | 0 | 5 | 0 |
| C05 탐지 검증 | 0 | 0 | 6 | 0 |
| C06 지속 개선 | 0 | 2 | 4 | 0 |
| §2.4 유인 방지 | 0 | 4 | 13 | 0 |

## 11. 재사용 가능한 기준점(Phase 1+ 우선 재사용)

1. **PDP 연결 지점**: `guard.preToolUse` + `intercept.Match` 가 유일한 도구 호출 수렴점이다. 유인 방지 위험 평가는 별도 훅을 만들지 말고 새 Decision 출처로 끼워 넣어야 한다.
2. **승인 원시 기능**: `intercept_pending` + decide endpoint + 타임아웃 정책이 "High 위험 일시 정지 후 검토 대기"를 그대로 담을 수 있다.
3. **작업 경계 선언**: `task_constraints` + 제약 주입 메커니즘을 확장해 "읽기 전용 초기 접촉 모드" 같은 모드 표시를 담을 수 있다.
4. **트래픽 증거**: `traffic/` 의 기록 프록시를 evidence_refs 의 출처로 쓸 수 있으나, 요약/해시와 마스킹을 보완해야 한다.
5. **LLM judge**: `intercept.Reviewer` 인터페이스(`intercept/intercept.go:137`)는 이미 있는 "모델 보조 판정" 확장 지점이다. 콘텐츠 신뢰도 탐지를 그 판정 차원 중 하나로 둘 수 있으나 유일한 판정으로 삼아서는 안 된다(과업 지시서 §2.4.2 는 단일 신호를 금지).
6. **도구 목록 DB 화**: `tools` 테이블 + `ToolResolve` 가 agent 별로 도구 면을 좁히는 기존 통로를 제공하며, 작업 수준 도구 축소(읽기 전용 모드의 기술적 구현)로 확장할 수 있다.

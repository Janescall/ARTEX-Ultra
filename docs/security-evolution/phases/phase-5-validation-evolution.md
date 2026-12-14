# Phase 5/6 — C05 탐지 검증 + C06 지속 개선(구현 기록)

## 구현 요약

**C05**: 인가된 테스트 계획(책임자, 시간 창, 중지 조건, 자산 범위) → 승인 → 실행 → 관측 결과 가져오기
→ 탐지율 / 오탐률 / 증거 완전성 / 평균 경보 지연 계산.
**C06**: 검증 결과를 보안 발견 사항으로 자동 전환(중복 제거) → 개선 제안 → 승인 → **Ed25519 서명 배포 패키지** → 롤백.

이번 회차는 **어떤 제3자에게도 트래픽을 보내지 않는다**: C05 는 계획 관리와 관측 결과 가져오기만 하며, 테스트 이벤트는 사용자가 자체 환경에서 발생시킨다.

## 데이터 모델

| 테이블 | 용도 |
|---|---|
| `sec_validation_plans` | 계획: owner / window / stop_conditions / asset_scope / status |
| `sec_validation_cases` | 케이스: 양성 사례(경보가 나야 함)와 음성 사례(경보가 나면 안 됨) |
| `sec_validation_runs` | 실행 기록 |
| `sec_validation_results` | 가져온 관측 결과(alert_ref / severity / latency / evidence) |
| `sec_findings` | 보안 발견 사항, `dedupe_key` 고유 |
| `sec_upgrade_proposals` | 개선 제안: 문제 / 근본 원인 / 변경 / 위험 / 테스트 계획 / 롤백 방안 |
| `sec_release_packages` | 배포 패키지: version / hash / signature / public_key / status |

## 핵심 제약(모두 테스트 있음)

| 제약 | 증거 |
|---|---|
| 승인되지 않은 계획은 실행할 수 없음 | `TestValidationPlanLifecycleAndReport`: run 전에 409 반환 |
| 불완전한 계획(owner/window/stop/cases 없음)은 승인할 수 없음 | `TestValidationPlanApprovalRequiresCompleteDefinition` |
| 승인되지 않은 제안은 배포할 수 없음 | `TestSecurityEvolutionLifecycle`: draft → 409 |
| 제안에는 테스트 계획과 롤백 방안이 반드시 있어야 함 | `TestProposalRequiresTestAndRollbackPlans` |
| 배포 패키지는 서명 검증이 가능하며, 위변조 후에는 검증 실패 | 같은 테스트에서 먼저 verify=valid, change_summary 를 바꾼 뒤 valid=false |
| 롤백은 멱등하게 거부 | 두 번째 rollback 은 409 반환 |
| 지표 분모 공개 | `security/validation` 단위 테스트: 탐지율 2/3, 오탐률 1/2, 증거 2/5, 지연은 경보가 난 케이스만 집계 |

## 지표 정의(작업 지시서와 일치)

- 탐지율 = 적중한 양성 사례 수 / 실행된 양성 사례 수
- 오탐률 = 오탐된 음성 사례 수 / 실행된 음성 사례 수
- 미탐 = 경보가 관측되지 않은 양성 사례(목록은 `missed_cases` 로 반환)
- 평균 지연 = 경보가 난 케이스의 지연 평균(알 수 없으면 -1 로 기록하고 평균에서 제외)
- 증거 완전율 = alert_ref 와 evidence 를 모두 갖춘 경보 케이스 / 전체 케이스

## 종단 간 검증(실제 인스턴스)

데모 실행 1회: 케이스 4개(양성 3, 음성 1), 경보 3건 가져오기(그중 1건은 음성 사례에 해당) →
탐지율 66.7%, 오탐률 100%, 증거 완전율 75%. 발견 사항 2건 자동 생성.
「Detection gap: credential dump」에 대해 제안 생성 → 승인 → v1 배포 → 서명 검증 통과.

## 알려진 제한

1. **커넥터는 범용 형식까지만**: `security/validation/connectors.go` 는 CSV / JSONL / Syslog
   (RFC5424, RFC3164) 가져오기를 지원하며, 파싱할 수 없는 행은 행 번호와 함께 사유를 반환한다. 벤더 전용 API 어댑터는 여전히 Phase 6 범위다.
2. **범위 검증은 강제하지 않음**: 의뢰자 요구에 따라 이번 회차에는 호스트 수준 인가 범위 차단을 구현하지 않는다. 계획의 `asset_scope` 는 기록만 한다.
3. 배포 패키지에는 이미 **활성 규칙 본문 스냅숏**, **정책 패키지**(도구 호출 정책 + 대상 허용/차단 규칙)와 서명이 들어 있으며,
   `artex-release` 가 오프라인으로 서명을 검증한 뒤 디스크에 쓸 수 있다. 서명 키는 후속 키 공고와 교체를 지원한다(Phase 6 문서 참고).
4. 제안 승인은 2인 검토를 지원한다: 승인 권한을 가진 두 번째 계정이 있으면 제안과 검증 계획 모두 서로 다른
   승인자 두 명이 필요하며, 작성자는 자기 변경을 승인할 수 없다. 내장 ARTEX 관리자 단일 계정 설치만 1인 승인을 유지한다.
   도구/자산 규칙의 예외 유효 기간은 지원하지만(Phase 2 참고), 승인 행위 자체에는 유효 기간이 없다.
5. 검증 발견 사항이 촉발한 배포는, 해당 계획에 원본 실행 이후의 completed 재실행이 있고 같은 케이스가 통과해야 게이트를 넘는다.
   완료된 계획은 이 증거를 만들기 위해 다시 실행을 시작할 수 있다.

## 롤백 안내

S 장의 테이블 3개와 R 장의 테이블 4개를 삭제하면 이번 회차 기능이 내려간다. 서명 개인 키는 프로세스 메모리에만 있으므로,
재시작 후 새 패키지는 새 키를 쓰며, 과거 패키지는 그 `public_key` 로 여전히 독립적으로 서명을 검증할 수 있다.

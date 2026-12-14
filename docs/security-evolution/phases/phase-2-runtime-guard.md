# Phase 2 — C02 Runtime Guard + §2.4 반유인(구현 기록)

## 구현 요약

작업 지시서 §2.4 의 위험 평가를 기존 `guard` 사전 훅에 연결하고, 세 가지 런타임 강화를 구현했다:

1. **다중 신호 위험 엔진**(`security/policy`) — 명령 텍스트, IOC, 활성 규칙, 도구 권한 드리프트, 자격 증명 노출의 다섯 가지 신호를 설명 가능한 결론으로 집계한다.
2. **자격 증명 환경 격리**(`security/policy/isolate.go`) — 시작 시 민감한 환경 변수를 프로세스 환경에서 빼내 Agent 의 shell 자식 프로세스가 읽지 못하게 한다.
3. **읽기 전용 초기 접촉 + fail-closed** — 실행 정책을 전환할 수 있으며, 실패 시 고위험 작업을 거부한다.

## 파일 변경 목록

| 파일 | 내용 |
|---|---|
| `security/policy/assess.go` | 신호 정의, 집계 점수, 처분 매핑(순수 로직, I/O 없음) |
| `security/policy/env.go` | 민감 변수 식별(목록 + 접미사 휴리스틱) |
| `security/policy/isolate.go` | 프로세스 환경 제거와 vault 읽기 |
| `security/policy/*_test.go` | 단위 테스트 + 실제 자식 프로세스 유출 검증 |
| `guard/risk.go` | 평가기: 신호 수집, IOC/규칙 매칭, 결정 저장, 캐시 |
| `guard/guard.go` | Pre/PostToolUse 연결, `RiskAssessor` 인터페이스, quarantine 콜백 |
| `db/security_policy.go` | `sec_policy_decisions` 읽기/쓰기, 실행 정책, active 규칙 조회 |
| `db/schema.sql` | 제 O 장 `sec_policy_decisions` |
| `server/security_runtime.go` | 정책 읽기/쓰기, 결정 목록, 위험 요약 |
| `server/manager.go`, `server/intercept.go` | 작업마다 위험 엔진을 갖춘 guard 를 조립 |
| `cmd/artex/main.go`, `config/config.go`, `agent/provider.go`, `server/auth.go` | 시작 시 자격 증명 격리, 애플리케이션 쪽은 vault 경유로 변경 |
| `web/.../threat-intel/page.tsx` | 「Runtime guard」 탭 추가 |
| `web/messages/*.json` | 5개 언어 문구 |
| `screenshots/en/runtime-guard.png` | 실제 스크린샷 |

## 인수 기준 대조(작업 지시서 §2.4.5)

| 인수 항목 | 결과 |
|---|---|
| 악성 지시/자격 증명 미끼/권한 초과 도구 요청이 통제를 촉발 | ✅ 단위 테스트가 credential_read / env_dump / exfil chain / tool_drift 를 다룸 |
| 단일 약한 신호만으로 판정하지 않음 | ✅ `TestAssessSingleWeakSignalStaysLow`: medium 신호 하나는 medium 에 머물고 차단하지 않음 |
| High/Critical 은 실제로 일시 중지 또는 차단 | ✅ `TestGuardBlocksOnCriticalWithoutDB`, `TestGuardBlocksWriteInReadOnlyMode` |
| 대상 콘텐츠가 인가 범위를 넓힐 수 없음 | ✅ 읽기 전용 모드는 서버 측 정책이 결정하며 도구가 바꿀 수 없음 |
| 로컬 자격 증명을 대상 쪽이 읽을 수 없음 | ✅ `TestIsolateCredentialsHidesSecretsFromChildProcesses` 가 실제 `sh` 자식 프로세스로 단언 |
| 모든 판단에서 규칙 버전, 증거, 정책 결정을 추적 가능 | ✅ `sec_policy_decisions` 에 signals + policy_version 저장 |
| 오탐 재검토, 예외 유효 기간, 철회 | ✅ 예외 유효 기간: 차단 규칙과 자산 규칙에 `expires_at` 을 설정할 수 있고 만료되면 매칭을 멈춤. 철회 = 규칙 비활성화/삭제 |
| 탐지 구성 요소가 실패해도 고위험은 fail-open 하지 않음 | ✅ 정책 기본값 `fail_closed=true` |

## 테스트 결과

```
$ go test ./security/policy            ok
$ go test ./guard                      ok
$ ARTEX_PG_DSN=... go test ./db -run 'TestRuntimePolicy|TestPolicyDecision|TestActiveRulesForRuntime'   ok
$ ARTEX_PG_DSN=... go test ./server -run TestSecurityRuntimePolicyAndDecisionsAPI                      ok
$ cd web && npx tsc --noEmit           ok
$ cd web && npm run check:i18n         ok(5개 언어 일치)
$ cd web && npm run build:static       ok
$ CGO_ENABLED=0 go build -tags embedui ok
```

## 알려진 제한

1. **샌드박스 미구현**: Bash 는 여전히 호스트에서 실행된다. 이번 회차에서는 자격 증명 환경 격리만 했고 컨테이너 수준 격리는 하지 않았다.
2. **네트워크 송신 화이트리스트는 HTTP(S) 만 다룸**: 강제 모드에서는 프록시가 연결 전에 인가되지 않은 호스트를 거부한다(
   `07-sandbox-and-egress.md` 참고). 직접적인 `nc` / `ssh` / DNS 는 프록시를 거치지 않아 여전히 제약받지 않는다.
3. **수동 허용의 유효 기간**: 일회성 `allow` 규칙은 `expires_at` 을 지원하며 만료 후에는 매칭되지 않는다(재시작이나 캐시 비우기 불필요).
   다만 단건 "ask→허용" 승인 기록 자체는 여전히 일회성이며, 기한이 있는 규칙으로 자동 전환되지 않는다.
4. **Sigma 런타임 매칭은 `|contains` 리터럴만 지원**: 다른 선택자 형태는 오판을 피하려고 런타임 매칭에 참여하지 않는다.
5. **자격 증명 격리는 프로세스 시작 시 한 번에 끝남**: 실행 중에 새로 추가된 환경 변수는 보호 범위에 들어가지 않는다.

## 보안 영향 분석

- 위험 평가는 읽기 전용이며 설명 가능하다. 모든 판단을 저장하고, 실패 시 조용히 넘어가지 않고 로그를 남긴다.
- 자격 증명 격리로 「대상이 Agent 를 유도해 `env` 를 실행시키는」 가장 직접적인 유출 경로를 줄였다.
- fail-closed 가 기본으로 켜져 있어, 평가 구성 요소가 실패하면 고위험 작업이 거부된다.
- 새로 추가된 정책 읽기/쓰기 API 는 기존 JWT 인증을 거친다.

## 롤백 안내

- `sec_risk_engine_enabled` 를 끄면 Phase 1 동작으로 돌아간다(차단 규칙과 승인은 유지).
- `main.go` 의 `policy.IsolateCredentials()` 를 제거하면 원래 환경 변수 동작이 복원된다.
- `sec_policy_decisions` 는 독립 테이블이라 바로 삭제할 수 있으며 기존 데이터에 영향이 없다.

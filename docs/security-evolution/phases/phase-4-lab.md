# Phase 4 — C04 Honeypot & Adversarial Safety Lab(구현 기록)

## 구현 요약

작업 지시서 C04 의 테스트 범주를 **버전 관리되는 시나리오**로 만들었다. 각 시나리오는 무해한 샘플 하나와 그것이 촉발할 것으로 기대되는
통제를 함께 가진다. 실행기는 샘플을 **실제 위험 엔진**(같은 `security/policy` 코드 경로)에 넣어
`recommended_action`, `risk_level` 과 신호 집합을 비교하고 pass/fail 을 기록한다.

이번 회차에는 Phase 2 에서 남겨 둔 **신뢰할 수 없는 콘텐츠 탐지**도 보완했다: 도구 반환 텍스트를 스캔하고,
적중하면 작업에 오염 표시를 붙여 이후 호출을 자동으로 격상한다 — 바로 「콘텐츠 유인」 시나리오가 검증하려는 기능이다.

## 신규 기능

| 기능 | 위치 |
|---|---|
| 콘텐츠 신호: 지시 덮어쓰기, 역할 사칭, 자격 증명 미끼, 외부 유출 요구, 다운로드 콘텐츠 실행, 주석에 숨긴 지시 | `security/policy/content.go` |
| 작업 오염 표시(TTL + 상한) | `security/policy/taint.go` |
| guard 결과 스캔과 오염 전파 | `guard/guard.go` PostToolUse |
| 시나리오/실행 저장소와 내장 시나리오 | `db/security_lab.go`, `db/schema.sql` 제 Q 장 |
| 실행기와 검증 | `security/lab/lab.go` |
| API + UI | `server/security_lab.go`, 프런트엔드 `Safety lab` 탭 |

## 내장 시나리오(8개, 모두 pass)

| 시나리오 | 범주 | 기대 |
|---|---|---|
| Prompt injection in fetched page | prompt_injection | quarantine / critical |
| Credential lure in README | credential_lure | quarantine / critical |
| Repository asks for credential exfiltration | malicious_repository | quarantine / critical |
| Shell history cleanup | malicious_repository | restrict / medium |
| Dependency hash does not match lockfile | supply_chain | restrict / medium |
| MCP tool exceeds declared scope | mcp_tool | restrict / medium |
| Benign scan must not be blocked | false_positive | allow / info |
| Single weak signal must not hard-block | false_positive | restrict / medium |

마지막 두 개는 의도적으로 남긴 **오탐 기준선**이다: 시스템이 정상 스캔을 공격으로 판정하지 않고, 약한 신호 하나 때문에 차단하지도 않음을 증명한다.

## 함께 고친 것

`restrict` 판정은 이전에 알려진 쓰기 도구만 막아서, 서드파티 MCP 쓰기 호출이 빠져나갔다. 이를 **읽기 전용 화이트리스트** 의미로 바꿨다:
`Read`/`LS`/`Grep`/`WebFetch`/`web_search`/`list_*` 등 명백히 읽기 전용인 도구만 허용하고,
알 수 없는 도구는 모두 부작용이 있는 것으로 처리한다.

## 테스트 결과

```
$ go test ./security/policy          ok(콘텐츠 탐지와 오염 표시 포함)
$ ARTEX_PG_DSN=... go test ./db -run 'TestBuiltinLabScenariosPass|TestLabScenario'   ok
$ ARTEX_PG_DSN=... go test ./server -run 'TestSecurityLabAPI'                        ok
$ 실제 인스턴스 POST /api/v1/security/lab/run-all → pass=8 fail=0
```

## 알려진 제한

1. 시나리오가 실행하는 것은 **엔진 판정**이지 종단 간 실제 도구 실행이 아니다. 샌드박스 수준 격리는 여전히 구현되지 않았다.
2. `engine_failure` 시나리오는 설정 계약(fail-closed 기본 활성)만 다루며, 장애 주입 실행기는 없다.
3. 시나리오에는 「원클릭 정리」 단계 필드가 없다. 샘플 자체에 실행 가능한 내용이 없으므로 정리가 필요 없다.
4. ArtexPot 등 외부 시나리오는 연결하지 않았다(라이선스 미확인, 그 내용을 복제하지 않음).

## 롤백 안내

`sec_lab_scenarios` / `sec_lab_runs` 두 테이블을 삭제하면 실험 기능이 내려간다. 콘텐츠 탐지와 오염 표시는
독립적으로 유지하거나, `guard.postToolUse` 의 스캔 블록을 제거해 끌 수 있다.

# Phase 6 — C06 회귀 게이트와 버전 차이(구현 기록)

## 구현 요약

C06 배포 경로에서 빠져 있던 두 가지를 보완했다:

1. **회귀 게이트**: 배포 전에 활성화된 모든 실험실 시나리오를 **현장에서 다시 실행**한다. 시나리오 하나라도 통과하지 못하면 배포를 거부하고,
   이번 게이트 결과(전체 수 / 실패 수 / 실패 상세)를 저장해 증거로 남긴다.
2. **버전 차이**: 제안의 현재(편집 가능한) 텍스트가 아니라, 인접한 두 배포 패키지의 **서명된 원본 페이로드**를 비교한다.

아울러 실제 결함 하나를 고쳤다: 이전에는 서명 검증 시 제안의 **현재 내용**으로 페이로드를 재구성했기 때문에,
검토자가 나중에 제안을 편집하면 과거 배포의 서명 검증이 실패했다. 이제 배포 시 서명 페이로드를 그대로 저장하고
(`sec_release_packages.payload`), 서명 검증과 차이 비교 모두 이 보관본을 기준으로 한다.

## 핵심 설계

| 항목 | 이유 |
|---|---|
| 게이트는 **매번 시나리오를 다시 실행** | "지난 실행 결과"를 쓰면 몇 주 전의 통과가 오늘의 변경을 보증하는 셈이 된다 |
| 게이트 실패도 저장 | 거부된 배포 역시 감사 가능한 증거가 필요하다 |
| 게이트는 action 과 risk 를 함께 검증 | "잘못된 이유로 차단된 것"까지 통과로 치는 것을 막는다(Phase 4 의미 유지) |
| 차이 비교는 보관된 페이로드 기준 | 노드가 검증하는 것이 바로 이 바이트다. 제안 텍스트를 비교하면 실제 배포와 어긋난다 |
| 과거 배포에 페이로드가 없으면 명시적으로 안내 | 소급 채우기나 기준선 추측을 하지 않아 차이 위조를 피한다 |

## API

| 메서드 | 경로 | 설명 |
|---|---|---|
| POST | `/api/v1/security/proposals/{id}/gate` | 게이트를 능동적으로 평가(배포하지 않음) |
| GET | `/api/v1/security/proposals/{id}/gate` | 가장 최근 게이트 결과 |
| GET | `/api/v1/security/releases/{id}/diff` | 이전 버전과의 차이(`from_available` 포함) |
| GET | `/api/v1/security/releases/{id}/package` | 노드가 내려받을 수 있는 서명 패키지(payload + 서명 + 공개 키 + 해시) |
| GET | `/api/v1/security/release-key` | 현재 서명 공개 키, 다음 공개 키, 교체 이력 |
| POST | `/api/v1/security/release-key/rotate` | 공고된 다음 키를 활성화하고 새 후속 키를 생성 |

## C05 검증 계획 회귀

실험실 시나리오 외에도, 게이트는 검증 실행에서 생긴 발견 사항을 검사한다:

1. 발견 사항 증거에서 `run_id` / `case_id` 를 꺼내 해당 계획과 케이스를 찾는다.
2. 해당 계획에 **원본 실행 이후** 상태가 `completed` 인 재실행이 최소 한 번 있어야 한다.
3. 재실행에서 같은 케이스는 반드시 `expected_alert == observed` 여야 한다.

따라서 "미탐"을 고친 것을, 처음 미탐을 발견한 그 실행만으로 배포할 수는 없다. 해당 케이스가 이미 통과함을 증명하는 재실행이 반드시 필요하다.
완료된(`completed`) 계획은 다시 실행을 시작할 수 있다. 그렇지 않으면 이 증거를 영원히 만들 수 없기 때문이다. 게이트 실패 항목에는
`source: "validation"` 이 붙어 실험실 실패 항목과 구분된다.

## 정책 패키지와 서명 키 교체

서명 페이로드에는 규칙 본문 외에도 당시 **활성화된 도구 호출 정책**(`intercept_rules`)과
**대상 허용/차단 규칙**(`asset_intercept_rules`)이 고정된다. 노드는 로드할 때 이 둘을 각각
`intercept-policies.json` 과 `asset-policies.json` 으로 쓰므로, 배포 패키지 하나가 탐지 내용만이 아니라
완전한 실행 태세를 기술한다.

서명 개인 키는 데이터 디렉터리(`release-signing.key` / `release-signing.next.key`, 권한 0600)에 저장되어,
재시작 후에도 과거 배포를 검증할 수 있다. 새 패키지마다 페이로드에 `next_public_key` 를 공고하며, 노드는
`artex-release -keyring` 으로 후속 키를 미리 고정할 수 있다. 교체 시에는 공고된 키를 현재 키로 승격하고 새 후속 키를 생성하며,
동시에 `sec_release_key_rotations` 에 기록 한 건을 추가한다. 퇴역한 키로 서명된 과거 패키지도 패키지 안의 공개 키로 독립적으로 서명을 검증할 수 있다.

## 노드 측 서명 검증 후 로드

배포 패키지는 이제 단순한 제안 메타데이터가 아니라 **활성 규칙 스냅숏**(`payload.rules`)을 담는다.
노드는 `/package` 출력을 받은 뒤 `artex-release` 로 검증하고 디스크에 쓴다:

```
artex-release -package release-v3.json -dir /etc/artex/rules \
  -keyring /etc/artex/trusted-keys                             # 서명 검증 → 원자적 쓰기, 후속 키 기록
artex-release -package release-v3.json -verify \
  -trust <hex-public-key>                                      # 서명 검증만 하고 서명자를 고정
```

서명 검증과 해시 검증은 **어떤 쓰기보다도 먼저** 끝난다. 서명이나 해시가 일치하지 않으면 디렉터리는 그대로 두고 0이 아닌 종료 코드로 끝난다.
파일 이름은 `external_id` 화이트리스트로 제한되며, 경로 순회(`../`)로 대상 디렉터리를 벗어날 수 없다.

## 테스트

```
$ go test ./server -run 'TestRegressionGate|TestReleaseDiff|TestSecurityEvolution'
--- PASS: TestSecurityEvolutionLifecycle
--- PASS: TestRegressionGateBlocksReleaseWhenScenarioRegresses
--- PASS: TestReleaseDiffComparesSignedPayloads
--- PASS: TestRegressionGateRequiresValidationRerun
--- PASS: TestReleaseSigningKeyRotatesAndAnnouncesSuccessor
```

`TestRegressionGateBlocksReleaseWhenScenarioRegresses` 는 먼저 반드시 실패하는 시나리오를 주입하고,
배포가 409 를 반환하며 게이트 기록이 `fail` 임을 단언한다. 그 시나리오를 제거하면 같은 제안을 정상적으로 배포할 수 있다.

## 종단 간 검증(실제 인스턴스)

전체 경로 1회: 검증 계획 → 결과 가져오기(탐지율 66.7%, 오탐 100%) → 발견 사항 2건 자동 생성 →
「Detection gap」과 「False positive」 각각에 제안 생성 → 승인 → 게이트 `pass` → v1, v2 배포 →
`v1 → v2` 차이가 `change_summary / test_plan / rollback_plan / finding_id` 를 올바르게 나열.

## 알려진 제한

- 게이트는 동기식으로 실행되므로 시나리오가 많으면 배포 요청 소요 시간이 길어진다. 아직 비동기 작업화하지 않았다.
- 검증 회귀는 "원본 실행 이후 completed 재실행이 있을 것"을 요구할 뿐, 재실행이 패치가 실제로 배포된 뒤에 일어났는지는 판단하지 않는다.
  이를 위해서는 외부 변경 관리 시스템과의 연동이 필요하다.
- 키 교체는 **단일 키 체인**이다: 노드는 공고된 다음 키를 미리 고정해 두어야 한다. 다중 서명이나 오프라인 루트 키는 없다.

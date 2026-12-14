# 08 — RBAC 와 2인 승인(구현 설명)

## 역할 매트릭스

| 기능 | viewer | auditor | operator | security_operator | approver | security_admin | admin |
|---|---|---|---|---|---|---|---|
| 콘솔 / 보안 데이터 읽기 | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| 작업, 대화, 자산 등 일반 작업 | — | — | ✅ | ✅ | ✅ | ✅ | ✅ |
| 인텔리전스 가져오기, 규칙 편집, 실험실, 검증 결과 | — | — | — | ✅ | — | ✅ | ✅ |
| 승인, 배포, 키 교체, 회귀 게이트 | — | — | — | — | ✅ | ✅ | ✅ |
| 사용자와 역할 관리 | — | — | — | — | — | — | ✅ |

구현 위치:

- 역할 열거와 계정 CRUD: `db/users.go`, `db/schema.sql` 의 `sec_users`.
- JWT 신원과 로그인: `server/auth.go`. 이름 있는 계정의 token 은 그 계정 자신의 비밀번호 해시에서 서명 키를 파생하므로,
  비밀번호를 바꾸면 그 계정의 기존 세션이 폐기된다.
- 라우트 수준 권한: `server/rbac.go` 의 `requiredPermission` / `requirePermission`. 이는
  `메서드 + 경로` 로 기능을 판정한다. 관리 화면에 새로 추가된 API 는 기본적으로 `operator` 이상을 요구하고, 보안 쓰기 API 는
  `security_operator`, 승인/배포는 `approver` 를 요구하며, 사용자 관리는 `admin` 만 허용한다.
- 감사 actor: `securityActor(r)` 가 검증된 token 의 컨텍스트에서 사용자 이름을 가져오며, 더 이상 상수나 요청 헤더를 쓰지 않는다.

## 2인 승인

`sec_approvals` 는 `(subject_kind, subject_id, actor, decision)` 을 기록하며, 유일 제약으로 같은 계정이
두 번 투표할 수 없게 한다. 승인 흐름:

1. `CountApprovers()` = 내장 ARTEX 관리자 + 활성화된 `admin`/`security_admin`/`approver` 계정.
2. 승인자가 1명뿐이면 단일 승인을 유지해, 관리자 한 명뿐인 설치가 잠기지 않게 한다.
3. 승인자가 2명 이상이면:
   - 제안/검증 계획 작성자는 자신의 변경을 승인할 수 없다.
   - 첫 번째 승인자가 통과시키면 상태가 `pending_approval` 이 된다.
   - 다른 두 번째 승인자가 통과시켜야 `approved` 가 된다.
   - 어느 승인자든 거부하면 바로 `rejected`.

배포와 키 교체는 계속 `approved` 상태 게이트를 쓰므로, 2인 승인은 두 번째 사람의 동의를 얻지 못한
배포를 제안 단계에서 막는다.

## API

| 메서드 | 경로 | 권한 |
|---|---|---|
| GET | `/api/auth/me` | 로그인한 누구나 |
| GET | `/api/v1/security/users` | admin |
| POST | `/api/v1/security/users` | admin |
| PATCH | `/api/v1/security/users/{id}` | admin |
| POST | `/api/v1/security/users/{id}/password` | admin |
| DELETE | `/api/v1/security/users/{id}` | admin |

## 알려진 한계

- 두 번째 승인자가 없으면 여전히 단일 승인이다. 이는 명시적인 호환 모드이며 "2인처럼 보이는" 것이 아니다.
- 승인 자체에는 유효 기간이 없다. 예외 유효 기간은 도구/자산 규칙 계층에서 구현한다(Phase 2 참조).
- 역할 변경은 다음 요청부터 적용된다(token 이 역할을 캐시하지 않고 서버가 매번 계정을 읽음). 다만 세분화된
  테넌트 수준 RBAC 는 없다.
- 내장 ARTEX 계정은 삭제하거나 강등할 수 없다. 이것이 복구 진입점이다.

## 인수

```
$ ARTEX_PG_DSN=... go test ./server -run 'TestRBACRoleEnforcement|TestDualApprovalRequiresTwoDistinctApprovers|TestUserCreationRejectsReservedAndPrivilegeEscalation'
$ ARTEX_PG_DSN=... go test ./server -count=1
$ cd web && npx tsc --noEmit
$ cd web && npm run check:i18n
```

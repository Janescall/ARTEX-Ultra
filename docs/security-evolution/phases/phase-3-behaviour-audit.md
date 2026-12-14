# Phase 3 — C03 Behaviour Monitor & Audit(구현 기록)

## 구현 요약

**추가 기록 전용이며 해시 체인을 갖춘 행위 이벤트 테이블**을 만들고, 작업 수명 주기, 도구 호출, 모델 호출의 세 경계에 계측 지점을 심어
한 작업의 결정 체인을 복원, 내보내기, 검증할 수 있게 했다.

## 파일 변경 목록

| 파일 | 내용 |
|---|---|
| `security/audit/event.go` | 통합 이벤트 Schema(OTel 명명: trace_id/span_id/parent_span_id), 이벤트 유형 폐쇄 어휘, UTC 시각 |
| `security/audit/redact.go` | 민감 키 이름과 값 패턴 마스킹, 긴 값 자르기 |
| `security/audit/hash.go` | 이벤트 정규화와 해시(prev_hash 체인 포함) |
| `security/audit/recorder.go` | 비동기 기록기: 유한 큐, 폐기 카운트, critical 동기 쓰기, Flush 장벽 |
| `security/audit/*_test.go` | 마스킹/해시/기록기/폐기 카운트 테스트 |
| `db/security_audit.go` | 추가 기록(advisory lock 으로 직렬화), 조회, 작업 타임라인, 체인 검증 |
| `db/schema.sql` | 제 P 장 `sec_security_events` |
| `guard/guard.go` | Pre/PostToolUse 계측: requested / allowed / blocked / completed |
| `server/engine.go` | 작업 start/pause/resume/stop + trace 생성과 전파 |
| `llmrec/llmrec.go` | model.call 이벤트(차원만 기록, prompt/응답 본문 제외) |
| `server/security_audit.go` | 이벤트 조회, 타임라인, 체인 검증, JSONL/CSV 내보내기, 수집 상태 |
| `web/.../threat-intel/page.tsx` | 「Behaviour timeline」 탭 |
| `screenshots/en/audit-timeline.png` | 실제 스크린샷 |

## 인수 기준 대조(작업 지시서 C03)

| 인수 항목 | 결과 |
|---|---|
| 통합 이벤트 Schema(OTel 호환 명명) | ✅ `security/audit/event.go` 참고 |
| UTC 시각과 안정적인 trace/span | ✅ `Normalize` 가 UTC 를 강제하고 마이크로초 단위로 자름(PG 정밀도와 일치), trace 32자리 / span 16자리 |
| 민감 필드 마스킹 또는 해시 | ✅ 키 이름 매칭 + Bearer/sk-/gh*_/DSN/개인 키/`password=` 값 패턴 |
| 추가 기록 전용/위변조 방지 | ✅ `prev_hash`/`integrity_hash` 체인. `VerifySecurityChain` 이 첫 번째 끊긴 지점을 찾아냄 |
| 이벤트 연관, 타임라인, 내보내기, 보존 | ✅ 작업 타임라인, trace 필터, JSONL/CSV 내보내기. 보존 정책은 아직 미정 |
| 수집 실패를 관측 가능 | ✅ 기록기가 enqueued/written/failed/dropped 를 집계하고 `/events/health` 로 노출 |
| 평문 자격 증명을 기록하지 않음 | ✅ API 테스트가 저장된 속성에 secret 이 없음을 단언 |

## 테스트 결과

```
$ go test ./security/audit        ok
$ ARTEX_PG_DSN=... go test ./db -run 'TestSecurityEvent|TestTaskTimeline'   ok
$ ARTEX_PG_DSN=... go test ./server -run TestSecurityAuditEventsAPIFlow     ok
$ cd web && npx tsc --noEmit / npm run check:i18n / npm run build:static    ok
$ CGO_ENABLED=0 go build -tags embedui                                      ok
```

체인 검증 테스트는 실제로 한 행의 `severity` 를 고쳐 쓰고, `VerifySecurityChain` 이 보고하는 `broken_at` 이 그 행을 가리키는지 단언한다 —
위변조가 조용히 넘어가지 않음을 증명한다.

## 알려진 제한

1. **호스트/네트워크 메타데이터**는 시작 시점 스냅숏(hostname 해시, OS/arch, PID)만 기록하며, 프로세스/파일/연결 수준 수집은 연결하지 않았다.
   작업 지시서가 요구한 「운영 체제 기능별 계층화」 어댑터는 이후로 미룬다.
2. **보존 정책과 내보내기 감사**(누가 무엇을 내보냈는지)는 아직 구현하지 않았다.
3. **모델 호출**은 차원(모델, 소요 시간, token, 상태)만 기록하고 본문은 포함하지 않는다. 본문은 여전히 별도의 LLM 녹화 스위치로 관리된다.
4. 타임라인 UI 는 현재 전역/작업별 조회만 되며, trace 별 접기 보기는 만들지 않았다.

## 롤백 안내

- `sec_security_events` 테이블을 제거하면 모든 감사 기능이 내려간다. 다른 기능은 이에 의존하지 않는다.
- 기록기는 nil 로 둘 수 있으며(`Manager.audit`), guard/engine/llmrec 의 계측 지점은 모두 nil 안전하다.

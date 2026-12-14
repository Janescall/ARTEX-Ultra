# Phase 1 — C01 Intelligence Hub(구현 기록)

## 구현 요약

C01 의 최소 수직 슬라이스를 완성했다: **소스 등록 → 격리 가져오기 → 정규화 검증 → 버전 → 승인 → 활성화 → 롤백**, 그리고 IOC 정규화와 중복 제거 가져오기.

## 파일 변경 목록

| 파일 | 내용 |
|---|---|
| `security/intel/sigma.go` | Sigma YAML 파싱과 검증(신뢰할 수 없는 콘텐츠를 다루는 유일한 경계) |
| `security/intel/sigma_test.go` | 파서 단위 테스트(정상/필드 누락/빈 선택자/초대형 입력) |
| `security/intel/stix.go` | STIX 2.1 bundle 파싱과 IOC 추출(객체 단위 검증) |
| `security/intel/stix_test.go` | STIX 파싱 단위 테스트(IOC 추출/객체 거부/초대형 입력) |
| `db/security_intel.go` | 소스, 동기화 실행, 격리 구역, 규칙, 버전, 상태 머신, IOC 의 저장 계층 |
| `db/security_intel_test.go` | 저장 계층 통합 테스트(PG) |
| `db/schema.sql` | 제 N 장 `sec_*` 테이블 추가(멱등 DDL) |
| `server/security_intel.go` | REST handler 16개 |
| `server/security_intel_test.go` | HTTP 종단 간 테스트(실제 라우트 + JWT) |
| `server/server.go` | 라우트 등록(`/api/v1/security/*`) |
| `web/src/app/(main)/system/threat-intel/page.tsx` | 인텔리전스 센터 페이지(소스/가져오기/규칙/IOC 4개 탭) |
| `web/src/lib/types.ts`, `web/src/lib/api.ts` | 프런트엔드 타입과 클라이언트 메서드 |
| `web/src/navigation/sidebar/sidebar-items.ts` | 사이드바 "인텔리전스 센터" 진입점 |
| `web/messages/{en,ko,zh,es,ja}.json` | 5개 언어 문구(`nav.item.threat-intel` + `threatIntel.*`) |

## 테스트 명령과 결과

```
$ go build ./...                                  # ok
$ go vet ./security/... ./db ./server             # ok
$ go test ./security/intel -count=1               # ok
$ ARTEX_PG_DSN=... go test ./db -run 'TestSecurity|TestSigmaImport|TestRuleState|TestIndicator'
ok  github.com/Autumn-27/artex/db
$ ARTEX_PG_DSN=... go test ./server -run TestSecurityIntelAPI
ok  github.com/Autumn-27/artex/server
$ cd web && npx tsc --noEmit                      # ok
$ cd web && npm run check:i18n                    # 모든 locale 키 집합 일치
$ cd web && npm run build:static                  # /system/threat-intel 생성
```

> 참고: 이 머신의 컨테이너화된 PostgreSQL 이 도중에 멈춰, 검증을 마치기 위해 로컬 PostgreSQL 16 을 소스에서 임시로 컴파일해 띄웠다(`/tmp/pg16`, 5433 포트, 테스트 전용). DB/HTTP 통합 테스트는 그 위에서 모두 통과했다. `go test ./server` 전체 실행 시 여전히 간헐적으로 `TempDir RemoveAll cleanup: directory not empty` 실패가 난다 — 변경하지 않은 `task-cq2grstw` 작업 트리에서도 같은 실패가 재현되어(3회 중 2회) 기존 테스트 경쟁 조건이며 이번 변경과 무관함을 확인했다.

## 알려진 제한

1. **가져오기 범위**: `/sources/{id}/sync` 는 운영자가 제공한 문서 묶음을 받을 수도 있고, `http`, `taxii`, `file`, `misp` 소스를 능동적으로 가져올 수도 있다. `git` 소스는 여전히 업로드만 받고 저장소 클론은 하지 않는다. TAXII 는 collection 의 `objects` 엔드포인트를 지정해야 하며(`POST /api/v1/security/taxii/discover` 로 `api_roots` → `collections` 에서 자동으로 얻을 수 있음), `more`/`next` 로 페이지를 넘긴다. 성공/부분 성공할 때마다 이번 run 의 시작 시각을 `cursor_at` 으로 기록하고 다음 실행에서 `added_after` 로 쓰므로, 정기 동기화는 증분만 가져온다(빈 페이지 = 성공, 가져오기 0건). MISP 는 `attributes/restSearch` 페이지 단위 내보내기를 쓰고 `timestamp` 에 같은 커서를 사용한다. API key 는 쓰기 전용이며 인터페이스는 `auth_token_set` 만 반환한다. 작업 지시서의 "가져온 저장소 안의 스크립트를 자동 실행하지 말 것"은 여전히 유효하다: 가져온 콘텐츠는 격리 구역에만 들어가고 실행되지 않는다.
2. **규칙 형식**: Sigma, YARA, Suricata 의 파싱과 격리 가져오기를 지원한다(`security/intel/yara.go`,
   `security/intel/suricata.go`). YARA/Suricata 는 규칙 자산으로만 등록되며 **실행 엔진은 없다**.
   TAXII 가져오기는 구현되지 않았다. STIX 의 `indicator` 에서는
   ipv4/ipv6/domain/url/file hash 다섯 종류의 IOC 만 추출한다. 관계, 관측 등 객체는 격리 보관만 하고 판정에는 쓰지 않는다.
3. **서명된 배포 패키지 없음**: 규칙 배포 패키지 서명과 노드 배포는 Phase 5 범위다.
4. **테넌트 UI 없음**: `tenant_id` 는 schema 에 예약돼 있지만 인터페이스는 단일 테넌트로 고정돼 있다.
5. **규칙이 런타임에 연결되지 않음**: `active` 규칙은 현재 등록 상태일 뿐이며 아직 `guard/intercept` 가 소비하지 않는다(Phase 2 연동).

## 보안 영향 분석

- 외부 콘텐츠는 `security/intel.ParseSigma` 에서만 타입이 있는 값으로 변환된다. DB 에는 파싱된 필드와 원문 해시만 저장한다.
- 파싱에 실패한 콘텐츠는 사유와 함께 격리 구역에 남고 규칙 테이블에 들어가지 않는다.
- 규칙 상태 머신은 승인을 건너뛰고 바로 `active` 로 가는 것을 금지한다. 내용이 바뀌면 강제로 `validated` 로 되돌린다.
- 모든 쓰기 작업은 `created_by` / `reviewed_by` / `approved_by` 와 시각을 기록한다.
- 새로 추가된 아웃바운드 네트워크 호출도, 새로 추가된 키 저장소도 없다.

## 롤백 안내

- 코드 롤백: `server/server.go` 의 라우트 등록 16줄을 제거하면 모든 인터페이스가 내려간다. 페이지와 사이드바 진입점은 독립 파일이라 따로 제거할 수 있다.
- 데이터 롤백: `sec_*` 테이블은 기존 테이블과 외래 키 의존이 없어 바로 `DROP TABLE` 할 수 있다. 기존 업무 데이터에는 영향이 없다.
- schema 는 순수 증분이므로, 구버전 바이너리도 `sec_*` 테이블이 있는 DB 에서 계속 실행할 수 있다.

## 다음 단계 제안

Phase 2(C02 런타임 방어) 재사용 지점:
- `security/intel` 의 IOC 조회를 `intercept` 판정에 연결해 새로운 Decision 출처로 삼는다.
- 반유인(anti-lure) 위험 평가를 `guard.preToolUse` 에 삽입해 작업 지시서 §2.4.2 의 `risk_level/confidence/signals/evidence_refs/recommended_action/policy_version` 구조를 산출한다.

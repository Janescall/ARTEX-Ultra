package notify

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Filter 는 notification_channels.filter JSONB 열의 계약으로, 채널 인스턴스의 필터 조건이다.
// 모든 필드는 선택 사항이며 생략하면 '필터 없음'이다 — 이것이 바로 잘못된 설정에 대한 안전한 기본 의미다. ParseFilter 참고.
type Filter struct {
	// MinSeverity 는 최소 등급 기준(low/medium/high/critical)이며, 비어 있으면 기준 없음.
	MinSeverity string `json:"min_severity"`
	// TaskIDs / AssetIDs 가 빈 배열이면 제한 없음. 비어 있지 않으면 이벤트와 교집합이 있어야 한다.
	TaskIDs  []int64 `json:"task_ids"`
	AssetIDs []int64 `json:"asset_ids"`
	// VulnClassInclude 가 비어 있으면 모두 받는다. 비어 있지 않으면 vulnclass 가 그중 하나의 키워드에 걸려야 한다.
	// VulnClassExclude 는 키워드 하나라도 걸리면 제외한다(제외가 포함보다 우선).
	// 매칭 방식은 대소문자를 구분하지 않는 부분 문자열이다 — 정규식보다 안전하다: 사용자가 정규식을 잘못 써도 채널이 조용히 무력화되지 않는다.
	VulnClassInclude []string `json:"vulnclass_include"`
	VulnClassExclude []string `json:"vulnclass_exclude"`
	// OnStatusChange 는 이 채널이 취약점 상태 변경 이벤트를 받을지 결정한다(realtime 모드에서만 의미 있음).
	OnStatusChange bool `json:"on_status_change"`
}

// ParseFilter 는 채널 필터 설정을 파싱한다.
//
// **절대 error 를 반환하지 않는다.** 이것은 의도된 설계 선택이다: 필터 조건 설정이 잘못되면 모두 영값
// Filter(= 필터 없음 = 전부 일치)로 물러난다. 취약점 알림 시스템에서는 **한 건 더 보내는 것이
// 고위험 하나를 조용히 놓치는 것보다 훨씬 낫기** 때문이다. 파싱 실패를 '푸시 안 함'으로 만들면, 사용자에게 겉보기에는 설정이 끝났지만
// 실제로는 아무것도 보내지 않는 채널을 주는 셈이다 — 이것이 최악의 실패 방식이다.
func ParseFilter(raw []byte) Filter {
	var f Filter
	if len(raw) == 0 {
		return f
	}
	// 파싱에 실패하면 f 는 영값 그대로, 즉 필터 없음이다.
	_ = json.Unmarshal(raw, &f)
	return f
}

// ValidMinSeverity 는 s 가 유효한 등급 기준인지 알려 준다(빈 문자열은 기준 없음).
func ValidMinSeverity(s string) bool {
	if s == "" {
		return true
	}
	_, ok := severityRank[s]
	return ok
}

// Validate 는 필터 설정에서 **값이 제한된** 필드를 검증하며, 채널 저장 시 호출된다.
//
// 쓰기 시점에 막아야 하는 이유: Match 는 알 수 없는 기준을 `rank >= 0` 으로 판정하므로 항상 참이다 —
// 즉 min_severity 에 오타가 하나 나면("hgih") 필터가 **조용히 무력화**되어
// '전부 푸시'가 된다. 이는 이 패키지의 '놓치느니 더 보낸다'는 절충 방향과는 맞지만(놓치지는 않음),
// 결과적으로 사용자는 등급별 푸시를 하는 줄 알지만 실제로는 모든 취약점을 그룹에 쏟아붓게 되고,
// 설정이 잘못됐다는 어떤 징후도 없다. 이런 '조용한 격하'는 입구에서 막아야 한다.
//
// Validate 는 **쓰기** 경로에서만 쓴다는 점에 주의. 읽기 경로는 여전히 ParseFilter 의 관대한 의미를 따르므로
// 과거 데이터에 이미 있는 잘못된 값 때문에 채널 전체를 읽지 못하는 일은 없다.
func (f Filter) Validate() error {
	if !ValidMinSeverity(f.MinSeverity) {
		return fmt.Errorf("올바르지 않은 최소 심각도입니다: %q. low / medium / high / critical 중에서 선택하거나, 비워 두면 제한하지 않습니다", f.MinSeverity)
	}
	return nil
}

// Match 는 이벤트를 이 필터 조건이 있는 채널로 전송해야 하는지 판정한다.
//
// **절대 error 를 반환하지 않는다**. 이유는 ParseFilter 와 같다: 내부 이상은 모두 '일치'로 처리한다.
// 판정 순서: 이벤트 유형 → 등급 기준 → 작업/자산 범위 → 취약점 유형 키워드.
func Match(f Filter, s Snapshot) bool {
	// 상태 변경 이벤트는 명시적으로 켠 채널만 받는다. 기본은 꺼짐이다. 대다수 사용자는
	// '푸시'를 상태 전환마다 일일이 따라가는 기록이 아니라 '새 취약점 발견'으로 기대하기 때문이다.
	if s.Kind == EventFindingStatusChanged && !f.OnStatusChange {
		return false
	}
	if !AtLeast(s.Severity, f.MinSeverity) {
		return false
	}
	if len(f.TaskIDs) > 0 && !slices.Contains(f.TaskIDs, s.TaskID) {
		return false
	}
	if len(f.AssetIDs) > 0 && !intersectsInt(f.AssetIDs, s.AssetIDs) {
		return false
	}
	// 제외 우선: 제외 키워드 하나라도 걸리면 탈락한다. 포함 목록에 동시에 걸려도 마찬가지다.
	if len(f.VulnClassExclude) > 0 && containsAnyFold(s.VulnClass, f.VulnClassExclude) {
		return false
	}
	if len(f.VulnClassInclude) > 0 && !containsAnyFold(s.VulnClass, f.VulnClassInclude) {
		return false
	}
	return true
}

func intersectsInt(a, b []int64) bool {
	// 작은 집합이라 선형 탐색이면 충분하다. 양쪽 모두 '사람이 직접 고른 수십 개' 규모라
	// map 을 만드는 비용이 이득보다 크다.
	for _, v := range b {
		if slices.Contains(a, v) {
			return true
		}
	}
	return false
}

// containsAnyFold 는 s 가 keywords 중 하나라도 포함하는지 알려 준다(대소문자 구분 없음).
func containsAnyFold(s string, keywords []string) bool {
	lower := strings.ToLower(s)
	for _, kw := range keywords {
		kw = strings.ToLower(strings.TrimSpace(kw))
		if kw != "" && strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

package db

import (
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// 자산 차단 규칙의 매칭/실행 계층. asset_intercept.go 는 규칙 저장만 맡고, 여기서는
// 「대상 자산」의 도메인/IP/URL 을 활성 규칙과 매칭한다. agent 도구(add_intent,
// insert_assets)가 의도를 내려보내거나 자산을 삽입하기 전에 호출하며, 적중하면 거부한다.

// AssetInterceptKindLabel 는 kind 의 표시 라벨을 반환하며, agent 에게 주는 설명 메시지에 쓴다.
func AssetInterceptKindLabel(kind string) string {
	switch kind {
	case "exact_domain":
		return "도메인(완전 일치)"
	case "exact_ip":
		return "IP(완전 일치)"
	case "exact_url":
		return "URL(완전 일치)"
	case "fuzzy_domain":
		return "도메인(퍼지)"
	case "fuzzy_ip":
		return "IP(퍼지)"
	case "fuzzy_url":
		return "URL(퍼지)"
	case "cidr":
		return "CIDR 대역"
	}
	return kind
}

// Reason 은 읽을 수 있는 적중 사유를 반환한다. 형식: 자산 차단 규칙에 적중 [도메인(퍼지): .gov.cn](메모).
func (r AssetInterceptRule) Reason() string {
	s := fmt.Sprintf("자산 차단 규칙에 적중 [%s: %s]", AssetInterceptKindLabel(r.Kind), r.Pattern)
	if note := strings.TrimSpace(r.Note); note != "" {
		s += "(" + note + ")"
	}
	return s
}

// ActiveAt reports whether the rule may match at now. A rule with no expiry is
// active until disabled; a rule past expires_at stops matching immediately,
// without waiting for a cache reload or a restart.
func (r AssetInterceptRule) ActiveAt(now time.Time) bool {
	return r.Enabled && (r.ExpiresAt == nil || r.ExpiresAt.After(now))
}

// matchOne 는 활성 규칙 하나가 주어진 도메인/IP/URL 후보 문자열에 적중하는지 판단하고, 적중한 구체적 값을 반환한다.
func matchOne(r AssetInterceptRule, domains, ips, urls []string) (string, bool) {
	p := strings.TrimSpace(r.Pattern)
	if p == "" {
		return "", false
	}
	switch r.Kind {
	case "exact_domain":
		for _, d := range domains {
			if strings.EqualFold(strings.TrimSpace(d), p) {
				return d, true
			}
		}
	case "exact_ip":
		for _, ip := range ips {
			if strings.TrimSpace(ip) == p {
				return ip, true
			}
		}
	case "exact_url":
		for _, u := range urls {
			if strings.TrimSpace(u) == p {
				return u, true
			}
		}
	case "fuzzy_domain":
		lp := strings.ToLower(p)
		for _, d := range domains {
			if d != "" && strings.Contains(strings.ToLower(d), lp) {
				return d, true
			}
		}
	case "fuzzy_ip":
		for _, ip := range ips {
			if ip != "" && strings.Contains(ip, p) {
				return ip, true
			}
		}
	case "fuzzy_url":
		lp := strings.ToLower(p)
		for _, u := range urls {
			if u != "" && strings.Contains(strings.ToLower(u), lp) {
				return u, true
			}
		}
	case "cidr":
		_, ipnet, err := net.ParseCIDR(p)
		if err != nil {
			return "", false
		}
		for _, ip := range ips {
			if pip := net.ParseIP(strings.TrimSpace(ip)); pip != nil && ipnet.Contains(pip) {
				return ip, true
			}
		}
	}
	return "", false
}

// MatchAssetInterceptRules 는 주어진 도메인/IP/URL 후보 문자열에 적중하는 첫 활성 규칙과 적중한 구체적 값을 반환한다.
// insert_assets 가 원본 입력(아직 저장되지 않은 assetInputItem)으로 매칭할 때 쓴다.
func MatchAssetInterceptRules(rules []AssetInterceptRule, domains, ips, urls []string) (AssetInterceptRule, string, bool) {
	now := time.Now()
	for _, r := range rules {
		if !r.ActiveAt(now) {
			continue
		}
		if v, ok := matchOne(r, domains, ips, urls); ok {
			return r, v, true
		}
	}
	return AssetInterceptRule{}, "", false
}

// interceptCandidates 는 저장된 자산에서 차단 매칭용 도메인/IP/URL 후보 문자열을 뽑는다.
// URL 의 host 는 분리해 분류하므로, 「URL 만 있는」 서비스형 자산도 도메인/IP 규칙에 적중할 수 있다.
func (a *Asset) interceptCandidates() (domains, ips, urls []string) {
	add := func(dst *[]string, s string) {
		if s = strings.TrimSpace(s); s != "" {
			*dst = append(*dst, s)
		}
	}
	add(&domains, a.Domain)
	add(&domains, a.RootDomain)
	for _, d := range a.BoundDomains {
		add(&domains, d)
	}
	add(&ips, a.IP)
	add(&urls, a.URL)
	if a.URL != "" {
		if u, err := url.Parse(a.URL); err == nil {
			if h := u.Hostname(); h != "" {
				if net.ParseIP(h) != nil {
					add(&ips, h)
				} else {
					add(&domains, h)
				}
			}
		}
	}
	return domains, ips, urls
}

// InterceptLabel 는 자산의 짧은 식별자를 반환하며, agent 에게 주는 설명 메시지에 쓴다.
func (a *Asset) InterceptLabel() string {
	var target string
	switch {
	case a.Domain != "":
		target = a.Domain
	case a.URL != "":
		target = a.URL
	case a.IP != "":
		target = a.IP
	default:
		target = fmt.Sprintf("#%d", a.ID)
	}
	return fmt.Sprintf("자산#%d[%s] %s", a.ID, a.Type, target)
}

// whitelistEnforced 는 허용 규칙이 아직 화이트리스트를 이루는지 판단한다. enabled 만 보고
// expires_at 는 보지 않는다: 만료된 allow 규칙은 어떤 대상도 통과시키지 않지만 화이트리스트 자체는 계속 유효하다.
// 그렇지 않으면 임시 예외 하나가 만료될 때 화이트리스트 전체가 함께 철회되어 모든 대상을 여는 셈이 된다.
func whitelistEnforced(rules []AssetInterceptRule) bool {
	for _, r := range rules {
		if r.Enabled {
			return true
		}
	}
	return false
}

// AssetGateDecision 는 「차단 먼저, 허용 나중」 게이트가 후보 문자열 묶음에 내린 판정 결과다.
type AssetGateDecision struct {
	Allowed bool
	Reason  string // 거부 사유(자산 식별자 제외). Allowed=true 이면 비어 있음
}

// EvaluateAssetGate 는 작업 단위 게이트 판정을 실행한다:
//  1. 활성 blockRules 중 하나라도 적중 → 거부(차단 사유).
//  2. 아니면 allowRules 에 활성 항목이 있는데 하나도 적중하지 않음 → 거부(허용 범위 밖).
//  3. 아니면 통과.
//
// allowRules 가 비어 있거나 활성 항목이 없으면 허용 게이트는 동작하지 않는다(화이트리스트 미사용, 모두 통과).
// 「허용 규칙 미설정」 때문에 모든 자산이 막히지 않게 하기 위해서다.
func EvaluateAssetGate(blockRules, allowRules []AssetInterceptRule, domains, ips, urls []string) AssetGateDecision {
	if rule, _, ok := MatchAssetInterceptRules(blockRules, domains, ips, urls); ok {
		return AssetGateDecision{Allowed: false, Reason: rule.Reason()}
	}
	if whitelistEnforced(allowRules) {
		if _, _, ok := MatchAssetInterceptRules(allowRules, domains, ips, urls); !ok {
			return AssetGateDecision{Allowed: false, Reason: "작업 허용(화이트리스트) 범위 밖이라 테스트할 수 없습니다"}
		}
	}
	return AssetGateDecision{Allowed: true}
}

// AssetInterceptHit 는 게이트에서 거부된 자산 하나를 나타낸다(차단 적중 또는 허용 범위 밖).
type AssetInterceptHit struct {
	Asset  *Asset
	Reason string // 읽을 수 있는 사유
}

// Describe 는 읽을 수 있는 설명을 반환한다: 자산 정보 + 사유.
func (h AssetInterceptHit) Describe() string {
	return fmt.Sprintf("%s → %s", h.Asset.InterceptLabel(), h.Reason)
}

// ListAssetInterceptRules 는 *DB 의 같은 이름 메서드를 그대로 넘겨, AssetStore 만 가진 호출 측
// (예: agent 도구)도 규칙을 읽을 수 있게 한다.
func (s *AssetStore) ListAssetInterceptRules() ([]AssetInterceptRule, error) {
	return s.db.ListAssetInterceptRules()
}

// CheckAssetsIntercept 는 id 로 자산을 불러와 하나씩 「차단 먼저, 허용 나중」 게이트 판정을 하고, 거부된 자산을
// 모두 반환한다. 차단 규칙 = 전역 ∪ 작업 단위 block, 허용 규칙 = 작업 단위 allow(이 작업만).
// id 가 없으면 바로 반환한다. 전역 GetByIDs(작업 범위 필터 없음)를 써서 scope 때문에 차단이 약해지지 않게 한다.
func (s *AssetStore) CheckAssetsIntercept(taskID int64, ids []int64) ([]AssetInterceptHit, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	blockRules, err := s.db.ListAssetInterceptRules()
	if err != nil {
		return nil, err
	}
	var allowRules []AssetInterceptRule
	if taskID > 0 {
		tb, ta, err := s.TaskInterceptRulesSplit(taskID)
		if err != nil {
			return nil, err
		}
		blockRules = append(blockRules, tb...)
		allowRules = ta
	}
	// 차단 규칙도 없고 활성 허용 규칙도 없음 → 판정 불필요, 모두 통과.
	if len(blockRules) == 0 && !whitelistEnforced(allowRules) {
		return nil, nil
	}
	assets, err := s.GetByIDs(ids)
	if err != nil {
		return nil, err
	}
	var hits []AssetInterceptHit
	for _, a := range assets {
		domains, ips, urls := a.interceptCandidates()
		if d := EvaluateAssetGate(blockRules, allowRules, domains, ips, urls); !d.Allowed {
			hits = append(hits, AssetInterceptHit{Asset: a, Reason: d.Reason})
		}
	}
	return hits, nil
}

package db

import (
	"sort"
	"strings"
)

// TestDimension is one problem domain a pentest should exercise on an asset.
// Keys are stable identifiers; labels are shown in the planner/worker context.
type TestDimension struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

// ClassDimensionCoverage is the aggregate across in-scope assets: how many
// assets the dimension applies to, and how many have a fact/finding that names it.
type ClassDimensionCoverage struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Total  int    `json:"total"`
	Tested int    `json:"tested"`
}

// AssetClassCoverage is one asset's problem-domain ledger. Tested means a fact
// or finding anchored to this asset mentions the dimension (a negative result
// counts); Missing is the remaining applicable set.
type AssetClassCoverage struct {
	AssetID int64    `json:"asset_id"`
	Label   string   `json:"label"`
	Type    string   `json:"type"`
	Tested  []string `json:"tested"`
	Missing []string `json:"missing"`
}

// ClassCoverage is the per-asset problem-domain matrix. It is a reference
// figure for planning, not a claim that a missing dimension is vulnerable.
type ClassCoverage struct {
	Dimensions     []ClassDimensionCoverage `json:"dimensions"`
	Assets         []AssetClassCoverage     `json:"assets"`
	AssetsTotal    int                      `json:"assets_total"`
	AssetsWithGaps int                      `json:"assets_with_gaps"`
	Truncated      bool                     `json:"truncated"`
}

type testDimension struct {
	key     string
	label   string
	aliases []string
}

// Aliases are matched case-insensitively against the asset's fact/finding text.
// ASCII aliases are matched on word boundaries so "rce" does not hit "source".
var (
	dimAuth = testDimension{key: "auth", label: "인증·세션", aliases: []string{
		"인증", "로그인", "세션", "session", "jwt", "token", "oauth", "sso", "약한 비밀번호",
		"기본 비밀번호", "비밀번호", "credential", "자격 증명", "2fa", "mfa", "인증 코드", "captcha",
		"캡차", "무차별 대입", "brute", "계정 잠금", "회원가입", "비밀번호 재설정", "reset password",
		"cookie", "cookies", "sessions", "tokens",
	}}
	dimAuthz = testDimension{key: "authz", label: "접근 제어·권한 상승", aliases: []string{
		"권한 우회", "idor", "bola", "bfla", "접근 제어", "권한 검증", "무단 접근", "privilege",
		"권한 상승", "횡적 이동", "rbac", "테넌트", "tenant",
	}}
	dimInjection = testDimension{key: "injection", label: "인젝션·코드 실행", aliases: []string{
		"인젝션", "sqli", "sql injection", "nosql", "명령 주입", "command injection", "코드 실행",
		"rce", "ssti", "템플릿 주입", "ldap", "xpath", "표현식 주입", "ognl", "spel", "crlf",
		"header injection", "log4j",
	}}
	dimXSS = testDimension{key: "xss", label: "크로스 사이트 스크립팅", aliases: []string{
		"xss", "크로스 사이트 스크립팅", "크로스사이트", "<script",
	}}
	dimSSRF = testDimension{key: "ssrf", label: "서버 측 요청 위조", aliases: []string{
		"ssrf", "서버 측 요청 위조", "요청 위조", "클라우드 메타데이터", "메타데이터", "169.254.169.254",
	}}
	dimFile = testDimension{key: "file", label: "파일·역직렬화", aliases: []string{
		"업로드", "upload", "다운로드", "download", "경로 탐색", "디렉터리 탐색", "path traversal",
		"lfi", "rfi", "파일 포함", "xxe", "외부 엔티티", "임의 파일", "파일 읽기", "파일 쓰기", "역직렬화",
		"deserialization", "unserialize",
	}}
	dimLogic = testDimension{key: "logic", label: "비즈니스 로직·경쟁 조건", aliases: []string{
		"비즈니스 로직", "로직 취약점", "경쟁 조건", "race", "레이스 컨디션", "대량 할당", "mass assignment",
		"결제", "주문", "쿠폰", "재전송", "replay", "구매 제한", "동시성",
	}}
	dimExposure = testDimension{key: "exposure", label: "정보 노출·설정 오류", aliases: []string{
		"정보 노출", "민감 정보", "유출", "disclosure", "백업", "backup", ".git", ".env",
		"swagger", "actuator", "debug", "디버그", "디렉터리 리스팅", "디렉터리 스캔", "robots",
		"소스 코드", "설정 오류", "cors", "교차 출처", "host header", "캐시", "cache",
		"open redirect", "리다이렉트", "기본 페이지", "오류 페이지", "stack trace", "스택 트레이스",
	}}
	dimService = testDimension{key: "service", label: "서비스·알려진 취약점", aliases: []string{
		"포트 스캔", "열린 포트", "nmap", "서비스 식별", "banner", "배너", "cve", "약한 비밀번호",
		"기본 비밀번호", "무단 접근", "redis", "mongodb", "mysql", "ftp", "smb", "rdp", "ssh",
		"docker", "kubernetes", "k8s", "nacos", "rabbitmq", "elasticsearch", "jenkins",
		"tomcat",
	}}
)

var dimByKey = map[string]testDimension{
	dimAuth.key: dimAuth, dimAuthz.key: dimAuthz, dimInjection.key: dimInjection,
	dimXSS.key: dimXSS, dimSSRF.key: dimSSRF, dimFile.key: dimFile,
	dimLogic.key: dimLogic, dimExposure.key: dimExposure, dimService.key: dimService,
}

func pickDimensions(keys ...string) []testDimension {
	out := make([]testDimension, 0, len(keys))
	for _, key := range keys {
		out = append(out, dimByKey[key])
	}
	return out
}

// dimensionsForAsset decides which problem domains a given asset should cover.
// HTTP-facing assets get the full web set; host-only assets get the service and
// exposure checks; apps get identity/business-logic checks.
func dimensionsForAsset(assetType, rawURL, serviceType string) []testDimension {
	switch {
	case assetType == "endpoint":
		return pickDimensions("authz", "injection", "xss", "ssrf", "file", "logic")
	case rawURL != "" || serviceType == "http" || serviceType == "https":
		return pickDimensions("auth", "authz", "injection", "xss", "ssrf", "file", "logic", "exposure")
	case assetType == "app":
		return pickDimensions("auth", "authz", "logic", "exposure")
	default:
		return pickDimensions("service", "exposure")
	}
}

// mentionsDimension reports whether text names the dimension. Word boundaries
// apply only to ASCII aliases; Korean aliases are plain substrings.
func mentionsDimension(text, alias string) bool {
	for offset := 0; ; {
		i := strings.Index(text[offset:], alias)
		if i < 0 {
			return false
		}
		i += offset
		startOK := alias[0] >= 0x80 || i == 0 || !isASCIINameByte(text[i-1])
		end := i + len(alias)
		endOK := true
		if alias[len(alias)-1] < 0x80 {
			endOK = end >= len(text) || !isASCIINameByte(text[end])
		}
		if startOK && endOK {
			return true
		}
		offset = i + 1
	}
}

func isASCIINameByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

func testedDimensions(text string, dims []testDimension) []string {
	text = strings.ToLower(text)
	tested := make([]string, 0, len(dims))
	for _, dim := range dims {
		for _, alias := range dim.aliases {
			if mentionsDimension(text, alias) {
				tested = append(tested, dim.key)
				break
			}
		}
	}
	return tested
}

const classCoverageAssetCap = 10

type classAssetAgg struct {
	id          int64
	typ         string
	label       string
	rawURL      string
	serviceType string
	text        strings.Builder
}

// TaskClassCoverage computes the problem-domain matrix for the current task and
// its direct source tasks. It reuses the same scope/target CTEs as asset
// coverage, so the denominator is the same set the operator sees.
func (s *AssetStore) TaskClassCoverage(taskID int64) (*ClassCoverage, error) {
	out := &ClassCoverage{Dimensions: []ClassDimensionCoverage{}, Assets: []AssetClassCoverage{}}
	if taskID <= 0 {
		return out, nil
	}
	rows, err := s.db.Query(`WITH `+contextCoverageCTE+`
SELECT t.id, t.type, t.label, COALESCE(a.url,''), COALESCE(a.service_type,''),
       COALESCE(left(f.vulnclass,120),''), COALESCE(left(f.name,300),''), COALESCE(left(f.summary,1200),''),
       COALESCE(left(en.payload->>'summary', 600), '')
FROM target t
JOIN assets a ON a.id = t.id
LEFT JOIN exploration_anchors ea ON ea.asset_id = t.id
LEFT JOIN exploration_nodes en ON en.id = ea.node_id
     AND en.exploration_id IN (SELECT exploration_id FROM context_tasks)
LEFT JOIN findings f ON f.node_id = ea.node_id
ORDER BY t.id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	aggs := map[int64]*classAssetAgg{}
	var order []int64
	for rows.Next() {
		var id int64
		var typ, label, rawURL, serviceType, vulnClass, name, summary, factSummary string
		if err := rows.Scan(&id, &typ, &label, &rawURL, &serviceType, &vulnClass, &name, &summary, &factSummary); err != nil {
			return nil, err
		}
		agg := aggs[id]
		if agg == nil {
			agg = &classAssetAgg{id: id, typ: typ, label: label, rawURL: rawURL, serviceType: serviceType}
			aggs[id] = agg
			order = append(order, id)
		}
		for _, part := range []string{vulnClass, name, summary, factSummary} {
			if part != "" {
				agg.text.WriteString(part)
				agg.text.WriteByte('\n')
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	dimTotals := map[string]*ClassDimensionCoverage{}
	dimOrder := []string{}
	candidates := []AssetClassCoverage{}
	for _, id := range order {
		agg := aggs[id]
		dims := dimensionsForAsset(agg.typ, agg.rawURL, agg.serviceType)
		if len(dims) == 0 {
			continue
		}
		out.AssetsTotal++
		tested := testedDimensions(agg.text.String(), dims)
		testedSet := map[string]bool{}
		for _, key := range tested {
			testedSet[key] = true
		}
		for _, dim := range dims {
			total := dimTotals[dim.key]
			if total == nil {
				total = &ClassDimensionCoverage{Key: dim.key, Label: dim.label}
				dimTotals[dim.key] = total
				dimOrder = append(dimOrder, dim.key)
			}
			total.Total++
			if testedSet[dim.key] {
				total.Tested++
			}
		}
		missing := make([]string, 0, len(dims))
		for _, dim := range dims {
			if !testedSet[dim.key] {
				missing = append(missing, dim.key)
			}
		}
		if len(missing) > 0 {
			candidates = append(candidates, AssetClassCoverage{
				AssetID: agg.id, Label: agg.label, Type: agg.typ, Tested: tested, Missing: missing,
			})
		}
	}

	// Prefer HTTP-facing assets before host-only ones, then the widest gap.
	sort.SliceStable(candidates, func(i, j int) bool {
		left, right := aggs[candidates[i].AssetID], aggs[candidates[j].AssetID]
		leftHostOnly, rightHostOnly := isHostOnly(left), isHostOnly(right)
		if leftHostOnly != rightHostOnly {
			return !leftHostOnly
		}
		if len(candidates[i].Missing) != len(candidates[j].Missing) {
			return len(candidates[i].Missing) > len(candidates[j].Missing)
		}
		return candidates[i].AssetID < candidates[j].AssetID
	})
	out.AssetsWithGaps = len(candidates)
	if len(candidates) > classCoverageAssetCap {
		candidates = candidates[:classCoverageAssetCap]
		out.Truncated = true
	}
	out.Assets = candidates
	for _, key := range dimOrder {
		out.Dimensions = append(out.Dimensions, *dimTotals[key])
	}
	sort.SliceStable(out.Dimensions, func(i, j int) bool {
		return out.Dimensions[i].Key < out.Dimensions[j].Key
	})
	return out, nil
}

func isHostOnly(agg *classAssetAgg) bool {
	return agg.typ != "endpoint" && agg.rawURL == "" && agg.serviceType != "http" && agg.serviceType != "https"
}

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// assetInterceptCandidates 는 삽입할 자산 입력 항목 하나에서 도메인/IP/URL 후보 문자열을 뽑아 자산 차단 매칭에 쓴다.
// URL 의 host 를 분리해 분류하므로 「URL 만 있는」 서비스/엔드포인트 자산도 도메인/IP 규칙에 걸릴 수 있다.
func assetInterceptCandidates(item assetInputItem) (domains, ips, urls []string) {
	add := func(dst *[]string, s string) {
		if s = strings.TrimSpace(s); s != "" {
			*dst = append(*dst, s)
		}
	}
	add(&domains, item.Domain)
	for _, d := range item.BoundDomains {
		add(&domains, d)
	}
	add(&ips, item.IP)
	add(&ips, item.ServiceIP)
	add(&urls, item.URL)
	if item.URL != "" {
		if u, err := url.Parse(item.URL); err == nil {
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

// assetInputLabel 은 삽입할 자산 하나의 짧은 식별자를 반환하며 차단 안내 메시지에 쓴다.
func assetInputLabel(item assetInputItem) string {
	typ := strings.TrimSpace(item.Type)
	var target string
	switch {
	case strings.TrimSpace(item.Domain) != "":
		target = strings.TrimSpace(item.Domain)
	case strings.TrimSpace(item.URL) != "":
		target = strings.TrimSpace(item.URL)
	case strings.TrimSpace(item.IP) != "":
		target = strings.TrimSpace(item.IP)
	case strings.TrimSpace(item.ServiceIP) != "":
		target = strings.TrimSpace(item.ServiceIP)
	default:
		target = "(알 수 없음)"
	}
	if typ != "" {
		return fmt.Sprintf("[%s] %s", typ, target)
	}
	return target
}

// =====================================================================
// Unified asset insertion tools
// =====================================================================

// SetAssetStore wires the asset store and company store onto this ToolSet
// so the insert_assets, add_company_scope, and list_assets tools are active.
func (t *ToolSet) SetAssetStore(as *db.AssetStore, cs *db.CompanyStore) {
	t.as = as
	t.cs = cs
}

// assetInputItem is one element of the insert_assets "assets" array.
type assetInputItem struct {
	Type string `json:"type"` // root_domain|ip|subdomain|app|service|endpoint

	// ---- root_domain / subdomain ----
	Domain      string   `json:"domain"`
	ICP         string   `json:"icp"`
	RecordType  string   `json:"record_type"`
	RecordValue []string `json:"record_value"`

	// ---- ip ----
	IP           string           `json:"ip"`
	BoundDomains []string         `json:"bound_domains"`
	OpenPorts    []db.PortService `json:"open_ports"`

	// ---- app ----
	AppName     string `json:"app_name"`
	BundleID    string `json:"bundle_id"`
	Category    string `json:"category"`
	Description string `json:"description"`
	AppICP      string `json:"app_icp"`
	CompanyID   *int64 `json:"company_id"` // explicit company link (app only; others auto-attribute via scope)

	// ---- service (http) ----
	URL           string           `json:"url"`
	Technologies  []string         `json:"technologies"`
	StatusCode    *int             `json:"status_code"`
	ContentLength *int64           `json:"content_length"`
	PageTitle     string           `json:"page_title"`
	FaviconMMH3   string           `json:"favicon_mmh3"`
	Auth          []map[string]any `json:"auth"`
	ServiceName   string           `json:"service_name"`
	ServiceIP     string           `json:"service_ip"` // optional enrichment IP

	// ---- service (other) ----
	Port  int    `json:"port"`
	Proto string `json:"proto"`

	// ---- endpoint ----
	Method string           `json:"method"`
	Params []map[string]any `json:"params"`
}

// insertAssets is the unified insert_assets agent tool.
func (t *ToolSet) insertAssets() actool.CoreTool {
	return writeTool(
		"insert_assets",
		"새로 발견한 자산을 일괄 등록합니다. 한 번에 여러 타입을 혼합할 수 있습니다(type은 열거값 참조).\n"+
			"타입별 필수 필드: root_domain→domain; ip→ip(IPv4/IPv6여야 하며 호스트명 불가); subdomain→domain; app→app_name; service(HTTP)→url; service(비HTTP)→service_name+port(ip/domain 중 최소 하나 입력); endpoint→url+method. 기타 필드의 의미는 각 설명을 참조합니다.\n"+
			"auth/technologies/params는 추가 병합(append) 방식이며 기존 값을 덮어쓰지 않습니다.\n"+
			"반환값: {results:[{index,id,type}], errors:[{index,error}]}",
		obj(map[string]any{
			// task_id 는 모델에 노출하지 않는다: worker 가 어느 task 에 속하는지는 프로그램이 SetTaskID 로 확정한다(handler 참고).
			"assets": map[string]any{
				"type":        "array",
				"description": "자산 배열. 각 원소가 자산 레코드 하나에 대응합니다",
				"items": obj(map[string]any{
					"type": map[string]any{
						"type":        "string",
						"enum":        []string{"root_domain", "ip", "subdomain", "app", "service", "endpoint"},
						"description": "자산 유형",
					},
					// root_domain / subdomain
					"domain":      str("루트 도메인 또는 서브도메인(root_domain/subdomain 필수)"),
					"icp":         str("ICP 등록번호(선택)"),
					"record_type": str("DNS 레코드 유형: A/AAAA/CNAME/MX 등(subdomain 선택)"),
					"record_value": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "DNS 레코드 값 목록(subdomain 선택, 예: [\"1.2.3.4\",\"2.3.4.5\"])",
					},
					// ip
					"ip": str("IP 주소. 반드시 IPv4/IPv6 주소여야 하며 호스트명은 넣을 수 없습니다(호스트명은 type=subdomain 의 domain 필드 사용). ip 유형은 필수, service/endpoint 유형은 IP 연결용으로 넣을 수 있습니다"),
					"bound_domains": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "이 IP 에 묶인 도메인 목록(ip 유형 선택)",
					},
					"open_ports": map[string]any{
						"type":        "array",
						"description": "열린 포트 목록(ip 유형 선택)",
						"items": obj(map[string]any{
							"port":    intp("포트 번호"),
							"service": str("서비스 이름, 예: http/ssh/mysql 등(선택)"),
						}, "port"),
					},
					// app
					"app_name":    str("앱 이름(app 유형 필수)"),
					"bundle_id":   str("Bundle ID(app 유형 선택)"),
					"category":    str("앱 분류(선택)"),
					"description": str("앱 설명(선택)"),
					"app_icp":     str("앱 ICP 등록(선택)"),
					"company_id":  intp("소속 기업 id(app 유형 선택. app 은 scope 로 자동 귀속되지 않으므로 명시해야 합니다. id 는 add_company_scope 가 반환)"),
					// service (http)
					"url":         str("프로토콜과 포트를 포함한 전체 URL(HTTP 서비스 필수. service_type 은 자동으로 http)"),
					"status_code": intp("HTTP 응답 상태 코드, 예: 200/301/403/404(선택)"),
					"content_length": map[string]any{
						"type":        "integer",
						"description": "HTTP 응답 본문 바이트 수(선택)",
					},
					"page_title":   str("페이지 <title> 내용(선택)"),
					"favicon_mmh3": str("favicon MMH3 해시(선택)"),
					"technologies": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string"},
						"description": "지문/기술 스택 목록, 예: [\"Nginx\",\"Vue\",\"Bootstrap\"](선택)",
					},
					"auth": map[string]any{
						"type":        "array",
						"description": "발견한 인증 정보 목록. 각 항목에 type/username/password 등 필드 포함(선택, 덮어쓰지 않고 추가)",
						"items":       map[string]any{"type": "object"},
					},
					// service (other, HTTP 아님)
					"service_name": str("서비스 이름, 예: ssh/mysql/redis(HTTP 가 아닌 service 는 필수)"),
					"port":         intp("포트 번호(HTTP 가 아닌 service 는 필수)"),
					// endpoint
					"method": str("HTTP 메서드: GET/POST/PUT/PATCH/DELETE 등(endpoint 필수)"),
					"params": map[string]any{
						"type":        "array",
						"description": "요청 파라미터 목록. 각 항목에 location(query/body/header/path)/name/value/type 포함(선택, 덮어쓰지 않고 추가)",
						"items":       map[string]any{"type": "object"},
					},
				}, "type"),
			},
		}, "assets"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("insert_assets 가 활성화되지 않았습니다: AssetStore 가 초기화되지 않음"), nil
			}
			var a struct {
				Assets []assetInputItem `json:"assets"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf("invalid input: " + err.Error()), nil
			}
			// task_id 는 프로그램이 확정한다(worker: SetTaskID). 모델 입력은 받지 않는다 — 모델이 빠뜨리거나 잘못 넘겨
			// 자산이 작업에 귀속되지 않거나 엉뚱한 작업에 귀속되는 것을 막는다. 작업 컨텍스트가 없는 호출자(auto/pentest/chat)는 t.taskID=0.
			taskID := t.taskID

			type result struct {
				Index int    `json:"index"`
				ID    int64  `json:"id"`
				Type  string `json:"type"`
			}
			type errEntry struct {
				Index int    `json:"index"`
				Error string `json:"error"`
			}

			var results []result
			var errs []errEntry

			// 자산 게이트 규칙은 한 번에 불러온다. 읽기에 실패하면 판정을 건너뛴다(삽입은 막지 않음).
			// 차단 규칙 = 전역 ∪ 작업 수준 block, 허용 규칙 = 작업 수준 allow.
			blockRules, _ := t.as.ListAssetInterceptRules()
			var allowRules []db.AssetInterceptRule
			if t.taskID > 0 {
				if tb, ta, err := t.as.TaskInterceptRulesSplit(t.taskID); err == nil {
					blockRules = append(blockRules, tb...)
					allowRules = ta
				}
			}

			for i, item := range a.Assets {
				// 자산 게이트: 차단을 먼저, 허용을 나중에 본다. 거부된 자산은 삽입하지 않는다(Upsert 와 이후 부수 효과 생략).
				domains, ips, urls := assetInterceptCandidates(item)
				if d := db.EvaluateAssetGate(blockRules, allowRules, domains, ips, urls); !d.Allowed {
					errs = append(errs, errEntry{
						Index: i,
						Error: fmt.Sprintf("자산 %s %s, 삽입이 금지되었습니다", assetInputLabel(item), d.Reason),
					})
					continue
				}

				typ := strings.TrimSpace(item.Type)
				var id int64
				var err error

				switch typ {
				case "root_domain":
					id, err = t.as.UpsertRootDomain(db.UpsertRootDomainReq{
						Domain: item.Domain,
						ICP:    item.ICP,
						TaskID: taskID,
					})

				case "ip":
					id, err = t.as.UpsertIP(db.UpsertIPReq{
						IP:           item.IP,
						BoundDomains: item.BoundDomains,
						OpenPorts:    item.OpenPorts,
						TaskID:       taskID,
					})

				case "subdomain":
					id, err = t.as.UpsertSubdomain(db.UpsertSubdomainReq{
						Domain:      item.Domain,
						RecordType:  item.RecordType,
						RecordValue: item.RecordValue,
						ICP:         item.ICP,
						TaskID:      taskID,
					})

				case "app":
					id, err = t.as.UpsertApp(db.UpsertAppReq{
						Name:        item.AppName,
						BundleID:    item.BundleID,
						Category:    item.Category,
						Description: item.Description,
						ICP:         item.AppICP,
						CompanyID:   item.CompanyID,
						TaskID:      taskID,
					})

				case "service":
					// distinguish HTTP vs other by presence of url
					if item.URL != "" {
						// agent may send "ip" or "service_ip" for the enrichment IP; accept both
						svcIP := item.ServiceIP
						if svcIP == "" {
							svcIP = item.IP
						}
						id, err = t.as.UpsertHTTPService(db.UpsertHTTPServiceReq{
							URL:           item.URL,
							Technologies:  item.Technologies,
							StatusCode:    item.StatusCode,
							ContentLength: item.ContentLength,
							PageTitle:     item.PageTitle,
							FaviconMMH3:   item.FaviconMMH3,
							Auth:          item.Auth,
							IP:            svcIP,
							TaskID:        taskID,
						})
					} else {
						id, err = t.as.UpsertOtherService(db.UpsertOtherServiceReq{
							Domain:      item.Domain,
							IP:          item.IP,
							Port:        item.Port,
							ServiceName: item.ServiceName,
							Auth:        item.Auth,
							TaskID:      taskID,
						})
					}

				case "endpoint":
					id, err = t.as.UpsertEndpoint(db.UpsertEndpointReq{
						URL:    item.URL,
						Method: item.Method,
						Params: item.Params,
						IP:     item.ServiceIP,
						TaskID: taskID,
					})

				default:
					errs = append(errs, errEntry{Index: i, Error: "unknown type: " + typ})
					continue
				}

				if err != nil {
					errs = append(errs, errEntry{Index: i, Error: err.Error()})
					continue
				}
				results = append(results, result{Index: i, ID: id, Type: typ})
				t.writes.Assets++
				t.anchorOwner(id)
				if taskID > 0 {
					var sourceNodeID *int64
					if t.ownerNode > 0 {
						nodeID := t.ownerNode
						sourceNodeID = &nodeID
					}
					summary := "Agent 가 insert_assets 로 등록"
					if t.ownerNode > 0 {
						summary = fmt.Sprintf("Worker 의도 #%d 이 insert_assets 로 등록", t.ownerNode)
					}
					_ = t.as.SetTaskAssetSource(taskID, id, "agent", summary, sourceNodeID)
				}
				// 테스트 범위 자동 편입(source='auto'): worker 가 최상위에서 명시적으로 삽입한 이 항목에만, 그
				// 유형에 맞는 보수적 범위를 추가한다. side-effect 로 파생된 자산은 여기를 거치지 않으므로 범위가 무작정 커지지 않는다. taskID=0 이면 동작 없음.
				// 커버리지 스위치와 무관하다: task_scope 는 작업의 범위 경계(list/조회의 필터 기준)이고,
				// 커버리지 스위치는 이를 분모로 지표를 계산할지만 정할 뿐, 범위 자체를 쌓을지는 정하지 않는다.
				{
					svcIP := item.ServiceIP
					if svcIP == "" {
						svcIP = item.IP
					}
					_ = t.as.AddAutoScope(taskID, typ, item.Domain, item.URL, svcIP)
				}
			}

			return jsonResult(map[string]any{
				"results": results,
				"errors":  errs,
			})
		},
	)
}

// addCompanyScope writes to company_scope table and triggers asset attribution.
func (t *ToolSet) addCompanyScope() actool.CoreTool {
	return writeTool(
		"add_company_scope",
		"도메인/IP/CIDR/ICP 등록/기업 키워드를 특정 회사의 【자산 범위】에 추가합니다 — 도메인, 네트워크, ICP는 일치하는 자산을 자동으로 귀속시키며, 키워드는 Agent에게 범위 힌트로만 제공됩니다.\n"+
			"회사명은 유일합니다: company가 없으면 신규 생성하고, 있으면 재사용합니다(범위만 병합).\n"+
			"scope는 한 줄에 하나씩 작성하며, 시스템이 자동으로 인식합니다: 루트 도메인 / URL / 단일 IP / CIDR 대역 / ICP 등록 / 기업 키워드.\n"+
			"reason에 반드시 귀속 근거(whois/인증서/ASN 등)를 설명합니다.\n"+
			"가드레일: 네이키드 TLD와 과도하게 넓은 대역을 거부합니다(IPv4 프리픽스는 /16-/32, IPv6 프리픽스는 /32-/128 이어야 함). 유효하지 않은 행은 건너뛰며 errors로 반환합니다.",
		obj(map[string]any{
			"company": str("회사명(없으면 새로 만들고 있으면 재사용. 이름은 유일)"),
			"scope":   str("자산 범위, 한 줄에 하나: 도메인 / URL / IP / CIDR / ICP 등록 / 기업 키워드"),
			"reason":  str("귀속 근거(증거/출처). 반드시 입력"),
			"logo":    str("회사 아이콘 URL(선택. 회사를 새로 만들 때만 적용)"),
		}, "company", "scope"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.cs == nil {
				return actool.Errorf("add_company_scope 가 활성화되지 않았습니다: CompanyStore 가 초기화되지 않음"), nil
			}
			var a struct {
				Company string `json:"company"`
				Scope   string `json:"scope"`
				Reason  string `json:"reason"`
				Logo    string `json:"logo"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if strings.TrimSpace(a.Company) == "" {
				return actool.Errorf("company 는 비워 둘 수 없습니다"), nil
			}
			companyID, _, err := t.cs.UpsertCompany(a.Company, a.Logo)
			if err != nil {
				return actool.Errorf("회사 생성/조회 실패: " + err.Error()), nil
			}
			lines := splitLines(a.Scope)
			added, skipped, invalid, errMsgs := t.cs.AddScope(companyID, lines, a.Reason)
			out := map[string]any{
				"company_id": companyID,
				"added":      added,
				"skipped":    skipped,
				"invalid":    invalid,
			}
			if len(errMsgs) > 0 {
				out["errors"] = errMsgs
			}
			return jsonResult(out)
		},
	)
}

// addTaskScope lets the plan agent add test scope to THE CURRENT TASK — the coverage
// denominator and the task's authorization edge. Worker discoveries are auto-scoped
// (precise host) by insertAssets; this tool is for DELIBERATELY WIDENING: pull a whole
// root domain or whole company into scope, or add a specific subdomain / ip.
func (t *ToolSet) addTaskScope() actool.CoreTool {
	return writeTool(
		"add_task_scope",
		"테스트 범위를 【본 작업】에 추가합니다 — 이는 본 작업의 인가 경계이며, 동시에 자산 테스트 커버리지의 분모입니다.\n"+
			"kind 지원값: company(회사명 전체 자산) / root_domain(모든 서브도메인을 포함한 전체 루트 도메인) / subdomain(단일 정확한 서브도메인) / ip / cidr / icp / keyword.\n"+
			"설명: worker가 개별적으로 접한 호스트는 시스템이 【자동으로】 범위에 추가합니다(정확한 서브도메인). 본 도구는 【능동적으로 범위를 확대】하는 용도입니다 — 전체 루트 도메인/전체 회사를 편입하거나, 특정 서브도메인/IP를 보충합니다.\n"+
			"value: company는 회사명 또는 id를 전달합니다(회사가 이미 존재해야 함). root_domain/subdomain은 도메인을 전달합니다. ip/cidr는 IP 또는 대역을 전달합니다. icp/keyword는 등록번호 또는 기업 키워드를 전달합니다.\n"+
			"reason에 반드시 근거를 설명합니다(감사 가능). 여러 건은 entries 배열을 사용합니다.",
		obj(map[string]any{
			"entries": map[string]any{"type": "array", "description": "배치: [{kind, value}]. kind∈company/root_domain/subdomain/ip/cidr/icp/keyword.", "items": map[string]any{"type": "object"}},
			"kind":    str("[단일] company / root_domain / subdomain / ip / cidr / icp / keyword"),
			"value":   str("[단일] 회사명 또는 id / 도메인 / IP / CIDR / ICP / 키워드"),
			"reason":  str("추가 근거(감사용). 반드시 입력"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("add_task_scope 가 활성화되지 않았습니다: AssetStore 가 초기화되지 않음"), nil
			}
			if t.taskID <= 0 {
				return actool.Errorf("add_task_scope 에는 작업 컨텍스트가 필요합니다(현재 task 없음)"), nil
			}
			type scopeEntry struct {
				Kind  string `json:"kind"`
				Value string `json:"value"`
			}
			var a struct {
				Entries    []scopeEntry `json:"entries"`
				scopeEntry              // 단일 모드
				Reason     string       `json:"reason"`
			}
			_ = json.Unmarshal(in, &a)
			items := a.Entries
			if len(items) == 0 {
				items = []scopeEntry{a.scopeEntry}
			}
			var added []map[string]any
			errs := map[string]string{}
			for i, e := range items {
				ts, err := t.as.AddAgentScope(t.taskID, strings.TrimSpace(e.Kind), e.Value, a.Reason, "agent")
				if err != nil {
					errs[strconv.Itoa(i)] = err.Error()
					continue
				}
				added = append(added, map[string]any{"kind": ts.Kind, "domain": ts.Domain, "net": ts.Net, "value": ts.Value, "company_id": ts.CompanyID})
			}
			out := map[string]any{"added": added}
			if len(errs) > 0 {
				out["errors"] = errs
			}
			return jsonResult(out)
		},
	)
}

// listUntestedAssets lets the plan agent pull the current + directly inherited
// scope's not-yet-tested assets on demand (filter by type, paginated).
func (t *ToolSet) listUntestedAssets() actool.CoreTool {
	return readTool(
		"list_untested_assets",
		"【본 작업 및 직접 연관된 작업】 범위 내에서 아직 사실 앵커로 커버되지 않은 자산을 조회합니다(연관 범위는 읽기 전용이며, 추가 테스트 여부를 판단하는 참고용일 뿐 결정을 대신하지 않음).\n"+
			"자산 타입으로 선택적으로 필터링할 수 있습니다: root_domain/subdomain/service/app/endpoint/ip.\n"+
			"페이지네이션: page는 1부터 시작, page_size 기본값 10. 반환값 {assets:[{id,type,label}], total, page, page_size}. 작업 컨텍스트에서만 사용할 수 있습니다.",
		obj(map[string]any{
			"type":      str("자산 유형 필터(선택): root_domain/subdomain/service/app/endpoint/ip"),
			"page":      intp("페이지 번호, 1부터(기본 1)"),
			"page_size": intp("페이지당 개수(기본 10)"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("list_untested_assets 가 활성화되지 않았습니다: AssetStore 가 초기화되지 않음"), nil
			}
			if t.taskID <= 0 || t.ts == nil {
				return actool.Errorf("list_untested_assets 에는 작업 컨텍스트가 필요합니다"), nil
			}
			var a struct {
				Type     string `json:"type"`
				Page     int    `json:"page"`
				PageSize int    `json:"page_size"`
			}
			_ = json.Unmarshal(in, &a)
			if a.Page <= 0 {
				a.Page = 1
			}
			if a.PageSize <= 0 {
				a.PageSize = 10
			}
			offset := (a.Page - 1) * a.PageSize
			assets, total, err := t.as.ListUntestedAssetsWithSources(t.taskID, strings.TrimSpace(a.Type), a.PageSize, offset)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return jsonResult(map[string]any{
				"assets": assets, "total": total, "page": a.Page, "page_size": a.PageSize,
			})
		},
	)
}

// listAssets lets an agent query the asset table.
func (t *ToolSet) listAssets() actool.CoreTool {
	return readTool(
		"list_assets",
		"자산 라이브러리를 조회합니다: DSL 표현식 검색 또는 id/ids 직접 지정, 페이지네이션 지원. 【본 작업 및 직접 연관된 작업】의 테스트 범위 내 자산만 반환합니다.\n"+
			"DSL: field=value 퍼지(ILIKE) | field==value 정확 일치 | field!=value 제외 | 숫자 필드는 > >= < <= 지원 | 단어만 입력하면 전문 퍼지 검색; AND/OR 조합(AND가 우선순위 높음), 괄호로 그룹화 가능. 자산 타입은 독립된 type 파라미터를 사용하며 DSL에 쓰지 않습니다.\n"+
			"id/ids를 전달하지 않을 때 dsl은 비어 있으면 안 됩니다(무조건 전체 조회는 허용하지 않음).\n"+
			"사용 가능한 필드: domain(루트/서브/서비스 도메인), root_domain, ip, url, page_title, icp, service_name, app_name, method(예: GET/POST), service_type(http|other), record_type(예: A/CNAME), technology(배열, =는 퍼지 ==는 정확), port/status_code/company_id(정수).\n"+
			"예시: status_code>=400 AND technology=shiro ; (port==80 OR port==443) AND technology=nginx",
		obj(map[string]any{
			"dsl":    str(`DSL 조회 표현식(문법/필드는 도구 설명 참고). id/ids 를 넘기지 않으면 비어 있으면 안 됩니다.`),
			"type":   str("자산 유형 필터: root_domain|ip|subdomain|app|service|endpoint(독립 필드로 dsl 과 함께 쓸 수 있음. type 만으로는 조회할 수 없고 dsl 이 필요)"),
			"id":     intp("자산 id 하나로 직접 조회(선택, dsl/type 과 함께 쓸 수 없음)"),
			"ids":    map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "여러 자산 id 로 직접 조회(선택, dsl/type 과 함께 쓸 수 없음)"},
			"limit":  intp("반환 상한, 기본 10(선택)"),
			"offset": intp("페이지 오프셋, 기본 0(선택)"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.as == nil {
				return actool.Errorf("list_assets 가 활성화되지 않았습니다: AssetStore 가 초기화되지 않음"), nil
			}
			var a struct {
				DSL    string  `json:"dsl"`
				Type   string  `json:"type"`
				ID     int64   `json:"id"`
				IDs    []int64 `json:"ids"`
				Limit  int     `json:"limit"`
				Offset int     `json:"offset"`
			}
			_ = json.Unmarshal(in, &a)
			if a.Limit <= 0 {
				a.Limit = 10
			}

			var assets []*db.Asset
			var err error
			switch {
			case a.ID > 0:
				assets, err = t.as.GetByIDsInScope(t.taskID, []int64{a.ID})
			case len(a.IDs) > 0:
				assets, err = t.as.GetByIDsInScope(t.taskID, a.IDs)
			case a.DSL != "":
				assets, err = t.as.QueryDSLInScope(a.DSL, a.Type, t.taskID, a.Limit, a.Offset)
			default:
				return actool.Errorf("id/ids 를 넘기지 않으면 dsl 은 비워 둘 수 없습니다: 조건 없이 전체 자산을 조회할 수 없으니 조회 조건을 주세요"), nil
			}
			if err != nil {
				return actool.Errorf("DSL 오류: " + err.Error()), nil
			}
			return jsonResult(map[string]any{
				"count":  len(assets),
				"assets": assets,
			})
		},
	)
}

// listCompanies lets an agent enumerate companies (기업) with their scope + asset count.
func (t *ToolSet) listCompanies() actool.CoreTool {
	return readTool(
		"list_companies",
		"자산 라이브러리 내의 【기업/회사】와 그 자산 범위(scope) 및 귀속된 자산 수를 나열합니다. 어떤 회사가 있는지 확인하고 "+
			"company_id를 얻는 데 사용합니다(insert_assets에서 app 연결, list_assets에서 company_id로 필터링할 때 사용). "+
			"search를 선택적으로 전달해 회사명을 퍼지 필터링할 수 있습니다(대소문자 구분 없음). 비워두면 전체를 반환합니다.",
		obj(map[string]any{
			"search": str("회사명 퍼지 필터(선택, 대소문자 구분 없음). 비우면 전체 반환"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.cs == nil {
				return actool.Errorf("list_companies 가 활성화되지 않았습니다: CompanyStore 가 초기화되지 않음"), nil
			}
			var a struct {
				Search string `json:"search"`
			}
			_ = json.Unmarshal(in, &a)
			cos, err := t.cs.ListCompanies()
			if err != nil {
				return actool.Errorf("회사 조회 실패: " + err.Error()), nil
			}
			q := strings.ToLower(strings.TrimSpace(a.Search))
			type companyOut struct {
				ID         int64    `json:"id"`
				Name       string   `json:"name"`
				AssetCount int      `json:"asset_count"`
				Scope      []string `json:"scope"`
			}
			out := make([]companyOut, 0, len(cos))
			for _, c := range cos {
				if q != "" && !strings.Contains(strings.ToLower(c.Name), q) {
					continue
				}
				scope := make([]string, 0, len(c.Scope))
				for _, r := range c.Scope {
					scope = append(scope, r.Raw)
				}
				out = append(out, companyOut{ID: c.ID, Name: c.Name, AssetCount: c.AssetCount, Scope: scope})
			}
			return jsonResult(map[string]any{"count": len(out), "companies": out})
		},
	)
}

// splitLines splits a multi-line string into non-empty trimmed lines.
func splitLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// WorkerTools returns the tool set for a work agent.
func (t *ToolSet) WorkerTools() []actool.CoreTool {
	return []actool.CoreTool{
		// list_findings 유지: 취약점 보고 전에 본 작업의 확인된 취약점을 먼저 조회해 같은 취약점을 중복 보고하지 않게 한다.
		t.listFindings(),
		t.addFinding(), t.recordFact(),
		// asset management (handlers guard nil store internally)。
		// add_company_scope 는 worker 에 주지 않는다: 기업 자산 범위 정의는 계획/메인/Auto 의 몫이며, worker 는 탐색만 실행한다.
		t.insertAssets(), t.listAssets(),
		// work 간 돌아보기: worker 도 다른 work 의 관찰을 재사용해 중복 작업을 피할 수 있다.
		// search_all_worker_traces: intent_id 를 몰라도 키워드로 전역에서 일치 단계를 찾는다.
		// get_worker_trace: 특정 work 를 정한 뒤 단계 나열/그 안에서 검색/전체 내용 조회.
		t.searchAllWorkerTraces(), t.getWorkerTrace(),
		// node_detail: worker 가 intent_id/노드 id 를 알면 그 노드의 전체 상세를 조회할 수 있다(위의 돌아보기와 함께).
		t.nodeDetail(),
		// 다음 도구는 여전히 worker 에 【주지 않고】 planner/main 에만 둔다(컨텍스트 읽기, work 간 회고는 계획의 몫이고,
		// worker 는 의도 하나의 실행과 결과 기록만 한다): list_facts / list_companies / list_worker_traces.
	}
}

// MainAgentTools returns the human-interface tool set.
func (t *ToolSet) MainAgentTools() []actool.CoreTool {
	return []actool.CoreTool{
		t.graphOverview(), t.listFindings(), t.listFacts(), t.nodeDetail(),
		t.expandDigest(), // cold-digest §6.1
		t.getWorkerOutput(), t.getWorkerTrace(), t.searchAllWorkerTraces(), t.addHint(), t.addIntent(),
		// steer_work: 사람이 실행 중인 의도(work)에 실시간으로 교정 지시를 넣을 수 있다(중단 없음, 진행 유지).
		t.steerWorkTool(),
		// set_goals: 사람이 실행 중에 본 작업에 새 최종 목표를 보탤 수 있다(플래너가 이에 따라 달성 여부를 다시 판단).
		t.setGoals(),
		// set_constraints: 사람이 실행 중에 본 작업의 운영 제약(allow/deny)을 보태거나 바꿔 planner/worker 의 탐색 경계를 정한다.
		t.setConstraints(),
		// asset management (handlers guard nil store internally)
		t.insertAssets(), t.addCompanyScope(), t.listAssets(),
		t.addFinding(), t.recordFact(),
		t.addTaskScope(),
		// list_untested_assets: 필요할 때 본 작업 범위 안 미테스트 자산(유형+페이지)을 조회해 보충 테스트를 스스로 결정.
		t.listUntestedAssets(),
	}
}

// AllDomainTools returns the union of all domain tools across all agent types,
// deduped by name (mainagent order wins). Used by the server to build a registry
// for injecting domain tools into agents (Auto, custom) that don't own a per-task
// ToolSet. The caller provides real stores; tools are callable at taskID=0 scope.
func (t *ToolSet) AllDomainTools() []actool.CoreTool {
	seen := map[string]bool{}
	var out []actool.CoreTool
	all := append(append(t.MainAgentTools(), t.PlannerTools()...), t.WorkerTools()...)
	for _, tool := range all {
		if !seen[tool.Name()] {
			seen[tool.Name()] = true
			out = append(out, tool)
		}
	}
	return out
}

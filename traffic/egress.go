package traffic

import (
	"fmt"
	"net"
	"strings"
)

// Egress modes. "off" keeps the historical record-only behaviour; "enforce"
// refuses any host not on the allowlist before a connection is attempted.
const (
	EgressOff     = "off"
	EgressEnforce = "enforce"
)

// egressMatcher decides whether a host may be reached. Matching rules:
//
//   - any host
//     example.com  exact host
//     .example.com example.com and every subdomain
//     10.0.0.0/8   any address inside the CIDR
//     203.0.113.7  exact IP
type egressMatcher struct {
	allowAll bool
	exact    map[string]bool
	suffixes []string
	nets     []*net.IPNet
}

func parseEgressAllow(list []string) *egressMatcher {
	m := &egressMatcher{exact: map[string]bool{}}
	for _, raw := range list {
		for _, item := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == ';' }) {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			switch {
			case item == "*":
				m.allowAll = true
			case strings.Contains(item, "/"):
				if _, n, err := net.ParseCIDR(item); err == nil {
					m.nets = append(m.nets, n)
				}
			case strings.HasPrefix(item, "."):
				m.suffixes = append(m.suffixes, strings.ToLower(item))
			default:
				host := strings.TrimSuffix(strings.ToLower(item), ".")
				m.exact[host] = true
			}
		}
	}
	return m
}

// Allowed reports whether the host may be reached. A bare host from the request
// may include a port; it is stripped before matching.
func (m *egressMatcher) Allowed(host string) bool {
	if m == nil {
		return false
	}
	if m.allowAll {
		return true
	}
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if ip := net.ParseIP(strings.Trim(h, "[]")); ip != nil {
		if m.exact[ip.String()] {
			return true
		}
		for _, n := range m.nets {
			if n.Contains(ip) {
				return true
			}
		}
	}
	// Strip a port, but not an IPv6 literal's colons.
	if i := strings.LastIndex(h, ":"); i > 0 && !strings.Contains(h, "]") && strings.Count(h, ":") == 1 {
		h = h[:i]
	}
	h = strings.TrimSuffix(h, ".")
	if m.exact[h] {
		return true
	}
	for _, suf := range m.suffixes {
		// ".example.com" matches "a.example.com" and "example.com" itself.
		if h == strings.TrimPrefix(suf, ".") || strings.HasSuffix(h, suf) {
			return true
		}
	}
	return false
}

// egressBlockBody is deliberately explicit that the block comes from the platform,
// not the target. A pentest agent that reads a bare 403 assumes a WAF and starts
// evasion attempts; this message tells it the operation is out of scope instead.
func egressBlockBody(host string) string {
	return fmt.Sprintf(`{"error":"egress blocked by ARTEX platform policy","host":%q,`+
		`"message":"【ARTEX 플랫폼 통제·비대상 방어】이 대상은 허가된 아웃바운드 화이트리스트에 없어 연결이 수립되지 않았습니다. `+
		`실행 정책에 이 호스트를 등록한 뒤 다시 시도하고, 우회를 시도하지 마세요."}`, host)
}

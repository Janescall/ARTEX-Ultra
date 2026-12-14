// Package notify 는 취약점 발견을 IM / 이메일로 푸시하는 채널 어댑터 계층을 구현한다.
//
// 계층: 이 패키지는 **리프 패키지**로 표준 라이브러리에만 의존한다. 데이터베이스도 server 도 모른다. 채널 설정은
// map[string]any 로 전달되고(notification_channels.config JSONB 열에 대응),
// 푸시할 내용은 Message 로 전달된다. 이렇게 나누면 서명 계산, UTF-8 자르기, 필터 매칭처럼
// 실제로 틀리기 쉬운 부분을 PostgreSQL 없이 단위 테스트할 수 있고, 호스트는 server 쪽에서 오케스트레이션만 하면 된다.
//
// 동시성 규약: Channel 구현은 반드시 **무상태**여야 한다. 같은 Channel 인스턴스가 여러 채널 설정
// (심지어 같은 채널의 여러 봇 인스턴스)에서 동시에 재사용되므로 모든 자격 증명은 cfg 인자로 전달하며,
// webhook URL 같은 것을 구현 자신의 필드에 캐시해서는 안 된다.
package notify

// 채널 유형 식별자. 값은 동시에 notification_channels.kind 의 허용 집합이며, server 쪽
// 화이트리스트로 검증한다(findings.status 와 같은 이유로 DB CHECK 를 쓰지 않아 채널 추가가 쉽다).
const (
	KindDingTalk = "dingtalk" // DingTalk 사용자 정의 봇
	KindFeishu   = "feishu"   // Feishu(Lark 포함) 사용자 정의 봇
	KindWeCom    = "wecom"    // WeCom(기업 위챗) 그룹 봇
	KindWebhook  = "webhook"  // 범용 Webhook: 메서드/헤더/JSON 템플릿 사용자 정의
	KindTelegram = "telegram" // Telegram Bot API
	KindEmail    = "email"    // SMTP 이메일
)

// 이벤트 유형. notification_events.kind 에 대응한다.
const (
	EventFindingCreated       = "finding_created"
	EventFindingStatusChanged = "finding_status_changed"
)

// InitKind 는 config 에서 kind 가 비어 있을 때의 기본값이다.
const InitKind = KindDingTalk

// severityRank 는 취약점 등급을 비교 가능한 서수로 매핑한다. 알 수 없는 등급은 0 을 반환하므로
// 어떤 min_severity 설정이든 알 수 없는 등급을 걸러 낸다 — 확실치 않으면 보내지 않아 오탐 도배를 막는다.
var severityRank = map[string]int{
	"low":      1,
	"medium":   2,
	"high":     3,
	"critical": 4,
}

// SeverityRank 는 등급의 서수를 반환한다. 알 수 없는 등급은 0 을 반환한다.
func SeverityRank(severity string) int { return severityRank[severity] }

// Lang, when wired by the server, returns the active user-facing output language
// ("en"/"ko"/"zh"/"es"/"ja") for the strings this leaf package renders into push /
// email messages (severity and status labels). Kept as an injected func so the
// package stays standard-library-only: it does not import config/db/server. nil
// (unit tests / standalone) → labelLang falls back to "ko", preserving the Korean
// localization golden tests.
var Lang func() string

func labelLang() string {
	if Lang != nil {
		switch v := Lang(); v {
		case "en", "ko", "zh", "es", "ja":
			return v
		}
	}
	return "ko"
}

// severityLabels / statusLabels hold the per-language display strings. "ko" keeps
// the exact Korean values the localization golden tests pin.
var severityLabels = map[string]map[string]string{
	"ko": {"critical": "🔴 심각", "high": "🟠 높음", "medium": "🟡 중간", "low": "🔵 낮음"},
	"en": {"critical": "🔴 Critical", "high": "🟠 High", "medium": "🟡 Medium", "low": "🔵 Low"},
	"zh": {"critical": "🔴 严重", "high": "🟠 高危", "medium": "🟡 中危", "low": "🔵 低危"},
	"es": {"critical": "🔴 Crítico", "high": "🟠 Alto", "medium": "🟡 Medio", "low": "🔵 Bajo"},
	"ja": {"critical": "🔴 重大", "high": "🟠 高", "medium": "🟡 中", "low": "🔵 低"},
}

var statusLabels = map[string]map[string]string{
	"ko": {"pending": "처리 대기", "in_progress": "처리 중", "confirmed": "확인됨", "resolved": "처리됨", "fixed": "수정됨", "false_positive": "오탐", "ignored": "무시", "duplicate": "중복", "risk_accepted": "위험 수용"},
	"en": {"pending": "Pending", "in_progress": "In progress", "confirmed": "Confirmed", "resolved": "Resolved", "fixed": "Fixed", "false_positive": "False positive", "ignored": "Ignored", "duplicate": "Duplicate", "risk_accepted": "Risk accepted"},
	"zh": {"pending": "待处理", "in_progress": "处理中", "confirmed": "已确认", "resolved": "已处理", "fixed": "已修复", "false_positive": "误报", "ignored": "忽略", "duplicate": "重复", "risk_accepted": "接受风险"},
	"es": {"pending": "Pendiente", "in_progress": "En curso", "confirmed": "Confirmado", "resolved": "Resuelto", "fixed": "Corregido", "false_positive": "Falso positivo", "ignored": "Ignorado", "duplicate": "Duplicado", "risk_accepted": "Riesgo aceptado"},
	"ja": {"pending": "対応待ち", "in_progress": "対応中", "confirmed": "確認済み", "resolved": "対応済み", "fixed": "修正済み", "false_positive": "誤検知", "ignored": "無視", "duplicate": "重複", "risk_accepted": "リスク受容"},
}

// SeverityLabel 은 이모지가 붙은 등급 이름(현재 출력 언어 기준)을 반환하며, 메시지 제목과 카드 색상에 쓰인다.
// 알 수 없는 등급은 지어내지 않고 그대로 돌려준다.
func SeverityLabel(severity string) string {
	if v, ok := severityLabels[labelLang()][severity]; ok {
		return v
	}
	return severity
}

// StatusLabel 은 처리 상태를 현재 출력 언어로 옮기며, 상태 변경 메시지에 쓰인다. 알 수 없는 상태는 그대로 돌려준다.
func StatusLabel(status string) string {
	if v, ok := statusLabels[labelLang()][status]; ok {
		return v
	}
	return status
}

// AtLeast 는 severity 가 min 기준에 도달했는지 판단한다. min 이 비어 있으면 기준이 없는 것으로 보고 모두 통과시킨다.
// 알 수 없는 severity 의 서수는 0 이라 비어 있지 않은 min 에는 모두 거부된다(severityRank 주석 참고).
func AtLeast(severity, min string) bool {
	if min == "" {
		return true
	}
	return SeverityRank(severity) >= SeverityRank(min)
}

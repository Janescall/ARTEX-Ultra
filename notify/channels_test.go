package notify

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

// singleMsg 는 따옴표와 줄바꿈이 들어간 단건 메시지를 만든다. 일부러 `"` 와 `\n` 을 포함한 제목/개요를 쓴다:
// 이것이 바로 템플릿 보간이 잘못된 JSON 을 가장 만들기 쉬운 입력이다.
func singleMsg() Message {
	return Message{
		Items: []Item{{
			FindingID: 42,
			Name:      `로그인 페이지 "SQL 인젝션" 위험`,
			VulnClass: "SQL 인젝션",
			Severity:  "high",
			Summary:   "파라미터 id\n필터링 안 됨 인젝션 발생",
			Assets:    []string{"a.example.com", "b.example.com"},
			DetailURL: "https://artex.local/function/findings/detail?id=42",
		}},
	}
}

// batchMsg 는 요약 메시지 한 배치를 만든다.
func batchMsg(n int) Message {
	m := Message{Batch: true, WindowMinutes: 30, HomeURL: "https://artex.local/function/findings"}
	for i := 0; i < n; i++ {
		m.Items = append(m.Items, Item{
			FindingID: int64(i + 1),
			Name:      "취약점" + itoa(i+1),
			VulnClass: "XSS",
			Severity:  "medium",
			Summary:   "반사형 크로스 사이트 스크립팅",
			Assets:    []string{"target.example.com"},
		})
	}
	return m
}

// capturePost 는 가짜 수신 측을 띄워, 받은 요청 본문과 헤더를 단언 함수로 넘긴다.
func capturePost(t *testing.T, respBody string, assert func(t *testing.T, body map[string]any, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("요청 본문이 올바른 JSON 이 아닙니다: %v\n원문: %s", err, raw)
			}
		}
		if assert != nil {
			assert(t, body, r)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, respBody)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDingTalkSendsActionCardWhenLinkPresent(t *testing.T) {
	srv := capturePost(t, `{"errcode":0,"errmsg":"ok"}`, func(t *testing.T, body map[string]any, _ *http.Request) {
		if body["msgtype"] != "actionCard" {
			t.Fatalf("상세 링크가 있으면 actionCard 를 보내야 하는데, %v 를 얻었습니다", body["msgtype"])
		}
		card, _ := body["actionCard"].(map[string]any)
		if card["singleURL"] != "https://artex.local/function/findings/detail?id=42" {
			t.Errorf("상세 링크가 사라졌습니다: %v", card["singleURL"])
		}
	})
	if _, err := (dingTalkChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL}, singleMsg()); err != nil {
		t.Fatalf("전송 실패: %v", err)
	}
}

func TestDingTalkFallsBackToMarkdownForBatch(t *testing.T) {
	srv := capturePost(t, `{"errcode":0,"errmsg":"ok"}`, func(t *testing.T, body map[string]any, _ *http.Request) {
		if body["msgtype"] != "markdown" {
			t.Fatalf("요약 메시지는 markdown 을 보내야 하는데, %v 를 얻었습니다", body["msgtype"])
		}
		md, _ := body["markdown"].(map[string]any)
		if !strings.Contains(md["text"].(string), "최근 30분간") {
			t.Errorf("요약 본문에 시간 창이 없습니다: %v", md["text"])
		}
	})
	if _, err := (dingTalkChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL}, batchMsg(3)); err != nil {
		t.Fatalf("전송 실패: %v", err)
	}
}

// TestDingTalkBusinessErrorIsPermanent 는 'HTTP 200 이지만 errcode 가 0 이 아님' 판정을 고정한다.
// errcode 를 확인하지 않으면 전송 실패를 성공으로 기록한다 — 중국 IM 플랫폼들에 공통된 함정이다.
func TestDingTalkBusinessErrorIsPermanent(t *testing.T) {
	srv := capturePost(t, `{"errcode":310000,"errmsg":"keywords not in content"}`, nil)
	_, err := (dingTalkChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL}, singleMsg())
	if err == nil {
		t.Fatal("errcode 가 0 이 아니면 오류를 내야 합니다")
	}
	if !IsPermanent(err) {
		t.Fatalf("키워드 불일치는 설정 오류이므로 영구 실패로 표시해야 하는데, %v 를 얻었습니다", err)
	}
	if !strings.Contains(err.Error(), "310000") {
		t.Errorf("오류 메시지에 플랫폼 오류 코드가 들어 있어야 하는데, %v 를 얻었습니다", err)
	}
}

func TestWeComTruncatesCJKWithinByteLimit(t *testing.T) {
	var contentLen int
	srv := capturePost(t, `{"errcode":0,"errmsg":"ok"}`, func(t *testing.T, body map[string]any, _ *http.Request) {
		md, _ := body["markdown"].(map[string]any)
		content, _ := md["content"].(string)
		contentLen = len(content)
		if !utf8.ValidString(content) {
			t.Fatal("자른 뒤 올바른 UTF-8 이 아닙니다 — WeCom 은 메시지 전체를 거부합니다")
		}
	})
	// 충분히 긴 멀티바이트(한글) 요약 배치를 만들어 반드시 4096 바이트를 넘게 한다.
	m := batchMsg(200)
	if _, err := (weComChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL}, m); err != nil {
		t.Fatalf("전송 실패: %v", err)
	}
	if contentLen > weComMarkdownLimit {
		t.Fatalf("본문 %d 바이트가 WeCom 상한 %d 를 넘었습니다", contentLen, weComMarkdownLimit)
	}
	if contentLen == 0 {
		t.Fatal("본문이 비어 있습니다")
	}
}

func TestWeComRateLimitIsRetryableButKeyErrorIsPermanent(t *testing.T) {
	limited := capturePost(t, `{"errcode":45009,"errmsg":"api freq out of limit"}`, nil)
	_, err := (weComChannel{}).Send(context.Background(), map[string]any{"webhook": limited.URL}, singleMsg())
	if err == nil || IsPermanent(err) {
		t.Fatalf("45009 는 굴러가는 창의 속도 제한이므로 재시도 가능해야 하는데, %v 를 얻었습니다", err)
	}

	badKey := capturePost(t, `{"errcode":93000,"errmsg":"invalid webhook url"}`, nil)
	_, err = (weComChannel{}).Send(context.Background(), map[string]any{"webhook": badKey.URL}, singleMsg())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("93000 은 key 가 유효하지 않음이라 재시도해도 낫지 않으므로 영구 실패여야 하는데, %v 를 얻었습니다", err)
	}
}

func TestFeishuCardStructureAndSign(t *testing.T) {
	const secret = "SECtest123"
	srv := capturePost(t, `{"code":0,"msg":"success"}`, func(t *testing.T, body map[string]any, _ *http.Request) {
		if body["msg_type"] != "interactive" {
			t.Fatalf("인터랙티브 카드를 보내야 하는데, %v 를 얻었습니다", body["msg_type"])
		}
		card, _ := body["card"].(map[string]any)
		header, _ := card["header"].(map[string]any)
		if header["template"] != "orange" {
			t.Errorf("high 등급은 orange 색이어야 하는데, %v 를 얻었습니다", header["template"])
		}
		// secret 을 설정했으면 반드시 서명 파라미터가 있어야 한다. 그렇지 않으면 Feishu 가 19021 로 거부한다.
		if body["sign"] == nil || body["timestamp"] == nil {
			t.Fatalf("서명 파라미터가 없습니다: %v", body)
		}
		// 카드 요소에는 url 이 취약점 상세를 가리키는 버튼이 하나 있어야 한다.
		elements, _ := card["elements"].([]any)
		foundButton := false
		for _, e := range elements {
			em, _ := e.(map[string]any)
			if em["tag"] != "action" {
				continue
			}
			actions, _ := em["actions"].([]any)
			for _, a := range actions {
				am, _ := a.(map[string]any)
				if am["url"] == "https://artex.local/function/findings/detail?id=42" {
					foundButton = true
				}
			}
		}
		if !foundButton {
			t.Fatal("카드에 상세 페이지를 가리키는 버튼이 없습니다")
		}
	})
	cfg := map[string]any{"webhook": srv.URL, "secret": secret}
	if _, err := (feishuChannel{}).Send(context.Background(), cfg, singleMsg()); err != nil {
		t.Fatalf("전송 실패: %v", err)
	}
}

func TestFeishuWithoutSecretOmitsSign(t *testing.T) {
	srv := capturePost(t, `{"code":0,"msg":"success"}`, func(t *testing.T, body map[string]any, _ *http.Request) {
		if body["sign"] != nil || body["timestamp"] != nil {
			t.Fatalf("secret 을 설정하지 않았으면 서명 파라미터가 없어야 합니다: %v", body)
		}
	})
	if _, err := (feishuChannel{}).Send(context.Background(), map[string]any{"webhook": srv.URL}, singleMsg()); err != nil {
		t.Fatalf("전송 실패: %v", err)
	}
}

func TestTelegramEscapesHTMLInUntrustedContent(t *testing.T) {
	var text string
	srv := capturePost(t, `{"ok":true}`, func(t *testing.T, body map[string]any, _ *http.Request) {
		text, _ = body["text"].(string)
		if body["parse_mode"] != "HTML" {
			t.Fatalf("HTML 파싱 모드를 써야 하는데, %v 를 얻었습니다", body["parse_mode"])
		}
	})
	m := Message{Items: []Item{{
		Severity: "high",
		// 제목과 개요는 테스트 대상/모델 출력에서 오는 신뢰할 수 없는 내용이다.
		Name:    `<script>alert(1)</script>`,
		Summary: "a & b < c",
	}}}
	if _, err := (telegramChannel{}).Send(context.Background(),
		map[string]any{"bot_token": "tok", "chat_id": "1", "base_url": srv.URL}, m); err != nil {
		t.Fatalf("전송 실패: %v", err)
	}
	if strings.Contains(text, "<script>") {
		t.Fatalf("HTML 이 이스케이프되지 않아 삽입이 가능합니다: %q", text)
	}
	if !strings.Contains(text, "&lt;script&gt;") {
		t.Fatalf("이스케이프된 엔티티를 기대했는데, %q 를 얻었습니다", text)
	}
	if !strings.Contains(text, "a &amp; b") {
		t.Fatalf("& 가 이스케이프되지 않았습니다. %q 를 얻었습니다", text)
	}
}

func TestTelegramErrorClassification(t *testing.T) {
	rateLimited := capturePost(t, `{"ok":false,"error_code":429,"description":"Too Many Requests"}`, nil)
	_, err := (telegramChannel{}).Send(context.Background(),
		map[string]any{"bot_token": "tok", "chat_id": "1", "base_url": rateLimited.URL}, singleMsg())
	if err == nil || IsPermanent(err) {
		t.Fatalf("429 는 재시도 가능해야 하는데, %v 를 얻었습니다", err)
	}

	forbidden := capturePost(t, `{"ok":false,"error_code":403,"description":"bot was blocked by the user"}`, nil)
	_, err = (telegramChannel{}).Send(context.Background(),
		map[string]any{"bot_token": "tok", "chat_id": "1", "base_url": forbidden.URL}, singleMsg())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("403 은 설정 문제이므로 영구 실패여야 하는데, %v 를 얻었습니다", err)
	}
}

func TestWebhookDefaultTemplateProducesValidJSON(t *testing.T) {
	// 이것이 기본 템플릿이 존재하는 이유다: 제목에 따옴표와 줄바꿈이 있으면, 단순한
	// `"title": "{{.Title}}"` 방식은 어떤 것이든 잘못된 JSON 을 만든다. {{json .}} 만이 그렇지 않다.
	srv := capturePost(t, `{"ok":true}`, func(t *testing.T, body map[string]any, _ *http.Request) {
		if body["title"] != `[🟠 높음] 로그인 페이지 "SQL 인젝션" 위험` {
			t.Errorf("제목이 올바르게 복원되지 않았습니다: %v", body["title"])
		}
		items, _ := body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("items 개수는 1 이어야 하는데, %d 를 얻었습니다", len(items))
		}
		it, _ := items[0].(map[string]any)
		if it["summary"] != "파라미터 id\n필터링 안 됨 인젝션 발생" {
			t.Errorf("개요가 올바르게 복원되지 않았습니다: %v", it["summary"])
		}
		// 숫자 값은 문자열이 아니라 JSON 숫자여야 한다(json:"...,string" 같은 방식은 이 함정에 빠진다).
		if _, ok := it["finding_id"].(float64); !ok {
			t.Errorf("finding_id 는 숫자여야 하는데, %T 를 얻었습니다", it["finding_id"])
		}
	})
	if _, err := (webhookChannel{}).Send(context.Background(), map[string]any{"url": srv.URL}, singleMsg()); err != nil {
		t.Fatalf("전송 실패: %v", err)
	}
}

func TestWebhookCustomTemplateAndHeaders(t *testing.T) {
	srv := capturePost(t, `{"ok":true}`, func(t *testing.T, body map[string]any, r *http.Request) {
		if r.Header.Get("X-Token") != "s3cret" {
			t.Errorf("사용자 정의 헤더가 사라졌습니다: %v", r.Header)
		}
		if body["msg"] != "3 건" {
			t.Errorf("사용자 정의 템플릿 렌더링이 잘못되었습니다: %v", body["msg"])
		}
		if body["first"] != "취약점1" {
			t.Errorf("range 추출이 잘못되었습니다: %v", body["first"])
		}
	})
	cfg := map[string]any{
		"url":           srv.URL,
		"headers":       map[string]any{"X-Token": "s3cret"},
		"body_template": `{"msg": {{json (printf "%d 건" .Count)}}, "first": {{json (index .Items 0).Name}}}`,
	}
	if _, err := (webhookChannel{}).Send(context.Background(), cfg, batchMsg(3)); err != nil {
		t.Fatalf("전송 실패: %v", err)
	}
}

func TestWebhookRejectsNonJSONRenderResult(t *testing.T) {
	cfg := map[string]any{"url": "https://example.com/hook", "body_template": `not json at all`}
	_, err := (webhookChannel{}).Send(context.Background(), cfg, singleMsg())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("렌더링 결과가 JSON 이 아니면 영구 실패여야 하는데(템플릿을 잘못 쓴 것이라 재시도는 소용없음), %v 를 얻었습니다", err)
	}
}

func TestWebhookValidateCatchesBadConfigEarly(t *testing.T) {
	bad := []map[string]any{
		{},
		{"url": "file:///etc/passwd"},
		{"url": "https://example.com", "method": "DELETE"},
		{"url": "https://example.com", "body_template": `{{.Items.`},
	}
	for i, cfg := range bad {
		if err := (webhookChannel{}).Validate(cfg); err == nil {
			t.Errorf("%d 번째 설정은 거부되어야 합니다: %v", i, cfg)
		}
	}
}

func TestEmailMessageIsWellFormed(t *testing.T) {
	msg, err := buildEmailMessage("artex@example.com", []string{"a@example.com", "b@example.com"}, singleMsg())
	if err != nil {
		t.Fatalf("메일 조립 실패: %v", err)
	}
	if !strings.HasPrefix(msg, "From: artex@example.com\r\n") {
		t.Fatalf("From 헤더가 잘못되었습니다:\n%s", msg)
	}
	if !strings.Contains(msg, "To: a@example.com, b@example.com\r\n") {
		t.Fatalf("To 헤더가 잘못되었습니다:\n%s", msg)
	}
	// 비 ASCII 제목은 반드시 RFC 2047 로 인코딩해야 한다. 그렇지 않으면 클라이언트에서 깨져 보인다.
	if !strings.Contains(msg, "Subject: =?utf-8?") {
		t.Fatalf("제목이 RFC 2047 로 인코딩되지 않았습니다:\n%s", msg)
	}
	if dec, err := new(mime.WordDecoder).DecodeHeader(mustExtractHeader(t, msg, "Subject")); err != nil {
		t.Fatalf("제목을 디코딩할 수 없습니다: %v", err)
	} else if !strings.Contains(dec, "SQL 인젝션") {
		t.Fatalf("디코딩한 제목 내용이 잘못되었습니다: %q", dec)
	}

	// 본문은 base64 이며, 풀면 올바른 HTML 이어야 한다.
	parts := strings.SplitN(msg, "\r\n\r\n", 2)
	if len(parts) != 2 {
		t.Fatal("메일에 헤더/본문 구분이 없습니다")
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(strings.TrimSpace(parts[1]), "\r\n", ""))
	if err != nil {
		t.Fatalf("본문 base64 디코딩 실패: %v", err)
	}
	html := string(decoded)
	if !strings.HasPrefix(html, "<div") {
		t.Fatalf("본문이 HTML 이 아닙니다: %.80s", html)
	}
	// 제목은 텍스트 위치에 그대로 나타난다: HTML 텍스트 내용의 큰따옴표는 유효한 문자라 이스케이프할 필요가 없다.
	// 여기서 '그대로 유지'를 단언하는 이유는, 나중에 누군가 실수로 따옴표 이스케이프를 한 겹 더해
	// 따옴표가 &quot; 로 표시되는 것을 막기 위해서다.
	if !strings.Contains(html, `"SQL 인젝션"`) {
		t.Fatalf("제목 안의 따옴표는 텍스트 위치에서 그대로 유지되어야 합니다: %.200s", html)
	}
}

// TestEmailEscapesStructuralInjection 은 메일 본문에서 정말 막아야 하는 삽입을 다룬다:
// 취약점 제목과 개요는 테스트 대상과 모델 출력에서 오는 신뢰할 수 없는 내용이다. 텍스트 위치에서는 반드시
// & < > 를 이스케이프해야 하고(그렇지 않으면 태그 삽입 가능), 속성 위치에서는 따옴표도 이스케이프해야 한다(그렇지 않으면 href 를 닫을 수 있음).
func TestEmailEscapesStructuralInjection(t *testing.T) {
	m := Message{
		Items: []Item{{
			Severity:  "high",
			Name:      `<script>alert(1)</script>`,
			Summary:   "a & b > c",
			DetailURL: `https://artex.local/x?a="onmouseover=alert(1)`,
		}},
	}
	html := htmlBody(m, 0)
	if strings.Contains(html, "<script>") {
		t.Fatalf("제목이 이스케이프되지 않아 태그를 삽입할 수 있습니다: %s", html)
	}
	if !strings.Contains(html, "&lt;script&gt;") {
		t.Fatalf("이스케이프된 엔티티를 기대했습니다: %s", html)
	}
	if !strings.Contains(html, "a &amp; b &gt; c") {
		t.Fatalf("& 와 > 가 이스케이프되지 않았습니다: %s", html)
	}
	// 상세 링크는 관리자가 설정하는 public_base_url 이라 그 자체로는 신뢰도가 높지만, 속성 위치에서는 여전히 반드시
	// 따옴표를 이스케이프해야 한다 — 그렇지 않으면 따옴표가 든 주소가 href 를 닫고 이벤트 핸들러를 삽입한다.
	if strings.Contains(html, `onmouseover=alert(1)">`) {
		t.Fatalf("href 속성이 올바르게 이스케이프되지 않았습니다: %s", html)
	}
	if !strings.Contains(html, "&quot;") {
		t.Fatalf("속성 위치의 따옴표는 이스케이프되어야 합니다: %s", html)
	}
}

func mustExtractHeader(t *testing.T, msg, name string) string {
	t.Helper()
	for _, line := range strings.Split(msg, "\r\n") {
		if strings.HasPrefix(line, name+": ") {
			return strings.TrimPrefix(line, name+": ")
		}
	}
	t.Fatalf("%s 헤더를 찾지 못했습니다", name)
	return ""
}

func TestChannelValidateReportsMissingFields(t *testing.T) {
	// 검증 오류는 설정자에게 그대로 보이므로, 막연한 '설정이 잘못됨'이 아니라 무엇이 빠졌는지 분명히 말해야 한다.
	cases := []struct {
		kind   string
		cfg    map[string]any
		substr string
	}{
		{KindDingTalk, map[string]any{}, "Webhook"},
		{KindFeishu, map[string]any{}, "Webhook"},
		{KindWeCom, map[string]any{}, "Webhook"},
		{KindTelegram, map[string]any{}, "Bot Token"},
		{KindTelegram, map[string]any{"bot_token": "t"}, "Chat ID"},
		{KindEmail, map[string]any{}, "SMTP"},
		{KindEmail, map[string]any{"host": "h"}, "포트"},
		{KindEmail, map[string]any{"host": "h", "port": 587, "from": "f"}, "수신자"},
	}
	for _, tc := range cases {
		ch, ok := Get(tc.kind)
		if !ok {
			t.Fatalf("채널 %s 가 등록되지 않았습니다", tc.kind)
		}
		err := ch.Validate(tc.cfg)
		if err == nil {
			t.Errorf("%s 설정 %v 는 검증에 실패해야 합니다", tc.kind, tc.cfg)
			continue
		}
		if !strings.Contains(err.Error(), tc.substr) {
			t.Errorf("%s 의 오류 메시지에 %q 가 언급되어야 하는데, %q 를 얻었습니다", tc.kind, tc.substr, err.Error())
		}
	}
}

// TestEmailSMTPErrorClassification 은 SMTP 4xx/5xx 의 의미 구분을 고정한다.
// 4xx 까지 영구 실패로 판정하면, 그레이리스트를 쓰는 메일 서버에서는 모든 푸시가 첫
// 시도 후 failed 로 떨어진다 — 그런데 그레이리스트야말로 자동 재시도가 가장 힘을 발휘해야 하는 상황이다.
func TestEmailSMTPErrorClassification(t *testing.T) {
	cases := []struct {
		reply     string
		permanent bool
	}{
		{"450 4.7.1 Greylisting in action, please come back later", false},
		{"451 4.3.0 Temporary system failure", false},
		{"452 4.2.2 Mailbox full", false},
		{"550 5.1.1 User unknown", true},
		{"553 5.1.3 Bad address syntax", true},
		{"554 5.7.1 Relay access denied", true},
		// 응답 코드를 얻지 못하면 '재시도 가능'으로 처리한다: 한 번 더 시도할지언정 일시적일 수 있는
		// 장애를 사망 판정하지 않는다.
		{"unexpected EOF", false},
		{"", false},
	}
	for _, tc := range cases {
		err := smtpStageError("수신자 거부됨", errors.New(tc.reply))
		if got := IsPermanent(err); got != tc.permanent {
			t.Errorf("응답 %q: permanent=%v 를 기대했는데 %v 를 얻었습니다", tc.reply, tc.permanent, got)
		}
		// 어떻게 분류하든 원문은 사용자가 문제를 파악할 수 있도록 남겨야 한다.
		if tc.reply != "" && !strings.Contains(err.Error(), tc.reply) {
			t.Errorf("응답 %q 의 원문이 버려졌습니다: %v", tc.reply, err)
		}
	}
}

func TestRegistryCoversAllKinds(t *testing.T) {
	// 여섯 채널 중 하나도 빠지면 안 된다 — 하나가 빠지면 UI 드롭다운에서 조용히 사라진다.
	want := []string{KindDingTalk, KindEmail, KindFeishu, KindTelegram, KindWebhook, KindWeCom}
	got := Kinds()
	if len(got) != len(want) {
		t.Fatalf("채널 수는 %d 여야 하는데, %d 를 얻었습니다: %v", len(want), len(got), got)
	}
	for _, k := range want {
		if !ValidKind(k) {
			t.Errorf("채널 %s 가 등록되지 않았습니다", k)
		}
		if ch, ok := Get(k); !ok || ch.Kind() != k {
			t.Errorf("채널 %s 의 Kind() 가 등록 키와 일치하지 않습니다", k)
		}
	}
	if ValidKind("nope") {
		t.Error("등록되지 않은 유형은 검증을 통과하면 안 됩니다")
	}
}

func TestPermanentErrorUnwrap(t *testing.T) {
	base := &permanentSentinel{}
	err := Permanent(base)
	if !IsPermanent(err) {
		t.Fatal("영구 실패로 식별되어야 합니다")
	}
	if !strings.Contains(err.Error(), "sentinel") {
		t.Fatalf("오류 메시지는 하위 오류를 그대로 전달해야 합니다: %v", err)
	}
	if Permanent(nil) != nil {
		t.Fatal("Permanent(nil) 은 반드시 nil 을 반환해야 합니다")
	}
	if IsPermanent(nil) {
		t.Fatal("nil 은 영구 실패가 아닙니다")
	}
}

type permanentSentinel struct{}

func (*permanentSentinel) Error() string { return "sentinel" }

package notify

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"time"
)

// dingTalkChannel 은 DingTalk 사용자 정의 봇을 구현한다.
//
// 플랫폼 특성(여기 구현의 절충을 결정함):
//   - 봇 하나당 분당 20건 제한이며, 초과분은 조용히 버려진다(HTTP 는 여전히 200 일 수 있음).
//     그래서 속도 제한은 클라이언트에서 해야 한다. DefaultRatePerMin 참고.
//   - 보안 설정은 서명 / 사용자 정의 키워드 / IP 화이트리스트 중 하나다. 서명만이 메시지 내용에
//     의존하지 않는 방식이므로 서명만 지원한다(셋 다 켜지 않은 맨 webhook 도 지원).
//   - 성공/실패 모두 HTTP 200 을 반환하고 body 의 errcode 로 구분한다 — errcode 를 확인하지 않으면
//     전송 실패를 성공으로 기록하게 된다.
type dingTalkChannel struct{}

func (dingTalkChannel) Kind() string { return KindDingTalk }

func (dingTalkChannel) DefaultRatePerMin() int { return 20 }

// DingTalk 의 Webhook 주소에는 access_token 이 들어 있어 그 자체가 자격 증명이므로 통째로 마스킹한다.
func (dingTalkChannel) SecretKeys() []string { return []string{"webhook", "secret"} }

// 대상은 DingTalk 의 Webhook 주소 자체다. 주소를 바꾸면 새 주소에 대해 서명 키도 반드시 다시 의사 표시해야 한다.
func (dingTalkChannel) DestinationKeys() []string { return []string{"webhook"} }

func (dingTalkChannel) Validate(cfg map[string]any) error {
	hook := cfgString(cfg, "webhook")
	if hook == "" {
		return errors.New("Webhook 주소가 없습니다")
	}
	if err := validateHTTPURL(hook); err != nil {
		return fmt.Errorf("Webhook 주소가 올바르지 않습니다: %w", err)
	}
	return nil
}

// Send 는 메시지를 한 번 전송한다. 상세 링크가 있는 단건이면 ActionCard(버튼 포함)를, 아니면 markdown 을 쓴다.
func (c dingTalkChannel) Send(ctx context.Context, cfg map[string]any, m Message) (int, error) {
	hook := cfgString(cfg, "webhook")
	if err := c.Validate(cfg); err != nil {
		return 0, Permanent(err)
	}
	endpoint, err := dingTalkSignedURL(hook, cfgString(cfg, "secret"), time.Now())
	if err != nil {
		return 0, Permanent(err)
	}

	title := markdownTitle(m)
	// DingTalk markdown 본문에는 명확한 바이트 상한이 없지만, 증거 필드가 비정상적으로 부풀지 않도록 상한 보호를 둔다.
	text, kept := markdownBody(m, 20000)

	var payload any
	if !m.Batch && len(m.Items) == 1 && m.Items[0].DetailURL != "" {
		payload = map[string]any{
			"msgtype": "actionCard",
			"actionCard": map[string]any{
				"title":          title,
				"text":           text,
				"btnOrientation": "0",
				"singleTitle":    "상세 보기",
				"singleURL":      m.Items[0].DetailURL,
			},
		}
	} else {
		payload = map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]any{"title": title, "text": text},
		}
	}

	raw, err := doJSON(ctx, "POST", endpoint, nil, payload)
	if err != nil {
		return 0, err
	}
	// DingTalk 은 업무 오류를 200 응답 안에 숨긴다.
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return 0, fmt.Errorf("DingTalk 응답을 해석하지 못했습니다: %w (%s)", err, snippet(raw))
	}
	if res.ErrCode != 0 {
		// 301000 은 서명 검증 실패, 310000 은 키워드 불일치 — 모두 설정 오류라
		// 재시도해도 저절로 낫지 않는다.
		return 0, Permanent(fmt.Errorf("DingTalk에서 오류가 발생했습니다 (%d): %s", res.ErrCode, res.ErrMsg))
	}
	return kept, nil
}

// dingTalkSignedURL 은 공식 서명 규칙에 따라 webhook 에 timestamp 와 sign 파라미터를 덧붙인다.
//
// 규칙: 서명 대상 문자열 = timestamp + "\n" + secret, HMAC-SHA256 의 **키도 secret** 이며,
// 결과를 base64 한 뒤 URL 인코딩한다. timestamp 는 밀리초다. secret 이 비어 있으면 그대로 반환하여
// 서명을 켜지 않은 봇을 지원한다.
func dingTalkSignedURL(hook, secret string, now time.Time) (string, error) {
	if secret == "" {
		return hook, nil
	}
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "\n" + secret))
	sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	u, err := url.Parse(hook)
	if err != nil {
		// err 를 그대로 전달하지 않는다: url.Parse 의 오류 텍스트에 전체 주소(access_token 포함)가 들어 있다.
		return "", fmt.Errorf("Webhook 주소를 해석하지 못했습니다: %s", redactRequestTarget(hook))
	}
	q := u.Query()
	q.Set("timestamp", ts)
	q.Set("sign", sign)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// validateHTTPURL 은 주소가 쓸 수 있는지, 프로토콜이 지원되는지 검증하고, 리터럴 IP 대상에 대해 내부망 여부를 판단한다.
//
// 신경 쓴 두 가지:
//
//  1. **오류 메시지는 반드시 마스킹해야 한다**. url.Parse 가 반환하는 것은 *url.Error 이고, 그 Error() 에는
//     **전체 원본 주소**가 들어 있는데, 이 기능의 서비스들은 주소 안에 자격 증명이 박혀 있다(DingTalk access_token,
//     WeCom key, Telegram 의 bot token, Feishu hook id). 예전에 여기서 바로 `return err` 했더니
//     '주소 형식이 잘못됨' 오류가 자격 증명을 그대로 끌고 나가 테스트 API 의 400 응답,
//     전송마다 저장되는 last_error, 서버 로그와 전송 기록 API 로 흘러갔다.
//
//  2. **리터럴 IP 는 바로 내부망 여부를 판단하고**, 도메인은 다이얼 단계에 맡긴다(blockInternalDial 이 최종
//     적용 지점이며 DNS 리바인딩도 막는다). 여기서 한 번 하는 이유는 설정 저장 시점에 바로 안내를 받게 하려는 것이지,
//     첫 전송이 실패할 때까지 기다리게 하려는 것이 아니다.
//
// 프로토콜 제한은 방어적 조치다: file:///gopher:// 같은 것은 http.Client 가 예상 밖의
// 동작을 하게 만든다(scheme 검사로 이미 막히지만, 이 공격면을 열어 둘 이유가 없다).
func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("주소를 해석할 수 없습니다 (%s)", redactRequestTarget(raw))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("http 또는 https 만 지원합니다. 받은 값: %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("호스트 이름이 없습니다")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && isBlockedDialIP(ip) && !allowLocalTargets() {
		return fmt.Errorf("로컬 또는 링크 로컬 주소 %s 로는 전송하지 않습니다 (로컬 서비스로 보내야 하면 %s=1 로 설정하세요)", ip, AllowLocalTargetsEnv)
	}
	return nil
}

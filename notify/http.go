package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// allowLocalTargets 는 루프백 / 링크 로컬 주소로 메시지를 전송하는 것을 허용할지 결정한다.
//
// 기본은 거부다. 이 주소 대역은 IM 봇이나 공인 메일 서버가 있을 곳이 아니며, 여기로
// 닿는 대상은 민감하다: 같은 머신의 다른 서비스 관리 포트, 그리고 클라우드 환경의 메타데이터 엔드포인트
// (169.254.169.254, 인스턴스 자격 증명을 읽을 수 있음). 전송 주소는 관리자가 설정하지만, XSS/CSRF 로
// 탈취된 관리 세션이나 같은 JWT 를 공유하는 두 번째 사람이 설정을 바꿔 응답 내용을 읽어 올 수 있다
// — doJSON 은 4xx/5xx 응답 본문의 앞 200바이트를 last_error 에 쓰고, 전송 기록 API 가
// 이를 그대로 보여 주므로 이것이 반쯤 블라인드인 읽기 프리미티브가 된다.
//
// 하지만 '로컬 SMTP 릴레이'(127.0.0.1:25 의 postfix)는 자체 메일 구축에서 흔한 구성이라
// 일괄 차단하면 사람을 막아 버린다. 그래서 하드코딩으로 허용하지 않고 명시적 탈출구를 남긴다:
// ARTEX_NOTIFY_ALLOW_LOCAL=1 로 설정하면 허용한다.
//
// AllowLocalTargetsEnv 로 내보내는 이유는 테스트가 이를 명확히 켤 수 있게 하기 위해서다 — 이 패키지와 server 패키지의
// 테스트는 127.0.0.1 의 httptest 가짜 수신자를 많이 쓰므로, 켜지 않으면 모두 가드에 막힌다.
const AllowLocalTargetsEnv = "ARTEX_NOTIFY_ALLOW_LOCAL"

func allowLocalTargets() bool {
	v := strings.TrimSpace(os.Getenv(AllowLocalTargetsEnv))
	return v == "1" || strings.EqualFold(v, "true")
}

// isBlockedDialIP 는 대상 IP 가 '기본적으로 전송을 허용하지 않는' 주소 대역에 속하는지 알려 준다.
//
// 루프백, 링크 로컬(클라우드 메타데이터 169.254.169.254 포함), 미지정, 멀티캐스트만 거부한다.
// RFC1918 사설망은 **거부하지 않는다**: 내부망에 직접 구축한 Mattermost / SMTP 릴레이는 아주 흔한 정당한 용도라,
// 함께 막으면 실제 환경에서 기능을 아예 쓸 수 없게 된다. 이 절충은 의도된 것이다 —
// 방어는 정말 민감한 대상을 막되, 정상 배포까지 함께 망가뜨려서는 안 된다.
func isBlockedDialIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	// IPv4-mapped IPv6(::ffff:127.0.0.1)는 IPv4 로 되돌려 판단해야 한다. 그렇지 않으면 검사를 우회한다.
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast()
}

// blockInternalDial 은 http.Transport 다이얼러의 Control 훅으로, **연결을 맺을 때**
// 대상 주소를 검사한다.
//
// 설정 저장 시에만 검증하지 않고 다이얼 단계에 두는 이유: 여기가 최종 적용 지점이기 때문이다.
// 설정 검증을 우회하는 두 경우를 함께 막는다 — DNS 리바인딩(검증 시에는 공인 IP 로 해석되고
// 실제 연결 시에는 내부망으로 해석됨)과 리디렉션(호스트 간 이동은 이미 거부하지만, 같은 호스트 내 이동이
// 여전히 경로를 다른 곳으로 돌릴 수 있음).
func blockInternalDial(_, address string, _ syscall.RawConn) error {
	if allowLocalTargets() {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("대상 주소를 해석할 수 없습니다: %q", host)
	}
	if isBlockedDialIP(ip) {
		return fmt.Errorf("로컬 또는 링크 로컬 주소 %s 로는 전송하지 않습니다 (로컬 서비스로 보내야 하면 %s=1 로 설정하세요)", ip, AllowLocalTargetsEnv)
	}
	return nil
}

// notifyTransport 는 기본 Transport 위에 다이얼 가드 하나만 추가한다.
// Clone 으로 기본 튜닝(연결 풀, HTTP/2, 타임아웃, proxy 등)을 모두 유지해,
// 검사 하나를 추가하려고 다른 동작을 바꾸지 않는다.
var notifyTransport = func() *http.Transport {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Transport{}
	}
	clone := t.Clone()
	clone.DialContext = (&net.Dialer{Timeout: 10 * time.Second, Control: blockInternalDial}).DialContext
	return clone
}()

// httpClient 는 모든 채널 전송이 공유하는 클라이언트다.
//
// 프로젝트의 전역 출구 프록시(server 쪽 GlobalProxy)를 일부러 재사용하지 **않는다**: 그 프록시는 침투
// 대상 트래픽용이라 불안정한 터널인 경우가 많고, 알림 가용성이 대상 네트워크의 흔들림에 묶여서는 안 된다.
// IM 푸시는 직접 연결하면 된다. 타임아웃은 15초 — 이보다 느린 상대는 사실상 이미 장애 상태다.
//
// 호스트 간 리디렉션 거부: 이 기능의 전송 주소는 모두 '고정된 endpoint 하나' 형태라 정상적이라면
// 다른 호스트로 리디렉션되지 않는다. 그런데 이들 서비스의 자격 증명(DingTalk 의 access_token, WeCom 의 key, Telegram 의
// bot token)은 **URL 안에 있으므로**, 호스트 간 이동을 따라가면 자격 증명을 리디렉션 대상에게 넘기는 셈이다. 같은 호스트
// 내 이동(끝에 슬래시 보충 등)은 계속 허용한다.
var httpClient = &http.Client{
	Timeout:   15 * time.Second,
	Transport: notifyTransport,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("리다이렉트가 너무 많습니다")
		}
		if len(via) > 0 && req.URL.Host != via[0].URL.Host {
			return fmt.Errorf("다른 호스트로의 리다이렉트는 허용하지 않습니다 (%s → %s)", via[0].URL.Host, req.URL.Host)
		}
		return nil
	},
}

// respBodyLimit 는 읽어 들일 응답 본문 크기를 제한한다. 상대가 이상하면 아주 큰 내용을 돌려줄 수 있는데, 우리는
// 전송 기록에 표시할 오류 코드와 짧은 오류 설명만 있으면 된다.
const respBodyLimit = 8 << 10

// doJSON 은 요청을 한 번 보내고 응답 본문(길이 제한됨)을 반환한다.
//
// payload 가 nil 이면 빈 body 를 보낸다(GET 이나 플랫폼이 body 를 요구하지 않는 경우).
// headers 의 키·값은 그대로 덧붙이며, 범용 Webhook 의 사용자 정의 헤더에 쓰인다.
//
// 오류 분류가 이 함수의 핵심 책임이다: 네트워크 계층 실패와 5xx/408/429 는 '재시도 가능',
// 나머지 4xx 는 '영구 실패'로 분류한다 — 403 을 재시도해 봐야 같은 오류를 로그에 세 번 찍을 뿐이다.
func doJSON(ctx context.Context, method, url string, headers map[string]string, payload any) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			// 직렬화 실패는 로컬 버그(설정 필드 타입 오류)라 재시도해도 나아지지 않는다.
			return nil, Permanent(fmt.Errorf("요청 본문을 만들지 못했습니다: %w", err))
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		// URL 이 잘못됨 — 대개 사용자가 주소를 잘못 입력한 것이므로 영구 실패에 해당한다.
		// 여기서도 err 를 그대로 전달하면 안 된다: url.Parse 의 오류 텍스트에 전체 주소가 들어 있다.
		return nil, Permanent(fmt.Errorf("요청 주소가 올바르지 않습니다: %s", redactRequestTarget(url)))
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		// 연결 거부, DNS 실패, 타임아웃 — 대부분 일시적 장애이므로 백오프 재시도에 맡긴다.
		//
		// 오류 텍스트는 반드시 마스킹한 뒤 밖으로 전달해야 한다. 이유: http.Client.Do 가 반환하는 것은 *url.Error 이고,
		// 그 Error() 는 `Op "전체URL": 하위 오류` 형태인데, 이 기능의 서비스들은 자격 증명이 **URL 안에 있다**
		// (DingTalk access_token, WeCom key, Feishu hook id, Telegram /bot<token>/).
		// 마스킹하지 않으면 자격 증명이 이 오류 문자열을 따라 네 곳으로 흘러간다: notification_deliveries
		// 의 last_error(평문 저장), 전송 기록 API 응답(**채널 설정 마스킹을 우회**),
		// 서버 로그, 그리고 테스트 발송 API 가 프런트엔드로 돌려주는 502 텍스트.
		return nil, fmt.Errorf("요청에 실패했습니다: %s", redactTransportError(err))
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, respBodyLimit))
	if readErr != nil {
		return nil, fmt.Errorf("응답을 읽지 못했습니다: %w", readErr)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return raw, nil
	}
	// 429(속도 제한)와 408(타임아웃)은 재시도할 가치가 있다. 나머지 4xx 는 설정이나 권한 문제라 재시도는 의미가 없다.
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout {
		return nil, fmt.Errorf("상대 서버가 요청을 제한하거나 응답이 지연되었습니다 (HTTP %d): %s", resp.StatusCode, snippet(raw))
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("상대 서버에 오류가 발생했습니다 (HTTP %d): %s", resp.StatusCode, snippet(raw))
	}
	return nil, Permanent(fmt.Errorf("상대 서버가 요청을 거부했습니다 (HTTP %d): %s", resp.StatusCode, snippet(raw)))
}

// snippet 은 응답 본문을 짧은 한 줄 텍스트로 압축하여 오류 정보에 쓴다. 응답에는 줄바꿈과 많은 공백이 있을 수 있어,
// last_error 에 그대로 넣으면 전송 기록 페이지의 레이아웃이 깨진다.
func snippet(raw []byte) string {
	return OneLine(string(raw), 200)
}

// redactRequestTarget 은 전송 주소를 'scheme://host/…' 형태로 압축하여 오류 정보에 쓴다.
//
// 이 패키지의 유일한 주소 마스킹 기준이며, 일부러 **충분히 거칠게** 만들었다: scheme 과 host 외에는
// 모두 버린다. URL 의 어느 부분이 자격 증명인지 '범용적이면서 안전하게' 판단할 방법이 없기 때문이다:
//
//	DingTalk 자격 증명이 query 에        /robot/send?access_token=xxx
//	WeCom    자격 증명이 query 에        /cgi-bin/webhook/send?key=xxx
//	Feishu   자격 증명이 **경로 끝**에   /open-apis/bot/v2/hook/<hook_id>
//	Telegram 자격 증명이 **경로 중간**에 /bot<token>/sendMessage
//
// '유용한 부분만 남기려면' 채널별로 땜질해야 하고, 한 곳이라도 빠뜨리면 그대로 자격 증명 유출이다.
// host 만 남겨도 문제 파악에는 충분하며(DNS 해석 실패, 연결 불가, 인증서 오류 모두 위치를 짚을 수 있음),
// 구체적으로 어느 봇인지는 채널 설정의 마스킹된 끝자리 힌트로 알아본다.
//
// 파싱에 실패하면 고정 자리표시자를 반환한다 — 원본 문자열은 절대 그대로 돌려주지 않는다.
func redactRequestTarget(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(주소를 해석할 수 없음)"
	}
	return u.Scheme + "://" + u.Host + "/…"
}

// redactTransportError 는 전송 계층 오류에서 주소를 걷어 내고 근본 원인만 남긴다.
//
// *url.Error 의 구조는 {Op, URL, Err} 이며, Error() 는 URL 까지 함께 출력한다.
// 여기서는 Err 필드를 명시적으로 꺼내 그 Error() 를 피한다 — 나중에 문자열 치환하는 것보다 믿을 만하다.
// 치환은 URL 인코딩/이스케이프된 온갖 변형에 올바르게 대응해야 해서 빠뜨리기 쉽기 때문이다.
func redactTransportError(err error) string {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		host := ""
		if u, parseErr := url.Parse(uerr.URL); parseErr == nil {
			host = u.Host
		}
		if uerr.Err != nil {
			return fmt.Sprintf("%s %s: %s", uerr.Op, host, uerr.Err)
		}
		return fmt.Sprintf("%s %s: 알 수 없는 오류", uerr.Op, host)
	}
	// *url.Error 가 아닌 오류(리디렉션 정책이 반환한 오류 등)에도 주소가 있을 수 있으므로 똑같이 마스킹한다.
	return redactURLsInText(err.Error())
}

// redactURLsInText 는 텍스트에 나타나는 http(s) 주소를 마스킹 형태로 바꾼다.
//
// 구조화된 필드를 얻을 수 없는 오류(리디렉션 정책 오류, 서드파티 라이브러리의 사용자 정의 오류)에 대한 최후 방어선이다.
// http/https 접두사만 인식하고 공백과 따옴표로 나눈다 — 주소에는 이 두 종류의 문자가 들어가지 않는다.
func redactURLsInText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		rest := s[i:]
		if strings.HasPrefix(rest, "http://") || strings.HasPrefix(rest, "https://") {
			end := len(rest)
			if j := strings.IndexAny(rest, " \t\n\"'"); j >= 0 {
				end = j
			}
			b.WriteString(redactRequestTarget(rest[:end]))
			i += end
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

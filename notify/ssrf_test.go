package notify

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

// 이 파일은 관련된 두 가지 강화를 다룬다:
//   ① 전송 주소로 서버를 발판 삼아 내부망 / 클라우드 메타데이터를 공격할 수 없어야 한다(SSRF)
//   ② 주소 검증의 오류 메시지가 주소 안의 자격 증명을 실어 나가면 안 된다
//
// 테스트 환경에 대해: 이 패키지의 많은 테스트는 127.0.0.1 의 httptest 가짜 수신자를 쓰는데, 가드는 기본적으로
// 이를 막는다. 그래서 TestMain 에서 AllowLocalTargetsEnv 를 일괄로 켜고, 아래 SSRF 테스트들은 각각
// 이를 명시적으로 지워 **기본 거부** 동작을 단언한다.

func TestMain(m *testing.M) {
	// 일반 테스트가 로컬의 가짜 수신자에 연결할 수 있게 한다. SSRF 테스트는 스스로 잠시 비운다.
	_ = os.Setenv(AllowLocalTargetsEnv, "1")
	os.Exit(m.Run())
}

// TestDialGuardRejectsLoopbackByDefault 는 SSRF 방어의 핵심 단언이다:
// 기본 설정에서 루프백 주소로의 전송은 반드시 **연결 계층**에서 거부되어야 한다.
func TestDialGuardRejectsLoopbackByDefault(t *testing.T) {
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit = true
		_, _ = io.WriteString(w, `{"errcode":0}`)
	}))
	defer srv.Close()

	t.Setenv(AllowLocalTargetsEnv, "") // 탈출구 끄기 = 기본 동작
	_, err := (dingTalkChannel{}).Send(context.Background(),
		map[string]any{"webhook": srv.URL + "/robot/send"}, Message{Items: []Item{{Severity: "high"}}})
	if err == nil {
		t.Fatal("기본적으로 루프백 주소로의 전송을 허용하면 안 됩니다")
	}
	if hit {
		t.Fatal("요청이 이미 로컬 서비스에 닿았습니다 — 가드가 작동하지 않았습니다")
	}
	// 오류 메시지는 사용자에게 어떻게 허용하는지 안내해야 한다(로컬 SMTP 릴레이는 정당한 구성이다).
	if !strings.Contains(err.Error(), AllowLocalTargetsEnv) {
		t.Errorf("거부 메시지에 명시적으로 허용하는 방법이 설명되어야 합니다: %v", err)
	}
}

// TestDialGuardAllowsLoopbackWhenOptedIn 반대 방향 테스트: 명시적으로 켜면 반드시 쓸 수 있어야 한다.
// 그렇지 않으면 로컬 postfix / 내부망 릴레이 같은 정당한 배포가 일괄적으로 망가진다.
func TestDialGuardAllowsLoopbackWhenOptedIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
	}))
	defer srv.Close()

	t.Setenv(AllowLocalTargetsEnv, "1")
	if _, err := (dingTalkChannel{}).Send(context.Background(),
		map[string]any{"webhook": srv.URL + "/robot/send"}, Message{Items: []Item{{Severity: "high"}}}); err != nil {
		t.Fatalf("명시적으로 허용한 뒤에는 전송할 수 있어야 합니다: %v", err)
	}
}

func TestIsBlockedDialIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.1.2.3", "::1",
		"169.254.169.254", // 클라우드 메타데이터 엔드포인트 — 이 함수가 존재하는 주된 이유
		"169.254.1.1", "fe80::1",
		"0.0.0.0", "::",
		"224.0.0.1", "ff02::1",
		"::ffff:127.0.0.1", // IPv4-mapped 형태는 반드시 되돌린 뒤 판단해야 한다. 그렇지 않으면 우회 구멍이다
		"",
	}
	for _, s := range blocked {
		if !isBlockedDialIP(net.ParseIP(s)) {
			t.Errorf("%s 는 거부되어야 합니다", s)
		}
	}
	// RFC1918 사설망은 **일부러 허용**한다: 내부망에 직접 구축한 Mattermost / SMTP 릴레이는 흔한 정당한 용도다.
	// 이 단언이 그 절충을 고정한다 — 나중에 누군가 무심코 사설망 판단을 추가하면 여기서 실패하여
	// 의식적인 결정을 하도록 강제한다(배포 여러 개를 조용히 망가뜨리는 대신).
	allowed := []string{"10.0.0.5", "172.16.3.4", "192.168.1.10", "8.8.8.8", "2606:4700::1111"}
	for _, s := range allowed {
		if isBlockedDialIP(net.ParseIP(s)) {
			t.Errorf("%s 는 허용되어야 합니다(사설망은 흔한 정당한 전송 대상)", s)
		}
	}
}

// TestValidateHTTPURLRejectsLiteralPrivateTargets 는 설정 단계의 사전 안내를 다룬다:
// 리터럴 IP 는 첫 전송 실패를 기다리지 말고 저장 시점에 바로 거부되어야 한다.
func TestValidateHTTPURLRejectsLiteralPrivateTargets(t *testing.T) {
	t.Setenv(AllowLocalTargetsEnv, "")
	for _, raw := range []string{
		"http://127.0.0.1:8080/hook",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]:8080/hook",
	} {
		if err := validateHTTPURL(raw); err == nil {
			t.Errorf("%s 는 설정 단계에서 거부되어야 합니다", raw)
		}
	}
	// 공인 주소와 사설 주소는 평소대로 통과한다(사설망은 다이얼 단계에 맡기며, 거기서도 막지 않는다).
	for _, raw := range []string{"https://oapi.dingtalk.com/robot/send", "http://10.0.0.9/hook"} {
		if err := validateHTTPURL(raw); err != nil {
			t.Errorf("%s 는 검증을 통과해야 합니다: %v", raw, err)
		}
	}
}

// TestValidateHTTPURLErrorNeverLeaksCredentials 는 감사에서 지적한, 내가 지난 라운드에 빠뜨린 분기다.
//
// url.Parse 가 **실패**하면 *url.Error 를 반환하며, 그 Error() 에는 전체 원본 주소가 들어 있다. 지난 라운드에 나는
// http.Client.Do 의 반환 오류만 마스킹하고 여기를 빠뜨렸다. 그때 보충한 '영구 실패 경로' 테스트
// (file://, gopher://, ftp://)는 사실 모두 url.Parse 가 성공적으로 파싱하여 scheme 분기를 타므로,
// 전부 통과해도 이 경로가 안전함을 증명하지 못한다 — 가짜 보증이다.
func TestValidateHTTPURLErrorNeverLeaksCredentials(t *testing.T) {
	cases := []string{
		"http://127.0.0.1/%zz?access_token=" + leakProbeToken,         // 잘못된 퍼센트 이스케이프
		"https://a.example.com:port/x?access_token=" + leakProbeToken, // 포트가 숫자가 아님
		"http://[::1?access_token=" + leakProbeToken,                  // 괄호 짝이 맞지 않음
	}
	for _, raw := range cases {
		// 먼저 이 입력이 **실제로** url.Parse 를 실패시키는지 확인한다. 이 단계를 하지 않으면 테스트가
		// 아무도 모르게 다른 분기로 갈 수 있다(지난 라운드의 가짜 보증이 바로 이렇게 생겼다).
		if _, err := url.Parse(raw); err == nil {
			t.Errorf("%q 는 파싱에 실패해야 합니다. 그렇지 않으면 이 테스트는 대상 분기를 다루지 못합니다", raw)
			continue
		}
		err := validateHTTPURL(raw)
		if err == nil {
			t.Errorf("%q 는 검증에 실패해야 합니다", raw)
			continue
		}
		assertNoSecret(t, err.Error(), leakProbeToken)
	}
	// 채널 계층의 래핑도 주소를 실어 나가지 않는지 확인한다.
	t.Setenv(AllowLocalTargetsEnv, "")
	err := (dingTalkChannel{}).Validate(map[string]any{"webhook": cases[0]})
	if err == nil {
		t.Fatal("잘못된 주소는 검증에 실패해야 합니다")
	}
	assertNoSecret(t, err.Error(), leakProbeToken)
}

// TestEmailDialGuardRejectsLoopbackByDefault 는 SMTP 채널의 다이얼 가드를 다룬다.
//
// 이메일 채널은 예전에 맨 net.Dialer 를 써서 SSRF 방어 전체에서 유일한 구멍이었다: host 에
// 169.254.169.254 나 127.0.0.1 을 넣으면 바로 연결되고, smtp.NewClient 핸드셰이크가 실패하면
// 상대가 돌려준 그 한 줄을 오류에 감싸 last_error 를 거쳐 전송 기록 API 가 그대로 보여 주었다 — 바로 다른 채널에서
// 이미 막은 반쯤 블라인드인 읽기 프리미티브다. '연결 거부 vs 타임아웃'의 소요 시간 차이로 포트를 탐지할 수도 있었다.
//
// 이 패키지의 TestMain 은 AllowLocalTargetsEnv 를 전역으로 켜 두므로(많은 테스트가 127.0.0.1 의
// 가짜 수신자를 씀) 이 테스트는 반드시 스스로 이를 지워야 한다 — 그렇지 않으면 가드가 있든 없든 통과하며,
// 이것이 바로 그 구멍이 당시 어떤 테스트에서도 발견되지 않은 이유다.
func TestEmailDialGuardRejectsLoopbackByDefault(t *testing.T) {
	f := newFakeSMTP(t)
	cfg := emailCfg(t, f, nil)

	t.Setenv(AllowLocalTargetsEnv, "") // 탈출구 끄기 = 기본 동작
	_, err := (emailChannel{}).Send(context.Background(), cfg, singleMsg())
	if err == nil {
		t.Fatal("기본적으로 루프백 주소로 메일을 전송하는 것을 허용하면 안 됩니다")
	}
	// 연결 자체가 맺어지면 안 된다: 가드가 Control 훅에서 막으므로 EHLO 는 영영 보내지지 않는다.
	if f.sawCommand("EHLO") || f.sawCommand("HELO") {
		t.Fatal("SMTP 세션이 이미 수립되었습니다 — 가드가 작동하지 않았습니다")
	}
	// 오류 메시지는 사용자에게 어떻게 허용하는지 안내해야 한다(로컬 postfix 릴레이는 정당한 구성이다).
	if !strings.Contains(err.Error(), AllowLocalTargetsEnv) {
		t.Errorf("거부 메시지에 명시적으로 허용하는 방법이 설명되어야 합니다: %v", err)
	}
}

// TestEmailDialGuardAllowsLoopbackWhenOptedIn 은 짝을 이루는 반대 방향 테스트다: 명시적으로 켜면
// 정상적으로 전송할 수 있어야 한다. 내부망 자체 SMTP / 로컬 릴레이는 매우 흔한 배포라 가드가 일괄 차단하면 안 된다.
func TestEmailDialGuardAllowsLoopbackWhenOptedIn(t *testing.T) {
	f := newFakeSMTP(t)
	cfg := emailCfg(t, f, nil)

	t.Setenv(AllowLocalTargetsEnv, "1")
	if _, err := (emailChannel{}).Send(context.Background(), cfg, singleMsg()); err != nil {
		t.Fatalf("명시적으로 허용한 뒤에는 로컬 SMTP 로 전송할 수 있어야 합니다: %v", err)
	}
	if !f.sawCommand("EHLO") {
		t.Fatal("EHLO 가 보이지 않습니다 — 세션이 실제로 수립되지 않았습니다")
	}
}

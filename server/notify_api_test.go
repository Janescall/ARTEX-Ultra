package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/notify"
)

// 이 파일은 알림 발송 기능의 종단 간 동작을 다룬다: 취약점 저장 → 이벤트 → 분배 → 실제 HTTP 발송.
//
// 보안상 주의할 점: 이 케이스들은 **전역 Notifier.step() 을 호출하지 않고**, 직접 만든
// 채널에 대해서만 stepRealtime/stepDigest 를 호출한다. step() 은 DB 의 활성 채널을 모두 순회하므로 —
// 실제 DingTalk/WeCom 봇이 설정된 개발 DB 에서 테스트를 돌리면 전역 step 이 테스트 중
// 생긴 취약점을 그 그룹방에 실제로 발송해 버린다. 채널별 호출로 영향 범위를 테스트가 만든 가짜 수신 측으로 엄격히 한정한다.
//
// 정리: 케이스가 끝나면 이 케이스가 만든 이벤트(전송 건은 연쇄 삭제)와 채널을 지워, 실제 채널에 적체를 남기지 않는다.
//
// 단언 기준: stepRealtime/stepDigest 는 값을 반환하지 않고 내부에서 로그만 남기므로, 여기서 단언하는 것은
// **관찰 가능한 외부 동작**(가짜 수신 측이 무엇을 받았는지, 전송 행이 어떤 상태가 되었는지)이지 함수의
// 반환값이 아니다 — 반환값을 스텁으로 검사하는 것보다 실제 호출 경로에 더 가깝다.

// notifyFixture 는 이 파일 케이스들이 공유하는 장치다.
type notifyFixture struct {
	s       *Server
	pg      *db.DB
	request func(method, path, body string) *httptest.ResponseRecorder
	n       *Notifier
	// 직접 만든 task/exploration: 케이스가 취약점을 여기에 기록해 다른 케이스의 데이터와 격리한다.
	taskID int64
	expID  int64
	// cleanupMark 이후에 생긴 이벤트는 정리할 때 함께 삭제한다.
	cleanupMark int64
}

func newNotifyFixture(t *testing.T) *notifyFixture {
	t.Helper()
	// 이 파일의 가짜 수신 측은 모두 127.0.0.1 에서 돌지만, 전송은 기본적으로 루프백 주소를 거부한다
	// (같은 머신의 서비스와 클라우드 메타데이터를 노리는 SSRF 방지). 테스트는 이 스위치를 명시적으로 켠다.
	// "기본 거부" 동작의 보호는 notify 패키지의 ssrf_test.go 가 다룬다.
	t.Setenv(notify.AllowLocalTargetsEnv, "1")
	// 백그라운드 전송 루프(3초 tick)를 끈다. 이 파일의 케이스들은 stepRealtime·
	// stepDigest 를 직접 호출해 한 번의 분배 결과(앞 K건 송달·나머지 보류)를 검증하는데,
	// 백그라운드 루프가 같은 채널을 동시에 처리하면 집계가 타이밍에 따라 흔들려(느린 CI
	// 에서 간헐 실패) 결정성이 깨진다. 이 변수는 trafficEvidenceServer 가 서버를 세우기
	// 전에 설정돼야 효과가 있다.
	t.Setenv(notifyBackgroundDisabledEnv, "1")
	s, _, request := trafficEvidenceServer(t)
	pg := s.m.pg

	// 직접 task 를 하나 만든다: 공유 장치 trafficEvidenceServer 가 만든 task 로는 exploration id 를 얻을 수 없는데,
	// 취약점을 기록하려면 그것이 꼭 필요하다.
	task, err := s.m.CreateTask("알림 발송 테스트", "발송 동작 검증", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := strconv.ParseInt(task.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Exec(`DELETE FROM tasks WHERE id=$1`, taskID) })

	var mark int64
	if err := pg.QueryRow(`SELECT COALESCE(max(id),0) FROM notification_events`).Scan(&mark); err != nil {
		t.Fatal(err)
	}
	// 장치를 자체 완결적으로 만든다: fixture 를 만들기 전부터 있던 이벤트를 한 번에 분배 완료로 표시한다.
	//
	// 꼭 해야 하는 이유: FanOutPendingEvents 는 **전역**이라 DB 의 미분배 이벤트를 모두
	// 일치하는 모든 채널로 펼친다. 그런데 공유 장치 trafficEvidenceServer 자체도 취약점을 하나 기록하고
	// (바로 그것이 반환하는 초기 finding), 다른 케이스의 잔여물도 있을 수 있다. 격리하지 않으면
	// 이런 떠돌이 이벤트가 이 케이스의 채널로 분배되어 "전송 건이 N 개여야 한다" 같은 단언이
	// 맞았다 틀렸다 한다 — 게다가 틀리는 양상이 케이스 실행 순서에 따라 달라져 그냥 실패하는 것보다 추적하기 어렵다.
	if _, err := pg.Exec(`UPDATE notification_events SET fanned_out = true WHERE id <= $1 AND NOT fanned_out`, mark); err != nil {
		t.Fatal(err)
	}

	f := &notifyFixture{s: s, pg: pg, request: request, n: newNotifier(s), taskID: taskID, expID: task.ExpID, cleanupMark: mark}
	t.Cleanup(func() {
		if _, err := pg.Exec(`DELETE FROM notification_events WHERE id > $1`, f.cleanupMark); err != nil {
			t.Logf("알림 이벤트 정리 실패: %v", err)
		}
	})
	// 전체 스위치는 반드시 켜져 있어야 한다(다른 케이스가 껐을 수 있다).
	if err := pg.SetBool(settingNotifyEnabled, true); err != nil {
		t.Fatal(err)
	}
	return f
}

// record 는 실제 증거 기록 경로로 취약점 하나를 저장하고 finding id 를 반환한다.
// 이 경로는 **같은 트랜잭션** 안에서 발송 이벤트를 등록한다 — 바로 이 기능이 걸리는 지점이다.
func (f *notifyFixture) record(t *testing.T, vulnclass, severity string) int64 {
	t.Helper()
	out, err := f.s.evidenceStore().Record(context.Background(), db.RecordFindingInput{
		TaskID:        f.taskID,
		ExplorationID: f.expID,
		Worker:        "test",
		VulnClass:     vulnclass,
		Name:          vulnclass,
		Severity:      severity,
		Summary:       vulnclass + " 요약",
		Evidence:      "poc",
	}, nil)
	if err != nil {
		t.Fatalf("취약점 기록 실패: %v", err)
	}
	return out.FindingID
}

// channel 은 채널 설정을 다시 읽는다(채널별 stepX 호출에 쓴다).
func (f *notifyFixture) channel(t *testing.T, id int64) *db.NotificationChannel {
	t.Helper()
	ch, err := f.pg.NotificationChannelByID(context.Background(), id)
	if err != nil {
		t.Fatalf("채널 읽기 실패: %v", err)
	}
	return ch
}

// deliver 는 이벤트를 분배하고 지정한 채널에 대해서만 전송을 한 회차 돌린다.
func (f *notifyFixture) deliver(t *testing.T, chID int64, baseURL string) {
	t.Helper()
	ctx := context.Background()
	if _, _, err := f.pg.FanOutPendingEvents(ctx, 500); err != nil {
		t.Fatalf("분배 실패: %v", err)
	}
	f.n.stepRealtime(ctx, f.channel(t, chID), 50, baseURL)
}

// createChannel 은 HTTP 인터페이스로 채널을 만들며, 인터페이스 자체의 검증 경로도 함께 다룬다.
func (f *notifyFixture) createChannel(t *testing.T, payload map[string]any) int64 {
	t.Helper()
	raw, _ := json.Marshal(payload)
	r := f.request("POST", "/api/notify/channels", string(raw))
	if r.Code != 200 {
		t.Fatalf("채널 생성 실패 %d: %s", r.Code, r.Body)
	}
	var res struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &res); err != nil || res.ID == 0 {
		t.Fatalf("채널 생성 응답 이상: %s (%v)", r.Body, err)
	}
	t.Cleanup(func() { f.pg.Exec(`DELETE FROM notification_channels WHERE id=$1`, res.ID) })
	return res.ID
}

// fakeWebhook 은 받은 요청 본문을 기록하는 가짜 수신 측이다.
type fakeWebhook struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []map[string]any
}

func newFakeWebhook(t *testing.T) *fakeWebhook {
	t.Helper()
	f := &fakeWebhook{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"errcode":0,"errmsg":"ok"}`)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeWebhook) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func (f *fakeWebhook) body(t *testing.T, i int) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.bodies) {
		t.Fatalf("가짜 수신 측이 요청을 %d 건만 받아 %d 번째 건을 가져올 수 없습니다", len(f.bodies), i)
	}
	return f.bodies[i]
}

func (f *fakeWebhook) last(t *testing.T) map[string]any {
	t.Helper()
	if f.count() == 0 {
		t.Fatal("가짜 수신 측이 요청을 하나도 받지 못했습니다")
	}
	return f.body(t, f.count()-1)
}

// markdownText 는 요청 본문에서 본문 텍스트를 꺼내며, 업체별 필드 이름 차이를 흡수한다.
// DingTalk markdown 은 `text`, ActionCard 는 `text`, WeCom markdown 은 `content` 를 쓴다.
func markdownText(t *testing.T, body map[string]any) string {
	t.Helper()
	for _, key := range []string{"markdown", "actionCard"} {
		section, ok := body[key].(map[string]any)
		if !ok {
			continue
		}
		for _, field := range []string{"text", "content"} {
			if s, ok := section[field].(string); ok && s != "" {
				return s
			}
		}
	}
	t.Fatalf("요청 본문에 인식할 수 있는 본문 텍스트가 없습니다: %v", body)
	return ""
}

// agePendingBatch 는 채널의 대기 중 전송 건을 오래된 것으로 만들어, 요약 배치 기한 도래를 테스트하는 데 쓴다.
func (f *notifyFixture) agePendingBatch(t *testing.T, chID int64) {
	t.Helper()
	if _, err := f.pg.Exec(`UPDATE notification_deliveries SET created_at = now() - interval '2 hours'
WHERE channel_id=$1 AND state=$2`, chID, db.NotifyStatePending); err != nil {
		t.Fatal(err)
	}
}

func TestNotifyEndToEndRealtimeDelivery(t *testing.T) {
	f := newNotifyFixture(t)
	hook := newFakeWebhook(t)
	chID := f.createChannel(t, map[string]any{
		"name":   "실시간 발송",
		"kind":   notify.KindDingTalk,
		"config": map[string]any{"webhook": hook.URL},
	})
	f.record(t, "SQL 인젝션", "high")
	f.deliver(t, chID, "")

	if hook.count() != 1 {
		t.Fatalf("메시지 1 건이 발송되어야 하는데 실제로는 %d 건입니다", hook.count())
	}
	text := markdownText(t, hook.last(t))
	// "SQL 인젝션" 은 입력으로 넣은 취약점 제목이라 카드에 그대로 에코된다(사용자 데이터,
	// 번역 대상 아님). "높음"·"개요" 는 렌더 라벨이다 — 심각도는 notify.SeverityLabel("high")
	// 가 내는 "🟠 높음", 요약 머리글은 writeItem 이 붙이는 "**개요**:" 에 각각 들어 있다.
	for _, want := range []string{"SQL 인젝션", "높음", "개요"} {
		if !strings.Contains(text, want) {
			t.Fatalf("메시지 본문에 %q 가 없습니다:\n%s", want, text)
		}
	}
	// 전송 건은 sent 로 전이되어야 한다.
	var pending int
	if err := f.pg.QueryRow(`SELECT count(*) FROM notification_deliveries WHERE channel_id=$1 AND state <> $2`,
		chID, db.NotifyStateSent).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("전송 후에도 sent 로 표시되지 않은 건이 %d 건 남아 있습니다", pending)
	}
}

func TestNotifyChannelAPIMasksSecretsAndPreservesOnUpdate(t *testing.T) {
	f := newNotifyFixture(t)
	chID := f.createChannel(t, map[string]any{
		"name":   "마스킹 케이스",
		"kind":   notify.KindDingTalk,
		"config": map[string]any{"webhook": "https://oapi.dingtalk.com/robot/send?access_token=abc123456", "secret": "SECabcdef123456"},
	})

	r := f.request("GET", "/api/notify/channels", "")
	if r.Code != 200 {
		t.Fatalf("채널 목록 조회 실패 %d: %s", r.Code, r.Body)
	}
	if strings.Contains(r.Body.String(), "abc123456") || strings.Contains(r.Body.String(), "SECabcdef123456") {
		t.Fatalf("인터페이스 응답에 자격 증명이 노출되었습니다: %s", r.Body)
	}
	var listed struct {
		Channels []struct {
			ID         int64          `json:"id"`
			Config     map[string]any `json:"config"`
			SecretKeys []string       `json:"secret_keys"`
		} `json:"channels"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	var mine *struct {
		ID         int64          `json:"id"`
		Config     map[string]any `json:"config"`
		SecretKeys []string       `json:"secret_keys"`
	}
	for i := range listed.Channels {
		if listed.Channels[i].ID == chID {
			mine = &listed.Channels[i]
		}
	}
	if mine == nil {
		t.Fatal("새로 만든 채널이 목록에 없습니다")
	}
	if !notify.IsMasked(fmt.Sprint(mine.Config["webhook"])) || !notify.IsMasked(fmt.Sprint(mine.Config["secret"])) {
		t.Fatalf("자격 증명 필드는 마스킹 값이어야 합니다: %v", mine.Config)
	}
	if len(mine.SecretKeys) == 0 {
		t.Fatal("인터페이스는 어떤 필드가 자격 증명인지 프런트엔드에 알려야 합니다")
	}

	// PATCH 로 이름만 바꾸고 마스킹된 자격 증명을 되돌려 보낸다: 실제 자격 증명은 그대로 유지되어야 한다.
	body, _ := json.Marshal(map[string]any{
		"name":   "이름 변경 후",
		"config": map[string]any{"webhook": fmt.Sprint(mine.Config["webhook"]), "secret": fmt.Sprint(mine.Config["secret"])},
	})
	if r := f.request("PATCH", fmt.Sprintf("/api/notify/channels/%d", chID), string(body)); r.Code != 200 {
		t.Fatalf("수정 실패 %d: %s", r.Code, r.Body)
	}
	cfg := f.channelConfig(t, chID)
	if cfg["webhook"] != "https://oapi.dingtalk.com/robot/send?access_token=abc123456" {
		t.Fatalf("마스킹 값을 되돌려 보냈더니 실제 자격 증명을 덮어썼습니다: %v", cfg["webhook"])
	}
	if cfg["secret"] != "SECabcdef123456" {
		t.Fatalf("마스킹 값을 되돌려 보냈더니 secret 을 덮어썼습니다: %v", cfg["secret"])
	}
	if f.channel(t, chID).Name != "이름 변경 후" {
		t.Fatal("이름이 바뀌지 않았습니다")
	}

	// secret 을 명시적으로 비우면 반영되어야 한다("마스킹 값 회신=변경 없음"과 구분된다).
	body, _ = json.Marshal(map[string]any{"config": map[string]any{"secret": ""}})
	if r := f.request("PATCH", fmt.Sprintf("/api/notify/channels/%d", chID), string(body)); r.Code != 200 {
		t.Fatalf("secret 비우기 실패 %d: %s", r.Code, r.Body)
	}
	if _, still := f.channelConfig(t, chID)["secret"]; still {
		t.Fatal("빈 문자열이면 secret 을 비워야 합니다")
	}
}

func (f *notifyFixture) channelConfig(t *testing.T, id int64) map[string]any {
	t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal(f.channel(t, id).Config, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestNotifyChannelAPICreateValidation(t *testing.T) {
	f := newNotifyFixture(t)
	cases := []struct {
		name    string
		payload map[string]any
		wantSub string
	}{
		// wantSub 는 server/notify_api.go 가 내보내는 한국어 검증 오류와 일치시킨다
		// (notifyErrKindInvalidFmt·notifyErrNameMissing·notifyErrModeInvalid 의 안정 문구).
		// webhook 두 건은 notify/dingtalk.go 의 Validate 가 내는 오류인데, 그 webhook 주소
		// 검증 문구는 이미 한국어로 현지화됐으므로(notify/dingtalk_feishu_wecom_localized_test.go
		// 가 "Webhook 주소가 없습니다"·"Webhook 주소가 올바르지 않습니다" 로 검증한다) 기대
		// 문자열도 한국어 안정 문구로 맞춘다.
		{"유형 오류", map[string]any{"name": "x", "kind": "nope", "config": map[string]any{}}, "채널 유형이 올바르지 않습니다"},
		{"이름 누락", map[string]any{"kind": notify.KindDingTalk, "config": map[string]any{"webhook": "https://e.com/h"}}, "채널 이름을 입력하세요"},
		{"webhook 누락", map[string]any{"name": "x", "kind": notify.KindDingTalk, "config": map[string]any{}}, "Webhook 주소가 없습니다"},
		{"webhook 프로토콜 오류", map[string]any{"name": "x", "kind": notify.KindDingTalk, "config": map[string]any{"webhook": "file:///etc/passwd"}}, "Webhook 주소가 올바르지 않습니다"},
		{"모드 오류", map[string]any{"name": "x", "kind": notify.KindDingTalk, "mode": "sometimes", "config": map[string]any{"webhook": "https://e.com/h"}}, "발송 모드가 올바르지 않습니다"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.payload)
			r := f.request("POST", "/api/notify/channels", string(raw))
			if r.Code != 400 {
				t.Fatalf("400 을 반환해야 하는데 %d 를 받았습니다: %s", r.Code, r.Body)
			}
			if !strings.Contains(r.Body.String(), tc.wantSub) {
				t.Fatalf("오류 메시지에 %q 가 있어야 하는데 받은 값: %s", tc.wantSub, r.Body)
			}
		})
	}
	if r := f.request("DELETE", "/api/notify/channels/99999999", ""); r.Code != 404 {
		t.Fatalf("없는 채널 삭제는 404 여야 하는데 %d 를 받았습니다", r.Code)
	}
}

func TestNotifyFilterBlocksBelowThreshold(t *testing.T) {
	f := newNotifyFixture(t)
	hook := newFakeWebhook(t)
	chID := f.createChannel(t, map[string]any{
		"name":   "심각만",
		"kind":   notify.KindDingTalk,
		"config": map[string]any{"webhook": hook.URL},
		"filter": map[string]any{"min_severity": "critical"},
	})
	f.record(t, "낮은 위험 문제", "low")
	if _, _, err := f.pg.FanOutPendingEvents(context.Background(), 500); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.pg.QueryRow(`SELECT count(*) FROM notification_deliveries WHERE channel_id=$1`, chID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("기준 미만 취약점은 전송 건을 만들면 안 되는데 %d 건이 생겼습니다", n)
	}
	f.n.stepRealtime(context.Background(), f.channel(t, chID), 50, "")
	if hook.count() != 0 {
		t.Fatal("필터링된 취약점은 메시지를 보내면 안 됩니다")
	}
}

func TestNotifyDigestBatchesMultipleFindingsIntoOneMessage(t *testing.T) {
	f := newNotifyFixture(t)
	hook := newFakeWebhook(t)
	chID := f.createChannel(t, map[string]any{
		"name":   "요약 발송",
		"kind":   notify.KindDingTalk,
		"mode":   db.NotifyModeDigest,
		"config": map[string]any{"webhook": hook.URL},
	})
	for i := 0; i < 3; i++ {
		f.record(t, fmt.Sprintf("요약 취약점%d", i+1), "high")
	}
	ctx := context.Background()
	if _, _, err := f.pg.FanOutPendingEvents(ctx, 500); err != nil {
		t.Fatal(err)
	}
	ch := f.channel(t, chID)

	// 기한 전: 보내지 않는다.
	f.n.stepDigest(ctx, ch, 50, "")
	if hook.count() != 0 {
		t.Fatal("요약 배치가 기한 전에 발송되었습니다")
	}

	// 배치를 오래된 것으로 만든 뒤: 세 건이 메시지 하나로 합쳐진다.
	f.agePendingBatch(t, chID)
	f.n.stepDigest(ctx, ch, 50, "")
	if got := hook.count(); got != 1 {
		t.Fatalf("세 건이 메시지 하나로 요약되어야 하는데 실제로는 %d 건을 보냈습니다", got)
	}
	text := markdownText(t, hook.last(t))
	// 시간창이 있는 다이제스트 머리말은 markdown.go 가 "**최근 N분간 신규 취약점 N건**"
	// 으로 렌더한다(digestInterval 기본 30분이라 WindowMinutes>0).
	if !strings.Contains(text, "최근") || !strings.Contains(text, "신규 취약점 3건") {
		t.Fatalf("요약 메시지에 건수/시간 범위 문구가 없습니다:\n%s", text)
	}
	for i := 1; i <= 3; i++ {
		if !strings.Contains(text, fmt.Sprintf("요약 취약점%d", i)) {
			t.Fatalf("요약 메시지에 %d 번째 건이 없습니다:\n%s", i, text)
		}
	}
	// 같은 배치는 batch_id 를 공유해야 한다.
	var distinct, total int
	if err := f.pg.QueryRow(`SELECT count(DISTINCT batch_id), count(*) FROM notification_deliveries WHERE channel_id=$1`, chID).Scan(&distinct, &total); err != nil {
		t.Fatal(err)
	}
	if total != 3 || distinct != 1 {
		t.Fatalf("세 전송 건은 batch_id 하나를 공유해야 하는데 distinct=%d total=%d 입니다", distinct, total)
	}
}

func TestNotifyDisabledChannelDoesNotSend(t *testing.T) {
	f := newNotifyFixture(t)
	hook := newFakeWebhook(t)
	chID := f.createChannel(t, map[string]any{
		"name":    "비활성 채널",
		"kind":    notify.KindDingTalk,
		"enabled": false,
		"config":  map[string]any{"webhook": hook.URL},
	})
	f.record(t, "비활성 기간의 취약점", "critical")
	if _, _, err := f.pg.FanOutPendingEvents(context.Background(), 500); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.pg.QueryRow(`SELECT count(*) FROM notification_deliveries WHERE channel_id=$1`, chID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("비활성 채널은 전송 건을 만들면 안 되는데 %d 건이 생겼습니다", n)
	}
}

func TestNotifyStatusChangeDelivery(t *testing.T) {
	f := newNotifyFixture(t)
	hook := newFakeWebhook(t)
	chID := f.createChannel(t, map[string]any{
		"name":   "상태 변경 구독",
		"kind":   notify.KindDingTalk,
		"config": map[string]any{"webhook": hook.URL},
		"filter": map[string]any{"on_status_change": true},
	})
	finding := f.record(t, "상태 변경 케이스", "high")
	r := f.request("PATCH", fmt.Sprintf("/api/exploration/findings/%d", finding), `{"status":"fixed"}`)
	if r.Code != 200 {
		t.Fatalf("상태 변경 실패 %d: %s", r.Code, r.Body)
	}
	f.deliver(t, chID, "")

	// 두 건이어야 한다: fixed 건이 상태 변경이고, finding_created 건도 같은 회차에 발송될 수 있다.
	// 상태 변경 건이 실제로는 더 늦게 만들어지지만, 순서에 의존하지 않고 전부 찾는다.
	found := false
	for i := 0; i < hook.count(); i++ {
		text := markdownText(t, hook.body(t, i))
		// 상태 변경 카드는 markdown.go 가 "**상태 변경**: %s → %s" 로, 상태값은
		// notify.StatusLabel 이 렌더한다(fixed → "수정됨").
		if strings.Contains(text, "상태 변경") && strings.Contains(text, "수정됨") {
			found = true
		}
	}
	if !found {
		t.Fatalf("'상태 변경 → 수정됨' 이 담긴 메시지를 받지 못했습니다(총 %d 건)", hook.count())
	}
}

func TestNotifyStatusChangeSuppressedByDefault(t *testing.T) {
	f := newNotifyFixture(t)
	hook := newFakeWebhook(t)
	chID := f.createChannel(t, map[string]any{
		"name":   "상태 변경 미구독",
		"kind":   notify.KindDingTalk,
		"config": map[string]any{"webhook": hook.URL},
	})
	finding := f.record(t, "변경 미구독", "high")
	if r := f.request("PATCH", fmt.Sprintf("/api/exploration/findings/%d", finding), `{"status":"false_positive"}`); r.Code != 200 {
		t.Fatalf("상태 변경 실패 %d: %s", r.Code, r.Body)
	}
	if _, _, err := f.pg.FanOutPendingEvents(context.Background(), 500); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.pg.QueryRow(`SELECT count(*) FROM notification_deliveries d
JOIN notification_events e ON e.id = d.event_id
WHERE d.channel_id=$1 AND e.kind=$2`, chID, notify.EventFindingStatusChanged).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("상태 변경을 구독하지 않은 채널은 상태 변경 전송 건을 받으면 안 되는데 %d 건을 받았습니다", n)
	}
}

func TestNotifyTestMessageEndpoint(t *testing.T) {
	f := newNotifyFixture(t)
	hook := newFakeWebhook(t)
	chID := f.createChannel(t, map[string]any{
		"name":   "테스트 발송",
		"kind":   notify.KindDingTalk,
		"config": map[string]any{"webhook": hook.URL},
	})
	if r := f.request("POST", fmt.Sprintf("/api/notify/channels/%d/test", chID), ""); r.Code != 200 {
		t.Fatalf("테스트 발송 실패 %d: %s", r.Code, r.Body)
	}
	if hook.count() != 1 {
		t.Fatalf("가짜 수신 측은 테스트 메시지 1 건을 받아야 하는데 %d 건을 받았습니다", hook.count())
	}
	// 테스트 메시지는 한눈에 테스트임을 알 수 있어야 하며, 실제 취약점으로 오인되면 안 된다.
	// 테스트 메시지 제목은 notify_api.go 의 notifyTestName("테스트 메시지 · 채널 설정 정상").
	if text := markdownText(t, hook.last(t)); !strings.Contains(text, "테스트") {
		t.Fatalf("테스트 메시지에는 테스트임이 표시되어야 합니다: %s", text)
	}
	// 설정이 망가졌을 때는 채널의 원래 오류를 사용자에게 그대로 돌려줘야 한다.
	badID := f.createChannel(t, map[string]any{
		"name":   "잘못된 주소",
		"kind":   notify.KindDingTalk,
		"config": map[string]any{"webhook": "http://127.0.0.1:1/hook"},
	})
	if r := f.request("POST", fmt.Sprintf("/api/notify/channels/%d/test", badID), ""); r.Code != 502 {
		t.Fatalf("전송 실패 시 502 를 반환해야 하는데 %d 를 받았습니다: %s", r.Code, r.Body)
	}
}

func TestNotifyDeliveriesHistoryAndRetry(t *testing.T) {
	f := newNotifyFixture(t)
	// 반드시 실패하는 주소를 가리켜 failed 전송 건을 만든다.
	chID := f.createChannel(t, map[string]any{
		"name":   "실패 재시도",
		"kind":   notify.KindDingTalk,
		"config": map[string]any{"webhook": "http://127.0.0.1:1/hook"},
	})
	f.record(t, "실패할 발송", "high")
	ctx := context.Background()
	if _, _, err := f.pg.FanOutPendingEvents(ctx, 500); err != nil {
		t.Fatal(err)
	}
	ch := f.channel(t, chID)
	// 재시도 예산이 바닥날 때까지 연달아 전송한다.
	for i := 0; i < db.MaxNotifyAttempts; i++ {
		f.n.stepRealtime(ctx, ch, 50, "")
		if _, err := f.pg.Exec(`UPDATE notification_deliveries SET next_attempt_at = now() - interval '1 minute' WHERE channel_id=$1`, chID); err != nil {
			t.Fatal(err)
		}
	}
	var state string
	if err := f.pg.QueryRow(`SELECT state FROM notification_deliveries WHERE channel_id=$1`, chID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != db.NotifyStateFailed {
		t.Fatalf("재시도 소진 후에는 failed 여야 하는데 %s 입니다", state)
	}

	r := f.request("GET", fmt.Sprintf("/api/notify/deliveries?channel_id=%d&state=failed", chID), "")
	if r.Code != 200 {
		t.Fatalf("이력 조회 실패 %d: %s", r.Code, r.Body)
	}
	var hist struct {
		Deliveries []struct {
			ID        int64  `json:"id"`
			State     string `json:"state"`
			LastError string `json:"last_error"`
			Attempts  int    `json:"attempts"`
			Title     string `json:"title"`
		} `json:"deliveries"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &hist); err != nil {
		t.Fatal(err)
	}
	if hist.Total != 1 || len(hist.Deliveries) != 1 {
		t.Fatalf("실패한 전송 건 1 건이 조회되어야 하는데 total=%d len=%d 입니다", hist.Total, len(hist.Deliveries))
	}
	if hist.Deliveries[0].LastError == "" {
		t.Fatal("이력에 실패 원인이 있어야 합니다. 없으면 사용자가 원인을 찾을 수 없습니다")
	}
	if hist.Deliveries[0].Attempts < db.MaxNotifyAttempts {
		t.Fatalf("시도 횟수가 기록되어야 하는데 %d 입니다", hist.Deliveries[0].Attempts)
	}
	if hist.Deliveries[0].Title != "실패할 발송" {
		t.Fatalf("이력에 취약점 제목이 나와야 하는데 %q 입니다", hist.Deliveries[0].Title)
	}

	// 수동 재전송: pending 으로 돌아가고 횟수가 0 으로 초기화되어야 한다.
	if r := f.request("POST", fmt.Sprintf("/api/notify/deliveries/%d/retry", hist.Deliveries[0].ID), ""); r.Code != 200 {
		t.Fatalf("재전송 실패 %d: %s", r.Code, r.Body)
	}
	var attempts int
	if err := f.pg.QueryRow(`SELECT state, attempts FROM notification_deliveries WHERE id=$1`, hist.Deliveries[0].ID).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	if state != db.NotifyStatePending || attempts != 0 {
		t.Fatalf("재전송 후에는 pending 이고 attempts=0 이어야 하는데 %s/%d 입니다", state, attempts)
	}
}

func TestNotifyMetaAndSettingsRoundTrip(t *testing.T) {
	f := newNotifyFixture(t)
	r := f.request("GET", "/api/notify/meta", "")
	if r.Code != 200 {
		t.Fatalf("meta 실패: %s", r.Body)
	}
	var meta struct {
		Kinds []struct {
			Kind       string   `json:"kind"`
			SecretKeys []string `json:"secret_keys"`
		} `json:"kinds"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &meta); err != nil {
		t.Fatal(err)
	}
	if len(meta.Kinds) != len(notify.Kinds()) {
		t.Fatalf("meta 는 채널 %d 개를 모두 나열해야 하는데 %d 개입니다", len(notify.Kinds()), len(meta.Kinds))
	}
	for _, k := range meta.Kinds {
		if len(k.SecretKeys) == 0 {
			t.Errorf("채널 %s 가 자격 증명 필드를 알리지 않았습니다", k.Kind)
		}
	}

	// 전역 설정 세 가지를 왕복 검증한다. 끝의 슬래시는 정규화로 제거되어야 한다. 그러지 않으면 링크가 "//function/..." 으로 만들어진다.
	if r := f.request("PUT", "/api/settings", `{"notify_public_base_url":"https://artex.example.com/","notify_digest_interval_min":15,"notify_enabled":true}`); r.Code != 200 {
		t.Fatalf("설정 쓰기 실패 %d: %s", r.Code, r.Body)
	}
	t.Cleanup(func() {
		f.pg.Exec(`DELETE FROM settings WHERE key IN ($1,$2)`, settingNotifyPublicBaseURL, settingNotifyDigestMinutes)
	})
	payload := f.s.settingsPayload()
	if payload["notify_public_base_url"] != "https://artex.example.com" {
		t.Fatalf("링크 주소가 정규화되지 않았습니다: %v", payload["notify_public_base_url"])
	}
	if payload["notify_digest_interval_min"] != 15 {
		t.Fatalf("요약 주기가 반영되지 않았습니다: %v", payload["notify_digest_interval_min"])
	}

	// 잘못된 값은 거부되어야 한다.
	for _, body := range []string{
		`{"notify_public_base_url":"ftp://x"}`,
		`{"notify_digest_interval_min":0}`,
		`{"notify_digest_interval_min":99999}`,
	} {
		if r := f.request("PUT", "/api/settings", body); r.Code != 400 {
			t.Errorf("%s 는 400 을 반환해야 하는데 %d 를 받았습니다", body, r.Code)
		}
	}
}

// TestNotifyDeepLinkUsesPublicBaseURL 은 링크 조합을 다룬다: public_base_url 이 설정되어 있으면
// 단건 메시지는 반드시 버튼이 있는 ActionCard 를 써야 하고, 링크는 취약점 상세 페이지를 가리켜야 한다.
func TestNotifyDeepLinkUsesPublicBaseURL(t *testing.T) {
	f := newNotifyFixture(t)
	hook := newFakeWebhook(t)
	chID := f.createChannel(t, map[string]any{
		"name":   "링크",
		"kind":   notify.KindDingTalk,
		"config": map[string]any{"webhook": hook.URL},
	})
	finding := f.record(t, "링크가 있는 취약점", "high")
	f.deliver(t, chID, "https://artex.example.com")

	body := hook.last(t)
	card, _ := body["actionCard"].(map[string]any)
	if card == nil {
		t.Fatalf("링크가 있으면 ActionCard 를 써야 하는데 msgtype=%v 입니다", body["msgtype"])
	}
	want := fmt.Sprintf("https://artex.example.com/function/findings/detail?id=%d", finding)
	if card["singleURL"] != want {
		t.Fatalf("링크가 틀렸습니다\n기대 %s\n실제 %v", want, card["singleURL"])
	}
}

// TestNotifyNoDeepLinkWithoutBaseURL 은 반대 경우를 다룬다: 외부 주소가 설정되지 않았으면 잘못된 링크를 만들면 안 되며
// (예: localhost 나 상대 경로를 가리키는 링크), 일반 markdown 으로 되돌아가야 한다.
func TestNotifyNoDeepLinkWithoutBaseURL(t *testing.T) {
	f := newNotifyFixture(t)
	hook := newFakeWebhook(t)
	chID := f.createChannel(t, map[string]any{
		"name":   "링크 없음",
		"kind":   notify.KindDingTalk,
		"config": map[string]any{"webhook": hook.URL},
	})
	f.record(t, "링크 없는 취약점", "high")
	f.deliver(t, chID, "")

	body := hook.last(t)
	if body["msgtype"] != "markdown" {
		t.Fatalf("외부 주소가 설정되지 않았으면 markdown 을 보내야 하는데 %v 입니다", body["msgtype"])
	}
	// 상세 링크 머리글은 markdown.go 가 "[상세 보기](URL)" 로 렌더한다 — 외부 주소가
	// 없으면 이 링크가 아예 나오지 않아야 한다(옛 중국어 "查看详情" 를 검사하면 라벨이
	// 한국어로 바뀐 지금은 항상 통과해 회귀를 못 잡는다).
	if text := markdownText(t, body); strings.Contains(text, "상세 보기") {
		t.Fatalf("외부 주소가 설정되지 않았으면 상세 링크가 나오면 안 됩니다:\n%s", text)
	}
}

// TestNotifyDigestSegmentsAndDefersRemainder 는 "조용한 유실" 수정의 종단 간 증거다.
//
// 요약 메시지는 채널 길이 상한(WeCom 4096 바이트)의 제약을 받으므로, 한 배치가 다 들어가지 않으면 **건 단위로** 잘라야 한다.
// 이번 메시지에 들어간 건은 도달 완료로 표시하고, 나머지는 대기열로 돌아가 다음 메시지를 기다린다. 예전 구현은 배치 전체를
// 성공으로 표시했다 — 잘려 나간 건은 메시지에도, 실패 목록에도 없는데 전송 이력은 성공으로 나와
// 취약점이 그대로 사라졌다.
//
// 네 가지를 단언한다: ① 실제로 담긴 건수만 표시했다 ② 나머지는 여전히 대기 중이다 ③ 미뤄진 건은
// **재시도 횟수를 소모하지 않았다** ④ 한 회차를 더 돌리면 남은 것을 보낼 수 있다(멈추지 않는다).
func TestNotifyDigestSegmentsAndDefersRemainder(t *testing.T) {
	f := newNotifyFixture(t)
	hook := newFakeWebhook(t)
	// WeCom 을 쓴다: markdown 상한이 4096 바이트로 여섯 채널 중 가장 빠듯하다.
	chID := f.createChannel(t, map[string]any{
		"name":   "분할 요약",
		"kind":   notify.KindWeCom,
		"mode":   db.NotifyModeDigest,
		"config": map[string]any{"webhook": hook.URL},
	})
	const total = 60
	// 제목을 길게 잡아 60 건이 4096 바이트를 훨씬 넘게 해서 반드시 분할되게 한다.
	longName := strings.Repeat("긴취약점이름", 6)
	for i := 0; i < total; i++ {
		f.record(t, longName+strconv.Itoa(i+1), "high")
	}
	ctx := context.Background()
	if _, _, err := f.pg.FanOutPendingEvents(ctx, 500); err != nil {
		t.Fatal(err)
	}
	f.agePendingBatch(t, chID)
	ch := f.channel(t, chID)

	f.n.stepDigest(ctx, ch, 50, "")
	if hook.count() != 1 {
		t.Fatalf("메시지는 한 건만 발송되어야 하는데 %d 건입니다", hook.count())
	}

	var sent, pending int
	if err := f.pg.QueryRow(`SELECT
    count(*) FILTER (WHERE state=$2),
    count(*) FILTER (WHERE state=$3)
  FROM notification_deliveries WHERE channel_id=$1`, chID, db.NotifyStateSent, db.NotifyStatePending).
		Scan(&sent, &pending); err != nil {
		t.Fatal(err)
	}
	if sent == 0 {
		t.Fatal("도달 완료로 표시된 건이 있어야 합니다")
	}
	if pending == 0 {
		t.Fatalf("한 배치 %d 건이 4096 바이트에 다 들어갈 수 없으므로 대기 중인 나머지가 있어야 합니다. sent=%d", total, sent)
	}
	if sent+pending != total {
		t.Fatalf("건수가 맞지 않습니다: sent=%d pending=%d total=%d(도달도 대기도 아님=유실)", sent, pending, total)
	}
	// 메시지 본문은 이번 메시지에 포함되지 않은 건이 몇 개인지 사실대로 알려야 한다.
	// 분절 안내는 markdown.go 가 "(이 메시지에는 앞 N건만 … 나머지 N건은 다음 메시지에서 …)" 로 렌더한다.
	if text := markdownText(t, hook.last(t)); !strings.Contains(text, "나머지") {
		t.Fatalf("메시지에 이번에 포함되지 않은 건이 있다는 설명이 있어야 합니다:\n%.400s", text)
	}

	// 미뤄진 건은 재시도 예산을 소모하면 안 된다: 가져갈 때 attempts 를 낙관적으로 +1 했으므로 미룰 때 다시 빼야 한다.
	var maxAttempts int
	if err := f.pg.QueryRow(`SELECT COALESCE(max(attempts),0) FROM notification_deliveries
WHERE channel_id=$1 AND state=$2`, chID, db.NotifyStatePending).Scan(&maxAttempts); err != nil {
		t.Fatal(err)
	}
	if maxAttempts > 0 {
		t.Fatalf("미뤄진 건은 재시도 횟수를 소모하면 안 됩니다(그러지 않으면 몇 번 뒤 실패로 판정됩니다). attempts=%d", maxAttempts)
	}

	// 수렴할 때까지 반복한다. 단언하는 것은 **결국 전부 도달**했고 중간에 실제로 여러 회차로 나뉘었다는 것이다 —
	// "두 번째 회차에 다 보냄"보다 강한 단언이다: 분할이 멈추지 않고 남은 건도 잃지 않음을 증명한다.
	rounds := 0
	for {
		var undelivered int
		if err := f.pg.QueryRow(`SELECT count(*) FROM notification_deliveries
WHERE channel_id=$1 AND state <> $2 AND state <> $3`, chID, db.NotifyStateSent, db.NotifyStateFailed).
			Scan(&undelivered); err != nil {
			t.Fatal(err)
		}
		if undelivered == 0 {
			break
		}
		rounds++
		if rounds > total+5 {
			t.Fatalf("분할 전송이 수렴하지 않습니다: %d 회차를 돌았는데도 %d 건이 미결 상태입니다", rounds, undelivered)
		}
		before := hook.count()
		f.n.stepDigest(ctx, ch, 50, "")
		if hook.count() == before {
			t.Fatalf("%d 번째 회차에 아무 진전이 없습니다. 남은 %d 건이 영원히 멈춥니다", rounds, undelivered)
		}
	}
	if rounds < 2 {
		t.Fatalf("4096 바이트 메시지 하나에 긴 제목 취약점 %d 건이 다 들어갈 수 없으므로 여러 회차로 나눠 보내야 하는데 실제로는 %d 회차만 썼습니다", total, rounds)
	}
	// 첫 회차 이후의 각 회차는 **순수 이어 보내기**여야 하며, 채널이 거부한 건은 없어야 한다.
	var failed int
	if err := f.pg.QueryRow(`SELECT count(*) FROM notification_deliveries WHERE channel_id=$1 AND state=$2`,
		chID, db.NotifyStateFailed).Scan(&failed); err != nil {
		t.Fatal(err)
	}
	if failed != 0 {
		t.Fatalf("가짜 수신 측은 항상 성공을 반환하므로 실패한 건이 없어야 하는데 %d 건입니다", failed)
	}
}

// TestNotifyBackoffTableMatchesAttemptBudget 은 어긋남 방지 단언이다.
//
// 재시도 예산(db.MaxNotifyAttempts)과 백오프 순서표(notifyBackoff)는 서로 다른 패키지에 있다.
// 전자는 상태 기계의 정책이고 후자는 엔진의 실행 박자다. 한쪽만 바꾸면 — 예를 들어 예산을 5
// 회로 올리고 백오프 단계 추가를 잊으면 — 코드는 오류를 내지 않고 4·5 번째 재시도가 마지막 단계 간격을 그대로 써서
// "재시도 리듬이 이유 없이 느려짐"으로 나타나며, 원인을 찾을 때 여기를 떠올리기 어렵다.
// 둘의 길이가 같다고 단언해 이런 어긋남이 CI 에서 바로 드러나게 한다.
func TestNotifyBackoffTableMatchesAttemptBudget(t *testing.T) {
	if len(notifyBackoff) != db.MaxNotifyAttempts {
		t.Fatalf("백오프 단계 수(%d)와 최대 시도 횟수(%d)가 다릅니다 — 하나를 바꾸면 다른 하나도 함께 바꿔야 합니다",
			len(notifyBackoff), db.MaxNotifyAttempts)
	}
	// 백오프 간격은 단조 비감소여야 한다. 그러지 않으면 재시도가 갈수록 급해져 오히려 전송 제한을 악화시킨다.
	for i := 1; i < len(notifyBackoff); i++ {
		if notifyBackoff[i] < notifyBackoff[i-1] {
			t.Fatalf("백오프 간격은 단조 비감소여야 합니다: %d 단계 %v < %d 단계 %v",
				i, notifyBackoff[i], i-1, notifyBackoff[i-1])
		}
	}
}

// TestNotifyRateLimitDoesNotConsumeRetryBudget 은 "토큰을 먼저 얻고 그다음 가져간다"는 순서를 고정한다.
// 순서가 뒤집히면(먼저 가져간 뒤 포기) 전송 제한에 막힌 전송 건이 이미 attempts 를 한 번 계산한 상태가 되어,
// 단순한 대기만으로 예산이 바닥나 결국 failed 가 된다.
func TestNotifyRateLimitDoesNotConsumeRetryBudget(t *testing.T) {
	// 토큰 버킷 자체만 테스트하므로 Server 가 필요 없다(이를 위해 만들어서도 안 된다).
	n := &Notifier{buckets: map[int64]*notifyBucket{}}
	now := time.Now()
	// 분당 1 건: 버킷이 꽉 찼을 때 최대 1 건.
	if got := n.takeTokens(1, 1, notifyMaxSendsPerChannelPerTick, now); got != 1 {
		t.Fatalf("버킷이 꽉 찼을 때 분당 1 건이면 토큰 1 개를 가져와야 하는데 %d 입니다", got)
	}
	if got := n.takeTokens(1, 1, notifyMaxSendsPerChannelPerTick, now.Add(time.Millisecond)); got != 0 {
		t.Fatalf("토큰이 바닥나면 즉시 0 을 반환해야 하는데 %d 입니다", got)
	}
	if got := n.takeTokens(1, 1, notifyMaxSendsPerChannelPerTick, now.Add(30*time.Second)); got != 0 {
		t.Fatalf("주기의 절반에서는 토큰 1 개가 다 채워지면 안 되는데 %d 입니다", got)
	}
	if got := n.takeTokens(1, 1, notifyMaxSendsPerChannelPerTick, now.Add(time.Minute)); got != 1 {
		t.Fatalf("한 주기가 지나면 토큰 1 개가 보충되어야 하는데 %d 입니다", got)
	}
	// 전송 제한이 없는 채널은 유한한 상한을 따라, 한 회차가 무한 적체에 붙잡히지 않게 한다.
	if got := n.takeTokens(2, 0, notifyUnlimitedBurstPerTick+10, now); got != notifyUnlimitedBurstPerTick {
		t.Fatalf("전송 제한이 없으면 회차당 상한 %d 를 반환해야 하는데 %d 입니다", notifyUnlimitedBurstPerTick, got)
	}
	// 채널 간 토큰 버킷은 서로 독립적이다.
	if got := n.takeTokens(1, 1, notifyMaxSendsPerChannelPerTick, now.Add(time.Millisecond)); got != 0 {
		t.Fatalf("채널 1 의 버킷은 여전히 비어 있어야 하는데 %d 입니다", got)
	}
}

// TestNotifyTakeTokensKeepsUnusedTokens 는 "want 개만 가져간다"는 의미를 고정한다.
//
// 예전 구현은 버킷을 통째로 비운 뒤 호출자가 잘라 냈기 때문에, rate=100/min 채널이 버킷을 가득 모아도
// 한 회차에 5 건만 쓰고 남은 토큰 95 개는 그냥 버려졌다. 채널에 이번 회차 대기 중인 전송 건이 없어도 똑같이 차감됐다.
// 그 결과 주석이 말하던 "적체 시 rate_per_min 건을 한 번에 몰아 보낼 수 있다"는 어떤 경우에도 불가능했다.
func TestNotifyTakeTokensKeepsUnusedTokens(t *testing.T) {
	n := &Notifier{buckets: map[int64]*notifyBucket{}}
	now := time.Now()
	// 버킷은 처음에 꽉 차 있고(100), 이번 회차에는 5 개만 필요하다.
	if got := n.takeTokens(1, 100, 5, now); got != 5 {
		t.Fatalf("want=5 이면 토큰을 정확히 5 개 가져와야 하는데 %d 입니다", got)
	}
	// 핵심 단언: 남은 95 개는 버킷에 그대로 있어야 하며, 비워져 버려지면 안 된다.
	// 시간을 진행시키지 않아, 가져온 것이 보충분이 아니라 잔량에서만 나올 수 있게 한다.
	if got := n.takeTokens(1, 100, 95, now); got != 95 {
		t.Fatalf("남은 토큰을 계속 가져올 수 있어야 하는데(기대 95) %d 입니다 — 버킷이 회차마다 통째로 비워졌습니다", got)
	}
	if got := n.takeTokens(1, 100, 1, now); got != 0 {
		t.Fatalf("버킷이 이미 비었으므로 0 을 반환해야 하는데 %d 입니다", got)
	}
	// want<=0 이면 토큰을 하나도 차감하면 안 된다(빈 회차는 비용 없음).
	n2 := &Notifier{buckets: map[int64]*notifyBucket{}}
	if got := n2.takeTokens(1, 20, 0, now); got != 0 {
		t.Fatalf("want=0 이면 0 을 반환해야 하는데 %d 입니다", got)
	}
	if got := n2.takeTokens(1, 20, 20, now); got != 20 {
		t.Fatalf("want=0 호출은 토큰을 소모하면 안 되므로 20 개를 모두 가져올 수 있어야 하는데 %d 입니다", got)
	}
}

// TestDigestTickPlanDecouplesBatchSizeFromSendBudget 은 요약 모드의 두 단위를 고정한다.
//
// 요약 배치 크기가 회차당 요청 예산에 묶이면, rate_per_min=20 인 채널은 3 초 tick 마다
// 토큰을 1 개만 보충받아 요약 메시지마다 취약점이 1 건씩만 담긴다 — 기능상 요약이 없는 것과 같은데
// 메시지 머리에는 "최근 30 분간 취약점 1 건 추가"라고 적힌다. 이 퇴화는 오류를 내지 않고,
// 기존 종단 간 케이스로도 드러나지 않으므로(그 케이스들은 stepDigest 에 충분히 큰 limit 를 직접 넘겨
// step 의 할당량 계산을 우회한다) 여기서 결정 자체를 직접 단언한다.
func TestDigestTickPlanDecouplesBatchSizeFromSendBudget(t *testing.T) {
	tokens, claimLimit := digestTickPlan()
	// 배치 하나 = 메시지 하나 = 요청 한 번 = 토큰 하나. 토큰의 단위는 메시지이지 취약점이 아니다.
	if tokens != 1 {
		t.Fatalf("요약 배치 하나는 메시지 한 건만 보내므로 토큰을 정확히 1 개 소모해야 하는데 %d 입니다", tokens)
	}
	if claimLimit != db.MaxDigestBatchSize {
		t.Fatalf("요약 배치 크기는 메모리 상한 db.MaxDigestBatchSize=%d 여야 하는데 %d 입니다",
			db.MaxDigestBatchSize, claimLimit)
	}
	// 핵심 관계: 배치 크기는 회차당 요청 예산보다 훨씬 커야 한다. 둘이 같은 규모가 되면
	// 또다시 "메시지를 몇 건 보내는가"와 "한 배치에 취약점을 몇 건 담는가"를 한 숫자로 섞었다는 뜻이다.
	if claimLimit <= notifyMaxSendsPerChannelPerTick {
		t.Fatalf("요약 배치 크기 %d 는 회차당 요청 예산 %d 의 제약을 받으면 안 됩니다 — "+
			"요청 예산은 임대에서 역산한 '요청을 몇 번 보내는가'이고, '한 배치에 취약점을 몇 건 담는가'와는 다른 단위입니다",
			claimLimit, notifyMaxSendsPerChannelPerTick)
	}
}

// TestNotifyTickBudgetFitsWithinLease 는 또 하나의 어긋남 방지 단언이다.
//
// 채널별 회차당 전송 건수 상한(notifyMaxSendsPerChannelPerTick)은 임대 시간에서 역산한 값이다.
// 한 회차에 순차 전송하는 최악 소요 시간은 반드시 임대보다 짧아야 한다. 그러지 않으면 뒤쪽 건은 다 보내기 전에 임대가 만료되어,
// 다중 인스턴스 배포에서 상대 쪽이 그것들을 다시 가져가 중복 전송한다. 이 세 상수는 서로 다른 곳에 있어
// 어느 하나를 바꿔도 아무 오류 없이 관계가 깨질 수 있다 — 그래서 여기서 고정한다.
func TestNotifyTickBudgetFitsWithinLease(t *testing.T) {
	worst := time.Duration(notifyMaxSendsPerChannelPerTick) * notifySendTimeout
	if worst >= notifyLease {
		t.Fatalf("채널 하나의 한 회차 최악 소요 시간 %v 는 임대 %v 에 도달하거나 넘으면 안 됩니다"+
			"(notifyMaxSendsPerChannelPerTick=%d × notifySendTimeout=%v) — "+
			"이 세 상수 중 하나를 바꾸면 나머지 둘도 함께 확인해야 합니다",
			worst, notifyLease, notifyMaxSendsPerChannelPerTick, notifySendTimeout)
	}
}

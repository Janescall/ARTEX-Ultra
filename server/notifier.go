package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/notify"
)

// 전역 설정 키(settings 키-값 테이블에 저장하므로 테이블을 따로 만들 필요가 없다).
const (
	// settingNotifyEnabled 는 발송 전체 스위치다. 기본값은 켜짐이다. 유지보수 중 한 번에 발송을 멈추는 용도이지,
	// 기능의 활성화 조건이 아니다 — 실제 활성화 조건은 "채널이 설정되어 있는가"다.
	settingNotifyEnabled = "notify_enabled"
	// settingNotifyPublicBaseURL 은 취약점 상세 링크를 만들 때 쓰는 외부 접속 주소다
	// (예: https://artex.example.com). 비워 두면 메시지에 링크 버튼을 넣지 않는다.
	// 프로젝트에 재사용할 수 있는 외부 주소 설정이 없어서 여기에 새로 추가했다.
	settingNotifyPublicBaseURL = "notify_public_base_url"
	// settingNotifyDigestMinutes 는 요약 모드의 주기(분)다.
	settingNotifyDigestMinutes = "notify_digest_interval_min"
)

const (
	// notifyTick 은 전송 엔진의 폴링 간격이다. 3 초가 이 엔진의 실시간성 상한이며,
	// "취약점 DB 저장"부터 "메시지가 IM 에 도착"하기까지의 주된 지연 요인이기도 하다.
	notifyTick = 3 * time.Second
	// notifyBackgroundDisabledEnv 가 설정되면 서버가 백그라운드 전송 루프
	// (newNotifier(s).Run)를 띄우지 않는다. 통합 테스트는 stepRealtime·stepDigest 를
	// 직접 호출해 분배 결과를 결정론적으로 검증하는데, 3 초 주기의 백그라운드 루프가
	// 같은 채널을 동시에 처리하면 집계가 타이밍에 따라 흔들린다. 이를 막기 위한
	// 테스트 전용 스위치이며, 변수가 없으면 평소대로 기동한다(프로덕션 동작 불변).
	notifyBackgroundDisabledEnv = "ARTEX_NOTIFY_BACKGROUND_DISABLED"
	// notifyLease 는 전송 건을 가져갈 때 거는 임대(lease) 시간이다. 1회 전송의 최악 소요 시간보다 충분히 커야 한다
	// (notify 패키지 HTTP 클라이언트 타임아웃 15 초). 그렇지 않으면 같은 행을 두 개의
	// dispatcher 가 동시에 전송하게 된다.
	notifyLease = 3 * time.Minute
	// notifyFanOutPerTick 은 회차마다 분배하는 이벤트 수를 제한해, 채널을 처음 활성화할 때
	// 과거 적체분이 한꺼번에 전송 작업으로 펼쳐지는 것을 막는다.
	notifyFanOutPerTick = 200
	// notifyDefaultDigestMinutes 는 요약 주기의 기본값이다.
	notifyDefaultDigestMinutes = 30
	// notifyUnlimitedBurstPerTick 은 채널에 전송 제한이 없을 때의 회차당 전송 상한이다.
	// 존재 이유는 "채널 하나를 무제한으로 설정 + 한 번에 취약점 수천 건 발견"이
	// 한 회차 루프를 오래 붙잡아 두는 것을 막기 위해서다.
	notifyUnlimitedBurstPerTick = 50
	// notifyMaxSendsPerChannelPerTick 은 채널 하나가 한 회차에 최대 몇 건까지 전송하는지다.
	//
	// 이 상한은 **임대 시간**에서 역산한다. 가져갈 때 행에 거는 것은 임대(notifyLease = 3 분)이므로,
	// 한 회차에 순차 전송하는 건수가 많아 최악 소요 시간이 임대를 넘으면 뒤쪽 건은 다 보내기도 전에 임대가 만료된다.
	// 단일 프로세스 안에서는 상관없지만(Run 은 단일 goroutine 이 순차 실행하고 tick 은 재진입하지 않는다), **두
	// 프로세스가 같은 DB 에 연결된** 경우 상대 쪽이 임대가 만료된 행을 다시 가져가 중복 전송하고,
	// attempts 를 이중으로 올리며, 원래 프로세스가 아직 전송 중인데도 실패로 판정한다.
	//
	// 값 선정: 3 분 임대 / 30 초 1회 타임아웃 = 6 은 **임대를 꽉 채우는** 값이라 여유가 0 이므로
	// 쓸 수 없다. 5 로 두면 최악 소요 150 초에 30 초 여유가 남는다. 이 관계는
	// TestNotifyTickBudgetFitsWithinLease 가 고정한다 — notifyLease,
	// notifySendTimeout, 이 값 중 어느 하나를 바꿔도 그 단언이 실패한다.
	notifyMaxSendsPerChannelPerTick = 5
	// notifySendTimeout 은 1회 전송의 타임아웃이다. 바로 위 상수의 값도 이것으로 정해지며,
	// 둘을 곱한 값이 notifyLease 를 넘으면 안 된다. TestNotifyTickBudgetFitsWithinLease 참고.
	notifySendTimeout = 30 * time.Second
)

// notifyBackoff 는 실패 재시도의 백오프 순서이며, 인덱스는 이미 시도한 횟수다.
// 기회 3 번(첫 시도 포함)은 db.MaxNotifyAttempts 와 대응하므로 둘은 반드시 함께 바꾼다.
var notifyBackoff = []time.Duration{
	time.Second,
	5 * time.Second,
	30 * time.Second,
}

// 전달 실패·지연 사유. notification_deliveries.last_error 에 저장되어
// notify_api.go 의 전달 이력 응답을 거쳐 알림 페이지 「전달 기록」 표(delivery-list.tsx)에
// 그대로 표시된다. 따라서 사용자 노출 문구라 한국어로 둔다(진단 로그 log.Printf 는 원문 보존, Z2).
const (
	errDeliveryChannelKindUnregistered = "등록되지 않은 채널 유형입니다: %q"
	errDeliverySnapshotUnrenderable    = "이벤트 스냅샷을 해석하지 못해 이 취약점을 메시지로 만들지 못했습니다"
	errDeliveryChannelLengthCapped     = "이 메시지가 채널 길이 상한에 도달해 앞의 %d건만 전송했고, 나머지는 다음 배치로 미룹니다"
	errDeliveryNoDeliveredCount        = "채널이 전송 건수를 보고하지 않았습니다(delivered=%d)"
	errDeliveryRetryExhausted          = "%d회 재시도 후에도 실패했습니다: %s"
	errDeliverySnapshotEmpty           = "전달 항목 #%d 의 이벤트 스냅샷이 비어 있습니다"
	errDeliverySnapshotParse           = "전달 항목 #%d 의 이벤트 스냅샷을 해석하지 못했습니다: %w"
	errDeliveryBatchAllUnparseable     = "요약 배치의 전달 %d건을 모두 해석하지 못했습니다"
)

// Notifier 는 취약점 알림 발송의 전송 엔진이다.
//
// Scheduler 와 나란히 독립 goroutine 으로 실행된다(server.New 참고). 일부러 Scheduler 의
// tick 을 재사용하지 않는다. 발송의 실시간성 요구(3 초)는 트리거의 업무 리듬과 다르고,
// 둘의 실패가 서로 얽히지 않아야 한다 — 발송이 막혀도 agent 트리거에 영향을 주면 안 된다.
type Notifier struct {
	s  *Server
	pg *db.DB

	// mu 는 buckets 를 보호한다. 채널 수가 적고 경합이 낮아 뮤텍스 하나로 충분하며,
	// 이를 위해 더 세밀한 구조를 들일 가치는 없다.
	mu      sync.Mutex
	buckets map[int64]*notifyBucket
}

// notifyBucket 은 채널별 토큰 버킷이다.
//
// "분당 개수를 센 뒤 0 으로 초기화"하는 슬라이딩 윈도 대신 토큰 버킷을 쓰는 이유는 전자의 경계 효과가 나쁘기 때문이다.
// 윈도 끝에 20 건을 꽉 채워 보내고 바로 다음 순간 다시 20 건을 보내면 플랫폼 입장에서는 1 초 안에 40 건이라
// 전송 제한에 걸린다. 토큰 버킷은 일정한 속도로 보충되므로 이런 폭주를 자연스럽게 피한다.
type notifyBucket struct {
	tokens   float64
	lastFill time.Time
}

func newNotifier(s *Server) *Notifier {
	return &Notifier{s: s, pg: s.m.pg, buckets: map[int64]*notifyBucket{}}
}

// Run 은 ctx 가 끝날 때까지 반복한다. server.New 가 한 번 시작한다.
func (n *Notifier) Run(ctx context.Context) {
	if n.pg == nil {
		return
	}
	t := time.NewTicker(notifyTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.step(ctx)
		}
	}
}

// step 은 한 회차를 실행한다. 먼저 새 이벤트를 분배하고, 그다음 기한이 된 작업을 전송한다.
//
// 어느 단계가 실패해도 로그만 남기고 루프는 멈추지 않는다 — 알림 시스템 장애가 프로세스 수준 문제로 번져서는 절대 안 된다.
// 각 tick 은 독립적이므로 다음 회차에서 자연스럽게 재시도된다.
func (n *Notifier) step(ctx context.Context) {
	if !n.enabled() {
		return
	}
	if _, _, err := n.pg.FanOutPendingEvents(ctx, notifyFanOutPerTick); err != nil {
		log.Printf("[notify] failed to dispatch events: %v", err)
		return
	}
	channels, err := n.pg.ListNotificationChannels(ctx)
	if err != nil {
		log.Printf("[notify] failed to read channels: %v", err)
		return
	}
	baseURL := n.publicBaseURL()
	for _, ch := range channels {
		if !ch.IsEnabled() {
			continue
		}
		// 토큰 버킷의 계량 단위는 **메시지 건수**(HTTP 요청 수와 같다)이지 취약점 건수가 아니다.
		// 실시간 모드에서는 둘이 같지만(취약점 1 건당 메시지 1 건), 요약 모드에서는 취약점 한 묶음을 합쳐
		// 메시지 1 건으로 보내므로 토큰을 하나만 소모한다.
		//
		// 두 모드 모두 먼저 토큰 버킷에 묻고 나서 할당량만큼 가져간다 — 순서가 바뀌면 전송 제한에 막힌
		// 전송 건이 이미 재시도 횟수를 소모한 상태가 된다.
		now := time.Now()
		if ch.Mode == db.NotifyModeDigest {
			tokens, claimLimit := digestTickPlan()
			if n.takeTokens(ch.ID, ch.RatePerMin, tokens, now) <= 0 {
				continue
			}
			n.stepDigest(ctx, ch, claimLimit, baseURL)
			continue
		}
		allow := n.takeTokens(ch.ID, ch.RatePerMin, notifyMaxSendsPerChannelPerTick, now)
		if allow <= 0 {
			continue
		}
		n.stepRealtime(ctx, ch, allow, baseURL)
	}
}

// digestTickPlan 은 요약 채널의 이번 회차 토큰 소모량과 배치 크기 상한을 반환한다.
//
// 두 반환값은 **서로 다른 단위**이며, 바로 이것이 별도 함수로 뺀 이유다.
//
//   - tokens 는 메시지 건수다. 취약점 한 묶음을 메시지 하나로 합쳐 HTTP 요청을 한 번 보내므로 항상 1 이다.
//     그래서 rate_per_min 은 digest 에도 그대로 적용된다(분당 요약 메시지 최대 이만큼).
//   - claimLimit 는 이번 배치에 담을 최대 취약점 수다. 메모리 상한의 제약만 받으며 요청 예산과는 무관하다.
//
// 예전에는 rate_per_min 을 digest 에 적용하려고 회차당 요청 예산
// (notifyMaxSendsPerChannelPerTick, 임대에서 역산한 값)을 그대로 배치 크기로 넘겼다.
// 그 결과 rate_per_min=20 인 채널은 3 초 tick 마다 토큰을 1 개만 보충받아, 요약 메시지마다
// 취약점이 1 건씩만 담겼다 — digest 가 "요약 문구가 붙은 실시간 발송"으로 퇴화해 읽는 사람은
// "최근 30 분간 취약점 1 건 추가"를 줄줄이 받았고, db.MaxDigestBatchSize 에는 영원히 도달하지 못했다.
//
// 이 증상은 종단 간 테스트로는 잘 드러나지 않으므로(기존 케이스는 모두 충분히 큰 limit 를 직접
// stepDigest 에 넘겨 step 의 할당량 계산을 우회한다) 결정을 여기에 모아
// TestDigestTickPlanDecouplesBatchSizeFromSendBudget 이 직접 고정하게 했다.
func digestTickPlan() (tokens, claimLimit int) {
	return 1, db.MaxDigestBatchSize
}

// stepRealtime 은 채널의 실시간 작업을 가져와 전송한다. 취약점 1 건당 메시지 1 건이다.
func (n *Notifier) stepRealtime(ctx context.Context, ch *db.NotificationChannel, allow int, baseURL string) {
	deliveries, err := n.pg.ClaimRealtimeDeliveries(ctx, ch.ID, allow, notifyLease)
	if err != nil {
		log.Printf("[notify] failed to claim realtime deliveries channel=%d: %v", ch.ID, err)
		return
	}
	if len(deliveries) == 0 {
		return
	}
	channel, cfg, ok := n.adapt(ch)
	if !ok {
		_ = n.pg.FailDeliveries(ctx, deliveryIDs(deliveries), fmt.Sprintf(trMsg(errDeliveryChannelKindUnregistered), ch.Kind))
		return
	}
	for _, dl := range deliveries {
		msg, err := n.renderSingle(ctx, dl, baseURL)
		if err != nil {
			// 렌더링 실패는 로컬 데이터 문제라 재시도해도 나아지지 않는다.
			_ = n.pg.FailDeliveries(ctx, []int64{dl.ID}, err.Error())
			continue
		}
		n.send(ctx, channel, cfg, msg, []*db.NotificationDelivery{dl})
	}
}

// stepDigest 는 배치 기한이 되면 채널의 대기 중 전송 건을 메시지 하나로 모아 보낸다.
func (n *Notifier) stepDigest(ctx context.Context, ch *db.NotificationChannel, allow int, baseURL string) {
	window := n.digestInterval()
	due, err := n.pg.DigestBatchDue(ctx, ch.ID, window)
	if err != nil {
		log.Printf("[notify] failed to evaluate digest batch channel=%d: %v", ch.ID, err)
		return
	}
	if !due {
		return
	}
	deliveries, err := n.pg.ClaimDigestBatch(ctx, ch.ID, allow, notifyLease)
	if err != nil {
		log.Printf("[notify] failed to claim digest batch channel=%d: %v", ch.ID, err)
		return
	}
	if len(deliveries) == 0 {
		return
	}
	channel, cfg, ok := n.adapt(ch)
	if !ok {
		_ = n.pg.FailDeliveries(ctx, deliveryIDs(deliveries), fmt.Sprintf(trMsg(errDeliveryChannelKindUnregistered), ch.Kind))
		return
	}
	msg, included, err := n.renderBatch(ctx, deliveries, baseURL, int(window.Minutes()))
	if err != nil {
		_ = n.pg.FailDeliveries(ctx, deliveryIDs(deliveries), err.Error())
		return
	}
	// 스냅샷이 깨져 메시지에 들어가지 못한 전송 건은 명시적으로 실패 처리해야 한다. 그러지 않으면
	// included 밖에 남아 메시지에도 실패 목록에도 들어가지 않는다 — 발송이 성공해도 그 상태는
	// 이후 일괄 표시에서 누락되어, 임대가 만료돼 반복해서 다시 가져가질 때까지 영원히 sending 에 머문다.
	if skipped := excludeDeliveries(deliveries, included); len(skipped) > 0 {
		reason := errDeliverySnapshotUnrenderable
		if fErr := n.pg.FailDeliveries(ctx, deliveryIDs(skipped), reason); fErr != nil {
			log.Printf("[notify] failed to mark deliveries with bad snapshots channel=%s ids=%v: %v", ch.Kind, deliveryIDs(skipped), fErr)
		}
		log.Printf("[notify] skipped %d deliveries with unparsable snapshots channel=%d", len(skipped), ch.ID)
	}
	// 메시지에 들어간 것만 send 에 넘긴다. included[i] 와 msg.Items[i] 는 엄밀히 대응하며,
	// send 는 이 대응 관계로 "채널이 앞 K 건을 담았다고 보고함"을 올바른 전송 행에 반영한다.
	n.send(ctx, channel, cfg, msg, included)
}

// send 는 전송하고 결과에 따라 상태를 전이시킨다.
//
// 같은 묶음의 전송 건(요약 모드에서는 수십 건일 수 있음)은 발송 결과 하나를 공유한다. 모두 도달하거나 묶음 전체를 재시도한다.
// 건별 재시도는 하지 않는다 — 요약 메시지는 하나이므로 그중 일부만 다시 보내면 배치 의미가 어그러진다.
//
// 유일한 예외는 **채널 길이 상한으로 인한 분할**이다. 채널이 실제로 앞 K 건만 담았다고 보고하면,
// K+1 번째부터는 다음 배치로 남겨야지 함께 성공으로 표시해서는 안 된다. 그러지 않으면 잘려 나간
// 취약점들이 메시지에도, 실패 목록에도 없이 완전히 사라진다.
func (n *Notifier) send(ctx context.Context, channel notify.Channel, cfg map[string]any, msg notify.Message, deliveries []*db.NotificationDelivery) {
	// 1회 전송에 상한을 두어, 어느 채널 하나가 막혀 이번 회차의 나머지 채널을 모두 붙잡는 일을 막는다.
	sendCtx, cancel := context.WithTimeout(ctx, notifySendTimeout)
	defer cancel()
	delivered, err := channel.Send(sendCtx, cfg, msg)
	if err == nil && delivered > 0 {
		if delivered > len(deliveries) {
			// 채널이 보고한 건수가 전송 건수를 넘을 수는 없다. 실제로 그렇다면 렌더링 계층이 잘못 계산한 것이므로
			// 전부 도달한 것으로 처리하고 문제를 기록해 두는 편이 레코드를 엉망으로 쓰는 것보다 낫다.
			log.Printf("[notify] channel reported %d delivered, more than the %d sent channel=%s; treating all as delivered",
				delivered, len(deliveries), channel.Kind())
			delivered = len(deliveries)
		}
		sent, rest := deliveries[:delivered], deliveries[delivered:]
		if err := n.pg.MarkDeliveriesSent(ctx, deliveryIDs(sent)); err != nil {
			log.Printf("[notify] failed to mark as delivered channel=%s ids=%v: %v", channel.Kind(), deliveryIDs(sent), err)
		}
		if len(rest) > 0 {
			// 이번 메시지가 채널 길이 상한에 도달했다. 나머지는 즉시 대기열로 돌려 다음 tick 에서 이어 보낸다.
			// RescheduleDeliveries 가 아니라 DeferDeliveries 를 쓴다 — 이것은 실패가 아니므로
			// 재시도 예산을 소모하면 안 된다(가져갈 때 낙관적으로 +1 했으므로 거기서 다시 뺀다).
			if err := n.pg.DeferDeliveries(ctx, deliveryIDs(rest),
				fmt.Sprintf(trMsg(errDeliveryChannelLengthCapped), delivered)); err != nil {
				log.Printf("[notify] failed to queue remaining segments channel=%s ids=%v: %v", channel.Kind(), deliveryIDs(rest), err)
			}
		}
		return
	}
	if err == nil {
		// 채널이 오류도 보고하지 않고 몇 건을 보냈는지도 말하지 않았다. 실패로 처리해(백오프 적용)
		// 이 전송 건이 반복해서 가져가지기만 하고 영원히 표시되지 않는 일을 막는다.
		err = fmt.Errorf(trMsg(errDeliveryNoDeliveredCount), delivered)
	}

	// 실패 처리는 **건별로** 결정하며, 묶음 전체의 최대 시도 횟수로 판단하지 않는다.
	//
	// 예전에는 `if maxAttempts(deliveries) >= MaxNotifyAttempts` 로 묶음 전체를 실패 처리했지만, 묶음 안의
	// 건마다 시도 횟수가 다르다. 이미 두 번 재시도한 오래된 전송 건(attempts=2)이 같은 묶음의
	// 새 전송 건(attempts=1)까지 failed 로 끌고 들어가 — 새 취약점이 재시도 한 번 못 해 보고 영구히 사라졌고,
	// "오래된 행이 새 행을 끌어내리지 않게 한다"는 본래 취지와 정반대였다.
	permanent := notify.IsPermanent(err)
	var failIDs, exhaustedIDs []int64
	byDelay := map[time.Duration][]int64{}
	for _, dl := range deliveries {
		switch {
		case permanent:
			failIDs = append(failIDs, dl.ID)
		case dl.Attempts >= db.MaxNotifyAttempts:
			exhaustedIDs = append(exhaustedIDs, dl.ID)
		default:
			delay := notifyBackoff[min(dl.Attempts, len(notifyBackoff)-1)]
			byDelay[delay] = append(byDelay[delay], dl.ID)
		}
	}

	if len(failIDs) > 0 {
		if fErr := n.pg.FailDeliveries(ctx, failIDs, err.Error()); fErr != nil {
			log.Printf("[notify] failed to mark failure state channel=%s ids=%v: %v", channel.Kind(), failIDs, fErr)
		}
	}
	if len(exhaustedIDs) > 0 {
		reason := fmt.Sprintf(trMsg(errDeliveryRetryExhausted), db.MaxNotifyAttempts, err)
		if fErr := n.pg.FailDeliveries(ctx, exhaustedIDs, reason); fErr != nil {
			log.Printf("[notify] failed to mark failure state channel=%s ids=%v: %v", channel.Kind(), exhaustedIDs, fErr)
		}
	}
	// 지연 시간별로 묶어 재스케줄한다. 백오프가 3 단계뿐이라 그룹 수가 원래 매우 적으므로 건마다 따로
	// UPDATE 를 보낼 필요가 없다(그러면 500 건짜리 배치가 왕복 500 번을 만든다).
	for delay, group := range byDelay {
		if rErr := n.pg.RescheduleDeliveries(ctx, group, delay, err.Error()); rErr != nil {
			log.Printf("[notify] failed to requeue deliveries channel=%s ids=%v: %v", channel.Kind(), group, rErr)
		}
	}
	if len(failIDs)+len(exhaustedIDs) > 0 {
		log.Printf("[notify] delivery failed channel=%d kind=%s permanent=%d retries_exhausted=%d pending_retry=%d: %s",
			deliveries[0].ChannelID, channel.Kind(), len(failIDs), len(exhaustedIDs), len(byDelay), err)
	}
}

// excludeDeliveries 는 all 중 keep 에 없는 것들을 반환한다(포인터 동일성으로 비교).
// "메시지에 들어가지 못한" 전송 건을 찾는 데 쓴다 — 이것들은 반드시 명시적으로 처리해야 하며 회색 지대에 남겨 두면 안 된다.
func excludeDeliveries(all, keep []*db.NotificationDelivery) []*db.NotificationDelivery {
	inKeep := make(map[*db.NotificationDelivery]bool, len(keep))
	for _, dl := range keep {
		inKeep[dl] = true
	}
	var out []*db.NotificationDelivery
	for _, dl := range all {
		if !inKeep[dl] {
			out = append(out, dl)
		}
	}
	return out
}

// adapt 는 채널 구현을 가져와 그 설정을 해석한다.
// ok=false 를 반환하면 유형이 등록되지 않은 것이므로, 전송은 무한 재시도하지 말고 바로 실패 처리해야 한다.
func (n *Notifier) adapt(ch *db.NotificationChannel) (notify.Channel, map[string]any, bool) {
	channel, ok := notify.Get(ch.Kind)
	if !ok {
		return nil, nil, false
	}
	var cfg map[string]any
	if len(ch.Config) > 0 {
		// 설정 해석에 실패하면 빈 map 을 준다. 채널 자체의 Validate 가 "어느 필드가 빠졌는지"를 알려 주며,
		// 그 오류가 JSON 해석 오류보다 사용자가 고치는 데 더 도움이 된다.
		_ = json.Unmarshal(ch.Config, &cfg)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	return channel, cfg, true
}

// renderSingle 은 취약점 1 건짜리 메시지를 렌더링한다.
func (n *Notifier) renderSingle(ctx context.Context, dl *db.NotificationDelivery, baseURL string) (notify.Message, error) {
	snap, err := parseSnapshot(dl)
	if err != nil {
		return notify.Message{}, err
	}
	item, err := n.itemFor(ctx, snap, baseURL)
	if err != nil {
		return notify.Message{}, err
	}
	return notify.Message{Items: []notify.Item{item}, HomeURL: baseURL}, nil
}

// renderBatch 는 요약 메시지를 렌더링한다. 스냅샷을 건별로 해석한다 — 한 건이 깨지면 그 건만 건너뛰고,
// 그 때문에 요약 전체가 사라지지 않게 한다.
//
// 반환값 included 와 msg.Items 는 **엄밀히 일대일 대응**한다(i 번째 전송 건 ↔ i 번째 항목).
// 이 대응 관계는 필수 요건이다. 호출자는 "채널이 앞 K 건을 담았다고 보고함"에 따라 앞 K 개 전송 건을
// 도달 완료로 표시한다. 여기서 깨진 스냅샷을 건너뛰면서 그 전송 건을 included 에서 빼지 않으면
// 인덱스가 어긋난다 — 실패해야 할 깨진 항목이 도달 완료로 표시되고, 정상 항목은 미도달로 오판된다.
// 깨진 것들은 호출자가 명시적으로 실패 처리한다. stepDigest 참고.
func (n *Notifier) renderBatch(ctx context.Context, deliveries []*db.NotificationDelivery, baseURL string, windowMinutes int) (notify.Message, []*db.NotificationDelivery, error) {
	items := make([]notify.Item, 0, len(deliveries))
	included := make([]*db.NotificationDelivery, 0, len(deliveries))
	for _, dl := range deliveries {
		snap, err := parseSnapshot(dl)
		if err != nil {
			// 깨진 스냅샷은 메시지에도, included 에도 넣지 않는다 — 그 처리는 호출자가 맡는다
			// ("도달 완료"에 섞어 슬쩍 넘기지 않고 명시적으로 실패 처리한다).
			log.Printf("[notify] skipped unparsable snapshot in digest batch delivery=%d: %v", dl.ID, err)
			continue
		}
		item, err := n.itemFor(ctx, snap, baseURL)
		if err != nil {
			return notify.Message{}, nil, err
		}
		items = append(items, item)
		included = append(included, dl)
	}
	if len(items) == 0 {
		return notify.Message{}, nil, fmt.Errorf(trMsg(errDeliveryBatchAllUnparseable), len(deliveries))
	}
	return notify.Message{
		Items:         items,
		Batch:         true,
		WindowMinutes: windowMinutes,
		HomeURL:       baseURL,
	}, included, nil
}

// itemFor 는 이벤트 스냅샷을 발송할 항목으로 렌더링하면서, 자산 이름과 상세 링크도 함께 해석한다.
func (n *Notifier) itemFor(ctx context.Context, snap notify.Snapshot, baseURL string) (notify.Item, error) {
	assets, err := n.pg.NotificationAssetNames(ctx, snap.AssetIDs)
	if err != nil {
		// 자산 이름 해석 실패가 발송을 막아서는 안 된다. 이름을 못 읽는 것은 알림을 못 받는 것보다 훨씬 가볍고,
		// 메시지에서 자산 한 줄이 빠질 뿐이다.
		log.Printf("[notify] failed to resolve asset name finding=%d: %v", snap.FindingID, err)
	}
	item := notify.Item{
		FindingID:  snap.FindingID,
		Name:       snap.Name,
		VulnClass:  snap.VulnClass,
		Severity:   snap.Severity,
		Summary:    snap.Summary,
		Assets:     assets,
		FromStatus: snap.FromStatus,
		ToStatus:   snap.ToStatus,
	}
	if baseURL != "" {
		// 상세 페이지 라우트는 web/src/app/(main)/function/findings/detail/page.tsx 참고.
		// 이 페이지는 query 파라미터 id 에서 취약점 id 를 읽는다.
		item.DetailURL = fmt.Sprintf("%s/function/findings/detail?id=%d", baseURL, snap.FindingID)
	}
	return item, nil
}

// takeTokens 는 채널 토큰 버킷에서 **최대 want 개**의 토큰을 가져가고, 실제로 가져간 수를 반환한다.
//
// 토큰 1 개 = 메시지 1 건(HTTP 요청 1 회). 실시간 모드에서는 호출자가 필요한 건수만큼 넘기고,
// 요약 모드에서는 취약점 한 묶음을 메시지 하나로 보내므로 1 을 넘긴다.
//
// 버킷 용량은 그 채널의 분당 상한이며 일정한 속도로 보충된다. ratePerMin<=0 은 전송 제한 없음을 뜻하며,
// 이때는 유한하지만 충분히 큰 값을 반환해 단일 회차 루프가 무한 적체에 붙잡히지 않게 한다.
//
// want 상한은 꼭 필요하다. 없으면 버킷을 통째로 비울 수밖에 없는데, 호출자에게는 따로 회차당 상한이 있어
// 더 가져간 토큰은 쓰이지도 않고 다음 보충 전에 그냥 사라진다 — 모아 둔 폭주 용량에는 영원히 도달할 수 없고,
// "이번 회차에 대기 중인 전송 건이 하나도 없는" 경우에도 똑같이 차감된다.
func (n *Notifier) takeTokens(channelID int64, ratePerMin, want int, now time.Time) int {
	if want <= 0 {
		return 0
	}
	if ratePerMin <= 0 {
		return min(want, notifyUnlimitedBurstPerTick)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	b := n.buckets[channelID]
	if b == nil {
		b = &notifyBucket{tokens: float64(ratePerMin), lastFill: now}
		n.buckets[channelID] = b
	}
	// 실제 경과 시간에 따라 보충하며, 속도는 초당 ratePerMin/60 이다.
	if elapsed := now.Sub(b.lastFill).Seconds(); elapsed > 0 {
		b.tokens = minF(float64(ratePerMin), b.tokens+elapsed*float64(ratePerMin)/60)
		b.lastFill = now
	}
	// 아주 작은 epsilon 을 더한 뒤 정수로 만든다. 토큰 수는 부동소수점 누적값이라 두 번에 나눠 채우면
	// 0.5 + 0.5 가 0.9999999999 가 될 수 있고, 바로 int() 하면 0 으로 잘린다 —
	// 수학적으로는 꽉 찬 버킷에서 토큰을 꺼낼 수 없게 된다. 1e-9 는 토큰 1 개보다 훨씬 작아 실제 부족분을 놓치지 않는다.
	take := min(int(b.tokens+1e-9), want)
	if take <= 0 {
		return 0
	}
	b.tokens -= float64(take)
	return take
}

// enabled 는 전체 스위치를 읽는다.
func (n *Notifier) enabled() bool {
	return n.pg.GetBool(settingNotifyEnabled, true)
}

// publicBaseURL 은 링크용 외부 주소를 끝의 슬래시를 떼고 반환한다.
func (n *Notifier) publicBaseURL() string {
	v, ok, err := n.pg.GetSetting(settingNotifyPublicBaseURL)
	if err != nil || !ok {
		return ""
	}
	return trimTrailingSlash(v)
}

// digestInterval 은 요약 주기를 반환하며, 잘못되었거나 설정되지 않았으면 기본값으로 되돌린다.
func (n *Notifier) digestInterval() time.Duration {
	v, ok, err := n.pg.GetSetting(settingNotifyDigestMinutes)
	if err != nil || !ok {
		return time.Duration(notifyDefaultDigestMinutes) * time.Minute
	}
	m := 0
	if _, err := fmt.Sscanf(v, "%d", &m); err != nil || m <= 0 {
		return time.Duration(notifyDefaultDigestMinutes) * time.Minute
	}
	return time.Duration(m) * time.Minute
}

// parseSnapshot 은 전송 건에 대응하는 이벤트의 스냅샷을 해석한다.
func parseSnapshot(dl *db.NotificationDelivery) (notify.Snapshot, error) {
	var snap notify.Snapshot
	if len(dl.Snapshot) == 0 {
		return snap, fmt.Errorf(trMsg(errDeliverySnapshotEmpty), dl.ID)
	}
	if err := json.Unmarshal(dl.Snapshot, &snap); err != nil {
		return snap, fmt.Errorf(trMsg(errDeliverySnapshotParse), dl.ID, err)
	}
	if snap.Kind == "" {
		// 이벤트 유형은 이벤트 행을 기준으로 한다. 스냅샷의 값은 이전 버전이 썼을 수 있다.
		snap.Kind = dl.EventKind
	}
	return snap, nil
}

func deliveryIDs(deliveries []*db.NotificationDelivery) []int64 {
	out := make([]int64, 0, len(deliveries))
	for _, dl := range deliveries {
		out = append(out, dl.ID)
	}
	return out
}

func trimTrailingSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

func minF(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

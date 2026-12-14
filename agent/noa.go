package agent

import (
	"log"
	"path/filepath"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/noaadapter"
)

// noaWarn returns a diagnostics sink tagging non-fatal noa messages with the
// session, routed through the package logger (agents have no per-instance one).
func noaWarn(session string) func(string) {
	return func(msg string) { log.Printf("[noa] %s: %s", session, msg) }
}

// noa 는 norma v0.4.0 에서 도입된 「모델 주도 컨텍스트 압축」 기능이며, 플랫폼 실험 기능으로 사용자가
// 시스템 설정에서 켜고 끈다. 내장 compaction 과는 배타적이다: noaadapter.Enable 이 유일한 진입점으로, 한 번에
// 컨텍스트 관리자(Compactor), Compress 도구, 세 부분으로 된 상주 프롬프트를 건다. Enable 을 호출하지 않으면 꺼진 것이다
// (내장 compaction 은 평소대로 동작). 스위치는 각 agent 에 주입된 noaEnabledFn 이 해석하며 run 마다 한 번
// 읽으므로, 전환은 이후 시작되는 run 에만 영향을 주고 agent 를 다시 만들 필요가 없다.

// enableNoa 는 해석기가 켜짐을 보고하면 noa 를 opts 에 연결한다. archiveRoot 는 압축 원문의 영구 저장 기준 디렉터리이고
// (전역 workDir 을 쓰며 모든 agent 가 <workDir>/noa 아래에 모이고 작업/의도 디렉터리로 흩어지지 않음), sessionID 는
// 그 아래 아카이브 하위 디렉터리 이름이다(전역 유일하므로 같은 기준 디렉터리 안에서 충돌하지 않음).
//
// noa 는 실험 기능이다: 연결에 실패해도 실제 작업을 중단해서는 안 된다. 오류가 나면 onWarn 으로 보고하고 내장 압축으로 되돌린다.
// 활성화에 성공하면 opts.Compaction 을 비워, agentcore 가 「두 컨텍스트 관리자가 동시에 설정됨」 경고를 내지 않게 한다.
func enableNoa(opts *agentcore.Options, enabled func() bool, archiveRoot, sessionID string, onWarn func(string)) {
	if enabled == nil || !enabled() {
		return
	}
	if opts.OnWarn == nil {
		opts.OnWarn = onWarn
	}
	if err := noaadapter.Enable(opts, noaadapter.Options{
		ArchiveBaseDir: filepath.Join(archiveRoot, "noa"),
		SessionID:      sessionID,
		OnWarn:         onWarn,
	}); err != nil {
		if onWarn != nil {
			onWarn("noa 압축 활성화에 실패해 내장 압축으로 되돌립니다: " + err.Error())
		}
		return
	}
	// Compactor 가 Compaction 보다 우선하지만 둘이 함께 있으면 agentcore 가 매번 경고하므로 명시적으로 비운다.
	opts.Compaction = nil
}

package agent

import (
	"context"
	"errors"
	"fmt"
)

// AbortCause names why an agent run's context was cancelled. Every cancellation
// site should attach one so the activity trace can report the real initiator.
type AbortCause struct {
	Code  string
	Short string
	Text  string
}

func (c *AbortCause) Error() string { return c.Text }

func cause(code, short, text string) *AbortCause {
	return &AbortCause{Code: code, Short: short, Text: text}
}

// Causef builds a cause that includes runtime-specific detail.
func Causef(code, short, format string, args ...any) *AbortCause {
	return &AbortCause{Code: code, Short: short, Text: fmt.Sprintf(format, args...)}
}

var (
	// Task-level execution context.
	AbortPausedByUser = cause("paused_by_user", "사용자가 작업을 일시정지했습니다",
		"사용자가 작업 제어 API(POST /api/tasks/{id}/control, action=pause)로 작업을 일시정지했습니다. 이번 Planner/Worker 실행은 의도적으로 취소되었으며, 실행 중이던 의도는 frontier(open)로 돌아가 작업을 재개하면 다시 받아 처음부터 실행합니다")
	AbortPausedByOrchestrator = cause("paused_by_orchestrator", "오케스트레이션 Agent 가 작업을 일시정지했습니다",
		"오케스트레이션 Agent 가 pause_task 도구를 호출해 이 작업을 일시정지했습니다. 이번 Planner/Worker 실행은 의도적으로 취소되었으며, 실행 중이던 의도는 frontier(open)로 돌아가 재개 후 다시 실행합니다")
	AbortTaskDeleted = cause("task_deleted", "작업이 삭제되었습니다",
		"작업을 삭제하는 중입니다(DELETE /api/tasks/{id}). 삭제 차단벽이 이 작업에서 실행 중인 Planner, Worker, 메인 Agent 를 취소했으며, 이번 실행 결과는 더 이상 사용되지 않습니다")
	AbortPausedOnReload = cause("paused_on_reload", "백엔드가 작업의 일시정지 상태를 복원했습니다",
		"백엔드가 시작하면서 데이터베이스에 저장된 상태에 따라 작업 일시정지를 복원했습니다. 이번 실행은 취소되었으며, 정상이라면 복원 단계에는 실행 중인 Agent 가 없습니다")
	AbortGoalMet = cause("goal_met", "플래너가 작업 목표 달성을 판정했습니다",
		"플래너가 작업 목표 달성을 판정해 작업을 done 으로 설정한 뒤, 아직 실행 중인 Worker 를 취소했습니다. 이 의도들은 실패가 아니라 stopped 로 표시됩니다")
	AbortSettleDrainTimeout = cause("settle_drain_timeout", "작업 시간 초과 마무리의 대기 시간을 모두 썼습니다",
		"작업이 timeout 에 도달한 뒤 실행 중인 Worker 가 정상적으로 마무리하기를 기다렸지만 90초 drain 유예로도 부족해 강제 취소했습니다. 의도는 exhausted 로 표시되며, 마무리 단계에서 이미 기록된 사실과 자산은 보존됩니다")

	// Per-work context.
	AbortKilledByPlanner = cause("killed_by_planner", "플래너가 이 의도를 종료했습니다",
		"플래너가 kill_work 를 호출해 이 의도를 직접 종료했습니다. 보통 방향이 빗나갔거나 계속할 가치가 없다는 뜻이며, 의도는 stopped 로 표시되고 자동으로 다시 받지 않습니다")
	AbortWorkPausedByUser = cause("work_paused_by_user", "사용자가 이 Worker 의도를 일시정지했습니다",
		"사용자가 실행 중인 Worker 를 일시정지했습니다. 이번 호출은 취소되고 의도는 paused 로 바뀌었습니다. 이미 등록된 의도, 사실, 취약점, 활동 기록은 모두 보존되며 재개 후 처음부터 다시 실행합니다")
	AbortWorkCancelledByUser = cause("work_cancelled_by_user", "사용자가 이 Worker 의도를 삭제했습니다",
		"사용자가 실행 중인 Worker 를 삭제했습니다. 이번 호출은 취소되었습니다. Worker 가 쓰기 구역을 벗어나면 서버가 사용자가 고른 삭제 방식대로 이 의도를 처리합니다 — 소프트 삭제는 삭제됨으로만 표시하고 모든 산출물을 보존하며, 하드 삭제는 이 의도와 이것만이 뒷받침하던 하류 노드를 연쇄적으로 제거합니다")
	AbortWorkFinished = cause("work_finished", "Worker 가 정상 종료되어 context 를 해제했습니다",
		"Worker 가 정상 종료되어 엔진이 detachWork 에서 context 리소스를 해제했습니다. 실행 중단이 아닙니다. 중단 메시지에 이것이 보인다면 취소와 종료 이벤트 사이에 경쟁이 일어났다는 뜻입니다")
	AbortPausedRaceGuard = cause("paused_race_guard", "작업 일시정지 중이라 새 실행 시작을 거부했습니다",
		"작업이 일시정지 상태일 때 엔진은 새 실행 context 를 내주지 않습니다. claim 과 일시정지 사이의 경쟁으로 Worker 가 계속 시작되는 것을 막기 위한 것이며, 이미 받은 의도는 frontier 로 돌아갑니다")

	// Main Agent and standalone conversation contexts.
	AbortChatStoppedByUser = cause("chat_stopped_by_user", "사용자가 이번 대화를 중지했습니다",
		"사용자가 중지를 눌러 이번 메인 Agent 또는 대화 Agent 실행을 직접 중단했습니다. 이미 생긴 활동 기록은 보존되며, 다음 메시지를 계속 보낼 수 있습니다")
	AbortChatPausedWithTask = cause("chat_paused_with_task", "작업이 일시정지되어 메인 Agent 대화가 중단되었습니다",
		"사용자가 작업을 일시정지하면서 실행 중이던 메인 Agent 대화도 함께 취소되었습니다. 이미 생긴 활동 기록은 보존되며, 작업을 재개해도 이번 메시지를 자동으로 다시 실행하지 않습니다")
	AbortChatTurnFinished = cause("chat_turn_finished", "이번 대화가 정상 종료되어 context 를 해제했습니다",
		"이번 대화가 정상 종료되어 서버가 이 대화의 context 리소스를 해제하는 중입니다. 실행 중단이 아닙니다. 중단 메시지에 이것이 보인다면 취소와 종료 이벤트 사이에 경쟁이 일어났다는 뜻입니다")

	// Process-level and per-run hard backstop.
	AbortShutdown = cause("shutdown", "백엔드 프로세스가 종료되는 중입니다",
		"백엔드 프로세스가 SIGINT 또는 SIGTERM 을 받아 재시작, 업데이트 또는 종료하는 중입니다. 실행 중인 모든 Agent 가 취소되며, 재시작 후 남아 있는 running 의도는 open 으로 초기화되어 다시 실행됩니다")
	AbortRunHardTimeout = cause("run_hard_timeout", "단일 실행의 강제 시간 초과 안전장치가 작동했습니다",
		"단일 실행이 소프트 벽시계 예산과 추가 유예를 넘겼습니다. 모델 요청이나 어떤 도구가 오랫동안 반환되지 않아 정상적인 라운드 경계 마무리를 실행할 수 없었다는 뜻입니다. 중단 직전에 반환되지 않은 마지막 도구 호출을 중점적으로 확인하세요")
)

// AbortReason resolves the named cause attached to a cancelled run context.
func AbortReason(ctx context.Context) (code, short, text string, ok bool) {
	c := context.Cause(ctx)
	if c == nil {
		return "", "", "", false
	}
	var ac *AbortCause
	if errors.As(c, &ac) {
		return ac.Code, ac.Short, ac.Text, true
	}
	switch {
	case errors.Is(c, context.DeadlineExceeded):
		return "deadline_exceeded", "상위 context 가 deadline 에 도달했습니다",
			"상위 context 가 deadline 에 도달했지만 설정한 쪽이 WithTimeoutCause 로 이름 있는 원인을 붙이지 않았습니다: " + c.Error(), true
	case errors.Is(c, context.Canceled):
		return "canceled_no_cause", "취소한 쪽이 이름 있는 원인을 붙이지 않았습니다",
			"상위 context 가 취소되었지만 취소한 쪽이 context.WithCancelCause 로 이름 있는 원인을 붙이지 않았습니다. agent/cancelcause.go 에 원인을 등록하고 그 취소 지점에 연결하세요", true
	default:
		return "other", firstLine(c.Error(), 80), c.Error(), true
	}
}

package server

import (
	"strings"
	"testing"
)

// A long task goal repeated per event was the dominant bloat. These tests pin the
// fix: the task-context header (description + goal) is rendered ONCE per task, no
// matter how many same-task fires are merged.

const longGoal = "문제 f2-05 의 보호된 flag 를 얻어 submit_flag 로 제출한다. 이 문제의 암호문은 이미 크게 좁혀졌고 flag 는 바이너리 내장 데이터에서만 도출할 수 있다……" // 수천 자 분량의 상속된 사실을 대표

func sameTaskFires(n int) []triggeredRun {
	items := make([]triggeredRun, n)
	for i := range items {
		items[i] = triggeredRun{
			agentKey: "tec_benchmark", taskID: 72, taskDesc: "f2-05 리버싱", taskGoal: longGoal,
			message: "【이번 실행은 도구 호출로 트리거됨】\n도구: submit_flag\n입력: {...}\n반환: {correct:false}", mergeable: true,
		}
	}
	return items
}

func TestMergeAllRunsWritesTaskGoalOnce(t *testing.T) {
	out := mergeAllRuns(sameTaskFires(39))
	if got := strings.Count(out.message, longGoal); got != 1 {
		t.Fatalf("same-task goal should appear exactly once in a merged-all run, got %d", got)
	}
	if strings.Count(out.message, "── 트리거 ") < 1 || !strings.Contains(out.message, "트리거 39") {
		t.Fatalf("all 39 event bodies should be present: %q", out.message)
	}
	// A merged run embeds its header inline, so finalTriggerMessage must not re-add it.
	if out.taskDesc != "" || out.taskGoal != "" {
		t.Fatalf("merged run must clear taskDesc/taskGoal to avoid a duplicate header")
	}
	if finalTriggerMessage(out) != out.message {
		t.Fatalf("finalTriggerMessage must not prepend another header for a merged run")
	}
}

func TestMergeAllRunsGroupsInterleavedTasks(t *testing.T) {
	// Fires from two tasks arriving interleaved (A,B,A,B) must still carry each
	// task's context exactly once — grouping, not per-event repetition.
	mk := func(id int64, goal string) triggeredRun {
		return triggeredRun{agentKey: "a", taskID: id, taskDesc: "d", taskGoal: goal, message: "body", mergeable: true}
	}
	out := mergeAllRuns([]triggeredRun{mk(1, "GOAL_A"), mk(2, "GOAL_B"), mk(1, "GOAL_A"), mk(2, "GOAL_B")})
	if got := strings.Count(out.message, "GOAL_A"); got != 1 {
		t.Fatalf("task #1 goal should appear once despite interleaving, got %d", got)
	}
	if got := strings.Count(out.message, "GOAL_B"); got != 1 {
		t.Fatalf("task #2 goal should appear once despite interleaving, got %d", got)
	}
	if !strings.Contains(out.message, "작업 총 2 개") {
		t.Fatalf("header should report 2 tasks: %q", out.message)
	}
	if got := strings.Count(out.message, "── 트리거 "); got != 4 {
		t.Fatalf("all 4 event bodies should be present, got %d", got)
	}
}

func TestMergeTriggeredRunsWritesTaskGoalOnce(t *testing.T) {
	out := mergeTriggeredRuns(sameTaskFires(5))
	if got := strings.Count(out.message, longGoal); got != 1 {
		t.Fatalf("same-task goal should appear exactly once in a by-task merge, got %d", got)
	}
}

func TestFinalTriggerMessageSingleFirePrependsHeaderOnce(t *testing.T) {
	item := sameTaskFires(1)[0]
	msg := finalTriggerMessage(item)
	if got := strings.Count(msg, longGoal); got != 1 {
		t.Fatalf("single fire should carry the task goal exactly once, got %d", got)
	}
	if !strings.HasPrefix(msg, "【작업 #72") {
		t.Fatalf("single fire should be prefixed with the task-context header: %q", msg)
	}
}

func TestTaskContextHeaderEmptyForIntervalFire(t *testing.T) {
	if h := taskContextHeader(0, "", ""); h != "" {
		t.Fatalf("interval/none trigger (no task) must produce no header, got %q", h)
	}
	// An interval fire's message must pass through untouched.
	item := triggeredRun{message: "예약 트리거 본문"}
	if finalTriggerMessage(item) != "예약 트리거 본문" {
		t.Fatalf("interval fire message must pass through unchanged")
	}
}

func TestTaskContextHeaderTruncatesLongGoal(t *testing.T) {
	huge := strings.Repeat("很", 5000)
	h := taskContextHeader(72, "d", huge)
	if len([]rune(h)) > 800 { // 200 desc + 500 goal + 잘림 표시/장식, 5000 보다 훨씬 작음
		t.Fatalf("header should be bounded even for a huge goal, got %d runes", len([]rune(h)))
	}
}

// TestTriggerSynthesisChineseFramingPreserved 는 P3 트리거 메시지 합성부가 만드는 프레이밍
// (에이전트 두뇌 입력)을 명시 고정한다(F10/F19 경계 판정). 이 문구들은 원래 중국어 보존 대상이었으나
// 한국어로 번역했다(함수 이름은 식별자라 그대로 둔다). finalTriggerMessage → runTriggeredRun →
// ca.Chat 의 user 메시지로 들어가는 에이전트 입력이자 전사에 노출되는 이중 용도다.
// 위 머지/헤더 동작 테스트가 `【작업 #`·`── 트리거 `·`작업 총 N 개` 를
// 이미 핀하지만, 작업 컨텍스트 헤더의 목표 프레이밍과 by-task 머지 안내는 아직 미핀이라
// 여기서 보강한다(conversations.go 주석과 짝).
func TestTriggerSynthesisChineseFramingPreserved(t *testing.T) {
	// 작업 컨텍스트 헤더의 목표 프레이밍( (목표: …)) 고정 — 입력에 CJK 를 안 넣어 프레이밍만 검증.
	if h := taskContextHeader(7, "d", "g"); !strings.Contains(h, " (목표: ") {
		t.Fatalf("작업 컨텍스트 헤더의 목표 프레이밍이 바뀌었습니다: %q", h)
	}
	// by-task 머지 안내 프레이밍 고정.
	if out := mergeTriggeredRuns(sameTaskFires(3)); !strings.Contains(out.message, "【이 대화는 작업 #") {
		t.Fatalf("by-task 머지 안내 프레이밍이 바뀌었습니다: %q", out.message)
	}
}

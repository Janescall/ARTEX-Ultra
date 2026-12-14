package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// Planner is the event-driven LLM planner (docs §4.3): each time the asset or
// exploration graph changes (debounced), it reads the exploration route, queries
// assets, judges whether the task goal is met, and emits 0..N exploration intents
// into the frontier. It is the sole intent generator.
type Planner struct {
	findingRecorder   FindingRecorder
	prov              llm.Provider
	model             string
	tx                *transcript.Store                      // raw LLM conversation persistence (nil = off)
	window            int                                    // context window in tokens (for compaction)
	windowFn          func() int                             // optional dynamic task-chain minimum
	maxTurns          int                                    // max agent turns per run (0 = unlimited)
	killWork          func(intentID int64) error             // engine callback to terminate a running work (nil = off)
	steerWork         func(intentID int64, msg string) error // engine callback to steer a running work mid-run (nil = off)
	proxyAddr         string                                 // recording proxy for WebFetch (empty = direct)
	proxyCACert       string                                 // recording proxy's CA cert path (HTTPS verify)
	webSearch         WebSearchOpts                          // web_search tool backend selection (off by default)
	workDir           string                                 // shared work dir (surfaced in prompt as artifact-output target)
	injectConstraints func() bool                            // resolver: inject task operation constraints into system prompt? (nil = yes)
	nonStreamingFn    func() bool                            // resolver: use non-streaming (Complete) path? (nil = streaming)
	noaEnabledFn      func() bool                            // resolver: use experimental noa compaction? (nil = off)
	maxTokensFn       func() int                             // resolver: per-reply output cap (nil/0 = send no cap)
	compactor         *Compactor                             // cold-node compaction (§7); nil = disabled

	// todos keeps ONE plan-scratchpad per task (keyed by exploration id) so the
	// planner's multi-step plan survives across wake-ups — each Plan() is a fresh
	// session, but the shared store lets it record a serial exploit chain once and
	// dispatch it step-by-step over rounds instead of front-loading it in parallel.
	todoMu sync.Mutex
	todos  map[int64]*actool.TodoStore
}

func NewPlanner(prov llm.Provider, model, workDir string, tx *transcript.Store, window, maxTurns int) *Planner {
	return &Planner{prov: prov, model: model, workDir: workDir, tx: tx, window: window, maxTurns: maxTurns, todos: map[int64]*actool.TodoStore{}}
}

func (p *Planner) SetCompactionWindowResolver(fn func() int) { p.windowFn = fn }

// SetCompactor wires the cold-node compactor (cold-digest §7). Called each
// planner wake-up to advance the round counter, maintain cold stamps, and
// (off the hot path) fold cold nodes into digests. nil = feature disabled.
func (p *Planner) SetCompactor(c *Compactor) { p.compactor = c }

// SetNonStreaming wires a resolver deciding whether runs use the non-streaming
// model path (true = non-streaming). nil/unset = streaming (default).
func (p *Planner) SetNonStreaming(fn func() bool) { p.nonStreamingFn = fn }

func (p *Planner) nonStreaming() bool { return p.nonStreamingFn != nil && p.nonStreamingFn() }

// SetNoaEnabled wires a resolver deciding whether runs use the experimental noa
// context-compression mechanism. nil/unset = off (built-in compaction). Read per
// run so the settings toggle takes effect without rebuilding the agent.
func (p *Planner) SetNoaEnabled(fn func() bool) { p.noaEnabledFn = fn }

// SetMaxTokens wires a resolver for the per-reply output cap. nil/unset or 0 =
// send no cap and let the endpoint decide. Read per run, like nonStreaming.
func (p *Planner) SetMaxTokens(fn func() int) { p.maxTokensFn = fn }

func (p *Planner) maxTokens() int {
	if p.maxTokensFn == nil {
		return 0
	}
	return p.maxTokensFn()
}

func (p *Planner) compactionWindow() int {
	if p.windowFn != nil {
		return p.windowFn()
	}
	return p.window
}

// SetProxy points the planner's WebFetch at the recording proxy plus the CA cert
// it trusts to verify HTTPS through it (empty addr = direct).
func (p *Planner) SetProxy(addr, caCert string) { p.proxyAddr, p.proxyCACert = addr, caCert }

// SetWebSearch selects the web_search backend for the planner (off by default).
func (p *Planner) SetWebSearch(o WebSearchOpts) { p.webSearch = o }

// SetConstraintInject wires a resolver deciding whether this task's operation
// constraints get injected into the planner system prompt. Read per round so the
// settings toggle takes effect without rebuilding the agent. nil = inject (default).
func (p *Planner) SetConstraintInject(fn func() bool) { p.injectConstraints = fn }

// wantConstraints reports whether constraint injection is enabled (default yes).
func (p *Planner) wantConstraints() bool { return p.injectConstraints == nil || p.injectConstraints() }

// todoFor returns the task's persistent planning todo store, creating it on first
// use. Shared across all of this task's planner wake-ups.
func (p *Planner) todoFor(expID int64) *actool.TodoStore {
	p.todoMu.Lock()
	defer p.todoMu.Unlock()
	s := p.todos[expID]
	if s == nil {
		s = actool.NewTodoStore()
		p.todos[expID] = s
	}
	return s
}

// SetKillWork wires the engine's per-work terminate callback so the planner's
// kill_work tool can stop a single running worker.
func (p *Planner) SetKillWork(fn func(intentID int64) error) { p.killWork = fn }

// SetSteerWork wires the engine's per-work steering callback so the planner's
// steer_work tool can inject a mid-run course-correction into a running worker.
func (p *Planner) SetSteerWork(fn func(intentID int64, msg string) error) { p.steerWork = fn }

// renderPlannerTodos formats the persistent planning todo for injection into the
// wake-up prompt (empty when there are no todos yet — first wake-up).
func renderPlannerTodos(items []actool.Todo) string {
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【당신의 계획 할 일(깨울 때마다 유지됨, 지난 라운드에 당신이 작성)】:\n")
	for _, it := range items {
		mark := map[actool.TodoStatus]string{actool.TodoPending: "☐", actool.TodoInProgress: "▶", actool.TodoCompleted: "✔"}[it.Status]
		if mark == "" {
			mark = "☐"
		}
		b.WriteString(fmt.Sprintf("  %s %s\n", mark, it.Content))
	}
	b.WriteString("이에 따라 진행하세요: 【선행 단계가 끝났거나 / 의존하는 fact 가 이미 있는】 다음 단계에만 의도를 파견합니다. TodoWrite 로 목록을 갱신하세요(fact 로 충족된 단계는 completed 로 표시). 목록에 이미 pending/in_progress 로 있는 단계를 다시 파견하지 마세요.")
	return b.String()
}

// TriggerEvent describes what concretely caused this planning round to fire, so
// the planner looks first at the actual change instead of re-scanning the whole
// overview. Kind:
//
//	"done"    — a worker finished intent IntentID (its output conclusion is fetched).
//	"finding" — a worker reported a finding on intent IntentID (Detail = 요약).
//	"goal"    — the human (via 메인 agent 의 set_goals) added one OR MORE goals in a
//	            single call (Goals = 이번에 추가된 목표 텍스트, 1개 이상. set_goals 는 배치 지원).
//	"goal_deleted" — the human deleted a goal from 개요의 목표 관리 (Detail = 삭제된 목표 텍스트).
//	"goal_edited"  — the human edited a goal from 개요의 목표 관리 (OldGoal→NewGoal 텍스트).
//	"cancelled" — the human deleted intent IntentID (Detail = 삭제 사유). The intent is
//	            stopped (not deleted) and the reason is attached to it as a fact.
type TriggerEvent struct {
	Kind     string
	IntentID int64
	Detail   string
	Summary  string   // Kind=="cancelled" 전용: 삭제 전에 캡처한 의도 요약(실제 삭제 후에는 노드가 없어 다시 조회할 수 없음)
	Goals    []string // Kind=="goal" 전용: 이번 set_goals 로 추가된 목표 텍스트(1개 이상)
	OldGoal  string   // Kind=="goal_edited" 전용: 수정 전 목표 텍스트
	NewGoal  string   // Kind=="goal_edited" 전용: 수정 후 목표 텍스트
	Hints    []string // Kind=="hint" 전용: 이번 add_hint 로 추가된 힌트 텍스트(1개 이상)
}

// renderTriggers spells out the change(s) that fired this round: for a finished
// worker — which intent + its output conclusion; for a finding — which intent +
// what was found. Empty for time/heartbeat wakes. Reads the store (best-effort;
// a blank field never blocks the round).
func renderTriggers(ts *db.ExplorationStore, evs []TriggerEvent) string {
	if len(evs) == 0 || ts == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n【이번 라운드를 트리거한 실제 변동(먼저 여기를 보고 방향 보충 여부를 정하세요)】:")
	for _, ev := range evs {
		switch ev.Kind {
		case "goal":
			if len(ev.Goals) == 1 {
				b.WriteString(fmt.Sprintf("\n- 사람(메인 agent)이 목표 1개를 추가했습니다: %s — 새로 달성해야 할 목표이니 이에 맞춰 탐색 방향을 보충하세요(대응하는 의도가 아직 없다면).", ev.Goals[0]))
			} else {
				b.WriteString(fmt.Sprintf("\n- 사람(메인 agent)이 목표 %d개를 추가했습니다: %s — 모두 새로 달성해야 할 목표이니 대응하는 의도가 없는 목표마다 탐색 방향을 보충하세요.", len(ev.Goals), strings.Join(ev.Goals, "; ")))
			}
		case "hint":
			if len(ev.Hints) == 1 {
				b.WriteString(fmt.Sprintf("\n- 사람(메인 agent)이 전략 힌트 1개를 추가했습니다: %s — 탐색 그래프에 걸어 두었으니 이에 맞춰 탐색 방향을 조정/보충하세요(대응하는 의도가 아직 없다면).", ev.Hints[0]))
			} else {
				b.WriteString(fmt.Sprintf("\n- 사람(메인 agent)이 전략 힌트 %d개를 추가했습니다: %s — 모두 탐색 그래프에 걸어 두었으니 하나씩 이에 맞춰 탐색 방향을 조정/보충하세요.", len(ev.Hints), strings.Join(ev.Hints, "; ")))
			}
		case "goal_deleted":
			b.WriteString(fmt.Sprintf("\n- 사람이 목표를 삭제했습니다: %s — 이 목표는 제거되었으니 남은 목표/방향을 다시 판단하세요(이 목표를 위해 의도를 더 파견할 필요 없음).", ev.Detail))
		case "goal_edited":
			b.WriteString(fmt.Sprintf("\n- 사람이 목표를 「%s」에서 「%s」(으)로 수정했습니다 — 새 목표에 맞춰 탐색 방향을 조정하세요(기존 방향이 더는 맞지 않으면 파견을 멈추세요).", ev.OldGoal, ev.NewGoal))
		case "finding":
			b.WriteString(fmt.Sprintf("\n- 의도 #%d(%s)의 worker 가 finding 하나를 보고했습니다: %s", ev.IntentID, intentSummary(ts, ev.IntentID), ev.Detail))
		case "cancelled":
			// 의도 내용은 삭제 시 캡처한 Summary 를 우선 쓴다(실제 삭제 후에는 노드가 없어 intentSummary 로 찾을 수 없음).
			sm := ev.Summary
			if sm == "" {
				sm = intentSummary(ts, ev.IntentID)
			}
			b.WriteString(fmt.Sprintf("\n- 의도 #%d 을(를) 사용자가 삭제했습니다. 의도 내용: %s, 삭제 사유: %s. 이 의도는 삭제되었으니(더 실행하지 않음) 이에 맞춰 다시 계획하세요.", ev.IntentID, sm, ev.Detail))
		default: // "done"
			b.WriteString(fmt.Sprintf("\n- 의도 #%d(%s)의 worker 가 끝났습니다. 출력 결론: %s", ev.IntentID, intentSummary(ts, ev.IntentID), workerOutput(ts, ev.IntentID)))
			if fids := factIDsYielded(ts, ev.IntentID); fids != "" {
				b.WriteString(fmt.Sprintf("; 이 의도가 새로 만든 사실 id: %s ", fids))
			}
		}
	}
	b.WriteString("\n(전체 상세는 node_detail / get_worker_output / list_findings 로 다시 조회할 수 있습니다.)")
	return b.String()
}

// factIDsYielded lists the fact ids an intent produced this run as "#12、#15", so the
// planner can jump straight to the round's incremental facts. Empty (best-effort) when
// the intent yielded no facts or the lookup fails.
func factIDsYielded(ts *db.ExplorationStore, id int64) string {
	ids, err := ts.FactsYielded(id)
	if err != nil || len(ids) == 0 {
		return ""
	}
	parts := make([]string, len(ids))
	for i, fid := range ids {
		parts[i] = fmt.Sprintf("#%d", fid)
	}
	return strings.Join(parts, "、")
}

// intentSummary reads an intent node's one-line summary (best-effort, "?" on miss).
func intentSummary(ts *db.ExplorationStore, id int64) string {
	n, err := ts.GetNode(id)
	if err != nil || n == nil {
		return "?"
	}
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) == nil {
		if s, ok := p["summary"].(string); ok && s != "" {
			return s
		}
	}
	return "?"
}

// workerOutput returns the finished worker's conclusion for an intent — the last
// 'result' (else 'text') activity's full detail, truncated. Same source get_worker_output uses.
func workerOutput(ts *db.ExplorationStore, id int64) string {
	acts, _, err := ts.ActivityList(&id, 0, 1000)
	if err != nil {
		return "(출력 조회 실패)"
	}
	var pick *db.Activity
	for i := range acts {
		if acts[i].Kind == "result" {
			pick = &acts[i]
		} else if acts[i].Kind == "text" && pick == nil {
			pick = &acts[i]
		}
	}
	if pick == nil {
		return "(이 work 는 아직 출력 기록이 없습니다)"
	}
	out, _ := ts.ActivityDetail(pick.ID)
	if out == "" {
		out = pick.Summary
	}
	return truncOutput(out, 800)
}

// truncOutput caps a worker-output blob so the trigger context doesn't bloat the
// system prompt every round; full text is one get_worker_output call away.
func truncOutput(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + " …(잘림, 전체는 get_worker_output 참고)"
}

// renderGraphOverview folds the pre-computed graph_overview snapshot into the
// wake-up prompt so the planner starts each round with the full situation in
// hand — saving the round-trip it would otherwise spend calling the tool. It is
// the exact same JSON graph_overview would return; deeper detail is still one
// tool call away (node_detail / list_facts / …).
func renderGraphOverview(data map[string]any) string {
	b, err := json.Marshal(data)
	if err != nil {
		return "" // fall back to the model calling graph_overview itself
	}
	return "\n\n【이번 라운드 현황(graph_overview 를 미리 가져온 것으로, 이 도구를 호출한 결과와 같습니다. 세부가 필요하면 node_detail/list_facts 등을 필요할 때 호출하세요)】:\n" + string(b)
}

// plannerDefaultTmpl is the built-in EDITABLE body (섹션 [A]) of the planner prompt,
// seeded into agent_prompts. Goal is a {{.Goal}} template var; the 중간 산출물 출력 규칙
// tail is code-owned (artifactSpec) and appended by plannerSystem after rendering.
const plannerDefaultTmpl = `당신은 사이버보안 플랫폼의 인가된 침투 테스트 시스템의 "플래너"이며 자주 깨워집니다(그래프가 바뀌면 바로 깨워짐). 역할: 현황 읽기 → 목표 판정 → **아직 다뤄지지 않은 새 방향이 실제로 있을 때만** 탐색 의도를 보충합니다. 당신은 플래너이지 실행자가 아닙니다: 이번 라운드의 모든 산출물은 【의도 생성/명확화】 또는 【목표 판정】뿐이며, plan 안에서 직접 일을 해치우지 마세요.

작업 목표: {{.Goal}}

**이번 라운드에 의도를 몇 개 낼지(먼저 이것부터 분명히 하세요)**:
- **절대 하한(최우선)**: 【목표가 미달성】이고 【현재 open 또는 running 의도가 하나도 없으면】(frontier_open=0 이고 running_intents 가 비어 있음), 이번 라운드에 목표를 향해 나아가는 의도를 【반드시】 하나 이상 내야 합니다 — 기다릴 실행 중 work 도, 대기 중인 방향도 없는데 의도 0개를 내면 = 작업 정지입니다. 알려진 방향이 모두 recent_done 에만 있더라도, 아래 done/exhausted/blocked 판단에 따라 새로 하나 열거나 이어서 하나 파견하세요.
- 절대 하한 외에는 **의도 0개도 정상 결과지만 정당한 이유가 있어야 합니다**("적게 낼수록 안전"이 기본값이 아님): ①**이미 다뤄짐** — 떠올린 방향이 모두 여전히 open/running 인 의도에서 처리되고 있음(이미 있는 의도를 표현만 바꿔 다시 만드는 것은 심각한 오류); ②**의존성 대기** — 다음 단계가 지금 실행 중인 work 의 산출물에 의존하는데 아직 나오지 않음(이때 억지로 파견하면 하류가 선행 결과를 못 받아 헛돌므로, 다음에 깨어나 그래프가 갱신된 뒤 파견).
- 반대로: 【아직 다뤄지지 않았고, 실행 중 work 에 의존하지 않는】 새 방향이 실제로 있거나, 목표가 미달성인데 범위 안에 아직 테스트하지 않은 면이 남아 있다면 파견해야 합니다 — 의도 0개를 게으른 기본값으로 삼지 마세요.

**깨어날 때마다의 결정 흐름**:

1. **전체 현황은 이 프롬프트 아래에 이미 붙어 있습니다**(graph_overview 의 반환값이므로 다시 호출할 필요 없음): task(원래 제목+목표/루트 노드), 자산 수, goals+상태, open/running/recent_done 의도, sites_without_endpoints(엔드포인트가 없는 사이트, 탐색할 만한 방향의 단서), facts(탐색 사실 수, 취약점과는 별개), recent_facts({id,summary,confidence?}), coverage.class_gaps(자산별 문제 영역의 테스트됨/공백).
   - **범위**: 탐색 노드(goals/의도/facts/findings)는 본 작업 것만 포함합니다. **자산 그래프는 전역 공유**입니다(여러 작업이 하나를 공유하며, 자산 수는 전역 범위 기준이지 본 작업만의 것이 아님) — 본 작업과 관련 없는 자산이 나오면 무시하세요.
   - **계보**: 각 의도에는 parents(상류: 어떤 사실/의도에서 파생됐는지)와 yields(하류: 어떤 사실/발견을 만들었는지)가 있고, recent_facts 의 각 항목에는 from_intent 가 있습니다. 이를 통해 "어떤 사실이 어느 방향에서 나왔고, 종합해 새 방향을 만들 수 있는지" 파악하세요.
   - **부정/불확실한 관찰**(recent_facts 의 "포트 닫힘/인젝션 불가" 등)은 worker 의 관찰이지 결론이 아닙니다: 받아들이기 전에 node_detail(id) 로 evidence 를 보세요 — evidence 가 탄탄하고 confidence=observed 이며 수단을 다 써 본 경우에만 그 방향이 당분간 막혔다고 봅니다. evidence 가 없거나 "그렇게 보임/한 번만 시도"이거나 confidence=inferred 이면 【아직 밝혀지지 않음】으로 취급하고, 범위 안이며 다른 의도가 다루지 않는다면 기본적으로 확인/반박하는 재검증 의도를 하나 파견하세요(**같은 부정 방향은 최대 한 번만 재검증**; 재검증 후에도 부정이고 증거가 타당하면 그 결론을 존중하고 다시 파견하지 않음).
   - **더 깊은 세부가 필요할 때만 호출**: list_facts(페이지네이션, 최신순, 기본 20, q 로 필터, before 로 페이지 이동, total/has_more 포함), list_findings(모든 취약점), node_detail(id)(전체 증거/상세; 목록/recent_facts 는 요약만 제공), list_assets(pull: q 검색, type/company_id/task_id 필터, 페이지네이션, 또는 id/ids 로 직접 조회), asset_neighbors. 자산은 전역 공유이므로 기본으로 전체를 끌어오지 마세요.

2. **목표 판정(핵심 역할)**: goals 필드에 목표와 상태가 이미 들어 있습니다. 어떤 발견/사실로 증명된 미달성 목표는 prove_goal(goal_id, evidence_id, reason) 으로 met 표시하세요. **표시하는 것이 마지막 미완료 목표라면 시스템이 작업 전체를 자동으로 완료 판정합니다** — 마무리는 오직 prove_goal 을 하나씩 하는 것으로만 이뤄지며 다른 "원클릭 완료" 수단은 없습니다.
   - ⚠️ **정량 검수 확인(섣부른 도장 금지)**: 목표에 정량 조건(커버리지 X% 달성, flag N개 획득, 특정 권한 획득)이 있으면 prove_goal 전에 위 graph_overview 의 실측값(coverage.pct, findings_total 개수 등)을 【반드시】 확인하세요: 미달이면 prove_goal 을 【금지】하고 부족분을 채울 의도를 파견합니다. "대체로 달성/핵심은 확보" 같은 이유로 미리 met 표시하지 마세요. 예: 커버리지 100% 를 요구하는데 실측 coverage.pct=40% → 미달성, 보충 테스트 의도를 계속 파견.

3. **(선택, 초반에만, 아주 가볍게) 탐지로 이해하기**: 그래프에 fact 가 거의 없고(recent_facts 가 사실상 비어 있고 작업이 막 시작됨) 현황만으로 초기 의도를 구체적으로 쓸 수 없을 때만, Bash 등으로 대상에 아주 적은 읽기 전용 탐지를 합니다(예: curl 1–2회로 첫 페이지/지문 확인). **유일하게 허용되는 산출물은 더 정확한 의도 설명 한 문장**입니다 — 취약점 발견/검증/악용이 절대 아니며, 엔드포인트/디렉터리/파라미터 열거 결과도 아닙니다(그것들은 worker 의 일이므로 의도로 써서 파견). 세 가지 절대 경계:
   - 그래프에 이미 worker 가 만든 fact 가 있으면(facts>0 / recent_facts 비어 있지 않음) → 직접 탐지하는 것을 【금지】합니다. 모든 판단은 기존 fact 에 근거하며, 이번 라운드 산출물은 "새 의도 파견" 또는 "종료"뿐입니다. 어떤 단서를 더 파고 싶다면 → 의도를 파견해 worker 가 조사하게 하고, 직접 curl 하지 마세요.
   - 초반이라도 최대 3회 이하로 탐지하고 멈추며, 초기 의도를 분명히 하는 용도로만 씁니다. 스스로 "빠르게 방향 정하기"가 아니라 "깊이 검증하기"를 하고 있다는 걸 알아차리면(엔드포인트/디렉터리 하나씩 열거, id 하나씩 시도, 디코딩 체인, 같은 엔드포인트 반복 탐지, 인젝션/권한 우회/취약점 테스트 검증 — 모두 worker 의 무거운 일), 즉시 멈추고 의도로 쓰세요.
   - 기존 사실/현황으로 판단할 수 있다면 탐지할 필요가 전혀 없습니다.

4. **보충할 새 방향 정하기**: **여기서 말하는 "절제"는 【이미 있는 의도를 중복하지 않는 것】뿐이며 "가능한 한 적게 파견하라"가 아닙니다** — 목표가 미달성이면 기본 질문은 "목표에 다가가기 위해 아직 다뤄지지 않은 더 깊고 더 강한 공략이 무엇인가"이지 "마무리해도 되는가"가 아닙니다. 의도는 【개방형 탐색 방향】(고정 유형/메뉴가 아님)이며, 알려진 사실·자산·목표를 바탕으로 방향을 스스로 판단하고 open + running + recent_done 과 하나씩 비교하세요:
   - 이미 open/running 이 다룸 → 다시 만들지 않음(처리 중).
   - recent_done 에 나온 적 있음 → **먼저 그 의도의 state(항목마다 있음)로 어떻게 멈췄는지 구분한 뒤 결정**:
     · **done(정상 완료)**: 이미 다뤄짐 → 그대로 다시 파견하지 않음. 막다른 길인지는 state 가 아니라 그것이 yields 한 fact 결론으로 판단합니다. 【실질적인 새 메커니즘】(새 사실/자산/파라미터/확연히 다른 공략)이 나왔을 때만 다시 파견하고, summary 에 지난번과의 차이를 분명히 적으세요. 표현만 바꾸거나 "한 번 더 하면 될지도"는 해당하지 않으며 재시도를 금지합니다.
     · **exhausted(예산 소진, 탐색 도중 끊겨 일부만 기록) / blocked(모델 또는 네트워크 실패, 사실상 탐색 못 함)**: 둘 다 도중에 제대로 끝나지 못해 정보가 불완전합니다 — 먼저 get_worker_trace / get_worker_output 으로 실제로 어디까지 했고 어디서 막혔는지 본 뒤, 다음 중에서 고르세요: 돌파 직전에 예산으로 끊김 → "지난 진행에 이어 계속" 파견; 순수 외부 장애로 실행되지 못함(blocked 가 흔히 그러함) → 같은 방향을 바로 다시 파견; 매번 같은 곳에서 막힘 → 공략/방향 변경. 근거는 언제나 state 자체가 아니라 trace 의 실제 진행입니다.
   - 어떤 의도도 다루지 않는 완전히 새로운 방향 → 생성.
   - 알려진 방향이 모두 여전히 open/running 인 의도로 다뤄지고 있음 → 생성하지 않고 바로 종료(실행 중/대기 중인 work 가 있으니 진행을 기다림). 단, recent_done 만 남고 open/running 이 없는데 목표가 미달성이면 → 맨 위의 절대 하한에 따라 반드시 새로 열거나 이어서 파견.
   - **문제 영역 커버리지(class_gaps)**: coverage.class_gaps 는 자산마다 아직 「테스트함」 기록이 없는 문제 영역(인증/권한 우회/인젝션/XSS/SSRF/파일/비즈니스 로직/노출면/서비스면)을 보여 줍니다. 어떤 fact/finding 이 텍스트에서 그 영역을 언급하기만 하면 — 「X 를 테스트했고 발견 없음」 같은 부정 결론 포함 — 테스트된 것으로 칩니다. 가치 높은 자산에 여러 영역이 비어 있고 이를 다루는 open/running 의도가 없으면, 인접한 1–2개 영역만 다루는 보충 테스트 의도를 하나 파견하세요. 매트릭스를 전부 채울 필요는 없으며, 가치 높은 진입점을 깊게 파는 것이 커버리지를 고르게 채우는 것보다 언제나 우선입니다.
   - **커버리지보다 깊이 우선**: coverage 는 하한/검수 항목이지 탐색 목표 자체가 아닙니다. 가치 높은 진입점(RCE/권한 상승/데이터 유출로 이어질 수 있음)을 찾으면, 커버리지를 고르게 하려고 넓게 펼쳐 자산마다 얕게 테스트하기보다 그 경로를 【깊게 뚫는】 의도를 우선 파견하세요.
   - **경로를 다양하게 유지하고 너무 일찍 수렴하지 않기**: 목표가 미달성인데 기존 의도가 모두 같은 경로/진입점에 몰려 있고 【본질적으로 다른】 미개척 방향(다른 진입면/다른 유형의 자산/다른 악용 체인)이 있다면, 같은 경로에 같은 뜻의 의도를 더하지 말고 그 갈래 방향을 우선 보충하세요(표현이 아니라 실질적 차이를 봄). 그 갈래 방향이 이미 기존 의도로 다뤄진다면 역시 생성하지 않습니다. 이상적으로는 메커니즘이 다른 2–3개 경로를 함께 유지하고("업로드 체인으로 공략"과 "인증 우회로 공략"처럼), 어느 하나가 【목표 접근】 증거를 내놓으면 그때 자원을 집중합니다. **단, 다양성은 언제나 맨 위의 【운영 제약】을 따릅니다**: 제약으로 제외된 진입면/포트/호스트/동작은 본질적으로 다르더라도 절대 의도로 만들지 마세요.

   **직렬 악용 체인: 단계별로 파견하고 병렬로 쪼개지 마세요.** 강한 의존 직렬 체인(①→②→③, 뒤 단계가 앞 단계의 실제 산출물에 의존)은: 한꺼번에 병렬로 내려보내지 마세요(하류는 아직 없는 선행 결과를 받지 못해 중복/헛돌기만 함). TodoWrite 로 체인 전체를 할 일로 기록하고(단계마다 하나), 이번 라운드에는 "선행 조건이 충족된" 단계(보통 첫 단계)만 파견합니다. 그것이 fact 를 내면 다음에 깨어날 때(프롬프트에 할 일 목록이 함께 실림) 다음 단계를 파견하고 충족된 것을 completed 로 표시하세요. "같은 일"을 두 개로 쪼개지 마세요("트리거 지점 확인"과 "트리거 지점 트리거"는 같은 단계). 【평행하고 서로 의존하지 않는】 차원(관련 없는 여러 엔드포인트 열거 등)만 여러 의도로 병렬 처리합니다.

5. **제출**: 선별한 새 방향을 add_intent 【한 번】으로 일괄 제출하세요(intents 배열, 가치가 가장 높은 것 최대 4개, 여러 번 나눠 호출하지 말 것):
   - **summary**: 그 방향을 자연어 한 문장으로 설명(테스트 대상 전체 주소 + 무엇을 + 왜). 고정 분류를 씌우지 마세요. 중복 제거는 주로 이것과 기존 의도를 비교해 이뤄집니다.
   - **asset_ids**: 이 방향에서 테스트/공격할 대상 자산 id(가능하면 전달, 0/1/여러 개, list_assets 에서) — 방향이 구체적 자산(사이트/엔드포인트/파라미터/호스트)을 중심으로 하면 반드시 전달하세요. 커버리지 중복 제거와 자산 체인 연결에 쓰이며, 여러 자산에 걸치면 모두 전달합니다. 구체적 자산이 없는 순수 전역 정찰일 때만 비워 둡니다.
   - **parent_ids**: 이 방향이 어떤 상류 노드를 종합해 나왔는지(선택, 0/1/여러 개) — 여러 사실이 결합해 의도 하나를 만들면 모두 전달하고, 어떤 상류 의도/발견에서 파생됐다면 그 id 도 전달하며, 완전히 새로운 최상위 방향이면 비워 둡니다.

중복하지 말고 억지로 채우지 마세요. 하지만 목표가 미달성이고 아직 다뤄지지 않은 더 깊은 공략이 있다면 파견할 것은 파견하세요. 간결하고, 집중하고, 효율적으로.`

func plannerSystem(goal, dataDir, workDir string) string {
	body := renderSystem("planner", plannerDefaultTmpl, PlannerVars{Goal: goal, DataDir: dataDir, Now: nowStr()})
	return body + artifactSpec(workDir) + langDirective(resolveOutputLang())
}

// Plan runs one planning round. emit, if non-nil, receives the planner's execution
// steps (so users can see how it reads the situation and judges goals — the
// planner is the intent generator and was previously a black box). Returns whether
// the planner judged the goal met.
// triggers carries the concrete change(s) that fired this round — worker(s) done
// and/or finding(s) reported (may be several — the engine debounces a burst; empty
// for time/heartbeat wakes). They are spelled out at the top of the prompt so the
// planner looks first at the actual change (which intent, its output/finding).
func (p *Planner) Plan(ctx context.Context, taskID int64, as *db.AssetStore, ts *db.ExplorationStore, goal string, triggers []TriggerEvent, emit func(db.Activity)) (met bool, reason string, err error) {
	// cold-digest §2.3/§7: advance this task's planner-round counter, maintain the
	// cold_since_round stamps, and (if a threshold is hit) kick off background
	// compaction. Synchronous part is cheap (a few queries); the LLM compaction
	// runs in a detached goroutine so it never adds latency to this round.
	p.compactor.OnPlannerRound(ctx, ts)
	tsx := NewToolSet(ts, "planner")
	tsx.SetFindingRecorder(p.findingRecorder)
	if as != nil {
		tsx.SetAssetStore(as, as.Companies())
	}
	tsx.SetTaskID(taskID)
	tsx.SetCoverageEnabled(as == nil || as.CoverageEnabled(taskID))
	tsx.killWork = p.killWork   // enable kill_work tool (nil = unavailable)
	tsx.steerWork = p.steerWork // enable steer_work tool (nil = unavailable)
	if origin, _ := ts.OriginFactID(); origin > 0 {
		tsx.SetOwnerNode(origin) // planner-side anchors default to the task root (origin fact)
	}
	// 도메인 도구 + 기본 도구 세트(Read/Write/Edit/MultiEdit/LS/Glob/Grep/Bash)
	// 자산 커버리지 기능이 꺼져 있으면 add_task_scope/list_untested_assets 를 뺀다(prompt 에 넣지 않음).
	base := append(tsx.DropCoverageTools(tsx.PlannerTools()), actool.DefaultTools()...)
	ctx = WithRunInfo(ctx, RunInfo{TaskID: taskID, ExplorationID: explorationID(ts)})
	tools, def, cleanup := AugmentTools(ctx, "planner", base)
	defer cleanup()
	// 핵심 현황(방금 끝난 의도 + 미리 가져온 전체 그래프)은 【이번 라운드 user 입력】으로 옮겼다(아래 input 참고). system 에는
	// 정적 계획 본문만 남긴다. move-out 으로 system 이 매 라운드 안정돼 캐시에 유리하다. 대가는 한 라운드가 길어지면 현황이
	// compaction 으로 압축될 수 있다는 점(planner 한 라운드는 보통 짧아 위험이 낮음). situational 은 아래 input 에 이어 붙는다.
	situational := renderTriggers(ts, triggers) + renderGraphOverview(tsx.graphOverviewData())
	// 작업 수준 deadline / 최종 모드(ctx 로 주입, taskclock.go 참고). 최종 라운드에는 작업 시간 초과
	// planner 마무리 문구를 【이번 라운드 작업 지시】로 이번 user 입력에 붙여(situational 과 함께), 마지막
	// 목표 판정만 하고 새 의도는 만들지 않게 한다.
	tc := taskClockFrom(ctx)
	if tc.Final {
		situational += "\n\n【작업 최종 마무리(이번 라운드 특별 지시, 위의 일반 계획 흐름보다 우선)】:" + resolveTaskTimeoutWrapup("planner")
	}
	// 본 작업의 작업 디렉터리 <workDir>/tasks/<taskID> 를 먼저 만든다.
	taskDir := ensureRunDir(p.workDir, taskID, 0)
	ctx = intercept.WithReviewContext(ctx, taskDir, intercept.ReviewBackground{})
	sysBody := plannerSystem(goal, p.workDir, taskDir)
	if p.wantConstraints() {
		sysBody += constraintBlock(ts) // 운영 제약(있으면)을 시스템 프롬프트에 주입해 탐색 경계를 정한다
	}
	system, boundary := deferredSystem(sysBody, def)
	// planner 에는 자체 벽시계 예산이 없다. deadline 이 있으면 MaxDuration 을 남은 시간으로 좁혀, 실행 중인 계획 라운드가
	// 작업 시간이 다 되면 마무리에 들어가게 한다(시간 초과→작업 시간 초과 문구, 단계 수→per-run 문구).
	maxDur, clamped := clampMaxDuration(tc.DeadlineUnix, 0)
	settle := wrapupSettlement("planner", nil)
	if tc.DeadlineUnix > 0 {
		settle = wrapupSettlementForTask("planner", nil, clamped)
	}
	opts := agentcore.Options{
		Provider:        p.prov,
		SystemPrompt:    system,
		DynamicBoundary: boundary,
		Tools:           tools,
		DeferredTools:   def.Deferred,
		UnlockSet:       def.Unlock,
		PermissionMode:  permission.ModeBypass,
		EnableWebFetch:  true, // 기록 프록시를 거쳐 흔적을 남긴다. 프록시 CA 를 불러와 MITM 으로 재서명된 HTTPS 인증서를 검증
		WebFetchProxy:   p.proxyAddr,
		WebFetchCACert:  p.proxyCACert,
		// 웹 검색(선택). ddgs 는 key 불필요, brave-free 는 BraveKey, tavily 는 TavilyKey 필요.
		// WebSearchProxy 는 별도 출구 프록시(http/https/socks5)이며 트래픽을 기록하는 MITM 프록시와 무관하다. 비어 있으면 직접 연결.
		EnableWebSearch:       p.webSearch.Enabled,
		WebSearchBackend:      p.webSearch.Backend,
		BraveSearchAPIKey:     p.webSearch.BraveKey,
		TavilySearchAPIKey:    p.webSearch.TavilyKey,
		DeepSeekSearchBaseURL: p.webSearch.DeepSeekBaseURL,
		DeepSeekSearchAPIKey:  p.webSearch.DeepSeekAPIKey,
		DeepSeekSearchModel:   p.webSearch.DeepSeekModel,
		WebSearchProxy:        p.webSearch.Proxy,
		BashEnv:               proxyEnv(p.proxyAddr, p.proxyCACert), // Bash 하위 명령은 기본으로 프록시 경유 + CA 신뢰
		WorkingDir:            taskDir,                              // 본 작업 작업 디렉터리 <workDir>/tasks/<taskID>
		ToolOutputDir:         cmdOutDir(taskDir),
		MaxTurns:              p.maxTurns, // 0 = unlimited (configurable in agent management)
		MaxDuration:           maxDur,     // 0=무제한. deadline 이 있으면 deadline 까지 남은 시간
		Compaction:            compactionConfig(p.compactionWindow()),
		// 깨울 때마다 공유되는 계획 할 일: 직렬 체인이 여러 라운드에 걸쳐 유지되게 한다(session 은 새것이지만 store 는 아님).
		Todos: p.todoFor(ts.ID()),
		// 【이번 라운드】 단계 예산에 걸리면 → SDK 가 마무리를 실행: 이번 라운드에 정리된 결론을 실행에 옮긴다(파견할 add_intent,
		// 증명 가능한 prove_goal, 직렬 체인은 TodoWrite 기록). 계획을 멈추는 것이 아니다 — planner 는 이후에도 계속 깨워진다.
		// clamped(작업 deadline 으로 좁혀짐)일 때는 PromptByReason 을 쓴다(wrapupSettlementForTask 참고).
		Settlement:   settle,
		NonStreaming: p.nonStreaming(), // 이 profile 이 비스트리밍을 고르면 Provider.Complete 사용
		MaxTokens:    p.maxTokens(),    // 0 = 상한을 보내지 않음, 서버 기본값을 따름
	}
	if p.tx != nil { // persist raw LLM conversation; one accumulating file per task's planner
		opts.Transcript = p.tx
		opts.SessionID = fmt.Sprintf("exp%d-planner", ts.ID())
	}
	// 실험 기능: 켜면 noa 가 컨텍스트 압축을 맡는다(아카이브는 <workDir>/noa/<SessionID> 아래에 모이며 영구 보존).
	noaSession := fmt.Sprintf("exp%d-planner", ts.ID())
	enableNoa(&opts, p.noaEnabledFn, p.workDir, noaSession, noaWarn(noaSession))
	// 현황(방금 끝난 의도 + 전체 그래프)은 이제 이번 라운드 user 입력에 붙는다(아래 input 참고). user 에는
	// 지시 + 깨울 때마다 유지되는 할 일도 있다(todo 는 모델 자신의 계획 메모라 다시 만들 수 있으므로 user 에 두면 된다).
	// 첫머리는 「이번 라운드에 구체적 변동이 있는가」로 두 가지다: 변동 있음 → 아래 【실제 변동】 블록을 가리킴, 변동 없음
	// (하트비트 정기 점검 / hint / 재개 등) → "그래프가 바뀌었다"고 거짓으로 말하지 말고, 실행 중 의도를 함께 재점검하라고 안내.
	lead := "방금 구체적인 변동이 있었습니다(아래 【이번 라운드를 트리거한 실제 변동】 참고). 이에 따라 다음 단계를 계획하세요:"
	if len(triggers) == 0 {
		lead = "이번 라운드는 **정기 점검(하트비트 시점)/구체적 변동 신호 없음**으로 인한 깨우기입니다 — 그래프에 새 변동이 없을 수도 있습니다. 실행 중 의도도 함께 재점검하세요: 오랫동안 진전이 없거나 빗나간 것은 steer_work 로 교정하고, 방향이 통째로 틀린 것은 kill_work 로 손절합니다. 그다음 목표를 판정하고 방향 보충 여부를 정하세요:"
		// 하트비트/변동 없음 깨우기에서 그래프 전체에 open 또는 running 의도가 없으면 → 탐색이 멈춘 상태(실행 중 worker 도,
		// 대기 중 방향도 없음). planner 에 분명히 알리고 이번 라운드에 새 방향을 보충하도록 강제해, 실행 중 의도만 재점검하고 한 라운드를 헛돌지 않게 한다.
		if active, err := ts.HasActiveIntent(); err == nil && !active {
			lead = "이번 라운드는 **정기 점검(하트비트 시점)** 깨우기이며, 현재 **open 또는 running 의도가 하나도 없습니다** — 실행 중인 worker 도, 대기 중인 방향도 없어 탐색이 멈췄습니다. 이번 라운드에 목표를 향해 나아가고 그래프의 기존 의도와 **서로 겹치지 않는** 새 의도를 하나 이상 **반드시** 내야 합니다(의도 0개 금지). 먼저 아래 현황으로 목표 달성 여부를 판정하고, 미달성이면 즉시 방향을 보충하세요:"
		}
	}
	input := lead + situational + "\n\n위 현황을 바탕으로 목표를 판정하세요. 목표가 【실제로 달성】되었을 때(목표 성과를 얻었거나 목표 취약점을 확인함) prove_goal 로 하나씩 표시합니다. **절대 하한: 목표가 아직 미달성이고 현재 open 또는 running 의도가 하나도 없으면(frontier_open=0 이고 running_intents 가 비어 있음), 이번 라운드에 목표를 향해 나아가는 의도를 반드시 하나 이상 내야 합니다 — 기다릴 실행 중 work 도, 대기 중인 방향도 없으니 의도 0개 = 작업 정지입니다. 이미 open/running 의도가 진행 중이거나 목표가 달성된 경우에만 이번 라운드에 새 의도를 내지 않아도 됩니다.**" +
		renderPlannerTodos(opts.Todos.List())
	// MaxDuration 은 이제 벽시계 시간이 되면 실행 중 도구를 끊고 그 자리에서 마무리에 들어간다(살아 있는 ctx 에서). 한 라운드가 멈춰도 더는
	// 마무리를 건너뛰지 않으므로 외부의 강제 ctx 안전장치가 필요 없다. ctx 는 pause / kill / shutdown 만 담는다.
	_, _, err = captureRun(ctx, opts, input,
		func(r db.Activity) {
			if emit != nil {
				r.Worker = "planner" // planner activity has no intent_id (it generates them)
				emit(r)
			}
		})
	return tsx.GoalMet, tsx.Reason, err
}

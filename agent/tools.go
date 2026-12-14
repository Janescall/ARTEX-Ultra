package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// compactIntents distills intents to {id, summary, state, asset_ids, parents,
// yields} so the planner sees both the direction and its LINEAGE — parents (the
// upstream nodes it derived from: facts/intents/findings) and yields (the facts/
// findings it produced) — without pulling full payloads. parentsOf/yieldsOf are
// built from the exploration edges in graph_overview.
func compactIntents(ns []*db.Node, parentsOf, yieldsOf map[int64][]int64) []map[string]any {
	out := make([]map[string]any, 0, len(ns))
	for _, n := range ns {
		var p map[string]any
		_ = json.Unmarshal(n.Payload, &p)
		m := map[string]any{"id": n.ID, "summary": p["summary"], "state": n.State}
		if n.Inherited {
			m["source_task_id"] = n.SourceTaskID
			m["inherited"] = true
		}
		// asset_ids is the structured "which assets this direction covers" signal for
		// dedup; fall back to legacy payload keys (target_ids plural, then target_id
		// single) so intents stored before the rename still surface their anchors.
		if tg, ok := p["asset_ids"]; ok && tg != nil {
			m["asset_ids"] = tg
		} else if tg, ok := p["target_ids"]; ok && tg != nil {
			m["asset_ids"] = tg
		} else if tg, ok := p["target_id"]; ok && tg != nil && tg != "" {
			m["asset_ids"] = []any{tg}
		}
		if ps := parentsOf[n.ID]; len(ps) > 0 {
			m["parents"] = ps // 상류: 이 의도가 어떤 노드에서 파생됐는지(여러 사실이 함께 하나의 의도를 만들 수 있음)
		}
		if ys := yieldsOf[n.ID]; len(ys) > 0 {
			m["yields"] = ys // 하류: 이 의도가 만든 사실/발견
		}
		out = append(out, m)
	}
	return out
}

// ToolSet exposes the PG-backed dual graph (asset + exploration) to an LLM agent.
// One ToolSet is created per planner/worker run; per-run signals live here.
type ToolSet struct {
	findingRecorder FindingRecorder
	as              *db.AssetStore   // asset store (optional; nil = asset tools not available)
	cs              *db.CompanyStore // company store (optional)
	ts              *db.ExplorationStore
	worker          string
	taskID          int64 // PG tasks.id; 0 when unknown (tests / orchestrator cross-task reads)
	// coverageDisabled mirrors tasks.coverage_enabled=false. Stored inverted so the
	// zero value (all existing ToolSet constructions) means ENABLED — matching the
	// DB default (true). When true: graphOverviewData drops the coverage block, the
	// auto-scope hook (insertAssets) is skipped, and add_task_scope/list_untested_assets
	// are filtered out of the agent's tool list. The scope field stays regardless.
	coverageDisabled bool
	// ownerNode is the exploration node that writes attach to: assets this run
	// touches get anchored to it as lineage/provenance (NOT visibility — the asset
	// graph is global and shared). Worker = its claimed intent; planner = begin root.
	ownerNode int64
	GoalMet   bool
	Reason    string
	writes    WriteCounts
	// killWork, if set, terminates a running work by intent id (engine callback,
	// wired by the planner). nil = the kill_work tool reports unavailable.
	killWork func(intentID int64) error
	// steerWork, if set, queues a mid-run course-correction for the work running an
	// intent id (engine callback, wired by the planner): the worker injects it before
	// its next tool call and re-plans, without being killed. nil = tool unavailable.
	steerWork func(intentID int64, msg string) error
	// enrich, if set, receives async auto-completion triggers (DNS resolve for a
	// domain, HTTP probe for a site). nil = no engine enrichment.
	enrich EnrichTrigger
	// notify, if set, wakes the task's planner after a graph change that should be
	// re-planned promptly (currently: a new hint). nil = no wake (the hint is still
	// stored and read on the next round triggered by other events). debounced.
	notify func()
	// notifyFinding, if set, wakes the task's planner when this run reports a finding,
	// carrying (intentID, summary) so the round can spell out which intent found what.
	// Wired for workers; nil elsewhere → falls back to notify (bare wake).
	notifyFinding func(intentID int64, summary string)
	// resumeTask, if set, revives the task after a graph change that should make a
	// stopped task run again (currently: set_goals adds a goal). It flips a terminal/
	// paused task back to running and (re)starts the engine loops — a plain notify()
	// can't, because the planner's terminal gate swallows wakes. Wired ONLY for the
	// main agent (human steering); nil for the goals decomposer and workers.
	resumeTask func()
	// notifyGoal, if set, wakes the planner AND records ONE "사람이 목표 N개를 추가했습니다: …" trigger
	// for a whole set_goals call (batch-aware — one call, one trigger, not one per goal)
	// so the next round spells out the added goals (instead of the planner having to
	// spot new open goals in the overview). Wired ONLY for the main agent; nil for the
	// goals decomposer (round-0 has no running planner to inform) and workers → those
	// fall back to the bare notify.
	notifyGoal func(texts []string)
	// notifyHint, if set, wakes the planner AND records ONE "사람이 전략 힌트 N개를 추가했습니다: …"
	// trigger for a whole add_hint call (batch-aware — one call, one trigger) so the next
	// round is told the round was fired by a new hint and spells the hint out, instead of
	// the planner having to spot it folded into the graph overview. Wired for the main
	// agent + cross-task orchestration; nil elsewhere → falls back to the bare notify.
	notifyHint func(texts []string)
}

// SetNotifyGoal wires the goal-add trigger callback (see ToolSet.notifyGoal). Set only
// by the main-agent chat, so runtime-added goals are announced to the planner by name.
func (t *ToolSet) SetNotifyGoal(fn func([]string)) { t.notifyGoal = fn }

// SetNotifyHint wires the hint-add trigger callback (see ToolSet.notifyHint). Set by
// the main-agent chat and cross-task orchestration, so a runtime-added hint fires a
// planner round announced by name instead of a bare wake.
func (t *ToolSet) SetNotifyHint(fn func([]string)) { t.notifyHint = fn }

// SetResumeTask wires the task-revive callback (see ToolSet.resumeTask). Set only by
// the main-agent chat, so runtime-added goals can pull a finished task back to running.
func (t *ToolSet) SetResumeTask(fn func()) { t.resumeTask = fn }

// SetNotify wires the planner-wake callback (see ToolSet.notify). Set by callers
// that hold the task handle (main-agent chat, cross-task orchestration).
func (t *ToolSet) SetNotify(fn func()) { t.notify = fn }

// SetNotifyFinding wires the finding-wake callback (see ToolSet.notifyFinding).
func (t *ToolSet) SetNotifyFinding(fn func(int64, string)) { t.notifyFinding = fn }

// EnrichTrigger is the enrichment engine seen from the tool layer (see package
// enrich). Kept as an interface here to avoid coupling agent → enrich.
type EnrichTrigger interface {
	ResolveDomain(id int64, host string)
	ProbeSite(id int64, url string)
}

// WriteCounts breaks down what a worker persisted this run, by node kind, so the
// engine can log an accurate "wrote back" summary instead of lumping assets and
// findings under "facts" (record_fact → Facts, insert_assets → Assets,
// report_finding → Findings; each element of a batch counts once).
type WriteCounts struct {
	Facts    int
	Assets   int
	Findings int
}

// Total is every node persisted this run, regardless of kind — the
// "explored but persisted nothing" signal (Total == 0).
func (w WriteCounts) Total() int { return w.Facts + w.Assets + w.Findings }

// String renders the per-kind breakdown for logs, e.g. "사실1 자산25 취약점0".
func (w WriteCounts) String() string {
	return fmt.Sprintf("facts=%d assets=%d findings=%d", w.Facts, w.Assets, w.Findings)
}

// Writes reports what this run wrote back, split by node kind (so the engine can
// tell "explored but persisted nothing" apart from a completed intent, and log an
// honest breakdown instead of calling assets/findings "facts").
func (t *ToolSet) Writes() WriteCounts { return t.writes }

func NewToolSet(ts *db.ExplorationStore, worker string) *ToolSet {
	return &ToolSet{ts: ts, worker: worker}
}

// SetTaskID sets the PG task id on this ToolSet so that report_finding can
// dual-write to the standalone findings table (which survives task deletion).
func (t *ToolSet) SetTaskID(id int64) { t.taskID = id }

// SetCoverageEnabled records whether this task has the asset-coverage feature on
// (default enabled). Passing false makes graphOverviewData omit the coverage block
// and DropCoverageTools filter the two coverage-only tools out of the agent's tool
// list. It does NOT stop scope accumulation: insertAssets' auto-scope hook runs
// either way, because task_scope is the task's range boundary (the filter basis for
// asset queries), not merely a coverage denominator.
func (t *ToolSet) SetCoverageEnabled(enabled bool) { t.coverageDisabled = !enabled }

// CoverageDisabled reports whether the coverage feature is off for this task.
func (t *ToolSet) CoverageDisabled() bool { return t.coverageDisabled }

// coverageOnlyTools are the LLM tools that only make sense when asset coverage is
// on. When the feature is off they are filtered out of the agent's tool list so
// they neither pollute the prompt nor let the model build a disabled denominator.
// add_task_scope is deliberately NOT here: task_scope is the task's range boundary
// (the filter basis for asset queries), not merely a coverage denominator, so the
// agents that own 범위 정의 keep it either way — in lockstep with insertAssets'
// auto-scope hook, which also runs regardless of the switch.
var coverageOnlyTools = map[string]bool{"list_untested_assets": true}

// DropCoverageTools returns tools with the coverage-only ones removed when this
// task has the feature disabled; otherwise it returns tools unchanged.
func (t *ToolSet) DropCoverageTools(tools []actool.CoreTool) []actool.CoreTool {
	if !t.coverageDisabled {
		return tools
	}
	out := tools[:0:0]
	for _, tool := range tools {
		if coverageOnlyTools[tool.Name()] {
			continue
		}
		out = append(out, tool)
	}
	return out
}

// Cross-task reuse: exported accessors returning the per-task tool logic bound to
// THIS ToolSet's store. Host-side orchestration tools build a ToolSet for an
// arbitrary task, then Call these — so cross-task reads/hint reuse the exact
// same logic as the in-task tools. (readTool ignores ToolContext, so Call(…,nil)
// is safe; add_hint is a writeTool but also doesn't deref the context here.)
func (t *ToolSet) GraphOverviewTool() actool.CoreTool      { return t.graphOverview() }
func (t *ToolSet) ListFindingsTool() actool.CoreTool       { return t.listFindings() }
func (t *ToolSet) GetWorkerTraceTool() actool.CoreTool     { return t.getWorkerTrace() }
func (t *ToolSet) ListWorkerTracesTool() actool.CoreTool   { return t.listWorkerTraces() }
func (t *ToolSet) SearchWorkerTracesTool() actool.CoreTool { return t.searchAllWorkerTraces() }
func (t *ToolSet) NodeDetailTool() actool.CoreTool         { return t.nodeDetail() }
func (t *ToolSet) AddHintTool() actool.CoreTool            { return t.addHint() }

// SetEnrich wires the async enrichment engine (DNS/HTTP auto-completion).
func (t *ToolSet) SetEnrich(e EnrichTrigger) { t.enrich = e }

// SetOwnerNode sets the exploration node that writes anchor to (worker: its
// intent node; planner/main: the begin root). Assets created/referenced while
// ownerNode is set are anchored to it as lineage (not visibility).
func (t *ToolSet) SetOwnerNode(id int64) { t.ownerNode = id }

// anchorOwner records a lineage edge from this run's owner node to an asset
// (no-op if unset). Provenance only — the asset graph is global and shared, so
// this no longer affects which assets a task can read.
func (t *ToolSet) anchorOwner(assetID int64) {
	if t.ts != nil && t.ownerNode > 0 && assetID > 0 {
		_ = t.ts.Anchor(t.ownerNode, assetID)
	}
}

// pid parses an id that may arrive as a JSON number or string ("" / 0 → 0).
func pid(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return n
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		v, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		return v
	}
	return 0
}

// pidList parses a list of ids (number|string), dropping zeros/invalids.
func pidList(raw []json.RawMessage) []int64 {
	var out []int64
	for _, r := range raw {
		if v := pid(r); v > 0 {
			out = append(out, v)
		}
	}
	return out
}

func obj(props map[string]any, required ...string) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}
func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func intp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func idp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func readTool(name, desc string, schema map[string]any, run func(context.Context, json.RawMessage) (actool.Result, error)) actool.CoreTool {
	return actool.Build(actool.Spec{
		Name: name, Description: desc, Schema: schema,
		ReadOnly:    func(json.RawMessage) bool { return true },
		Concurrent:  func(json.RawMessage) bool { return true },
		Permissions: func(context.Context, json.RawMessage, acperm.Context) acperm.Decision { return acperm.Allowed() },
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			return run(ctx, in)
		},
	})
}

func writeTool(name, desc string, schema map[string]any, run func(context.Context, json.RawMessage) (actool.Result, error)) actool.CoreTool {
	return actool.Build(actool.Spec{
		Name: name, Description: desc, Schema: schema,
		Permissions: func(context.Context, json.RawMessage, acperm.Context) acperm.Decision { return acperm.Allowed() },
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			return run(ctx, in)
		},
	})
}

// readExpTool / writeExpTool build a domain tool whose handler dereferences the
// task-bound ExplorationStore. Two ToolSets carry a nil store: the catalog's
// seed-only shell (never called) and the server-level one behind buildDomainReg,
// which the tools table can bind to ANY agent — including ones that never run
// inside a task (auto/pentest/reporter/사용자 정의 agent/사이드 질문). Refusing there
// keeps a mis-bound tool a bad tool call; without the guard it was a nil deref,
// and tool handlers run on the harness's own goroutine, so the panic is out of
// reach of every recover() in the server and kills the whole process.
func (t *ToolSet) readExpTool(name, desc string, schema map[string]any, run func(context.Context, json.RawMessage) (actool.Result, error)) actool.CoreTool {
	return readTool(name, desc, schema, t.needExploration(name, run))
}

func (t *ToolSet) writeExpTool(name, desc string, schema map[string]any, run func(context.Context, json.RawMessage) (actool.Result, error)) actool.CoreTool {
	return writeTool(name, desc, schema, t.needExploration(name, run))
}

// needExploration wraps a handler so it only runs with an exploration store.
// Tools that degrade more usefully than "unavailable" (report_finding points at
// add_task_hint, set_goals/set_constraints at the task itself) keep their own
// bespoke guard instead.
func (t *ToolSet) needExploration(name string, run func(context.Context, json.RawMessage) (actool.Result, error)) func(context.Context, json.RawMessage) (actool.Result, error) {
	return func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
		if t.ts == nil {
			return actool.Errorf(name + " 에는 작업 컨텍스트(탐색 그래프)가 필요합니다. 현재 agent는 작업 안에서 실행되지 않아 작업의 탐색 그래프를 가져올 수 없으므로 이 도구를 쓸 수 없습니다. 작업 안에서 사용하거나 task_id를 받는 작업 간 조회 도구(get_task_node_detail / list_task_findings / get_task_graph 등)를 대신 사용하세요."), nil
		}
		return run(ctx, in)
	}
}

func jsonResult(v any) (actool.Result, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return actool.Errorf(err.Error()), nil
	}
	return actool.Text(string(b)), nil
}

// --- read tools (planner + worker) ---

func (t *ToolSet) graphOverview() actool.CoreTool {
	return t.readExpTool("graph_overview",
		"(탐색 체인 그래프) 탐색 현황 요약: 자산 수, 엔드포인트가 없는 사이트, frontier, 발견, hints(사람/메인 에이전트의 전략 힌트이며 의도 생성 시 반드시 반영해야 함). 계획 시 가장 먼저 호출합니다.",
		obj(map[string]any{}),
		func(context.Context, json.RawMessage) (actool.Result, error) {
			return jsonResult(t.graphOverviewData())
		})
}

// graphOverviewData computes the distilled situational snapshot shared by the
// graph_overview tool and the planner's wake-up prompt (which pre-injects it so
// the model needn't spend a turn calling the tool — every plan round starts with
// an empty context and always needs this first).
func (t *ToolSet) graphOverviewData() map[string]any {
	out := map[string]any{}
	// goals summary folded in so the planner needn't call list_goals each round.
	goals, _ := t.ts.ListByKind(db.KindGoal, 100)
	gsum := make([]map[string]any, 0, len(goals))
	for _, g := range goals {
		var p map[string]any
		_ = json.Unmarshal(g.Payload, &p)
		gsum = append(gsum, map[string]any{"id": g.ID, "state": g.State, "text": p["text"]})
	}
	out["goals"] = gsum
	// hints: 사람/메인 agent가 add_hint로 그래프에 건 전략 힌트. folded in so the
	// planner reads them every round when generating intents (그러지 않으면 쓰기만 하고 읽지 않음).
	hints, _ := t.ts.ListByKind(db.KindHint, 50)
	hsum := make([]map[string]any, 0, len(hints))
	for _, h := range hints {
		var p map[string]any
		_ = json.Unmarshal(h.Payload, &p)
		hint := map[string]any{"id": h.ID, "state": h.State, "text": p["text"]}
		if findingTrafficBindingEnabled() && p["traffic_refs"] != nil {
			hint["traffic_refs"] = p["traffic_refs"]
		}
		hsum = append(hsum, hint)
	}
	out["hints"] = hsum
	// lineage from the exploration edges: an intent's parents (what it
	// derived_from — possibly several facts combined) and its yields (the
	// facts/findings it produced). factFrom maps a fact → the intent that
	// produced it. This is the relationship layer the flat lists lacked.
	edges, _ := t.ts.Edges(5000)
	parentsOf := map[int64][]int64{}
	yieldsOf := map[int64][]int64{}
	factFrom := map[int64]int64{}
	for _, e := range edges {
		switch e.Rel {
		case db.RelDerivedFrom, db.RelSpawns: // upstream: derived_from (fact/finding/intent→intent) or spawns (origin fact→goal, legacy begin→intent)
			parentsOf[e.To] = append(parentsOf[e.To], e.From)
		case db.RelYields: // intent --yields--> fact/finding
			yieldsOf[e.From] = append(yieldsOf[e.From], e.To)
			factFrom[e.To] = e.From
		}
	}
	// cold-digest §6: members folded into an active digest are shown via cold_digests
	// (below), not the flat recent_* lists. `covered` maps member id → its digest id.
	// §6 render-time revival check: a covered member that has become hot again (a new
	// intent derived from it) must reappear this round — so `hidden` folds a member out
	// only when it is covered AND still cold.
	covered, _ := t.ts.CoveredMembers()
	// Render-time hot set (ancestor of a live intent / fact under a live intent).
	// §6 revival check: a covered member that revived (now hot) must NOT stay folded
	// — hidden() only folds a member out when it is covered AND still cold. Computed
	// every round (cheap for real graph sizes); nil map degrades safely.
	var hotAtRender map[int64]bool
	if cg, _, err := loadColdGraph(t.ts); err == nil {
		hotAtRender = cg.hotSet()
	}
	hidden := func(id int64) bool { _, c := covered[id]; return c && !hotAtRender[id] }
	const openIntentsCap = 30
	fr, _ := t.ts.Frontier(openIntentsCap) // priority DESC, id ASC — 우선순위 상위 N개. 실제 총수는 frontier_open 참고
	out["open_intents"] = compactIntents(fr, parentsOf, yieldsOf)
	all, _ := t.ts.ListByKind(db.KindIntent, 300)
	var running, recentDone []*db.Node
	for _, n := range all {
		switch n.State {
		case "running":
			running = append(running, n)
		case "done", "blocked", "exhausted":
			if hidden(n.ID) {
				continue // in a cold_digest and still cold — shown via cold_digests (§6.2)
			}
			recentDone = append(recentDone, n) // 최신순(all은 id 내림차순). 접힌 것은 제외됨, 출력 시 최신 N개로 자름
		}
	}
	out["running_intents"] = compactIntents(running, parentsOf, yieldsOf)
	// done_intents_total: 종료된 의도(done/blocked/exhausted) 총수. recent_done_intents 와
	// 나란히 이름 붙임 — 후자는 그 최신 구간만 자른 뷰다. 두 키를 나란히 두면 "보이는 것은 N/총수"로 자명해져
	// planner 가 중복 제거 시 "표시 안 됨"을 "파견 안 함"으로 착각하지 않으며, 프롬프트에서 따로 설명할 필요가 없다.
	if dt, err := t.ts.CountFinishedIntents(); err == nil {
		out["done_intents_total"] = dt
	}
	// frontier_open: 열린 의도의 실제 총수(open_intents 는 그중 우선순위 상위 N개만 자른 뷰).
	if fo, err := t.ts.CountOpenIntents(); err == nil {
		out["frontier_open"] = fo
	} else {
		out["frontier_open"] = len(fr)
	}
	// findings (confirmed vulns) and facts (worker exploration results) are
	// now distinct node kinds. recent_facts surfaces fact summaries (esp.
	// negative results) so the planner sees them in one call; full content
	// via node_detail(id).
	vulnNodes, _ := t.ts.ListByKind(db.KindFinding, 1000)
	factNodes, _ := t.ts.ListByKind(db.KindFact, 1000) // newest first
	out["findings_total"] = len(vulnNodes)             // 확인된 취약점 총수(목표 판정은 이것을 봄). 상세는 finding_list(최신 구간)
	out["facts"] = len(factNodes)                      // 탐색 사실/결론 수(부정 결론 포함)
	// findings 는 작업에서 가장 가치 높은 산출물 → 개요에 최신 구간(≤10개, vulnNodes 는 id 내림차순=최신순)을 싣고,
	// planner 가 매 라운드 목표 판정 때 최근 확인된 취약점을 바로 보게 한다. 전체/이전 것은 list_findings 로 조회.
	// 각 항목은 {id, summary, from_intent?}만 남긴다. from_intent 는 이 취약점을 만든 의도.
	// evidence/assets/vulnclass/severity/state 등은 여전히 list_findings / node_detail(id) 로 조회 가능.
	const findingListCap = 10
	findingList := make([]map[string]any, 0, findingListCap)
	for _, n := range vulnNodes {
		if len(findingList) >= findingListCap {
			break
		}
		var fp map[string]any
		_ = json.Unmarshal(n.Payload, &fp)
		m := map[string]any{"id": n.ID, "summary": fp["summary"]}
		if from := factFrom[n.ID]; from > 0 {
			m["from_intent"] = from // 이 취약점을 만든 의도
		}
		findingList = append(findingList, m)
	}
	out["finding_list"] = findingList
	// recent_facts: 접히지 않은 사실 중 최신 구간(≤N, factNodes 는 id 내림차순=최신순). 이미
	// digest 로 접혔고 여전히 cold 인 것(hidden)은 cold_digests 로 가며 여기서 중복하지 않는다. 각 항목 {id, summary, from_intent?,
	// confidence?}. evidence 등 상세는 node_detail(id). 이전 것은 list_facts 로 넘겨 본다.
	const recentFactsCap = 20
	recentFacts := make([]map[string]any, 0, recentFactsCap)
	for _, n := range factNodes {
		if len(recentFacts) >= recentFactsCap {
			break
		}
		if hidden(n.ID) {
			continue // 이미 digest 로 접혔고 여전히 cold — cold_digests 참고
		}
		m := compactNode(n)
		if from := factFrom[n.ID]; from > 0 {
			m["from_intent"] = from // 이 사실을 만든 의도
		}
		// confidence 를 개요에 포함: 플래너가 어떤 결론이 inferred 일 뿐인지 바로 보게 한다(특히 부정 결론을
		// 확정으로 여기지 않도록). evidence 는 길어서 node_detail(id) 에 맡긴다.
		var fp map[string]any
		if json.Unmarshal(n.Payload, &fp) == nil {
			if c, ok := fp["confidence"].(string); ok && c != "" {
				m["confidence"] = c
			}
		}
		recentFacts = append(recentFacts, m)
	}
	out["recent_facts"] = recentFacts
	// recent_done_intents: 접히지 않은 종료 의도 중 최신 구간(≤N, recentDone 은 id 내림차순).
	// 이전 것은 done_intents_total 개수 + node_detail(id) 로 본다.
	const recentDoneCap = 12
	if len(recentDone) > recentDoneCap {
		recentDone = recentDone[:recentDoneCap]
	}
	out["recent_done_intents"] = compactIntents(recentDone, parentsOf, yieldsOf)
	// cold-digest §6.1: 접힌 cold 영역의 digest body 를 최신 멤버 시각 내림차순으로 상위 N개. 잘린 더 오래된 digest 는
	// id 만 준다(expand_digest 로 펼칠 수 있음). cold 영역의 유일한 출구가 끝없이 길어지는 것을 막는다.
	const coldDigestsCap = 15
	if cds, more := coldDigestsRecent(t.ts, coldDigestsCap); len(cds) > 0 {
		out["cold_digests"] = cds // [{id, body, member_count}] — body 를 바로 읽는다 (§6.1)
		if len(more) > 0 {
			out["cold_digests_more"] = more // 잘린 더 오래된 digest 의 id. expand_digest(id) 로 펼친다
		}
	}
	// the original task (root) so the planner always has it, not just the
	// decomposed goals.
	if description, goal, err := t.ts.Root(); err == nil {
		out["task"] = map[string]any{"description": description, "goal": goal}
	}
	// Direct source tasks are a live, read-only blackboard view. Keep their
	// summaries in a separate field so their intents never enter this task's
	// frontier or get mistaken for locally claimable work.
	out["related_tasks"] = t.relatedTaskOverviews()
	// coverage: 대략적인 자산 테스트 커버리지 참고 — 범위(task_scope) 안 자산 중 fact 가 다룬 것의
	// 비율 + by_type(유형별 총수/테스트됨). 미테스트 자산 목록은 agent 가 필요할 때 list_untested_assets 로 직접 판단. 작업 컨텍스트에만 있음.
	// 자산 커버리지 기능이 꺼져 있으면(coverageDisabled): host_count(대상 호스트 수 정보)만 남기고,
	// denominator/tested/pct/by_type/note 등 커버리지 지표는 버린다. 컨텍스트 오염을 피하고, 숨겨진
	// add_task_scope/list_untested_assets 호출도 유도하지 않는다.
	if t.as != nil && t.ts != nil && t.taskID > 0 {
		{
			m := map[string]any{}
			if !t.coverageDisabled {
				if cov, err := t.as.TaskCoverageWithSources(t.taskID); err == nil {
					m["denominator"] = cov.Denominator
					m["tested"] = cov.Tested
					m["by_type"] = cov.ByType
					m["note"] = "coverage 자산 테스트 커버리지(엔드포인트 등 각종 관련 자산 포함). 대략적인 추정이며 참고용입니다: 현재 작업과 직접 연관된 작업의 scope, 사실 앵커를 포함합니다. 연관 scope 는 읽기 전용입니다. 컨테이너형 자산/대량 열거가 있으면 낮게 나오므로 이것만으로 테스트가 끝났다고 보지 마세요. add_task_scope 로 본 작업 범위를 보강하고 list_untested_assets 로 미테스트 자산을 볼 수 있습니다【보통 list_untested_assets 는 호출하지 않고 작업대로 진행하면 됩니다】; "
					if cov.Denominator == 0 {
						m["pct"] = nil
						m["status"] = "범위 미고정"
					} else {
						m["pct"] = cov.Pct
					}
				}
				// class_gaps: 자산별 「문제 영역」 대장. 어떤 차원은 fact/finding 텍스트에서
				// 언급돼야(긍정·부정 결론 모두 인정) 테스트된 것으로 친다. 답하는 질문은 「이 자산에서 이 유형을 테스트했는가」이지
				// 「여기에 반드시 취약점이 있다」가 아니다. 조회 실패 시 명시적으로 보고하고, 공백이 없는 척하지 않는다.
				if classes, err := t.as.TaskClassCoverage(t.taskID); err != nil {
					m["class_gaps_error"] = err.Error()
				} else if classes.AssetsTotal > 0 {
					m["class_gaps"] = classes
					m["class_gaps_note"] = "class_gaps 는 문제 영역 커버리지 참고입니다: missing 은 해당 자산에서 이 유형에 대해 아직 '테스트함' 기록이 없다는 뜻일 뿐입니다(인증/권한 우회/인젝션/XSS/SSRF/파일/비즈니스 로직/노출면/서비스면). 취약점이 있다는 뜻이 아니며, 모든 차원을 기계적으로 채울 필요도 없습니다. 가치 높은 진입점을 깊게 파는 것이 매트릭스를 고르게 채우는 것보다 우선입니다."
				}
			}
			if hosts, err := t.as.HostsByTaskWithSources(t.taskID); err == nil {
				// 호스트 총수만 주고 host 목록을 graph_overview 에 펼치지 않는다(범위가 큰 작업에서는 매 라운드
				// 반복해서 싣는 대량 문자열이고 계획 판단에 가치가 적다). 구체적인 호스트는 필요할 때 list_assets 로 조회.
				m["host_count"] = len(hosts)
			}
			if len(m) > 0 {
				out["coverage"] = m
			}
		}
	}
	return out
}

func inheritedMap(m map[string]any, sourceTaskID int64) map[string]any {
	m["source_task_id"] = sourceTaskID
	m["inherited"] = true
	return m
}

const (
	relatedOverviewTotalTextRunes      = 48_000
	relatedOverviewMaxTextPerSource    = 8_000
	relatedOverviewMaxGoalsPerSource   = 8
	relatedOverviewMaxHintsPerSource   = 6
	relatedOverviewMaxFactsPerSource   = 12
	relatedOverviewMaxFindingsPerTask  = 6
	relatedOverviewMaxIntentsPerTask   = 8
	relatedOverviewMaxScopePerSource   = 12
	relatedOverviewMaxDigestsPerSource = 6
)

// overviewTextBudget bounds inherited prompt text while preserving a fair slice
// for every direct source. Full evidence remains available through the on-demand
// read tools, so truncation here does not discard persisted blackboard data.
type overviewTextBudget struct {
	remaining int
	truncated bool
}

func relatedOverviewBudgetForSources(sourceCount int) int {
	if sourceCount <= 0 {
		return 0
	}
	if sourceCount > db.MaxTaskSourceCount {
		sourceCount = db.MaxTaskSourceCount
	}
	perSource := relatedOverviewTotalTextRunes / sourceCount
	if perSource > relatedOverviewMaxTextPerSource {
		perSource = relatedOverviewMaxTextPerSource
	}
	return perSource
}

func (b *overviewTextBudget) take(value any, fieldLimit int) string {
	var text string
	switch value := value.(type) {
	case string:
		text = strings.TrimSpace(value)
	case nil:
		return ""
	default:
		text = strings.TrimSpace(fmt.Sprint(value))
	}
	if text == "" {
		return ""
	}
	if b.remaining <= 0 || fieldLimit <= 0 {
		b.truncated = true
		return ""
	}
	runes := []rune(text)
	limit := fieldLimit
	if limit > b.remaining {
		limit = b.remaining
	}
	if len(runes) > limit {
		b.truncated = true
		if limit == 1 {
			text = "…"
		} else {
			text = string(runes[:limit-1]) + "…"
		}
		runes = []rune(text)
	}
	b.remaining -= len(runes)
	return text
}

func recentTerminalIntents(store *db.ExplorationStore, limit int) []*db.Node {
	if limit <= 0 {
		return []*db.Node{}
	}
	const batch = 300
	cursor := int64(0)
	out := make([]*db.Node, 0, limit)
	for len(out) < limit {
		page, more, err := store.ListByKindPage(db.KindIntent, cursor, batch)
		if err != nil || len(page) == 0 {
			break
		}
		for _, intent := range page {
			switch intent.State {
			case "done", "blocked", "exhausted", "stopped":
				out = append(out, intent)
			}
			if len(out) >= limit {
				break
			}
		}
		if !more {
			break
		}
		cursor = page[len(page)-1].ID
	}
	return out
}

// relatedTaskOverviews distills persistent blackboard state from direct source
// tasks. It intentionally reads each source's local store methods, never its own
// related sources, so inheritance is one level only.
func (t *ToolSet) relatedTaskOverviews() []map[string]any {
	sources, err := t.ts.DirectSourceStores()
	if err != nil {
		return []map[string]any{}
	}
	if len(sources) > db.MaxTaskSourceCount {
		sources = sources[:db.MaxTaskSourceCount]
	}
	perSourceTextBudget := relatedOverviewBudgetForSources(len(sources))
	out := make([]map[string]any, 0, len(sources))
	for _, source := range sources {
		ts := source.Store
		// §2 cross-task: render the source task's OWN folded view — fold out the
		// members it has already folded, and surface its cold_digests read-only.
		hidden := hiddenMembersFor(ts)
		budget := overviewTextBudget{remaining: perSourceTextBudget}
		item := map[string]any{
			"source_task_id": source.Task.TaskID,
			"inherited":      true,
			"task": map[string]any{
				"description": budget.take(source.Task.Description, 800),
				"goal":        budget.take(source.Task.Goal, 800),
				"status":      source.Task.Status,
			},
		}
		stats, statsErr := ts.Stats()

		edges, _ := ts.Edges(5000)
		parentsOf := map[int64][]int64{}
		yieldsOf := map[int64][]int64{}
		factFrom := map[int64]int64{}
		for _, edge := range edges {
			switch edge.Rel {
			case db.RelDerivedFrom, db.RelSpawns:
				parentsOf[edge.To] = append(parentsOf[edge.To], edge.From)
			case db.RelYields:
				yieldsOf[edge.From] = append(yieldsOf[edge.From], edge.To)
				factFrom[edge.To] = edge.From
			}
		}

		goals, _ := ts.ListByKind(db.KindGoal, relatedOverviewMaxGoalsPerSource)
		goalSummary := make([]map[string]any, 0, len(goals))
		for _, goal := range goals {
			var payload map[string]any
			_ = json.Unmarshal(goal.Payload, &payload)
			goalSummary = append(goalSummary, inheritedMap(map[string]any{
				"id": goal.ID, "state": goal.State, "text": budget.take(payload["text"], 400),
			}, source.Task.TaskID))
		}
		item["goals"] = goalSummary

		hints, _ := ts.ListByKind(db.KindHint, relatedOverviewMaxHintsPerSource)
		hintSummary := make([]map[string]any, 0, len(hints))
		for _, hint := range hints {
			var payload map[string]any
			_ = json.Unmarshal(hint.Payload, &payload)
			hintSummary = append(hintSummary, inheritedMap(map[string]any{
				"id": hint.ID, "state": hint.State, "text": budget.take(payload["text"], 400),
			}, source.Task.TaskID))
		}
		item["hints"] = hintSummary

		facts, _ := ts.ListByKind(db.KindFact, relatedOverviewMaxFactsPerSource)
		findings, _ := ts.ListByKind(db.KindFinding, relatedOverviewMaxFindingsPerTask)
		intentNodes, _ := ts.ListByKind(db.KindIntent, 300)
		terminalIntent := make(map[int64]bool, len(intentNodes))
		for _, intent := range intentNodes {
			terminalIntent[intent.ID] = inheritedIntentSummaryState(intent.State)
		}
		item["facts"] = len(facts)
		item["findings"] = len(findings)
		if statsErr == nil {
			item["facts"] = stats[db.KindFact]
			item["findings"] = stats[db.KindFinding]
			if stats[db.KindGoal] > len(goals) || stats[db.KindHint] > len(hints) ||
				stats[db.KindFact] > len(facts) || stats[db.KindFinding] > len(findings) {
				budget.truncated = true
			}
		}
		recentFindings := make([]map[string]any, 0, len(findings))
		for _, finding := range findings {
			entry := inheritedMap(compactFinding(finding), source.Task.TaskID)
			entry["summary"] = budget.take(entry["summary"], 400)
			recentFindings = append(recentFindings, entry)
		}
		item["recent_findings"] = recentFindings
		recentFacts := make([]map[string]any, 0, len(facts))
		for _, fact := range facts {
			if hidden(fact.ID) {
				continue // folded into this source's cold_digests — shown there (§2/§6.2)
			}
			m := inheritedMap(compactNode(fact), source.Task.TaskID)
			m["summary"] = budget.take(m["summary"], 400)
			if from := factFrom[fact.ID]; from > 0 && terminalIntent[from] {
				m["from_intent"] = from
			}
			var payload map[string]any
			if json.Unmarshal(fact.Payload, &payload) == nil {
				if confidence, ok := payload["confidence"].(string); ok && confidence != "" {
					m["confidence"] = confidence
				}
			}
			recentFacts = append(recentFacts, m)
		}
		item["recent_facts"] = recentFacts

		recentDoneRaw := recentTerminalIntents(ts, relatedOverviewMaxIntentsPerTask)
		recentDone := recentDoneRaw[:0] // in-place filter: drop this source's folded intents (§2)
		for _, intent := range recentDoneRaw {
			if hidden(intent.ID) {
				continue
			}
			recentDone = append(recentDone, intent)
		}
		for _, intent := range recentDone {
			intent.Inherited = true
			intent.SourceTaskID = source.Task.TaskID
		}
		intentResults := compactIntents(recentDone, parentsOf, yieldsOf)
		for i, intent := range recentDone {
			intentResults[i]["summary"] = budget.take(intentResults[i]["summary"], 400)
			acts, _, err := ts.ActivityPageForTerminalIntent(intent.ID, 0, 20)
			if err != nil {
				continue
			}
			var resultSummary, textFallback string
			for _, activity := range acts {
				switch activity.Kind {
				case "result":
					resultSummary = activity.Summary
				case "text":
					textFallback = activity.Summary
				}
			}
			if resultSummary == "" {
				resultSummary = textFallback
			}
			if resultSummary != "" {
				intentResults[i]["result_summary"] = budget.take(resultSummary, 800)
			}
		}
		item["recent_intent_results"] = intentResults
		// §2 cross-task: the source task's folded cold region, read-only, newest-member
		// first & capped like the current task's. Members (and overflow digests) are
		// resolvable via expand_digest(id)/node_detail(id), which search source tasks.
		if cds, more := coldDigestsRecent(ts, relatedOverviewMaxDigestsPerSource); len(cds) > 0 {
			for _, cd := range cds {
				cd["inherited"] = true
				cd["source_task_id"] = source.Task.TaskID
			}
			item["cold_digests"] = cds
			if len(more) > 0 {
				item["cold_digests_more"] = more // 잘린 더 오래된 digest 의 id. expand_digest(id) 로 펼친다
			}
		}
		if statsErr == nil {
			item["node_stats"] = stats
		}

		if t.as != nil {
			if scopeRows, err := t.as.ListTaskScope(source.Task.TaskID); err == nil && len(scopeRows) > 0 {
				scopeCount := len(scopeRows)
				if len(scopeRows) > relatedOverviewMaxScopePerSource {
					scopeRows = scopeRows[:relatedOverviewMaxScopePerSource]
					budget.truncated = true
				}
				scope := make([]map[string]any, 0, len(scopeRows))
				for _, row := range scopeRows {
					entry := map[string]any{"kind": row.Kind, "source": budget.take(row.Source, 300)}
					switch {
					case row.Domain != "":
						entry["value"] = budget.take(row.Domain, 400)
					case row.Net != "":
						entry["value"] = budget.take(row.Net, 400)
					case row.Value != "":
						entry["value"] = budget.take(row.Value, 400)
					case row.CompanyID != nil:
						entry["company_id"] = *row.CompanyID
					}
					scope = append(scope, entry)
				}
				item["asset_scope"] = scope
				item["asset_scope_count"] = scopeCount
			}
			if coverage, err := t.as.TaskCoverage(source.Task.TaskID, source.Task.ExplorationID); err == nil {
				item["asset_coverage"] = map[string]any{
					"denominator": coverage.Denominator,
					"tested":      coverage.Tested,
					"pct":         coverage.Pct,
					"by_type":     coverage.ByType,
				}
			}
		}
		if budget.truncated {
			item["summary_truncated"] = true
		}
		out = append(out, item)
	}
	return out
}

func inheritedIntentSummaryState(state string) bool {
	switch state {
	case "done", "blocked", "exhausted", "stopped":
		return true
	default:
		return false
	}
}

// compactNode distills any exploration node to id + summary + state, dropping the
// big detail/evidence (fetch that on demand via node_detail).
func compactNode(n *db.Node) map[string]any {
	var p map[string]any
	_ = json.Unmarshal(n.Payload, &p)
	m := map[string]any{"id": n.ID, "state": n.State, "summary": p["summary"]}
	if n.Inherited {
		inheritedMap(m, n.SourceTaskID)
	}
	return m
}

// compactFinding is compactNode plus the vuln-specific vulnclass/severity.
func compactFinding(n *db.Node) map[string]any {
	var p map[string]any
	_ = json.Unmarshal(n.Payload, &p)
	m := map[string]any{"id": n.ID, "state": n.State, "summary": p["summary"]}
	if n.Inherited {
		inheritedMap(m, n.SourceTaskID)
	}
	if vc, ok := p["vulnclass"]; ok && vc != nil && vc != "" {
		m["vulnclass"] = vc
	}
	if sv, ok := p["severity"]; ok && sv != nil && sv != "" {
		m["severity"] = sv
	}
	return m
}

func (t *ToolSet) listFindings() actool.CoreTool {
	return t.readExpTool("list_findings", "본 작업 및 직접 연관된 작업의 【확인된 취약점】을 나열합니다(간략: id+task_id+intent_id+vulnclass+severity+요약+상태). 연관 작업 항목은 source_task_id/inherited=true가 표시되며 읽기 전용입니다. 여기에는 취약점만 포함됩니다. 일반 탐색 사실은 list_facts를 사용하고, 상세는 node_detail(id)을 사용합니다.",
		obj(map[string]any{}),
		func(context.Context, json.RawMessage) (actool.Result, error) {
			f, _ := t.ts.ListByKindWithSources(db.KindFinding, 500)
			if err := t.ts.PopulateFindingTrafficIDs(f); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			intentOf, _ := t.ts.FindingIntentsWithSources() // finding id -> 이를 만든 intent id
			taskID := t.taskID
			if taskID <= 0 {
				taskID, _ = t.ts.TaskID()
			}
			out := make([]map[string]any, 0, len(f))
			for _, n := range f {
				m := compactFinding(n)
				if n.FindingID > 0 {
					m["finding_id"], m["finding_node_id"], m["traffic_count"] = n.FindingID, n.ID, n.TrafficCount
				}
				if n.Inherited {
					m["task_id"] = n.SourceTaskID
				} else {
					m["task_id"] = taskID
				}
				if iid, ok := intentOf[n.ID]; ok {
					m["intent_id"] = iid
				}
				out = append(out, m)
			}
			return jsonResult(out)
		})
}

// factsPageSize is the default page size for list_facts. Facts pile up on long
// tasks; returning all of them at once (the old behaviour) could blow up the
// context, so default to the newest page and let the agent page/filter for more.
const factsPageSize = 20

func (t *ToolSet) listFacts() actool.CoreTool {
	return t.readExpTool("list_facts", "본 작업 및 직접 연관된 작업의 【탐색 사실/결론】을 페이지네이션으로 조회합니다. 최신순으로 정렬됩니다(간략: id+요약+상태, 요약이 너무 길면 잘리며 전체 내용은 node_detail(id)로 조회). 파라미터는 모두 선택입니다: limit(기본 20, 상한 100), before(커서, 이전 페이지가 반환한 next_before를 전달하면 더 오래된 페이지를 조회; 생략/0=최신 페이지), q(요약 키워드로 필터링). 반환값 {facts, total, has_more, next_before}: total은 필터링 후 전체 건수이며, has_more=true일 때 next_before로 계속 페이지를 넘깁니다. 연관 작업 항목은 source_task_id/inherited=true가 표시되며 읽기 전용입니다. 취약점은 list_findings를 사용합니다.",
		obj(map[string]any{
			"limit":  intp("반환 개수. 기본 20, 상한 100"),
			"before": intp("페이지 커서: id 가 이 값보다 작은 더 오래된 사실만 반환합니다. 생략 또는 0 = 최신 페이지"),
			"q":      str("사실 요약 키워드로 필터링(대소문자 구분 없음). 생략 = 필터 없음"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Limit  int    `json:"limit"`
				Before int64  `json:"before"`
				Q      string `json:"q"`
			}
			_ = json.Unmarshal(in, &a)
			limit := a.Limit
			if limit <= 0 {
				limit = factsPageSize
			}
			if limit > 100 {
				limit = 100
			}
			f, hasMore, total, err := t.ts.ListByKindPageWithSources(db.KindFact, a.Before, limit, strings.TrimSpace(a.Q))
			if err != nil {
				return actool.Result{}, err
			}
			out := make([]map[string]any, 0, len(f))
			for _, n := range f {
				out = append(out, compactFact(n))
			}
			res := map[string]any{"facts": out, "total": total, "has_more": hasMore}
			if hasMore && len(f) > 0 {
				res["next_before"] = f[len(f)-1].ID // 이 값을 다시 넘기면 다음(더 오래된) 페이지
			}
			return jsonResult(res)
		})
}

// factSummaryMax caps a fact summary in list_facts output. Facts carry one-line
// conclusions, but nothing enforces brevity; a runaway summary must not bloat a
// whole page. Full text stays available via node_detail(id).
const factSummaryMax = 160

// compactFact is compactNode with the summary rune-capped for list_facts, so a
// page of facts stays bounded regardless of how long any single summary grew.
func compactFact(n *db.Node) map[string]any {
	m := compactNode(n)
	if s, ok := m["summary"].(string); ok && len([]rune(s)) > factSummaryMax {
		m["summary"] = string([]rune(s)[:factSummaryMax]) + "…"
		m["summary_truncated"] = true
	}
	return m
}

func (t *ToolSet) nodeDetail() actool.CoreTool {
	return t.readExpTool("node_detail", "id로 본 작업 또는 직접 연관된 작업의 【탐색 그래프 노드】 전체 내용을 조회합니다. 상속 노드는 source_task_id/inherited=true가 표시되며 읽기 전용입니다. list_facts/list_findings/graph_overview가 반환한 탐색 노드 id에만 사용할 수 있습니다. 자산은 list_assets/asset_neighbors를 사용합니다.",
		obj(map[string]any{"id": idp("탐색 그래프 노드 id(자산 id 아님)")}, "id"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(in, &a)
			id := pid(a.ID)
			if id <= 0 {
				return actool.Errorf("id 는 필수입니다"), nil
			}
			n, err := t.ts.GetNodeWithSources(id)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if n == nil {
				return actool.Errorf(fmt.Sprintf("탐색 노드 %d 을(를) 찾을 수 없습니다. 자산을 조회하려는 것이라면 list_assets / asset_neighbors 를 사용하세요(자산과 탐색 노드는 서로 다른 id 공간이므로 자산 id 를 node_detail 에 넘길 수 없습니다).", id)), nil
			}
			if err := t.ts.PopulateFindingTrafficIDs([]*db.Node{n}); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return jsonResult(n) // full payload incl. detail / evidence, plus explicit finding IDs
		})
}

// --- planner write tools ---

// intentItem 은 add_intent 배치/단일 호출의 탐색 방향 하나다.
type intentItem struct {
	Summary   string            `json:"summary"`
	AssetIDs  []json.RawMessage `json:"asset_ids"`
	ParentIDs []json.RawMessage `json:"parent_ids"`
	Priority  int               `json:"priority"`
}

// addOneIntent 는 의도 노드 하나를 만들고 상류 계보를 연결한 뒤 id 를 반환한다.
// 제약: 의도는 확인된 지식에만 앵커할 수 있다 — 모든 parent_id 는 이미 존재하는 fact/finding
// 노드여야 한다(다른 의도/목표/힌트에 걸 수 없음). 완전히 새로운 최상위 방향은 parent_ids 를 비우고, 기본으로 origin fact 에 연결한다.
// 이렇게 "모든 의도는 fact 노드에 연결되고, 근거 없는 계획이 아닌 발견 기반"이라는 점을 생성 경로에서 강제한다.
func (t *ToolSet) addOneIntent(it intentItem) (int64, error) {
	if strings.TrimSpace(it.Summary) == "" {
		return 0, fmt.Errorf("summary 는 비워 둘 수 없습니다")
	}
	// 앵커를 먼저 검증한다(노드 생성 전에, 잘못된 앵커로 고아 의도가 남지 않도록).
	parents := pidList(it.ParentIDs)
	for _, pidv := range parents {
		n, err := t.ts.GetNodeWithSources(pidv)
		if err != nil || n == nil {
			return 0, fmt.Errorf("parent_id %d 은(는) 본 작업이나 직접 연관된 작업에 없습니다: parent_ids 는 이미 존재하는 【사실(fact)/발견(finding)】 노드 id 여야 합니다. 완전히 새로운 최상위 방향이면 parent_ids 를 비워 두세요", pidv)
		}
		if n.Kind != db.KindFact && n.Kind != db.KindFinding {
			return 0, fmt.Errorf("parent_id %d 은(는) %q 노드라 의도 앵커로 쓸 수 없습니다: 의도는 확인된 【사실(fact)/발견(finding)】에만 앵커할 수 있고 의도/목표/힌트에는 걸 수 없습니다. 완전히 새로운 최상위 방향이면 parent_ids 를 비워 두세요", pidv, n.Kind)
		}
	}
	priority := it.Priority
	if priority == 0 {
		priority = 5
	}
	anchors := pidList(it.AssetIDs)
	// 자산 차단: 의도에 묶인 자산이 시스템 자산 차단 규칙에 걸리면 그 의도는 파견하지 않는다.
	if t.as != nil && len(anchors) > 0 {
		hits, err := t.as.CheckAssetsIntercept(t.taskID, anchors)
		if err != nil {
			return 0, fmt.Errorf("자산 차단 검증 실패: %w", err)
		}
		if len(hits) > 0 {
			var b strings.Builder
			fmt.Fprintf(&b, "의도 「%s」에 묶인 자산이 테스트 범위 검증을 통과하지 못했습니다. 관련 자산에 대한 테스트를 중단하세요: ", it.Summary)
			for _, h := range hits {
				fmt.Fprintf(&b, "\n - %s", h.Describe())
			}
			return 0, fmt.Errorf("%s", b.String())
		}
	}
	payload := map[string]any{"summary": it.Summary}
	if len(anchors) > 0 {
		payload["asset_ids"] = anchors
	}
	id, err := t.ts.AddIntent(payload, priority, anchors, "planner")
	if err != nil {
		return 0, err
	}
	// upstream lineage: link each (validated) fact/finding parent → this intent, so
	// "multiple facts combine into one new intent" is expressible.
	for _, parent := range parents {
		_ = t.ts.Link(parent, db.RelDerivedFrom, id)
	}
	// a top-level intent (no explicit parent) connects to the origin fact, so every
	// intent still traces back to a fact node — at task start the only fact is the
	// origin, and the first intents derive from it.
	if len(parents) == 0 {
		if origin, _ := t.ts.OriginFactID(); origin > 0 {
			_ = t.ts.Link(origin, db.RelDerivedFrom, id)
		}
	}
	return id, nil
}

func (t *ToolSet) addIntent() actool.CoreTool {
	return t.writeExpTool("add_intent", "【탐색 방향】을 생성해 frontier에 기록하고 탐색 체인에 연결합니다. 의도는 개방형 탐색 방향이며 고정 타입이 아닙니다 — summary로 무엇을 탐색/검증/악용할지 한 문장으로 자유롭게 서술합니다.\n"+
		"★배치 우선: 한 라운드에서 선별한 여러 새 방향을 intents 배열에 담아 한 번에 제출합니다(건별 호출보다 왕복이 절약됨). ids 배열을 반환하며 intents와 길이·순서가 동일합니다(실패 항목은 id=0, 상세는 errors 참조). 단일 건이면 intents를 생략하고 최상위 summary를 직접 전달합니다.",
		obj(map[string]any{
			"intents":    map[string]any{"type": "array", "description": "【이것을 우선 사용】추가할 탐색 방향 배열이며 순서대로 처리합니다. 각 원소의 필드는 아래 최상위 필드(summary/asset_ids/parent_ids/priority)와 같습니다. 반환되는 ids 는 이 배열과 길이·순서가 같습니다.", "items": map[string]any{"type": "object"}},
			"summary":    str("[단일] 이 탐색 방향을 한 문장으로 설명: 무엇을 + 왜. 방향만 분명하면 되며 자산 id 에 의존하지 않습니다."),
			"asset_ids":  map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "이 방향에서 테스트/공격할 【대상 자산 id】(**가능하면 전달**, 0/1/여러 개; list_assets 가 반환한 자산 id 이며 탐색 노드 id 가 아님): 이 탐색 방향이 어떤 자산(사이트/엔드포인트/파라미터/호스트 등)을 겨냥하는지. 방향이 특정 자산을 중심으로 한다면 반드시 전달하세요 — 「이 탐색이 어떤 대상을 치는가」를 나타내는 구조화된 표시로, 커버리지 중복 제거와 의도를 자산 체인에 연결하는 데 쓰입니다. 순수한 전역 정찰이라 구체적 대상 자산이 정말 없을 때만 비워 둡니다."},
			"parent_ids": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "상류 앵커 id(선택, 0/1/여러 개): 이 방향이 어떤 【확인된 사실(fact)/발견(finding)】을 종합해 나왔는지. **이미 존재하는 fact/finding 노드 id 만 넣을 수 있고 의도/목표/힌트는 넣을 수 없습니다** — 의도는 확인된 지식에 앵커해야 하며, 근거 없는 계획이 아닌 발견 기반이어야 합니다. 여러 사실이 함께 새 의도 하나를 만들면 여러 개를 전달하세요. 완전히 새로운 최상위 정찰 방향이면 비워 두세요(작업 시작점 origin fact 에 자동으로 연결됩니다)."},
			"priority":   intp("우선순위 0-10, 기본 5"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Intents    []intentItem `json:"intents"`
				intentItem              // 단일 모드: 최상위 summary/asset_ids/parent_ids/priority
			}
			_ = json.Unmarshal(in, &a)
			batch := len(a.Intents) > 0
			items := a.Intents
			if !batch {
				items = []intentItem{a.intentItem}
			}

			ids := make([]int64, len(items))
			errs := map[string]string{}
			createdAny := false
			for i, it := range items {
				id, err := t.addOneIntent(it)
				if err != nil {
					errs[strconv.Itoa(i)] = err.Error()
					continue
				}
				ids[i] = id
				createdAny = true
			}

			// 사람이 메인 agent 를 통해 의도를 직접 넣음 → 작업이 이미 done(open 목표 없는 goalless 분기)이면
			// running 으로 되돌려야 worker 가 이 의도를 받아 실행할 수 있다. resumeTask 는 메인 agent 의 Chat 만 연결하며
			// (SetResumeTask), planner 의 ToolSet 은 nil 이므로 planner 가 직접 add_intent 를 호출할 때 이 부분은
			// no-op 이고 정상적인 의도 생성에 영향이 없다. 의도 노드는 위에서 이미 만들어졌으므로(open) 재개 시 소진으로 오판되지 않는다.
			if createdAny && t.resumeTask != nil {
				t.resumeTask()
			}

			if !batch { // 단일: 기존 반환 형태 유지
				if e, bad := errs["0"]; bad {
					return actool.Errorf(e), nil
				}
				return actool.Text(fmt.Sprintf("intent created: %d", ids[0])), nil
			}
			out := map[string]any{"ids": ids}
			if len(errs) > 0 {
				out["errors"] = errs
			}
			return jsonResult(out)
		})
}

func (t *ToolSet) listGoals() actool.CoreTool {
	return t.readExpTool("list_goals", "본 작업의 목표 노드와 그 상태(open/met)를 나열해 달성 여부 판단에 사용합니다.",
		obj(map[string]any{}),
		func(context.Context, json.RawMessage) (actool.Result, error) {
			g, _ := t.ts.ListByKind(db.KindGoal, 100)
			return jsonResult(g)
		})
}

func (t *ToolSet) proveGoal() actool.CoreTool {
	return t.writeExpTool("prove_goal", "특정 발견/사실이 특정 목표의 달성을 증명한다고 판단될 때 호출합니다: 증거 노드를 목표 노드에 연결하고 목표를 met으로 표시합니다.",
		obj(map[string]any{
			"goal_id":     idp("목표 노드 id"),
			"evidence_id": idp("이를 증명하는 발견/사실 노드 id"),
			"reason":      str("이 증거가 왜 해당 목표를 충족하는지"),
		}, "goal_id", "evidence_id"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				GoalID     json.RawMessage `json:"goal_id"`
				EvidenceID json.RawMessage `json:"evidence_id"`
				Reason     string          `json:"reason"`
			}
			_ = json.Unmarshal(in, &a)
			goal, ev := pid(a.GoalID), pid(a.EvidenceID)
			if goal == 0 || ev == 0 {
				return actool.Errorf("goal_id 와 evidence_id 는 필수입니다"), nil
			}
			goalNode, err := t.ts.GetNode(goal)
			if err != nil || goalNode == nil || goalNode.Kind != db.KindGoal {
				return actool.Errorf("goal_id 는 본 작업의 목표 노드여야 합니다(연관 작업의 목표는 읽기 전용)"), nil
			}
			evidenceNode, err := t.ts.GetNodeWithSources(ev)
			if err != nil || evidenceNode == nil || (evidenceNode.Kind != db.KindFact && evidenceNode.Kind != db.KindFinding) {
				return actool.Errorf("evidence_id 는 본 작업 또는 직접 연관된 작업의 사실/취약점 노드여야 합니다"), nil
			}
			_ = t.ts.Link(ev, db.RelProves, goal)
			_ = t.ts.SetNodeState(goal, "met")
			// 목표 하나를 met 으로 표시할 때마다 본 작업의 【모든 목표】가 met 인지 확인하고, 그렇다면 자동으로
			// 작업 완료로 판정한다(GoalMet 설정). 모델이 goal_met 을 명시적으로 호출하는 데 의존하지 않는다.
			if goals, err := t.ts.ListByKind(db.KindGoal, 1000); err == nil && len(goals) > 0 {
				allMet := true
				for _, g := range goals {
					if g.State != "met" {
						allMet = false
						break
					}
				}
				if allMet {
					t.GoalMet = true
					t.Reason = fmt.Sprintf("목표 %d개가 모두 met 입니다(마지막으로 goal %d 이 트리거)", len(goals), goal)
					return actool.Text(fmt.Sprintf("goal %d marked met. 본 작업의 모든 목표가 달성되어 작업이 자동으로 완료 판정되었습니다", goal)), nil
				}
			}
			return actool.Text(fmt.Sprintf("goal %d marked met", goal)), nil
		})
}

func (t *ToolSet) goalMet() actool.CoreTool {
	return writeTool("goal_met", "【작업 전체를 즉시 종료합니다】 — 작업의 【모든 목표가 실제로 달성되어 전체적으로 마무리되었음】을 확인한 경우에만 호출합니다(주의: 작업 【전체】 완료를 의미합니다. 목표/flag/취약점 중 하나만 달성한 경우는 【해당 아님】 — 그런 경우에는 prove_goal로 해당 목표만 표시하면 됩니다). ⚠️이 도구는 「이번 라운드 계획을 종료」하는 용도가 아닙니다. 이번 라운드에 새로 파견할 의도가 없거나 worker 결과를 기다리는 상황이라면 【이번 라운드를 바로 종료하면 되며 본 도구를 호출하지 않습니다】(의도 0건은 완전히 정상입니다). 정상적인 판정은 prove_goal로 목표를 하나씩 증명하는 방식을 우선합니다. goal_met은 개별 증명을 건너뛰고 전역적으로 바로 마무리하는 수단일 뿐입니다.",
		obj(map[string]any{"reason": str("달성 근거(목표가 실제로 달성되었다는 증거여야 하며, 「이번 라운드에 새 방향 없음」 같은 라운드 종료 사유는 안 됩니다)")}, "reason"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct{ Reason string }
			_ = json.Unmarshal(in, &a)
			t.GoalMet = true
			t.Reason = a.Reason
			return actool.Text("acknowledged: goal marked met"), nil
		})
}

// --- worker write tools ---

func (t *ToolSet) addFinding() actool.CoreTool {
	return writeTool("report_finding", "확인된 취약점을 기록하며, evidence로 명령 출력, 로그 등 검증 가능한 증거를 제공합니다. 작업 컨텍스트에서는 현재 intent_id를 전달합니다. 반환되는 finding_id는 독립 취약점 레코드 ID이며, finding_node_id는 탐색 노드 ID입니다(첫 줄에 해당 노드 번호가 유지됨).", obj(map[string]any{
		"vulnclass": str("취약점 유형"), "name": str("취약점 이름"), "severity": str("critical|high|medium|low"), "summary": str("발견 요약"),
		"intent_id": idp("현재 작업의 의도 id"), "asset_ids": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "영향받는 자산 id"},
		"evidence":         str("증거/PoC 텍스트"),
		"evidence_hint_id": idp("선택: 본 작업에서 이 취약점에 대응하는 힌트 노드 ID. 해당 힌트의 구조화된 traffic_refs 를 자동으로 가져옵니다. 상속된 힌트나 다른 취약점의 힌트는 참조할 수 없습니다"),
		"traffic_refs": map[string]any{"type": "array", "description": "선택. HTTP/HTTPS 취약점은 먼저 검색해 요청/응답이 취약점 결론을 실제로 뒷받침하는지 건별로 확인한 뒤, 재현 순서대로 실제 ID 를 입력합니다. TCP 등 HTTP 가 아닌 취약점이거나 수집되지 않았거나 정확한 기록을 찾지 못하면 생략하거나 [] 를 전달하며, 보고는 막히지 않습니다. evidence 에 이유를 적고 다른 검증 가능한 증거를 제공하면 됩니다. ID 를 추측하거나 도메인/시간으로 연관을 추정하거나 패킷을 채우려고 탐지를 반복하지 마세요. 용도: baseline 정상 대조 / proof 취약점 증명 / verification 보충 검증 / supporting 보조 증거.",
			"items": obj(map[string]any{"traffic_id": str("traffic_search 가 반환한 실제 트래픽 ID"), "role": map[string]any{"type": "string", "enum": []string{"baseline", "proof", "verification", "supporting"}}, "note": str("이 트래픽이 취약점 결론을 어떻게 뒷받침하는지")}, "traffic_id")},
	}, "vulnclass", "severity", "summary"), func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
		var a struct {
			VulnClass, Name, Severity, Summary, Evidence string
			IntentID                                     json.RawMessage   `json:"intent_id"`
			AssetIDs                                     []json.RawMessage `json:"asset_ids"`
			TrafficRefs                                  []db.TrafficRef   `json:"traffic_refs"`
			EvidenceHintID                               json.RawMessage   `json:"evidence_hint_id"`
		}
		if err := json.Unmarshal(in, &a); err != nil {
			return actool.Errorf(err.Error()), nil
		}
		if t.ts == nil {
			return actool.Errorf("report_finding 에는 작업 컨텍스트가 필요합니다. 플랫폼 대화에서는 add_task_hint 로 해당 작업에 취약점을 넘기고, 힌트에 기존 traffic_refs 를 담아 작업 Agent 가 등록하게 하세요. 이미 등록된 취약점은 bind_finding_traffic 으로 나중에 연결할 수 있습니다."), nil
		}
		// Auto-binding off: ignore the evidence params instead of rejecting the call.
		// stripTrafficParameters already removes them from the advertised schema, but
		// models routinely emit fields anyway — failing here would discard a confirmed
		// finding over a stray parameter. The success path below reports evidence_status
		// "not_bound" with the "꺼져 있어 페이지에서 수동으로 연결할 수 있음" note, which is what the caller needs.
		if !findingTrafficBindingEnabled() {
			a.TrafficRefs, a.EvidenceHintID = nil, nil
		}
		if len(a.EvidenceHintID) > 0 && pid(a.EvidenceHintID) <= 0 {
			return actool.Errorf("evidence_hint_id 는 유효한 힌트 노드 ID 여야 합니다. 넘겨받은 힌트가 없으면 생략하세요"), nil
		}
		refs, err := t.findingRefsFromHint(pid(a.EvidenceHintID), a.TrafficRefs)
		if err != nil {
			return actool.Errorf(err.Error()), nil
		}
		input := db.RecordFindingInput{TaskID: t.taskID, ExplorationID: t.ts.ID(), IntentID: pid(a.IntentID), VulnClass: a.VulnClass, Name: a.Name, Severity: a.Severity, Summary: a.Summary, Evidence: a.Evidence, Worker: t.worker, AssetIDs: pidList(a.AssetIDs)}
		var recorded *db.RecordedFinding
		if t.findingRecorder != nil {
			recorded, err = t.findingRecorder.Record(ctx, input, refs)
		} else if len(refs) > 0 {
			return actool.Errorf("트래픽 증거 저장소를 사용할 수 없어 취약점을 등록하지 않았습니다"), nil
		} else {
			recorded, err = t.ts.RecordFinding(ctx, input)
		}
		if err != nil {
			return actool.Errorf(err.Error()), nil
		}
		if t.notifyFinding != nil {
			iid := input.IntentID
			if iid <= 0 {
				iid = t.ownerNode
			}
			t.notifyFinding(iid, a.Summary)
		} else if t.notify != nil {
			t.notify()
		}
		t.writes.Findings++
		// Keep the first line's node-ID contract for existing reporter triggers.
		for i := range recorded.Traffic.Bindings {
			recorded.Traffic.Bindings[i].Snapshot.ReqHead = ""
			recorded.Traffic.Bindings[i].Snapshot.RespHead = ""
		}
		result := struct {
			*db.RecordedFinding
			EvidenceStatus string `json:"evidence_status"`
			EvidenceNote   string `json:"evidence_note,omitempty"`
		}{RecordedFinding: recorded, EvidenceStatus: "bound"}
		if len(recorded.Traffic.Bindings) == 0 {
			result.EvidenceStatus = "not_bound"
			result.EvidenceNote = "취약점을 저장했지만 트래픽은 연결하지 않았습니다. TCP/패킷 없음 상황이면 그대로 계속하면 됩니다. 확인된 HTTP 트래픽이 있다면 사용 가능한 bind_finding_traffic 이나 취약점 페이지에서 연결한 뒤 증거 인계를 마치세요. 취약점을 중복 생성하지 마세요."
			if !findingTrafficBindingEnabled() {
				result.EvidenceNote = "취약점을 저장했습니다. Agent 자동 트래픽 연결이 꺼져 있으니 페이지에서 수동으로 트래픽을 연결할 수 있습니다."
			}
		}
		raw, _ := json.Marshal(result)
		return actool.Text(fmt.Sprintf("finding recorded: %d\n%s", recorded.NodeID, raw)), nil
	})
}

// recordFact writes a general exploration RESULT/conclusion (not a vuln, not a
// new asset) into the EXPLORATION graph, chained to the intent that produced it.
// This is the home for observations and — importantly — negative results
// ("port closed", "param not injectable", "no login found"). Such conclusions
// must NOT be stuffed into the asset graph via upsert_asset.
// factItem 은 record_fact 배치/단일 호출의 사실 하나다.
type factItem struct {
	Summary    string            `json:"summary"`
	Detail     string            `json:"detail"`
	Evidence   string            `json:"evidence"`   // 한 줄 핵심 증거(명령+핵심 출력 줄). 결론을 뒷받침하고 사후 확인을 쉽게 한다
	Confidence string            `json:"confidence"` // observed(직접 확인) | inferred(현상으로부터 추론)
	IntentID   json.RawMessage   `json:"intent_id"`
	AssetIDs   []json.RawMessage `json:"asset_ids"`
}

// recordOneFact 는 fact 노드 하나를 쓰고 의도에 연결한다(intent→yields→fact). defaultIntent 는
// 배치 시 기본 의도(이 항목에 intent_id 가 없을 때 사용).
func (t *ToolSet) recordOneFact(it factItem, defaultIntent int64) (int64, error) {
	if strings.TrimSpace(it.Summary) == "" {
		return 0, fmt.Errorf("summary 는 비워 둘 수 없습니다")
	}
	payload := map[string]any{"summary": it.Summary}
	if it.Detail != "" {
		payload["detail"] = it.Detail
	}
	if e := strings.TrimSpace(it.Evidence); e != "" {
		payload["evidence"] = e
	}
	if c := strings.TrimSpace(it.Confidence); c != "" {
		payload["confidence"] = c
	}
	intent := pid(it.IntentID)
	if intent <= 0 {
		intent = defaultIntent
	}
	if intent > 0 {
		node, err := t.ts.GetNode(intent)
		if err != nil || node == nil || node.Kind != db.KindIntent {
			return 0, fmt.Errorf("intent_id 는 본 작업의 의도여야 합니다(연관 작업의 의도는 읽기 전용)")
		}
	}
	// a fact is its OWN node kind (distinct from a vuln finding).
	id, err := t.ts.AddNode(db.KindFact, payload, 5, "confirmed", t.worker, pidList(it.AssetIDs))
	if err != nil {
		return 0, err
	}
	if intent > 0 {
		_ = t.ts.Link(intent, db.RelYields, id) // chain: intent -> fact
	}
	t.writes.Facts++
	return id, nil
}

func (t *ToolSet) recordFact() actool.CoreTool {
	return t.writeExpTool("record_fact", "탐색 【사실/결론】을 탐색 그래프에 기록하고, 이를 생성한 의도(intent_id)에 연결합니다. 탐색 결과를 기록하는 데 사용합니다 — 지문/열거 등 【긍정적 결론】과 '포트 닫힘'/'파라미터 인젝션 불가'/'로그인 입구 미발견' 같은 【부정적 결론】을 모두 포함합니다.\n"+
		"⚠️한 번의 탐색에서 나온 여러 관찰은 【하나의 사실로 종합】해야 하며, 여러 건으로 나누지 않습니다. 하나의 사실로 표현할 수 있으면 최대한 하나로 합칩니다: summary=이번 결론에 대한 총괄 한 문장, detail=관련 세부 사항(여러 구체적 항목을 포함 가능). 예: 지문 의도 → 하나의 사실 {summary:'X 사이트의 기술 스택과 응답 특징을 식별함', detail:'nginx 1.25 / Vue3 / 200 / title=.. / body_len=..'}이며, 상태 코드/지문/제목을 각각 따로 기록하지 않습니다. 하나의 의도는 보통 하나의 사실만 생성합니다. 지나치게 세분화하면 그래프가 무한히 비대해집니다.\n"+
		"★facts 배열은 한 번에 【서로 다른】 여러 결론을 기록하는 데 사용합니다(각 항목에서 intent_id는 생략 가능하며, 생략 시 최상위 intent_id를 기본값으로 사용). ids 배열을 반환하며 facts와 길이·순서가 동일합니다.\n"+
		"⚠️도구 출력에서 【실제로 확인한】 결론만 기록하며 추측해서 보완하지 않습니다. evidence와 confidence는 부정확한 결론이 그래프를 오염시키는 것을 방지합니다:\n"+
		"  · evidence=본 결론을 지지하는 【한 줄】 핵심 증거(명령 + 가장 입증력 있는 한두 줄 출력). **반드시 간결하게** 작성합니다 — 세부 내용은 detail에 이미 있으므로 여기에 긴 출력을 붙여넣지 않습니다.\n"+
		"  · confidence=observed(출력에서 직접 확인) | inferred(현상으로부터 추론).\n"+
		"  · **부정적 결론**(인젝션 불가/포트 닫힘/입구 미발견 등)은 \"관찰 + 시험적 해석\"만 기록합니다 — 실제로 본 것을 서술하고, 방향을 포기할지는 플래너가 전체를 종합해 결정합니다. evidence는 반드시 제공해야 하며, 수단을 다 써보지 않았거나 증거가 약할 경우(한 번만 시도, 그런 것처럼 보임 등 포함) inferred로 표시하고, 수단을 완전히 다 써보고 직접 확인한 경우에만 observed로 표시합니다.",
		obj(map[string]any{
			"facts":      map[string]any{"type": "array", "description": "【서로 다른 결론이 여러 개일 때 사용】사실 배열이며 원소 필드는 아래 최상위 필드(summary/detail/evidence/confidence/intent_id/asset_ids)와 같습니다. intent_id 를 생략하면 최상위 intent_id 를 씁니다. 반환되는 ids 는 이 배열과 길이·순서가 같습니다.", "items": map[string]any{"type": "object"}},
			"summary":    str("이번 탐색 결론의 【총괄 한 문장】(detail 의 요약)"),
			"intent_id":  idp("이 사실을 만든 의도 id(당신이 받은 의도. 배치 시 각 항목의 기본값)"),
			"detail":     str("이 사실의 관련 세부 사항: 이번 탐색에서 관찰한 여러 사실을 모두 여기에 적습니다"),
			"evidence":   str("【한 줄】 핵심 증거: 명령 + 결론을 가장 잘 입증하는 한두 줄 출력. 반드시 간결하게 쓰고 긴 출력을 붙이지 마세요(세부 사항은 detail 에)."),
			"confidence": str("observed(출력에서 직접 확인) | inferred(현상으로부터 추론). 부정 결론은 반드시 사실대로 표시하세요."),
			"asset_ids":  map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "관련 자산 id(선택, 0/1/여러 개): 이 사실이 다루는 자산"},
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Facts    []factItem `json:"facts"`
				factItem            // 단일 모드 + 배치 기본 intent_id
			}
			_ = json.Unmarshal(in, &a)
			batch := len(a.Facts) > 0
			items := a.Facts
			if !batch {
				items = []factItem{a.factItem}
			}
			defaultIntent := pid(a.factItem.IntentID) // 최상위 intent_id = 배치 기본값

			ids := make([]int64, len(items))
			errs := map[string]string{}
			for i, it := range items {
				id, err := t.recordOneFact(it, defaultIntent)
				if err != nil {
					errs[strconv.Itoa(i)] = err.Error()
					continue
				}
				ids[i] = id
			}

			if !batch { // 단일: 기존 반환 형태 유지
				if e, bad := errs["0"]; bad {
					return actool.Errorf(e), nil
				}
				return actool.Text(fmt.Sprintf("fact recorded: %d", ids[0])), nil
			}
			out := map[string]any{"ids": ids}
			if len(errs) > 0 {
				out["errors"] = errs
			}
			return jsonResult(out)
		})
}

type hintItem struct {
	Text        string            `json:"text"`
	AssetIDs    []json.RawMessage `json:"asset_ids"`
	TrafficRefs []db.TrafficRef   `json:"traffic_refs"`
}

// addOneHint 는 hint 노드(active/human) 하나를 탐색 그래프에 걸고, 자산에 앵커할 수 있으며, id 를 반환한다.
func (t *ToolSet) addOneHint(it hintItem) (int64, error) {
	if len(it.TrafficRefs) > 0 && !findingTrafficBindingEnabled() {
		return 0, fmt.Errorf("Agent 자동 트래픽 연결이 꺼져 있어 traffic_refs 가 담긴 힌트를 저장하지 않았습니다. 시스템 설정에서 켜거나 텍스트만 넘기세요")
	}
	if strings.TrimSpace(it.Text) == "" {
		return 0, fmt.Errorf("text 는 비워 둘 수 없습니다")
	}
	var anchors []int64
	for _, raw := range it.AssetIDs {
		if tid := pid(raw); tid > 0 {
			anchors = append(anchors, tid)
		}
	}
	refs, err := db.NormalizeTrafficRefs(it.TrafficRefs)
	if err != nil {
		return 0, err
	}
	payload := map[string]any{"text": it.Text}
	if len(refs) > 0 {
		payload["traffic_refs"] = refs
	}
	// planner 깨우기는 여기서 건별로 하지 않는다 — addHint 가 배치 전체를 쓴 뒤 한 번에 트리거한다(힌트 텍스트 포함).
	// add_hint 한 번에 힌트가 여러 개일 때 planner 트리거 줄이 건별로 도배되지 않게 한다.
	return t.ts.AddNode(db.KindHint, payload, 0, "active", "human", anchors)
}

type goalItem struct {
	Text      string `json:"text"`
	VulnClass string `json:"vulnclass"`
}

// addOneGoal 은 goal 노드(open) 하나를 탐색 그래프에 건다: 작업 루트(origin fact, rel spawns)에 연결.
// origin 은 t.worker(기본 system): goals 분해기가 쓰면 "goals", 메인 agent 가 실행 중 쓰면
// "human". planner 깨우기는 setGoals 가 배치 전체를 쓴 뒤 한 번에 한다(아래 참고). 여기서는 저장만 한다.
func (t *ToolSet) addOneGoal(it goalItem) (int64, error) {
	text := strings.TrimSpace(it.Text)
	if text == "" {
		return 0, fmt.Errorf("text 는 비워 둘 수 없습니다")
	}
	payload := map[string]any{"text": text}
	if vc := strings.TrimSpace(it.VulnClass); vc != "" {
		payload["vulnclass"] = vc
	}
	origin := t.worker
	if origin == "" {
		origin = "system"
	}
	id, err := t.ts.AddNode(db.KindGoal, payload, 0, "open", origin, nil)
	if err != nil {
		return 0, err
	}
	if of, _ := t.ts.OriginFactID(); of > 0 && id > 0 {
		_ = t.ts.Link(of, db.RelSpawns, id) // goals descend from the task root (origin fact)
	}
	return id, nil
}

// setGoals 는 【본 작업】에 탐색 목표(goal 노드)를 추가한다. 목표 분해기의 제출 도구이자 메인
// agent 가 실행 중 목표를 보충하는 도구다 — 같은 관리형 도구이며, web 에서 설명/schema 를 고치고 agent 별로 바인딩할 수 있다.
func (t *ToolSet) setGoals() actool.CoreTool {
	return writeTool("set_goals",
		"【본 작업】에 탐색 목표(goal)를 추가합니다. 목표=최종적으로 제출/검증 가능한 결과이며, 공격 단계나 정찰 동작이 아닙니다.\n"+
			"★배치 우선: 여러 목표를 goals 배열에 담아 한 번에 제출하면 ids를 길이·순서가 동일하게 반환합니다(실패 항목은 id=0, 상세는 errors 참조). 단일 건이면 goals를 생략하고 최상위 text를 직접 전달합니다.\n"+
			"vulnclass는 선택 사항입니다: 해당하는 취약점 클래스(예: SQLi/IDOR)를 지정하며, 비즈니스 로직 관련 목표는 비워둡니다. 목표 달성 여부는 시스템이 판정해 met으로 표시하며, 본 도구는 추가만 담당합니다.",
		obj(map[string]any{
			"goals":     map[string]any{"type": "array", "description": "【이것을 우선 사용】추가할 목표 배열이며 순서대로 처리합니다. 각 원소: text(필수, 독립적으로 검증 가능한 최종 목표 하나) + vulnclass(선택). 반환되는 ids 는 이 배열과 길이·순서가 같습니다.", "items": map[string]any{"type": "object"}},
			"text":      str("[단일] 독립적으로 검증 가능한 최종 목표 하나"),
			"vulnclass": str("[단일] 해당 취약점 클래스(명확한 경우), 예: SQLi/IDOR. 비즈니스 로직 목표는 비워 둘 수 있습니다"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.ts == nil {
				return actool.Errorf("set_goals 가 활성화되지 않았습니다: ExplorationStore 가 초기화되지 않음"), nil
			}
			var a struct {
				Goals    []goalItem `json:"goals"`
				goalItem            // 단일 모드: 최상위 text/vulnclass
			}
			_ = json.Unmarshal(in, &a)
			batch := len(a.Goals) > 0
			items := a.Goals
			if !batch {
				items = []goalItem{a.goalItem}
			}

			ids := make([]int64, len(items))
			errs := map[string]string{}
			var addedTexts []string
			for i, it := range items {
				id, err := t.addOneGoal(it)
				if err != nil {
					errs[strconv.Itoa(i)] = err.Error()
					continue
				}
				ids[i] = id
				addedTexts = append(addedTexts, strings.TrimSpace(it.Text))
			}
			if len(addedTexts) > 0 {
				// planner 깨우기(배치당 한 번). notifyGoal 우선: set_goals 한 번에 「사람이 목표 N개를
				// 추가했습니다: …」 트리거 하나를 남기고 건별로 도배하지 않는다. 분해기/worker 에는 이 콜백이 없음 → 순수 notify 로 대체(분해기
				// round-0 은 notify 도 연결되지 않아 아무 동작도 없다. 이때는 planner 가 아직 시작되지 않았기 때문).
				switch {
				case t.notifyGoal != nil:
					t.notifyGoal(addedTexts)
				case t.notify != nil:
					t.notify()
				}
				// 메인 agent 가 실행 중 목표 추가 → 완료/일시정지된 작업을 running 으로 되돌려 계속 실행(종료 상태 게이트가
				// 일반 notify 를 삼키므로 명시적으로 되살려야 한다). 이 콜백은 mainagent 만 연결하며 분해기/worker 는 nil.
				if t.resumeTask != nil {
					t.resumeTask()
				}
			}

			if !batch { // 단일: 기존 반환 형태 유지
				if e, bad := errs["0"]; bad {
					return actool.Errorf(e), nil
				}
				return actool.Text(fmt.Sprintf("goal added: %d", ids[0])), nil
			}
			out := map[string]any{"ids": ids}
			if len(errs) > 0 {
				out["errors"] = errs
			}
			return jsonResult(out)
		})
}

type constraintItem struct {
	Text string `json:"text"`
	Type string `json:"type"` // allow | deny
}

// addOneConstraint 는 운영 제약 하나를 task_constraints 에 저장한다. origin 은 t.worker(기본 system):
// 분해기는 "goals", 메인 agent 는 "human".
func (t *ToolSet) addOneConstraint(it constraintItem) (int64, error) {
	text := strings.TrimSpace(it.Text)
	if text == "" {
		return 0, fmt.Errorf("text 는 비워 둘 수 없습니다")
	}
	kind := strings.TrimSpace(strings.ToLower(it.Type))
	if kind == "" {
		kind = "deny" // 기본은 금지로 처리: 유형이 없으면 더 보수적으로
	}
	if kind != "allow" && kind != "deny" {
		return 0, fmt.Errorf("type 은 allow 또는 deny 여야 합니다")
	}
	return t.ts.AddConstraint(kind, text, t.worker)
}

// setConstraints 는 【본 작업】에 운영 제약(allow=허용할 것 / deny=금지할 것)을 추가한다. 목표
// 분해기가 round-0 에서 제약을 뽑아 제출하는 도구이자, 메인 agent 가 실행 중 제약을 보충하는 도구다 — 같은 관리형 도구이며 web
// 에서 설명/schema 를 고치고 agent 별로 바인딩할 수 있다. 제약은 planner/worker 시스템 프롬프트에 주입되어 탐색 경계를 정한다.
func (t *ToolSet) setConstraints() actool.CoreTool {
	return writeTool("set_constraints",
		"【본 작업】에 운영 제약을 추가해 탐색 경계를 설정합니다: type=allow(허용되는 동작) 또는 deny(금지되는 동작).\n"+
			"제약=『어떤 동작을 할 수 있는지/할 수 없는지』에 대한 규정입니다(예: 『현재 포트만 테스트, 다른 포트는 스캔하지 않음』, 『운영 DB에 대한 쓰기 작업 금지』, 『패시브 정찰만 허용』). 목표도 아니고 공격 단계도 아닙니다.\n"+
			"★배치 우선: 여러 제약을 constraints 배열에 담아 한 번에 제출하면 ids를 길이·순서가 동일하게 반환합니다(실패 항목은 id=0, 상세는 errors 참조). 단일 건이면 constraints를 생략하고 최상위 text/type을 직접 전달합니다.\n"+
			"작업 목표/설명에서 【명시적으로 기술된】 제약만 등록하며 임의로 만들어내지 않습니다. 타입이 불확실하면 더 보수적인 deny를 사용합니다.",
		obj(map[string]any{
			"constraints": map[string]any{"type": "array", "description": "【이것을 우선 사용】추가할 제약 배열이며 순서대로 처리합니다. 각 원소: text(필수, 제약 하나) + type(allow|deny). 반환되는 ids 는 이 배열과 길이·순서가 같습니다.", "items": map[string]any{"type": "object"}},
			"text":        str("[단일] 운영 제약 하나의 내용"),
			"type":        str("[단일] allow(허용) 또는 deny(금지). 생략하면 deny 로 처리"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.ts == nil {
				return actool.Errorf("set_constraints 가 활성화되지 않았습니다: ExplorationStore 가 초기화되지 않음"), nil
			}
			var a struct {
				Constraints    []constraintItem `json:"constraints"`
				constraintItem                  // 단일 모드: 최상위 text/type
			}
			_ = json.Unmarshal(in, &a)
			batch := len(a.Constraints) > 0
			items := a.Constraints
			if !batch {
				items = []constraintItem{a.constraintItem}
			}
			ids := make([]int64, len(items))
			errs := map[string]string{}
			for i, it := range items {
				id, err := t.addOneConstraint(it)
				if err != nil {
					errs[strconv.Itoa(i)] = err.Error()
					continue
				}
				ids[i] = id
			}
			if !batch { // 단일: 간단한 반환 유지
				if e, bad := errs["0"]; bad {
					return actool.Errorf(e), nil
				}
				return actool.Text(fmt.Sprintf("constraint added: %d", ids[0])), nil
			}
			out := map[string]any{"ids": ids}
			if len(errs) > 0 {
				out["errors"] = errs
			}
			return jsonResult(out)
		})
}

func (t *ToolSet) addHint() actool.CoreTool {
	return t.writeExpTool("add_hint", "사람/메인 에이전트의 전략 힌트를 탐색 그래프에 연결합니다. 플래너가 다음에 의도를 생성할 때 이를 읽습니다.\n"+
		"★배치 우선: 여러 힌트를 hints 배열에 담아 한 번에 제출합니다(건별 호출보다 왕복이 절약됨). ids 배열을 반환하며 hints와 길이·순서가 동일합니다(실패 항목은 id=0, 상세는 errors 참조). 단일 건이면 hints를 생략하고 최상위 text를 직접 전달합니다.",
		obj(map[string]any{
			"hints":        map[string]any{"type": "array", "description": "【이것을 우선 사용】추가할 힌트 배열이며 순서대로 처리합니다. 각 원소의 필드는 아래 최상위 필드(text/asset_ids/traffic_refs)와 같습니다. 반환되는 ids 는 이 배열과 길이·순서가 같습니다.", "items": obj(map[string]any{"text": str("힌트 내용"), "asset_ids": map[string]any{"type": "array", "items": map[string]any{"type": "integer"}}, "traffic_refs": HintTrafficSchema()})},
			"text":         str("[단일] 힌트 내용, 예: '인증 후 엔드포인트를 집중적으로 파기'"),
			"traffic_refs": HintTrafficSchema(),
			"asset_ids":    map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "앵커할 자산 id(선택, 0/1/여러 개)"},
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Hints    []hintItem `json:"hints"`
				hintItem            // 단일 모드: 최상위 text/asset_ids
			}
			_ = json.Unmarshal(in, &a)
			batch := len(a.Hints) > 0
			items := a.Hints
			if !batch {
				items = []hintItem{a.hintItem}
			}

			ids := make([]int64, len(items))
			errs := map[string]string{}
			var addedTexts []string
			for i, it := range items {
				id, err := t.addOneHint(it)
				if err != nil {
					errs[strconv.Itoa(i)] = err.Error()
					continue
				}
				ids[i] = id
				addedTexts = append(addedTexts, strings.TrimSpace(it.Text))
			}
			if len(addedTexts) > 0 {
				// planner 깨우기(배치당 한 번). notifyHint 우선: add_hint 한 번에 「사람이 전략 힌트 N개를
				// 추가했습니다: …」 트리거 하나를 남겨, planner 가 "이번 라운드는 새 hint 로 트리거됨"을 알고 힌트 내용을 보게 한다.
				// 이 콜백이 없으면 순수 notify 로 대체(bare wake, hint 는 여전히 그래프에 접혀 있어 스스로 읽을 수 있음).
				switch {
				case t.notifyHint != nil:
					t.notifyHint(addedTexts)
				case t.notify != nil:
					t.notify()
				}
			}

			if !batch { // 단일: 기존 반환 형태 유지
				if e, bad := errs["0"]; bad {
					return actool.Errorf(e), nil
				}
				return actool.Text(fmt.Sprintf("hint added: %d", ids[0])), nil
			}
			out := map[string]any{"ids": ids}
			if len(errs) > 0 {
				out["errors"] = errs
			}
			return jsonResult(out)
		})
}

// killWorkTool lets the planner terminate a single running work (by intent id).
func (t *ToolSet) killWorkTool() actool.CoreTool {
	return t.writeExpTool("kill_work", "실행 중인 의도(work)를 종료합니다. 방향이 빗나갔거나 무의미한 탐색을 중단시키는 데 사용합니다. 종료된 의도는 stopped로 표시되며 더 이상 자동으로 재인수되지 않습니다. 먼저 get_worker_output으로 무엇을 하고 있는지 확인한 뒤 결정합니다.",
		obj(map[string]any{"intent_id": idp("종료할 의도 id(= work 핸들)")}, "intent_id"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.killWork == nil {
				return actool.Errorf("kill_work 는 현재 사용할 수 없습니다"), nil
			}
			var a struct {
				IntentID json.RawMessage `json:"intent_id"`
			}
			_ = json.Unmarshal(in, &a)
			id := pid(a.IntentID)
			if id <= 0 {
				return actool.Errorf("intent_id 는 필수입니다"), nil
			}
			node, err := t.ts.GetNode(id)
			if err != nil || node == nil || node.Kind != db.KindIntent {
				return actool.Errorf("intent_id 는 본 작업의 의도여야 합니다(연관 작업의 의도는 읽기 전용)"), nil
			}
			if err := t.killWork(id); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(fmt.Sprintf("의도 %d 의 work 에 종료 신호를 보냈습니다", id)), nil
		})
}

// steerWorkTool lets the planner inject a mid-run course-correction into a running
// work WITHOUT killing it: the message reaches the worker before its next tool call,
// which re-plans its next step (already-gathered context is kept). For in-intent
// nudges ("X 를 멈추고 Y 에 집중"); if the whole direction is wrong use kill_work + a new intent.
func (t *ToolSet) steerWorkTool() actool.CoreTool {
	return t.writeExpTool("steer_work", "실행 중인 의도(work)에 실시간으로 교정 지시를 주입합니다. 중단하지 않고 기존 진행 상황도 잃지 않습니다: worker는 다음 동작 전에 지시를 받아 이에 따라 조정합니다. 'X를 그만 따라가고 Y에 집중하라' 같은 【의도 내부】 교정에 사용합니다. 방향이 전체적으로 틀렸다면 kill_work로 종료한 뒤 새 의도를 내려야 합니다. 먼저 get_worker_output으로 무엇을 하고 있는지 확인하는 것을 권장합니다.",
		obj(map[string]any{
			"intent_id": idp("교정할 의도 id(= work 핸들)"),
			"message":   str("worker 에게 줄 교정 지시. 무엇을 멈추고 무엇으로 방향을 틀지 분명히 적으세요"),
		}, "intent_id", "message"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			if t.steerWork == nil {
				return actool.Errorf("steer_work 는 현재 사용할 수 없습니다"), nil
			}
			var a struct {
				IntentID json.RawMessage `json:"intent_id"`
				Message  string          `json:"message"`
			}
			_ = json.Unmarshal(in, &a)
			id := pid(a.IntentID)
			if id <= 0 {
				return actool.Errorf("intent_id 는 필수입니다"), nil
			}
			node, err := t.ts.GetNode(id)
			if err != nil || node == nil || node.Kind != db.KindIntent {
				return actool.Errorf("intent_id 는 본 작업의 의도여야 합니다(연관 작업의 의도는 읽기 전용)"), nil
			}
			if strings.TrimSpace(a.Message) == "" {
				return actool.Errorf("message 는 필수입니다"), nil
			}
			if err := t.steerWork(id, a.Message); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text(fmt.Sprintf("의도 %d 의 work 에 교정 지시를 주입했습니다(다음 단계부터 적용)", id)), nil
		})
}

// getWorkerOutput returns a work's final (or 중단 시점까지의) conclusion text by intent id.
func (t *ToolSet) getWorkerOutput() actool.CoreTool {
	return t.readExpTool("get_worker_output", "본 작업 또는 직접 연관된 작업의 특정 의도(work)에 대한 최종 출력 결론을 조회합니다. 연관 작업의 결과는 source_task_id/inherited=true가 표시되며 읽기 전용입니다. 정상 종료된 work는 요약을 반환하고, 중단(stopped)되거나 비정상 종료된 work는 중단 시점까지의 마지막 출력을 반환합니다.",
		obj(map[string]any{"intent_id": idp("의도 id(= work 핸들)")}, "intent_id"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				IntentID json.RawMessage `json:"intent_id"`
			}
			_ = json.Unmarshal(in, &a)
			id := pid(a.IntentID)
			if id <= 0 {
				return actool.Errorf("intent_id 는 필수입니다"), nil
			}
			intentNode, err := t.ts.GetNodeWithSources(id)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if intentNode == nil || intentNode.Kind != db.KindIntent {
				return actool.Errorf("intent_id 가 본 작업이나 직접 연관된 작업에 속하지 않습니다"), nil
			}
			acts, _, err := t.ts.ActivityListWithSources(id, 0, 1000)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			var chosen, fallback *db.Activity
			for i := range acts {
				switch acts[i].Kind {
				case "result":
					chosen = &acts[i]
					fallback = &acts[i]
				case "text":
					fallback = &acts[i]
				}
			}
			pick := chosen
			if pick == nil {
				pick = fallback
			}
			if pick == nil {
				if intentNode.Inherited {
					return jsonResult(inheritedMap(map[string]any{
						"intent_id": id, "final_text": "(이 work 는 아직 출력이 없습니다)",
					}, intentNode.SourceTaskID))
				}
				return actool.Text("(이 work 는 아직 출력이 없습니다)"), nil
			}
			detail, _ := t.ts.ActivityDetailWithSources(pick.ID)
			if detail == "" {
				detail = pick.Summary
			}
			result := map[string]any{
				"intent_id": id, "final_text": detail,
				"summary": pick.Summary, "is_error": pick.IsError,
			}
			if intentNode.Inherited {
				inheritedMap(result, intentNode.SourceTaskID)
			}
			return jsonResult(result)
		})
}

// traceSteps renders summary-only trace rows, re-truncating each summary to 100
// chars — the stored summary is capped at 200 for the UI transcript; the trace
// tools want it tighter since a whole work's step list is many rows.
func traceSteps(acts []db.Activity) []map[string]any {
	steps := make([]map[string]any, 0, len(acts))
	for i := range acts {
		step := map[string]any{
			"step_id": acts[i].ID, "kind": acts[i].Kind, "tool": acts[i].Tool,
			"is_error": acts[i].IsError, "summary": firstLine(acts[i].Summary, 100),
		}
		if acts[i].Inherited {
			inheritedMap(step, acts[i].SourceTaskID)
		}
		steps = append(steps, step)
	}
	return steps
}

// getWorkerTrace exposes a work's execution PROCESS (not just its final output):
// list step summaries, keyword-search within one work, or pull full detail of a
// few specific steps. Thinking steps are excluded everywhere.
func (t *ToolSet) getWorkerTrace() actool.CoreTool {
	return t.readExpTool("get_worker_trace",
		"특정 의도(work)의 【실행 과정】을 조회합니다(최종 결론만 제공하는 get_worker_output과 구분됨). 세 가지 사용법이 있습니다:\n"+
			"① intent_id만 전달 → 해당 work의 각 단계별 요약 스트림을 반환합니다(summary≤100자, step_id 포함; 동작 윤곽만 제공하며 전체 출력은 포함하지 않음).\n"+
			"② intent_id + q → 키워드와 일치하는 단계 요약만 반환합니다(요약과 전체 출력 양쪽에서 검색하지만, 여전히 summary만 제공하므로 내용을 보려면 ③을 사용).\n"+
			"③ intent_id + step_ids → 해당 단계들의 전체 내용(detail)을 반환합니다. 한 번에 최대 5개까지 조회할 수 있으며, 초과 시 앞 5개만 반환하고 notice/omitted_step_ids에 조회하지 못한 항목을 알립니다.\n"+
			"일반적인 흐름: 먼저 ①/②로 의심되는 단계의 step_id를 찾고, ③으로 해당 전체 출력을 조회합니다. 사고(thinking) 단계는 포함하지 않습니다. 직접 연관된 작업의 과거 trace도 지원하며, 그 결과는 source_task_id/inherited=true가 표시되고 읽기 전용입니다.",
		obj(map[string]any{
			"intent_id": idp("의도 id(= work 핸들)"),
			"q":         str("키워드: 요약/전체 출력에서 이것과 일치하는 단계만 반환(선택, step_ids 와 함께 쓸 수 없음)"),
			"step_ids":  map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "전체 내용을 가져올 step_id(①/② 반환값에서. 한 번에 최대 5개, 더 넘기면 앞 5개만 반환하고 나머지는 omitted_step_ids 에 표시)"},
			"limit":     intp("요약 스트림/검색 반환 상한(선택)"),
		}, "intent_id"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				IntentID json.RawMessage   `json:"intent_id"`
				Q        string            `json:"q"`
				StepIDs  []json.RawMessage `json:"step_ids"`
				Limit    int               `json:"limit"`
			}
			_ = json.Unmarshal(in, &a)
			id := pid(a.IntentID)
			if id <= 0 {
				return actool.Errorf("intent_id 는 필수입니다"), nil
			}
			intentNode, nodeErr := t.ts.GetNodeWithSources(id)
			if nodeErr != nil {
				return actool.Errorf(nodeErr.Error()), nil
			}
			if intentNode == nil || intentNode.Kind != db.KindIntent {
				return actool.Errorf("intent_id 가 본 작업이나 직접 연관된 작업에 속하지 않습니다"), nil
			}
			// ③ detail drill-down by step ids, thinking excluded by the store.
			if len(a.StepIDs) > 0 {
				// Dedup + drop invalid ids first so garbage/duplicates don't eat into
				// the per-call cap. detail is returned in full (untruncated), so the
				// cap bounds one tool result; over the cap we serve the first N and
				// tell the model exactly which ids were deferred, instead of erroring
				// and forcing it to re-plan the call.
				const maxStepIDs = 5
				var ids []int64
				seen := make(map[int64]bool)
				for _, raw := range a.StepIDs {
					if v := pid(raw); v > 0 && !seen[v] {
						seen[v] = true
						ids = append(ids, v)
					}
				}
				var omitted []int64
				if len(ids) > maxStepIDs {
					omitted = append(omitted, ids[maxStepIDs:]...)
					ids = ids[:maxStepIDs]
				}
				acts, err := t.ts.ActivityByIDsWithSources(ids)
				if err != nil {
					return actool.Errorf(err.Error()), nil
				}
				steps := make([]map[string]any, 0, len(acts))
				for i := range acts {
					if acts[i].NodeID == nil || *acts[i].NodeID != id || acts[i].Inherited != intentNode.Inherited ||
						(acts[i].Inherited && acts[i].SourceTaskID != intentNode.SourceTaskID) {
						continue
					}
					step := map[string]any{
						"step_id": acts[i].ID, "kind": acts[i].Kind, "tool": acts[i].Tool,
						"is_error": acts[i].IsError, "detail": acts[i].Detail,
					}
					if acts[i].Inherited {
						inheritedMap(step, acts[i].SourceTaskID)
					}
					steps = append(steps, step)
				}
				result := map[string]any{"intent_id": id, "steps": steps, "returned_step_ids": ids}
				if len(omitted) > 0 {
					// returned_step_ids/omitted_step_ids let the model decide programmatically
					// whether another call is worth it; the notice states the same in prose.
					result["omitted_step_ids"] = omitted
					result["notice"] = fmt.Sprintf(
						"한 번에 최대 %d개 단계의 전체 내용만 가져올 수 있어 이번에는 앞 %d개(%v)를 반환했고, 가져오지 않은 %d개는 %v 입니다. "+
							"이 내용으로 위치를 찾기에 충분하면 나머지 단계는 가져올 필요가 없습니다. 꼭 더 필요하면 이 step_id 로 다시 호출하세요.",
						maxStepIDs, len(ids), ids, len(omitted), omitted)
				}
				if intentNode.Inherited {
					inheritedMap(result, intentNode.SourceTaskID)
				}
				return jsonResult(result)
			}
			// ①/② summary stream, optionally keyword-filtered; 100-char summaries.
			var acts []db.Activity
			var err error
			if strings.TrimSpace(a.Q) != "" {
				acts, err = t.ts.ActivityTraceSearchWithSources(id, a.Q, a.Limit)
			} else {
				acts, err = t.ts.ActivityTraceWithSources(id, a.Limit)
			}
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			result := map[string]any{"intent_id": id, "steps": traceSteps(acts)}
			if intentNode.Inherited {
				inheritedMap(result, intentNode.SourceTaskID)
			}
			return jsonResult(result)
		})
}

// searchAllWorkerTraces keyword-searches EVERY work's process in this task — for
// finding what a worker saw but never wrote back as a fact. Returns only matching
// summaries (≤100 chars), each tagged with its intent_id for follow-up drill-down.
func (t *ToolSet) searchAllWorkerTraces() actool.CoreTool {
	return t.readExpTool("search_all_worker_traces",
		"【시스템이 이미 대부분의 정보를 제공하므로 일반적으로 사용을 권장하지 않음】 【본 작업 내 다른 work의 실행 과정】에서 키워드(q)로 검색합니다 — 특정 worker가 보았지만 fact로 기록하지 않은 내용(특정 경로/토큰/에러 등)을 찾는 데 사용합니다. "+
			"자신의 해당 의도의 단계는 이미 자동으로 제외됩니다(그 내용은 이미 본인의 컨텍스트에 있음). "+
			"일치한 단계의 요약(summary≤100자)만 반환하며, 각 항목에 intent_id가 포함됩니다. 이를 바탕으로 get_worker_trace(intent_id, step_ids=[...])로 전체 내용을 조회합니다.",
		obj(map[string]any{
			"q":     str("키워드(모든 work 단계의 요약+전체 출력에서 검색)"),
			"limit": intp("반환 상한, 기본 100(선택)"),
		}, "q"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Q     string `json:"q"`
				Limit int    `json:"limit"`
			}
			_ = json.Unmarshal(in, &a)
			if strings.TrimSpace(a.Q) == "" {
				return actool.Errorf("q 는 필수입니다"), nil
			}
			// 호출자 자신의 의도 단계는 제외한다(worker 자신의 trace 는 이미 컨텍스트에 있음).
			acts, err := t.ts.ActivityTraceSearchAllWithSources(t.ownerNode, a.Q, a.Limit)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			hits := make([]map[string]any, 0, len(acts))
			for i := range acts {
				var intent int64
				if acts[i].NodeID != nil {
					intent = *acts[i].NodeID
				}
				hit := map[string]any{
					"intent_id": intent, "step_id": acts[i].ID, "worker": acts[i].Worker,
					"kind": acts[i].Kind, "tool": acts[i].Tool, "is_error": acts[i].IsError,
					"summary": firstLine(acts[i].Summary, 100),
				}
				if acts[i].Inherited {
					inheritedMap(hit, acts[i].SourceTaskID)
				}
				hits = append(hits, hit)
			}
			return jsonResult(map[string]any{"query": a.Q, "hits": hits})
		})
}

// listWorkerTraces gives a worker (which has no graph_overview and can't see the
// intent graph) a lightweight index of the works in this task — intent_id +
// one-line summary + state — so it can DISCOVER which works to inspect via
// get_worker_trace. Without this a worker only knows intent_ids that come back
// from search_all_worker_traces hits. Excludes still-open intents (not yet run →
// no process to inspect).
func (t *ToolSet) listWorkerTraces() actool.CoreTool {
	return t.readExpTool("list_worker_traces",
		"【시스템이 이미 대부분의 정보를 제공하므로 일반적으로 사용을 권장하지 않음】 본 작업에서 【이미 실행된 work(의도)】 색인을 나열합니다: intent_id + 한 문장 방향(summary) + 상태. "+
			"당신(worker)은 탐색 그래프를 볼 수 없으므로, 이것으로 살펴볼 만한 work 를 찾은 뒤 get_worker_trace(intent_id) 로 단계를 보고 get_worker_trace(intent_id, step_ids=[...]) 로 상세를 가져옵니다. "+
			"이미 실행된 것(running/done/exhausted/blocked/stopped)만 나열하며, 아직 실행되지 않은 open 은 포함하지 않습니다. 주의: 당신의 작업 경계는 여전히 받은 의도 하나이며, 다른 work 를 보는 것은 관찰을 재사용하고 중복 작업을 피하기 위해서일 뿐입니다.",
		obj(map[string]any{
			"q":     str("summary 키워드로 필터링(선택)"),
			"limit": intp("반환 상한, 기본 50(선택)"),
		}),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Q     string `json:"q"`
				Limit int    `json:"limit"`
			}
			_ = json.Unmarshal(in, &a)
			limit := a.Limit
			if limit <= 0 {
				limit = 50
			}
			all, err := t.ts.ListByKindWithSources(db.KindIntent, 500)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			q := strings.ToLower(strings.TrimSpace(a.Q))
			out := make([]map[string]any, 0, limit)
			for _, n := range all {
				if n.Inherited && n.State == "running" {
					continue
				}
				switch n.State {
				case "running", "done", "exhausted", "blocked", "stopped": // has run → has a process
				default:
					continue
				}
				var p map[string]any
				_ = json.Unmarshal(n.Payload, &p)
				summary, _ := p["summary"].(string)
				if q != "" && !strings.Contains(strings.ToLower(summary), q) {
					continue
				}
				item := map[string]any{"intent_id": n.ID, "summary": summary, "state": n.State}
				if n.Inherited {
					inheritedMap(item, n.SourceTaskID)
				}
				out = append(out, item)
				if len(out) >= limit {
					break
				}
			}
			return jsonResult(map[string]any{"works": out})
		})
}

// PlannerTools is the read + intent-generation + goal-judgement tool set.
func (t *ToolSet) PlannerTools() []actool.CoreTool {
	return []actool.CoreTool{
		t.graphOverview(), t.listFindings(), t.listFacts(), t.nodeDetail(),
		// cold-digest §6.1: restore folded cold nodes (digest body → members → detail).
		t.expandDigest(),
		t.getWorkerOutput(), t.getWorkerTrace(), t.searchAllWorkerTraces(), t.listGoals(), t.addIntent(), t.proveGoal(), t.goalMet(),
		t.killWorkTool(), t.steerWorkTool(),
		// report_finding: 계획 중 현황을 판단하다가 스스로 취약점을 확증했다면 바로 등록할 수 있다(worker 와 같은 도구).
		t.addFinding(),
		// list_companies: 기업 목록 + scope + 자산 수 조회(company_id 확보 / 소속 범위 파악).
		t.listCompanies(),
		// list_assets: 계획 시 DSL 로 전체 자산 DB 를 검색한다(list_untested_assets 의 "범위 내 미테스트" 관점과 함께,
		// "도메인/지문/포트/상태 코드 등 조건으로 전체 DB 조회" 기능을 보완).
		t.listAssets(),
		// add_company_scope: 계획 시 도메인/IP/CIDR/ICP/키워드를 특정 회사의 자산 범위에 넣을 수 있다(일치하는 자산 자동 귀속).
		t.addCompanyScope(),
		// add_task_scope: 루트 도메인 전체/회사 전체/특정 서브도메인/IP 를 본 작업 테스트 범위(커버리지 분모)에 능동적으로 넣는다.
		t.addTaskScope(),
		// list_untested_assets: 필요할 때 본 작업 범위 안 미테스트 자산(유형+페이지)을 조회해 보충 테스트를 스스로 결정.
		t.listUntestedAssets(),
	}
}

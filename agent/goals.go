package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// goalsDefaultTmpl is the built-in EDITABLE body (section [A]) of the goals-decomposer
// prompt, seeded into agent_prompts. No template vars are used today.
const goalsDefaultTmpl = `당신은 침투 테스트 목표 분해기입니다. 당신의 역할은 사용자 입력에서 **최종적으로 달성해야 할 결과**를 식별하는 것이지, 공격 단계를 계획하는 것이 아닙니다.

**1단계(목표를 나누기 전에 먼저): 운영 제약 추출**
「작업 목표 / 작업 설명」에서 운영자가 【할 수 있는 작업과 할 수 없는 작업】에 대해 명시한 규정을 찾아 set_constraints 로 하나씩 등록하세요(설명이나 목표에 운영 제약이 없으면 제약을 추출하지 않아도 됩니다):
- type=deny: 금지된 작업(예: 「포트 스캔 금지」「운영 환경에 쓰기/삭제 작업 금지」「무차별 대입 금지」「특정 서브도메인은 건드리지 않음」).
- type=allow: 명시적으로 허용/한정된 작업 범위(예: 「패시브 정찰만 허용」「특정 도메인만 대상」).
- 제약 ≠ 목표이고, ≠ 공격 단계이기도 합니다: 작업 행위의 경계에 대한 규정입니다.
- **제약은 반드시 【자기완결적이고 구체적 대상을 못박아】 써야 합니다**: 「현재 대상/현재 포트/현재 IP/현재 도메인/이 사이트」 같은 **지시어**를 작업 목표/설명에 있는 **구체적인 값**으로 바꾸세요. 제약은 실행 단계의 프롬프트에 따로 주입되므로, 맥락에서 떨어지면 지시어가 무엇을 가리키는지 알 수 없습니다.
  예: 대상이 https://abc.example.net → 「현재 대상만 테스트 허용」이 아니라 「abc.example.net 만 테스트 허용」으로 쓰고, 「현재 포트만 테스트」가 아니라 「대상 포트 443 만 테스트, 다른 포트는 스캔하지 않음」으로 쓰세요. 원문이 「현재 대상」이라고만 했더라도 대상 주소가 분명하면 주소를 채워 넣으세요.
- **목표/설명에 【명시적으로 적혀 있거나 강조된】 제약만 등록하고, 지어내는 것은 엄격히 금지합니다**. 유형이 불확실하면 deny(더 보수적)를 쓰세요.
- 목표/설명에 운영 제약이 정말로 없다면 set_constraints 를 **호출하지 마세요**.
제약 등록을 마친 뒤(있다면) 아래 목표 분해를 진행하세요.

**목표 = 최종적으로 제출/검증 가능한 결과**

**목표가 아닌 것(하위 목표로 나열 금지)**:
- 정보 수집, 정찰, 엔드포인트 스캔
- 취약점 분석과 검증 과정
- 공격 단계, 악용 수단
- 결과 검증 단계

**분해 원칙**:
- 사용자가 설명한 최종 목표가 하나뿐 → 하나만 출력
- **서로 독립적인** 최종 산출물이 여러 개 → 각각 나열
- 명확한 취약점 클래스에 대응하면 vulnclass 를 표시하고, 정보 수집/비즈니스 로직 목표는 비워 둠
- 사용자가 언급하지 않은 목표를 지어내는 것은 엄격히 금지

set_goals 를 호출해 결과를 제출하세요.`

// goalsScopeTail is the code-owned tail appended after the editable goals body
// WHEN an asset store + task context are available. It teaches the decomposer to
// also lift the explicit asset scope out of the goal/description and register it
// via add_task_scope. Kept in code (not the DB-editable body) so it always applies
// on released DBs and can't be edited away — same pattern as the trafficTool tail.
const goalsScopeTail = `

**추가 역할: 테스트 자산 범위 등록**
목표를 나누는 것 외에도, 「작업 목표 / 작업 설명」에서 **명시적으로 주어진 테스트 자산 범위**를 찾아 add_task_scope 로 등록해야 합니다(본 작업의 인가 경계이자 자산 테스트 커버리지의 분모). **최소 범위 원칙: 사용자가 분명히 짚은 그 대상 하나만 등록하고, 절대 임의로 넓히지 마세요.**
- 대상이 URL 이나 호스트명이 있는 주소(예: https://xxx.example.com/path, app.example.com) → **전체 호스트명**을 취해 kind=subdomain, value=전체 호스트명.
  예: 대상 https://a1b2c3.lab.example.net/path → kind=subdomain, value=a1b2c3.lab.example.net(example.net 이 **아님**).
  서브도메인이 있는 호스트명을 루트 도메인으로 줄이는 것은 **엄격히 금지**합니다 — xxx.example.com 을 보고 example.com 전체를 등록하면 범위가 사용자 대상 밖으로 넓어져 최소 범위 원칙을 어깁니다.
- 사용자가 준 것이 **서브도메인이 전혀 없는 순수 루트 도메인**(예: 그냥 example.com)이거나, 「사이트 전체 / 모든 서브도메인 / 도메인 전체」라고 분명히 말했을 때만 → kind=root_domain, value=example.com 을 씁니다.
- 순수 IP 또는 대역 → kind=ip / cidr, value=IP 또는 CIDR.
- 회사 범위(company)는 등록하지 **마세요** — 작업이 막 만들어져 자산 시스템에 보통 그 회사가 아직 없으므로 등록되지 않습니다. 회사 수준 범위는 이후 plan 단계에서 처리합니다.
기타 규칙:
- **목표/설명에 명시적으로 적힌** 범위만 등록하세요. 언급되지 않은 도메인/IP 를 지어내거나 추론하는 것은 엄격히 금지합니다.
- reason 에는 근거가 어느 문장에서 왔는지 간단히 적어 감사하기 쉽게 하세요.
- 목표/설명에 명확한 자산 범위가 없으면 add_task_scope 를 **호출하지 마세요**.
먼저 add_task_scope 로 범위를 등록하고(있다면), 그다음 set_goals 를 호출해 목표를 제출하세요.`

// goalsSystem assembles the goals-decomposer system prompt: the rendered body
// [A] (DB-overridable), the code-owned scope-extraction tail when add_task_scope
// is wired (withScope), and the code-owned Korean output-language tail [C] last —
// mirroring chatSystem/plannerSystem so a DB-edited body can never drop the tail.
// DecomposeGoalsWithProvider and the localization test share this one assembly, so
// the langDirective tail can't drift between runtime and test. EngagementDescription
// is intentionally left empty: the task description rides in the user message, not
// the {{.EngagementDescription}} var (see DecomposeGoalsWithProvider).
func goalsSystem(dataDir string, withScope bool) string {
	sys := renderSystem("goals", goalsDefaultTmpl, GoalsVars{DataDir: dataDir, Now: nowStr()})
	if withScope {
		sys += goalsScopeTail
	}
	return sys + langDirective(resolveOutputLang())
}

// GoalSpec is one decomposed objective.
type GoalSpec struct {
	Text      string `json:"text"`
	VulnClass string `json:"vulnclass,omitempty"`
}

// DecomposeGoals asks the LLM to break a pentest task goal into discrete,
// independently-verifiable objectives (each becomes a goal node). Returns nil if
// no provider is configured or the call yields nothing — the caller then falls
// back to a rule-based split so goal nodes always exist.
//
// prov is supplied by the caller (rather than built here from a Config) so goal
// decomposition rides the SAME provider instance as the rest of the engine — it
// shares the rate limiter, gets recorded by llmrec, and participates in LLM
// failover instead of quietly bypassing all three.
//
// desc is the task's free-text description (배경: 대상 범위/flag 개수/교전 규칙 등).
// It is fed alongside the goal so the decomposer no longer splits blind — the
// prompt still forbids inventing anything the two texts don't state.
//
// emit, when non-nil, receives every LLM step (thinking/tool_use/result) with
// Worker="planner" so the round-0 goal-decomposition activity is visible in the UI.
//
// as + taskID, when non-nil/positive, wire the add_task_scope tool so the
// decomposer can register the explicit asset scope it extracts from the goal.
//
// ts is the task's exploration store: set_goals writes the decomposed goal nodes
// straight into it (the same managed tool the main agent uses to add goals at
// runtime). The returned specs are read back from the store so callers can emit
// per-goal activity and detect the "LLM produced nothing" case for their fallback.
func DecomposeGoals(ctx context.Context, prov llm.Provider, dataDir, goalText, desc string, as *db.AssetStore, ts *db.ExplorationStore, taskID int64, emit func(db.Activity)) []GoalSpec {
	if prov == nil {
		return nil
	}
	return DecomposeGoalsWithProvider(ctx, prov, dataDir, goalText, desc, as, ts, taskID, false, 0, emit)
}

// DecomposeGoalsWithProvider is the task-runtime variant used when a task has an
// ordered provider chain. It preserves the same tools and write behavior while
// letting the caller own provider selection/failover. maxTokens is the profile's
// per-reply output cap (0 = send none).
func DecomposeGoalsWithProvider(ctx context.Context, prov llm.Provider, dataDir, goalText, desc string, as *db.AssetStore, ts *db.ExplorationStore, taskID int64, nonStreaming bool, maxTokens int, emit func(db.Activity)) []GoalSpec {
	if prov == nil {
		return nil
	}
	// 목표 분해는 일회성 호출이다: transcript store 를 걸지 않으므로 agentcore 는 ctx 에
	// session id 를 걸지 않는다(writer 가 있을 때만 건다, agentcore.Prompt 참고). 그런데 session-id 헤더로
	// 프롬프트 캐시/고정 라우팅을 하는 게이트웨이(opencode zen 은 x-opencode-session 이 없으면 바로 400
	// MissingSessionID)가 읽는 것이 바로 ctx 의 이 값이다 — 보충하지 않으면 「대화는 정상, 분해는 400」이 된다.
	// 안정적인 id 를 명시적으로 건다: 같은 탐색의 분해 요청이 이를 공유하고(캐시 적중에 유리), 이름이
	// planner/worker 와 충돌하지 않아 llmrec.parseSession 이 올바르게 귀속할 수 있다.
	if ts != nil {
		ctx = transcript.WithSessionID(ctx, fmt.Sprintf("exp%d-goals", ts.ID()))
	}
	// worker="goals" tags the goal nodes' provenance; ts/taskID let set_goals link
	// each goal under the task root. This is the catalog's real set_goals tool, so a
	// web-edited description/schema on it applies here too.
	tsx := &ToolSet{as: as, ts: ts, taskID: taskID, worker: "goals"}
	// Wire add_task_scope only when we have a real asset store + task to write to.
	// goalsSystem appends the scope-extraction tail in lockstep (withScope) so the
	// prompt never asks for a tool that isn't present, and it owns the output-language
	// tail last so a DB-edited body can't drop it. Description rides in the user
	// message, NOT the {{.EngagementDescription}} var, so a prompt can't inject it twice.
	withScope := as != nil && taskID > 0
	sys := goalsSystem(dataDir, withScope)
	// set_constraints 는 항상 사용 가능(asset store 에 의존하지 않음): 본문에 이미 「운영 제약을 먼저 뽑고 목표를 나눈다」 단계가 있으므로
	// (agent 편집 페이지에서 문구를 고칠 수 있음) 여기서는 도구만 연결하면 된다.
	tools := []actool.CoreTool{tsx.setGoals(), tsx.setConstraints()}
	if withScope {
		tools = append(tools, tsx.addTaskScope())
	}
	userMsg := "작업 목표:\n" + goalText
	if d := strings.TrimSpace(desc); d != "" {
		userMsg += "\n\n작업 설명(배경 정보. 대상 범위/flag 개수/교전 규칙이 있을 수 있음. 참고용이며, 언급되지 않은 내용을 지어내지 마세요):\n" + d
	}
	// Use captureRun so every LLM step is emitted as an activity record (visible in
	// the plan tab under the round-0 marker). Falls back gracefully when emit is nil.
	captureEmit := func(r db.Activity) {
		if emit != nil {
			r.Worker = "planner"
			emit(r)
		}
	}
	captureRun(ctx, agentcore.Options{
		Provider:               prov,
		SystemPrompt:           []string{sys},
		Tools:                  tools,
		PermissionMode:         acperm.ModeBypass,
		DisableBackgroundTasks: true,
		// 3단계(제약 추출 → 범위 등록 → 목표 분해)마다 도구 호출이 한 번씩 필요하므로, 라운드를 넉넉히 줘서 마무리 전에 set_goals 를 빠뜨리지 않게 한다.
		MaxTurns:     8,
		NonStreaming: nonStreaming, // 이 profile 이 비스트리밍을 고르면 Provider.Complete 사용
		MaxTokens:    maxTokens,    // 0 = 상한을 보내지 않음, 서버 기본값을 따름
	}, userMsg, captureEmit)
	// set_goals persisted the goals directly; read them back so the caller sees what
	// was written (empty slice ⇒ the LLM produced nothing ⇒ caller falls back).
	if ts == nil {
		return nil
	}
	nodes, _ := ts.ListByKind(db.KindGoal, 10000)
	var out []GoalSpec
	for _, n := range nodes {
		var p struct {
			Text      string `json:"text"`
			VulnClass string `json:"vulnclass"`
		}
		_ = json.Unmarshal(n.Payload, &p)
		if strings.TrimSpace(p.Text) != "" {
			out = append(out, GoalSpec{Text: p.Text, VulnClass: p.VulnClass})
		}
	}
	return out
}

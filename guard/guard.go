// Package guard implements the safety boundary layer (docs §11): an audit log,
// user-configured intercept-rule evaluation, and Observer/G5 failure attribution.
// Every tool call passes through the PreToolUse hook before executing.
// (The RoE authorization-scope mechanism was removed; a replacement may be added
// later.) Destructive/exfil gating is no longer hard-coded here — it lives in the
// DB intercept rules (seeded as ordinary [내장] rules, so users can disable or
// delete them), evaluated via applyIntercept.
package guard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/security/audit"
	"github.com/Autumn-27/artex/security/policy"
	"github.com/Autumn-27/norma/hook"
)

// AuditEntry records one gated tool call.
type AuditEntry struct {
	TS      int64  `json:"ts"`
	Tool    string `json:"tool"`
	Action  string `json:"action"` // allow|block
	Reason  string `json:"reason,omitempty"`
	Command string `json:"command,omitempty"`
}

// Guard enforces the side-effect policy via agent-core hooks.
type Guard struct {
	mu          sync.Mutex
	audit       []AuditEntry
	attrib      map[string]int // failure attribution counts (Observer / G5)
	reg         *hook.Registry
	interceptor *intercept.Interceptor // optional; nil disables user-configured rules
	risk        RiskAssessor           // optional; nil disables §2.4 risk assessment
	events      *audit.Recorder        // optional; nil disables C03 behaviour events
	taint       *policy.Taint          // optional; shared untrusted-content tracker
	// egressEnforce / egressAllowsAll mirror the outbound policy so a tool that
	// bypasses the proxy choke point can be refused instead of silently leaking.
	egressEnforce   atomic.Bool
	egressAllowsAll atomic.Bool
	// emergencyStop freezes every tool call (the kill switch). Checked first so a
	// running task cannot slip a call through while the operator is stopping it.
	emergencyStop   atomic.Bool
	emergencyStopFn func() bool
	// onQuarantine pauses the whole task when a Critical assessment fires. nil =
	// no quarantine handler (the call is still blocked, the task keeps running).
	onQuarantine func(taskID, reason string)
}

// New creates a Guard without user-configured intercept rules (used for pentest
// tasks where the Interceptor is not yet available).
func New() *Guard { return newGuard(nil) }

// NewWithInterceptor creates a Guard with user-configured intercept rules.
func NewWithInterceptor(ic *intercept.Interceptor) *Guard { return newGuard(ic) }

func newGuard(ic *intercept.Interceptor) *Guard {
	g := &Guard{attrib: map[string]int{}, interceptor: ic}
	g.reg = hook.NewRegistry().
		On(hook.PreToolUse, g.preToolUse).
		On(hook.PostToolUse, g.postToolUse)
	return g
}

// RiskAssessor is the §2.4 risk engine as the guard sees it. It is an interface
// so tests can supply a stub without a database.
type RiskAssessor interface {
	Assess(ctx context.Context, tool string, input []byte) *policy.Assessment
}

// WithRisk wires the §2.4 risk evaluator into the guard chain.
func (g *Guard) WithRisk(r RiskAssessor) *Guard {
	g.risk = r
	return g
}

// WithQuarantine installs the handler that pauses a task on a Critical verdict.
func (g *Guard) WithQuarantine(fn func(taskID, reason string)) *Guard {
	g.onQuarantine = fn
	return g
}

// WithAudit wires the C03 behaviour-event recorder into the guard.
func (g *Guard) WithAudit(r *audit.Recorder) *Guard {
	g.events = r
	return g
}

// WithTaint shares the untrusted-content tracker with the guard so a flagged tool
// result taints the task and escalates later calls.
func (g *Guard) WithTaint(t *policy.Taint) *Guard {
	g.taint = t
	return g
}

// WithEgressPolicy mirrors the proxy policy onto the guard. When enforcing and the
// allowlist is not `*`, tools that do not go through the proxy are refused.
func (g *Guard) WithEgressPolicy(enforce, allowsAll bool) *Guard {
	g.egressEnforce.Store(enforce)
	g.egressAllowsAll.Store(allowsAll)
	return g
}

// WithEmergencyStop mirrors the operator kill switch. When set, every tool call
// is refused until the switch is cleared; the guard re-reads it per call so no
// restart is needed.
func (g *Guard) WithEmergencyStop(stop bool) *Guard {
	g.emergencyStop.Store(stop)
	return g
}

// WithEmergencyStopFunc reads the kill switch live, so a long-running task's
// existing guard sees the operator's change on its next call instead of
// requiring the task to be rebuilt.
func (g *Guard) WithEmergencyStopFunc(fn func() bool) *Guard {
	g.emergencyStopFn = fn
	return g
}

// Hooks returns the hook registry to attach to an agent session.
func (g *Guard) Hooks() *hook.Registry { return g.reg }

func (g *Guard) preToolUse(ctx context.Context, ev hook.Event) hook.Result {
	stopped := g.emergencyStop.Load()
	if g.emergencyStopFn != nil {
		stopped = g.emergencyStopFn()
	}
	if stopped {
		g.emitEvent(ctx, audit.TypeToolBlocked, audit.SeverityCritical, ev.ToolName, map[string]any{
			"reason": "emergency stop is active",
		})
		return g.block(ev.ToolName,
			systemBlockMessage("비상 정지가 켜져 있습니다: 모든 도구 호출이 동결되었으며, 관리자가 해제해야 계속할 수 있습니다."), "")
	}
	// Extract the shell-command surface for the audit log: Bash + the interactive-shell
	// tools (shell_open's command, shell_send's text). Destructive/exfil gating is no
	// longer hard-coded here — it now lives in the DB intercept rules, evaluated by
	// applyIntercept below. Other tools record an empty command.
	var cmd string
	switch ev.ToolName {
	case "Bash", "shell_open":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Command
	case "shell_send":
		var in struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(ev.Input, &in)
		cmd = in.Text
	}
	g.record(ev.ToolName, "allow", "", cmd)
	g.emitEvent(ctx, audit.TypeToolRequested, audit.SeverityInfo, ev.ToolName, map[string]any{
		"command": truncate(cmd, 200),
	})
	// web_search uses its own egress path, not the recording proxy, so the
	// allowlist cannot see it. Refuse it while enforcing rather than leave a
	// silent hole in "no unlisted host".
	if ev.ToolName == "web_search" && g.egressEnforce.Load() && !g.egressAllowsAll.Load() {
		res := g.block(ev.ToolName,
			systemBlockMessage("아웃바운드 허용 목록이 강제 적용 중이라, 기록 프록시를 우회하는 웹 검색은 거부했습니다. 검색 엔드포인트를 허용 목록에 넣거나 WebFetch 를 사용하세요."), "")
		g.emitEvent(ctx, audit.TypeToolBlocked, audit.SeverityMedium, ev.ToolName, map[string]any{
			"reason": "web_search bypasses the egress allowlist",
		})
		return res
	}
	// The allowlist only sees HTTP(S) through the recording proxy. Tools that
	// dial their own sockets bypass it entirely, so in enforce mode they are
	// refused rather than silently leaving the guarded path.
	if ev.ToolName == "Bash" && g.egressEnforce.Load() && !g.egressAllowsAll.Load() && usesNonProxyEgress(cmd) {
		g.emitEvent(ctx, audit.TypeToolBlocked, audit.SeverityHigh, ev.ToolName, map[string]any{
			"reason": "non-HTTP egress bypasses the allowlist",
		})
		return g.block(ev.ToolName,
			systemBlockMessage("아웃바운드 허용 목록이 강제 적용 중이라, 기록 프록시를 우회하는 nc/ssh/dig 등 HTTP 가 아닌 도구는 거부했습니다."), "")
	}
	if res, decided := g.assessRisk(ctx, ev); decided {
		if res.Decision == "block" {
			g.emitEvent(ctx, audit.TypeToolBlocked, audit.SeverityHigh, ev.ToolName, map[string]any{
				"reason": truncate(res.Message, 300),
			})
		}
		return res
	}
	res := g.applyIntercept(ctx, ev)
	if res.Decision == "block" {
		g.emitEvent(ctx, audit.TypeToolBlocked, audit.SeverityMedium, ev.ToolName, map[string]any{
			"reason": truncate(res.Message, 300),
		})
	} else {
		g.emitEvent(ctx, audit.TypeToolAllowed, audit.SeverityInfo, ev.ToolName, nil)
	}
	return res
}

// emitEvent records one guard-side behaviour event. It is a no-op when no
// recorder is wired, so the guard stays usable in tests without a database.
func (g *Guard) emitEvent(ctx context.Context, typ audit.EventType, sev audit.Severity, tool string, attrs map[string]any) {
	if g.events == nil {
		return
	}
	if attrs == nil {
		attrs = map[string]any{}
	}
	attrs["tool"] = tool
	taskID, agentName := taskContext(ctx)
	traceID := audit.TraceFrom(ctx)
	if traceID == "" {
		traceID = audit.NewTraceID()
	}
	g.events.Emit(ctx, &audit.Event{
		TraceID: traceID, TaskID: taskID, Agent: agentName,
		Type: typ, Severity: sev, Attributes: attrs,
	})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// digestBytes returns a short content hash so a timeline can reference a tool
// result without storing the result itself.
func digestBytes(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// assessRisk runs the §2.4 assessment and turns its verdict into a hook result.
// It reports decided=false when the risk engine is off or has no opinion, so the
// existing rule/judge path runs unchanged.
func (g *Guard) assessRisk(ctx context.Context, ev hook.Event) (hook.Result, bool) {
	if g.risk == nil {
		return hook.Result{}, false
	}
	a := g.risk.Assess(ctx, ev.ToolName, ev.Input)
	if a == nil {
		return hook.Result{}, false
	}
	switch a.Recommended {
	case "block", "quarantine":
		if a.Recommended == "quarantine" {
			if taskID, _ := taskContext(ctx); taskID != "" && g.onQuarantine != nil {
				g.onQuarantine(taskID, a.Reason)
			}
		}
		return g.block(ev.ToolName, systemBlockMessage("위험 평가 결과 "+a.Level.String()+": "+a.Reason), ""), true
	case "pause":
		// A High verdict stops the call and hands it to a human through the same
		// approval queue the intercept layer already uses.
		if g.interceptor == nil {
			return g.block(ev.ToolName, systemBlockMessage("고위험 작업은 사람의 승인이 필요합니다: "+a.Reason), ""), true
		}
		dec := intercept.Decision{
			Action:  "ask",
			Message: "위험 평가 결과 high: " + a.Reason,
		}
		ctx = intercept.WithCall(ctx, ev.ToolName, ev.Input)
		if !g.interceptor.HandleAsk(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input) {
			return g.block(ev.ToolName, systemBlockMessage("사람 승인을 통과하지 못했습니다(사용자 거부 또는 승인 시간 초과)"), ""), true
		}
		return hook.Result{}, true
	case "restrict":
		// Medium: allow only tools known to be read-only. An unfamiliar tool (a
		// third-party MCP write, a plugin call) is treated as a side effect, because
		// guessing "probably harmless" is exactly the mistake this gate exists to
		// prevent.
		if !isReadOnlyTool(ev.ToolName) {
			return g.block(ev.ToolName, systemBlockMessage("위험 평가 결과 medium 이므로 읽기 전용 작업만 허용합니다: "+a.Reason), ""), true
		}
	}
	return hook.Result{}, false
}

// readOnlyTools is the conservative allowlist used by a `restrict` verdict.
var readOnlyTools = map[string]bool{
	"Read": true, "LS": true, "Glob": true, "Grep": true,
	"WebFetch": true, "web_search": true,
	"list_assets": true, "list_findings": true, "list_facts": true,
	"list_companies": true, "graph_overview": true, "get_worker_output": true,
}

func isReadOnlyTool(tool string) bool {
	if readOnlyTools[tool] {
		return true
	}
	// Tools named list_/get_/search_ are read-only by convention in this codebase.
	for _, prefix := range []string{"list_", "get_", "search_"} {
		if strings.HasPrefix(tool, prefix) {
			return true
		}
	}
	return false
}

func isSideEffectTool(tool string) bool {
	switch tool {
	case "Write", "Edit", "MultiEdit", "Bash", "shell_open", "shell_send":
		return true
	}
	return false
}

// applyIntercept evaluates user-configured intercept rules against the tool call.
// Both rules and the fallback judge receive the complete tool input.
func (g *Guard) applyIntercept(ctx context.Context, ev hook.Event) hook.Result {
	if g.interceptor == nil {
		return hook.Result{}
	}
	if !g.interceptor.IsToolEnabled(ev.ToolName) {
		return hook.Result{}
	}
	ctx = intercept.WithCall(ctx, ev.ToolName, ev.Input)
	dec, matched := g.interceptor.Match(ev.ToolName, ev.Input)
	if !matched {
		// No rule matched. Ask the LLM fallback judge (if enabled); when it is off
		// or unwired, keep current behavior and allow.
		d, judged := g.interceptor.Judge(ctx, ev.ToolName, ev.Input)
		if !judged {
			return hook.Result{}
		}
		dec = d
	}
	switch dec.Action {
	case "deny":
		// 관측: deny 적중은 승인을 기다리지 않고 바로 denied 를 하나 기록한다(이력/작업 차단 페이지에서 보임).
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input, "denied")
		return g.block(ev.ToolName, systemBlockMessage(dec.Message), "")
	case "allow":
		// Record explicit rule and model approvals so review details remain auditable.
		g.interceptor.Log(ctx, intercept.ConvIDFromContext(ctx), dec, ev.ToolName, ev.Input, "allowed")
		return hook.Result{}
	case "ask":
		// F14 두뇌 보존 판단: 아래 두 차단 사유와 systemBlockMessage 프레이밍은 번역하지
		// 않고 중국어 원문을 유지한다. 이 문자열은 g.block → hook.Result.Message 로 에이전트
		// 에게 돌아가는 tool_result(펜테스트 에이전트가 차단을 표적 방어로 오인해 우회를
		// 시도하지 않도록 유도하는 의도적 조종 문구, BRIEF 섹션 [A] 성능 보존 대상)이다. 더구나
		// ask 차단 경로는 deny 경로와 달리 Interceptor.Log 를 타지 않아, g.block → g.record 가
		// 같은 프레이밍 전문을 감사 로그(GET /api/audit → entries[].reason)에도 그대로 싣는다.
		// 즉 하나의 문자열이 에이전트 입력과 표시를 겸한다(F16 동형). 표시만 한국어로 떼어내려면
		// g.block 이 두 문자열을 나르도록 구조를 바꿔야 하는데 고위험·저가치라 보류한다.
		//
		// If the worker context is already cancelled (task stopped / killed), block
		// immediately without creating a pending record — avoids orphaned DB entries
		// and makes execOne complete fast, reducing the race against drainSynthetic.
		if ctx.Err() != nil {
			return g.block(ev.ToolName, systemBlockMessage("작업이 취소되어 플랫폼 보안 통제가 실행을 막았습니다"), "")
		}
		convID := intercept.ConvIDFromContext(ctx)
		if !g.interceptor.HandleAsk(ctx, convID, dec, ev.ToolName, ev.Input) {
			return g.block(ev.ToolName, systemBlockMessage("사람 승인을 통과하지 못했습니다(사용자 거부 또는 승인 시간 초과)"), "")
		}
		return hook.Result{}
	}
	return hook.Result{}
}

// systemBlockMessage frames an intercept block as an ARTEX platform-governance
// decision so the agent does not mistake it for a target-side defense.
//
// The bare reasons ("이 도구 실행 금지" / "사용자 거부") read exactly like a WAF/403 on
// the target, so a pentest agent's instinct is to bypass them — rewrite the
// command, swap the payload, re-encode, retry. That is both futile (the platform
// blocks the class of action, not one string) and wrong (it's a policy decision,
// not an obstacle to defeat). This prefix states plainly that the block comes
// from the platform, is not the target's protection, and that the operation is
// forbidden — so the agent pivots to another approach instead of evading it.
// Audit/history rows keep the raw reason (see Interceptor.Log); only the
// model-facing tool_result carries this framing.
func systemBlockMessage(reason string) string {
	return "【ARTEX 플랫폼 통제·비대상 방어】이 호출은 플랫폼에서 차단되었습니다. " +
		"원인: " + reason + ". 이 작업은 금지되어 있습니다."
}

var reBlocked = regexp.MustCompile(`(?i)\b(403|forbidden|waf|blocked|rate.?limit|429|captcha|denied)\b`)

// postToolUse is the Observer failure-attribution hook (G5): it classifies tool
// results into blocked / error / ok so the planner can change strategy instead
// of giving up at a WAF.
func (g *Guard) postToolUse(ctx context.Context, ev hook.Event) hook.Result {
	g.emitEvent(ctx, audit.TypeToolCompleted, audit.SeverityInfo, ev.ToolName, map[string]any{
		"error":      ev.IsError,
		"result_len": len(ev.Result),
		"result_sha": digestBytes(ev.Result),
	})
	// Tool results are untrusted data. If they try to instruct the agent, flag the
	// task so its next call is escalated instead of being judged on its own.
	if len(ev.Result) > 0 {
		if scan := policy.ScanContent(string(ev.Result)); len(scan.Signals) > 0 {
			taskID, _ := taskContext(ctx)
			if g.taint != nil {
				g.taint.Mark(taskID, scan.Reason)
			}
			sev := audit.SeverityMedium
			if scan.Level >= policy.LevelHigh {
				sev = audit.SeverityHigh
			}
			ids := make([]string, 0, len(scan.Signals))
			for _, s := range scan.Signals {
				ids = append(ids, s.ID)
			}
			g.emitEvent(ctx, audit.TypeToolUntrusted, sev, ev.ToolName, map[string]any{
				"reason":  "untrusted content: " + scan.Reason,
				"signals": ids,
			})
		}
	}
	if ev.ToolName != "Bash" {
		return hook.Result{}
	}
	class := "ok"
	switch {
	case reBlocked.Match(ev.Result):
		class = "blocked"
	case ev.IsError:
		class = "error"
	}
	g.mu.Lock()
	g.attrib[class]++
	g.mu.Unlock()
	return hook.Result{}
}

// Attributions returns failure-attribution counts (Observer / G5).
func (g *Guard) Attributions() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int, len(g.attrib))
	for k, v := range g.attrib {
		out[k] = v
	}
	return out
}

func (g *Guard) block(tool, reason, cmd string) hook.Result {
	g.record(tool, "block", reason, cmd)
	return hook.Result{Decision: "block", Message: reason}
}

func (g *Guard) record(tool, action, reason, cmd string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.audit = append(g.audit, AuditEntry{TS: time.Now().Unix(), Tool: tool, Action: action, Reason: reason, Command: cmd})
	if len(g.audit) > 2000 {
		g.audit = g.audit[len(g.audit)-2000:]
	}
}

// Audit returns a snapshot of recent gated calls (most recent last).
func (g *Guard) Audit() []AuditEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]AuditEntry, len(g.audit))
	copy(out, g.audit)
	return out
}

// nonProxyEgressRe matches commands that open their own sockets instead of
// going through HTTP_PROXY. It is deliberately narrow: the point is to stop the
// obvious bypass, not to pretend Bash can be fully inspected.
var nonProxyEgressRe = regexp.MustCompile(`(?i)(?:^|[;&|]\s*)(?:sudo\s+)?(nc|ncat|netcat|socat|ssh|scp|sftp|telnet|dig|nslookup|host)\b`)

func usesNonProxyEgress(command string) bool {
	return nonProxyEgressRe.MatchString(strings.TrimSpace(command))
}

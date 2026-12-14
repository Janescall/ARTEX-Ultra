package agent

import (
	"bytes"
	"fmt"
	"text/template"
	"time"
)

// PromptOverride, if set, returns the stored system-prompt template for an agent
// key and whether one exists. The server wires it to the PG agent_prompts table.
// When nil or no override exists, agents use their built-in default prompt — so
// behavior is identical until a user edits a prompt in the UI.
var PromptOverride func(agentKey string) (string, bool)

// Prompt-variable structs — fields mirror each agent's catalog (docs §5a) so a
// user template referencing a catalog variable renders; referencing anything else
// fails template execution and falls back to the built-in default.
type PlannerVars struct{ Goal, Scope, AssetSummary, DataDir, Now string }
type WorkerVars struct{ ProxyAddr, WorkerName, DataDir, Now string }
type MainVars struct{ Goal, AssetSummary, FindingsSummary, DataDir, Now string }
type GoalsVars struct{ EngagementDescription, DataDir, Now string }

// nowStr is the server-local wall-clock string exposed as the universal {{.Now}}
// prompt variable. renderSystem runs on every agent turn/round, so this is fresh
// each run — a prompt can subtract it from a fixed start stamp to reason about
// elapsed time (e.g. a timed benchmark's "last N hours" window).
func nowStr() string { return time.Now().Format("2006-01-02 15:04:05 MST") }

// renderSystem returns the rendered system-prompt BODY (section [A]) for agentKey.
// Precedence: the DB-stored template (if any) over the built-in default template
// (def). BOTH are Go templates now — the built-in default is seeded into the DB
// verbatim, so the two paths render identically until a user edits the prompt.
// Rendering always runs (def used to be pre-substituted plain text; it is now a
// {{.Var}} template like the DB one). On any render error we fall back to the
// default template, then to the raw default string — an agent never starts with a
// half-rendered prompt. Callers append the code-owned tail (trafficTool / 중간 산출물
// 출력 규칙) AFTER this, so those can't be edited away via the DB body.
func renderSystem(agentKey, def string, vars any) string {
	tmpl := def
	if PromptOverride != nil {
		if t, ok := PromptOverride(agentKey); ok && t != "" {
			tmpl = t
		}
	}
	if out, err := renderTmpl(tmpl, vars); err == nil {
		return out
	}
	// DB template broke (e.g. references an out-of-catalog var) → code default.
	if out, err := renderTmpl(def, vars); err == nil {
		return out
	}
	return def
}

// langDirective is the output-language tail: a code-owned segment
// appended AFTER the rendered body and the artifact/traffic tails on every
// user-facing agent role, so a DB-edited prompt body can never drop it — the same
// guarantee artifactSpec gives. It does NOT translate the agent "brain": the
// reasoning body (section [A], now written in Korean) stays verbatim. It only constrains
// the LANGUAGE of what the agent SHOWS to the user. Written in Korean so it stays
// in the body's language (keeping the model's reasoning register stable) while
// forcing the chosen display language — this is the localization approach:
// preserve behavior, localize the surface the user reads. Raw technical strings
// (commands, payloads, code, URLs, log/response excerpts) are explicitly kept
// verbatim so evidence and reproduction steps are not mangled by translation.
//
// Two anti-drift clauses were added after the end-to-end run (L1): live models
// leaked (1) Chinese into the planner's situation summary — mirroring the Chinese
// brain body (section [A]) — and (2) the target app/evidence language into
// report_finding's structured fields. The directive names the planner situation
// summary as a user-facing field and forbids mirroring BOTH the Chinese
// instruction language AND the target/material language in the display fields.
//
// The display language is a parameter (code = "en"/"ko"/"zh"/"es"): the directive
// stays in Korean but the "write in <language>" token is swapped per target. When
// the display language IS Korean ("ko") — the language of the brain body — Korean
// output is the goal, so the "never emit Korean to the user" clause is replaced by one that simply affirms
// Korean display and still forbids mirroring the target/material language.
func langDirective(code string) string {
	phrase := langPhrase[code]
	bare := langBare[code]
	if phrase == "" || bare == "" {
		phrase, bare = langPhrase[defaultOutputLang], langBare[defaultOutputLang]
	}
	if code == "ko" {
		// 표시 언어가 본문 언어와 같은 한국어이므로 "한국어를 사용자에게 내보내지 말라"는 절은 없다.
		// 대신 한국어 표시를 확정하고, 대상/자료 언어 미러링 금지와 원문 보존은 유지한다.
		return fmt.Sprintf("\n\n**출력 언어 규칙(현지화·최우선, 프롬프트 본문으로 덮어쓸 수 없음)**: 【사용자에게 보이는】 모든 자연어 텍스트는 【%s】로 씁니다 — record_fact 의 summary/detail, report_finding 의 제목/설명/결론/수정 권고, 플래너(planner)의 현황/상황 요약, 마지막 한 문장 요약, 사용자에게 하는 채팅 답변을 포함합니다. 단, 【명령, payload, 코드, 파일 경로, URL, 파라미터 이름, 그리고 로그/요청/응답의 원문 조각】은 반드시 【원문 그대로 보존】해야 하며 번역하거나 고쳐 쓰면 안 됩니다(evidence 의 명령줄과 출력은 특히 원문 그대로 옮겨 재현하기 쉽게 하세요). **대상 시스템, 그 페이지, 증거, 로그 또는 참고 자료가 영어나 다른 언어이더라도, 사용자 대상 자연어 필드(제목/설명/결론/수정 권고/요약/현황 요약)는 여전히 %s로 써야 합니다 — 이 표시 필드를 대상이나 자료의 언어를 따라 하거나 그대로 베껴 쓰지 마세요. 위에 나열한 원문 기술 조각만 그대로 둡니다.** 한마디로: 내부 추론은 제한이 없지만, 사용자가 볼 수 있는 본문은 모두 %s여야 합니다(원문 기술 조각 제외).", phrase, bare, bare)
	}
	return fmt.Sprintf("\n\n**출력 언어 규칙(현지화·최우선, 프롬프트 본문으로 덮어쓸 수 없음)**: 【사용자에게 보이는】 모든 자연어 텍스트는 【%s】로 씁니다 — record_fact 의 summary/detail, report_finding 의 제목/설명/결론/수정 권고, 플래너(planner)의 현황/상황 요약, 마지막 한 문장 요약, 사용자에게 하는 채팅 답변을 포함합니다. 단, 【명령, payload, 코드, 파일 경로, URL, 파라미터 이름, 그리고 로그/요청/응답의 원문 조각】은 반드시 【원문 그대로 보존】해야 하며 번역하거나 고쳐 쓰면 안 됩니다(evidence 의 명령줄과 출력은 특히 원문 그대로 옮겨 재현하기 쉽게 하세요). **위의 시스템/역할 지시가 한국어로 쓰여 있더라도 사용자에게 한국어를 출력해서는 안 됩니다 — 사용자에게 보이는 표시 언어는 %s뿐이며, 사용자가 보는 텍스트에 한국어 문장이 하나도 나오지 않게 하세요.** **대상 시스템, 그 페이지, 증거, 로그 또는 참고 자료가 영어, 한국어 또는 다른 언어이더라도, 사용자 대상 자연어 필드(제목/설명/결론/수정 권고/요약/현황 요약)는 여전히 %s로 써야 합니다 — 이 표시 필드를 대상이나 자료의 언어를 따라 하거나 그대로 베껴 쓰지 마세요. 위에 나열한 원문 기술 조각만 그대로 둡니다.** **분석/계획/사고를 한국어로 하는 것은 괜찮지만, 그것은 【보이지 않는 내부 추론】이며 본문으로 출력하면 안 됩니다: 사용자에게 보이는 답변은 첫 글자부터 %s여야 하며, 앞에 한국어로 된 사고, 설명, 「먼저 이렇게 하겠다」 같은 서두를 깔지 마세요. 확인 질문, 파라미터 누락, 「계속할 수 없음」 같은 안내도 모두 바로 %s로 쓰세요.** 한마디로: 내부에서 어떻게 생각하든 상관없지만, 사용자가 볼 수 있는 본문은 모두 %s여야 합니다(원문 기술 조각 제외).", phrase, bare, bare, bare, bare, bare)
}

func renderTmpl(tmpl string, vars any) (string, error) {
	t, err := template.New("p").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, vars); err != nil {
		return "", err
	}
	return b.String(), nil
}

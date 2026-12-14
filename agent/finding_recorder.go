package agent

import (
	"context"

	"github.com/Autumn-27/artex/db"
)

// FindingRecorder is injected by the host; agents never synthesize or copy
// evidence bodies themselves. Its implementation owns the atomic write.
type FindingRecorder interface {
	Record(context.Context, db.RecordFindingInput, []db.TrafficRef) (*db.RecordedFinding, error)
}

// Tool-use guidance is appended without replacing the user's editable prompt.
// It does not require capture or claim that unavailable traffic tools exist.
const findingTrafficGuidance = "\n\n**취약점 트래픽 증거(선택)**: report_finding 으로 취약점을 보고할 때, 직접 보고 취약점 결론을 뒷받침한다고 확인한 HTTP 요청/응답이 있으면 traffic_refs 로 재현 순서대로 실제 ID 를 연결할 수 있습니다. 도메인과 시간은 후보를 거르는 데만 쓰며 연관을 추정하지 않습니다. TCP 등 HTTP 가 아닌 취약점이거나, 수집되지 않았거나, 정확한 일치가 없으면 생략하거나 [] 를 넘기고, evidence 에 명령 출력, 로그 등 다른 검증 가능한 증거를 남기며, 연결하지 않은 이유를 적기를 권합니다. ID 를 추측하지 말고, 패킷을 채우려고 탐지를 반복하지도 마세요."

func (t *ToolSet) SetFindingRecorder(r FindingRecorder)   { t.findingRecorder = r }
func (w *Worker) SetFindingRecorder(r FindingRecorder)    { w.findingRecorder = r }
func (p *Planner) SetFindingRecorder(r FindingRecorder)   { p.findingRecorder = r }
func (m *MainAgent) SetFindingRecorder(r FindingRecorder) { m.findingRecorder = r }

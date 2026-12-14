package notify

// Snapshot 은 notification_events.snapshot JSONB 열의 계약이다. 쓰는 쪽은 db 계층의
// 취약점 저장 트랜잭션, 읽는 쪽은 server 계층의 전송 엔진과 필터 매칭이다. 이 패키지에 정의한 이유는
// 이것이 '알림 도메인'의 페이로드이기 때문이다: db 는 직렬화만 맡고 필드 의미는 모른다.
//
// 렌더링 시 다시 조회하지 않고 취약점 필드를 중복 저장하는 이유: 취약점은 나중에 이름·등급·상태가 바뀔 수 있는데,
// 푸시 내용은 **발생 당시**의 결론을 반영해야 한다. 다시 조회하면 '나중에 low 로 바뀐' 값을 얻어
// 위험하게 오도할 수 있다. 또한 덕분에 fan-out 과 렌더링이 findings/tasks/assets 세 테이블을 JOIN 할 필요가 없다.
type Snapshot struct {
	// 이벤트 유형: finding_created / finding_status_changed
	Kind      string  `json:"kind"`
	FindingID int64   `json:"finding_id"`
	TaskID    int64   `json:"task_id"`
	VulnClass string  `json:"vulnclass"`
	Name      string  `json:"name"`
	Severity  string  `json:"severity"`
	Summary   string  `json:"summary"`
	AssetIDs  []int64 `json:"asset_ids"`
	// kind=finding_status_changed 일 때만 비어 있지 않다.
	FromStatus string `json:"from_status,omitempty"`
	ToStatus   string `json:"to_status,omitempty"`
}

// Item 은 푸시할 취약점 한 건으로, 채널 렌더링에 쓰인다.
type Item struct {
	FindingID int64
	Name      string
	VulnClass string
	Severity  string
	Summary   string
	// Assets 는 해석된 자산 표시 이름(도메인/IP 등)이다. server 계층이 채운다 —
	// 이 패키지는 데이터베이스를 건드리지 않으므로 이름을 얻을 수 없다.
	Assets []string
	// DetailURL 은 취약점 상세 링크다. 비어 있으면 public_base_url 이 설정되지 않은 것이며 렌더링 시 생략한다.
	DetailURL string
	// 상태 변경 이벤트 전용. 둘 다 비어 있지 않으면 '처리 대기 → 수정됨' 형태로 렌더링한다.
	FromStatus string
	ToStatus   string
}

// IsStatusChange 는 이 항목이 상태 변경 이벤트인지 알려 준다.
func (i Item) IsStatusChange() bool { return i.FromStatus != "" || i.ToStatus != "" }

// Title 은 항목의 표시 제목을 반환한다: 사람이 붙인 name 을 우선하고, 없으면 취약점 유형 vulnclass 를 쓰며,
// 둘 다 비어 있으면 자리표시자를 쓴다 — 빈 제목은 절대 출력하지 않는다.
func (i Item) Title() string {
	if i.Name != "" {
		return i.Name
	}
	if i.VulnClass != "" {
		return i.VulnClass
	}
	return "(이름 없는 취약점)"
}

// Message 는 채널로 한 번 보내는 전체 내용이다.
type Message struct {
	// 단건 푸시면 길이 1, 요약 푸시(digest)면 한 배치 전체.
	// 빈 슬라이스는 허용되지 않으며, 호출자가 최소 한 건을 보장해야 한다.
	Items []Item
	// Batch=true 면 요약 메시지로 렌더링한다(제목을 바꾸고 시간 창과 건수를 붙임).
	Batch bool
	// WindowMinutes 는 요약 주기(분)이며, Batch=true 일 때만 '최근 N분' 문구에 쓰인다.
	// 렌더링 시 time.Since 로 계산하지 않고 일부러 설정에서 명시적으로 넘긴다: 렌더링이 결정적이어야 테스트하기 쉽다.
	WindowMinutes int
	// HomeURL 은 플랫폼 대시보드 주소(전역 public_base_url)다. 비어 있으면 대시보드 링크를 넣지 않는다.
	HomeURL string
}

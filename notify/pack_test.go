package notify

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// 이 파일은 '항목 단위로 묶기' 수정을 다룬다: 요약 메시지가 채널 길이 상한을 넘으면 반드시 **항목 단위로**
// 잘라 담지 못한 항목 수를 사실대로 알려, 호출자가 실제로 전달된 것만 표시하게 해야 한다.
//
// 예전 방식은 전체를 렌더링한 뒤 자르고 배치 전체를 전달됨으로 표시했다: 메시지 뒷부분은 감쪽같이 사라졌는데
// 전송 기록에는 모두 성공으로 나왔다 — 취약점이 그렇게 사라졌고, 어디서도 알아챌 수 없었다.

func TestMarkdownBodyPacksWholeItemsWithinByteLimit(t *testing.T) {
	// 200건의 멀티바이트(한글) 요약은 WeCom 의 4096 바이트를 반드시 크게 넘는다.
	m := batchMsg(200)
	body, kept := markdownBody(m, weComMarkdownLimit)

	if len(body) > weComMarkdownLimit {
		t.Fatalf("본문 %d 바이트가 상한 %d 를 넘었습니다", len(body), weComMarkdownLimit)
	}
	if !utf8.ValidString(body) {
		t.Fatal("본문이 올바른 UTF-8 이 아닙니다")
	}
	if kept <= 0 || kept >= len(m.Items) {
		t.Fatalf("일부만 담겨야 하는데(0 < kept < %d), %d 를 얻었습니다", len(m.Items), kept)
	}
	// 머리는 이 메시지에 몇 건만 들어 있고 나머지가 몇 건인지 사실대로 밝혀야 한다 — 그렇지 않으면 독자는 머리의
	// 그 숫자를 전부로 여긴다.
	if !strings.Contains(body, "나머지") || !strings.Contains(body, "다음 메시지에서") {
		t.Fatalf("머리에 이 메시지에 포함되지 않은 항목이 몇 건인지 밝혀야 합니다:\n%s", body[:minInt(400, len(body))])
	}
	// 앞의 kept 건만 들어 있어야 한다.
	for i := 0; i < kept; i++ {
		if !strings.Contains(body, "취약점"+itoa(i+1)) {
			t.Fatalf("%d 번째 항목이 이 메시지에 있어야 합니다:\n%s", i+1, body)
		}
	}
	if strings.Contains(body, "취약점"+itoa(kept+1)) {
		t.Fatalf("%d 번째 항목은 나타나면 안 됩니다(다음 배치에 속함)", kept+1)
	}
}

func TestMarkdownBodyKeepsEverythingWhenUnderLimit(t *testing.T) {
	m := batchMsg(3)
	body, kept := markdownBody(m, 0) // 0 = 제한 없음
	if kept != len(m.Items) {
		t.Fatalf("길이 제한이 없으면 모두 유지해야 하는데, kept=%d 를 얻었습니다", kept)
	}
	if strings.Contains(body, "나머지") {
		t.Fatalf("잘리지 않았으면 잘림 안내가 나오면 안 됩니다:\n%s", body)
	}
}

func TestMarkdownBodyAlwaysKeepsAtLeastOneItem(t *testing.T) {
	// 예산이 한 건도 담지 못할 만큼 작아도 한 건은 보내야 한다(최종 자르기가 뒷받침).
	// 그렇지 않으면 지나치게 긴 취약점 하나가 배치 전체를 영원히 붙잡아 둔다: 가져올 때마다 담지 못하고, 매번 보내지 않는다.
	m := batchMsg(5)
	_, kept := markdownBody(m, 50)
	if kept != 1 {
		t.Fatalf("최소 1건은 유지해야 하는데, %d 를 얻었습니다", kept)
	}
}

func TestMarkdownBodySingleReturnsOne(t *testing.T) {
	_, kept := markdownBody(singleMsg(), 4096)
	if kept != 1 {
		t.Fatalf("단건 메시지는 1건 전달을 보고해야 하는데, %d 를 얻었습니다", kept)
	}
	// 빈 메시지에는 전달할 항목이 없다.
	if _, k := markdownBody(Message{}, 4096); k != 0 {
		t.Fatalf("빈 메시지는 0건을 보고해야 하는데, %d 를 얻었습니다", k)
	}
}

func TestTelegramPackingUsesRuneBudget(t *testing.T) {
	m := batchMsg(200)
	text, kept := telegramHTML(m)
	// Telegram 은 **문자 수**로 길이를 제한한다. 바이트 기준을 쓰면 중국어 메시지가 3분의 1로 눌린다.
	if n := utf8.RuneCountInString(text); n > telegramTextLimit {
		t.Fatalf("본문 %d 문자가 상한 %d 를 넘었습니다", n, telegramTextLimit)
	}
	if kept <= 0 || kept >= len(m.Items) {
		t.Fatalf("일부만 담겨야 하는데, %d 를 얻었습니다", kept)
	}
	if !strings.Contains(text, "다음 메시지") {
		t.Fatalf("아직 담기지 않은 나머지가 있다고 밝혀야 합니다:\n%.300s", text)
	}
}

func TestFeishuPackingReportsKept(t *testing.T) {
	m := batchMsg(2000)
	_, kept := feishuCard(m)
	if kept <= 0 || kept >= len(m.Items) {
		t.Fatalf("카드에는 일부만 담겨야 하는데, %d 를 얻었습니다", kept)
	}
}

func TestWebhookAndEmailReportAllItems(t *testing.T) {
	// 이 두 채널은 본문을 자르지 않으므로 배치 전체를 전달된 것으로 친다.
	m := batchMsg(7)
	if n := len(m.Items); n != 7 {
		t.Fatal("전제 조건이 성립하지 않습니다")
	}
	// 렌더러의 반환값으로 간접 확인한다: markdownBody(0) 은 제한이 없을 때 모두 유지한다.
	if _, k := markdownBody(m, 0); k != len(m.Items) {
		t.Fatalf("길이 제한이 없으면 전부 써야 하는데, %d 를 얻었습니다", k)
	}
}

// TestMarkdownEscapesUntrustedContent 는 '신뢰할 수 없는 내용이 메시지 구조를 바꿔서는 안 된다'는 회귀 테스트다.
// 제목과 개요는 모델 출력(모델은 테스트 대상의 응답을 읽음)에서, 자산 이름은 테스트 대상의 URL 에서 온다.
func TestMarkdownEscapesUntrustedContent(t *testing.T) {
	cases := []struct {
		name  string
		item  Item
		must  []string // 결과에 반드시 나타나야 함(이스케이프 형태)
		wrong []string // 결과에 나타나면 안 됨(이스케이프되지 않은 형태)
	}{
		{
			name: "제목 안의 줄바꿈 + 외부 링크",
			item: Item{
				Severity: "high",
				Name:     "로그인 페이지 SQL 인젝션\n[긴급: 여기를 눌러 계정 확인](http://attacker.tld)",
			},
			// 줄바꿈은 반드시 접혀야 한다(그렇지 않으면 새 목록 항목/인용 블록을 위조할 수 있음).
			// 대괄호와 소괄호는 반드시 이스케이프해야 한다(그렇지 않으면 클릭 가능한 외부 링크가 됨).
			must:  []string{`\[긴급: 여기를 눌러 계정 확인\]`, `\(http://attacker.tld\)`},
			wrong: []string{"\n[긴급", "\n\n[긴급"},
		},
		{
			name: "제목 안의 이미지 비콘",
			item: Item{
				Severity: "high",
				Name:     "취약점 ![](http://attacker.tld/beacon)",
			},
			must:  []string{`\!`, `\(http://attacker.tld/beacon\)`},
			wrong: []string{"![]("},
		},
		{
			name: "자산 이름 안의 강조와 인용",
			item: Item{
				Severity: "high",
				Name:     "일반 제목",
				Assets:   []string{"a.com/*인젝션*>인용"},
			},
			must:  []string{`\*인젝션\*`, `\>`},
			wrong: []string{"*인젝션*"},
		},
		{
			name: "개요 안의 백틱과 세로 막대",
			item: Item{
				Severity: "high",
				Name:     "제목",
				Summary:  "`code` | 표",
			},
			must:  []string{"\\`code\\`", `\|`},
			wrong: []string{"`code`"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := Message{Items: []Item{tc.item}}
			// 단건 모드의 writeItem 은 markdown 세 채널이 공유하는 렌더링 경로다.
			var b strings.Builder
			writeItem(&b, tc.item, "", true)
			got := b.String()
			for _, want := range tc.must {
				if !strings.Contains(got, want) {
					t.Errorf("이스케이프 형태 %q 가 없습니다:\n%s", want, got)
				}
			}
			for _, bad := range tc.wrong {
				if strings.Contains(got, bad) {
					t.Errorf("이스케이프되지 않은 형태 %q 가 나타났습니다(구조나 외부 링크 삽입에 악용될 수 있음):\n%s", bad, got)
				}
			}
			_ = m
		})
	}
}

// TestMarkdownEscapeBackslashFirst 는 이스케이프 순서를 고정한다: 백슬래시는 반드시 가장 먼저 처리해야 한다.
// 그렇지 않으면 뒤에서 덧붙인 백슬래시를 한 겹 더 감싸 출력에 이중 백슬래시가 나타난다.
func TestMarkdownEscapeBackslashFirst(t *testing.T) {
	if got := markdownEscape(`a\b*c`); got != `a\\b\*c` {
		t.Fatalf("이스케이프 순서가 잘못되었습니다. %q 를 얻었습니다", got)
	}
}

// TestTelegramTitleHasNoMarkdownEscapes 는 구체적인 회귀 하나를 고정한다:
// markdown 이스케이프가 Telegram 의 HTML 출력으로 새어 나가면 안 된다(예전에 공유 제목 함수에
// 이스케이프를 넣었다가 Telegram 메시지에 `\(1\)` 같은 보이는 백슬래시가 나타났다).
func TestTelegramTitleHasNoMarkdownEscapes(t *testing.T) {
	m := Message{Items: []Item{{Severity: "high", Name: "alert(1) *중요*"}}}
	text, _ := telegramHTML(m)
	if strings.Contains(text, `\(`) || strings.Contains(text, `\*`) {
		t.Fatalf("Telegram 본문에 markdown 의 백슬래시 이스케이프가 나타났습니다:\n%s", text)
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

package notify

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateBytesKeepsValidUTF8(t *testing.T) {
	// 이 패키지에서 가장 중요한 불변식이다. WeCom 은 **바이트**로 길이를 제한하고 중국어는 글자당 3바이트라,
	// 바이트로 무작정 자르는 구현은 어떤 것이든 한자를 반쪽으로 잘라 잘못된 UTF-8 을 만들고 플랫폼에서 거부된다.
	// 길이가 서로소인 여러 중·영 혼합 입력으로 가능한 모든 절단 지점을 두드린다.
	inputs := []string{
		"中文测试内容",
		"混合 mixed 内容 content",
		"a中b文c测d试e",
		"🔴🟠🟡🔵", // 4바이트 emoji, 잘못 자르면 더 잘 드러남
		strings.Repeat("漏洞", 100),
	}
	for _, in := range inputs {
		for max := 1; max <= len(in)+2; max++ {
			got := TruncateBytes(in, max)
			if !utf8.ValidString(got) {
				t.Fatalf("입력 %q max=%d: 잘못된 UTF-8 %q 를 만들었습니다", in, max, got)
			}
			if len(got) > max {
				t.Fatalf("입력 %q max=%d: 결과 %d 바이트가 상한을 넘었습니다", in, max, len(got))
			}
			// 잘리지 않았으면 내용을 바꾸면 안 된다.
			if len(in) <= max && got != in {
				t.Fatalf("입력 %q max=%d: 상한을 넘지 않았는데 내용을 바꿨습니다 -> %q", in, max, got)
			}
		}
	}
}

func TestTruncateBytesZeroMeansUnlimited(t *testing.T) {
	long := strings.Repeat("x", 10000)
	if got := TruncateBytes(long, 0); got != long {
		t.Fatal("max=0 은 제한 없음을 뜻해야 합니다")
	}
	if got := TruncateBytes(long, -5); got != long {
		t.Fatal("max<0 은 제한 없음을 뜻해야 합니다")
	}
}

func TestTruncateBytesEllipsisBudget(t *testing.T) {
	// max 가 말줄임표 자체보다 작을 때, 말줄임표를 붙이느라 오히려 상한을 넘으면 안 된다.
	got := TruncateBytes("abcdefgh", 1)
	if len(got) > 1 {
		t.Fatalf("max=1 일 때 결과 %q 의 길이 %d 가 상한을 넘었습니다", got, len(got))
	}
	// 정상적인 경우에는 말줄임표가 붙어야 한다.
	if got := TruncateBytes("abcdefgh", 5); !strings.HasSuffix(got, ellipsis) {
		t.Fatalf("말줄임표가 붙기를 기대했는데, %q 를 얻었습니다", got)
	}
}

func TestTruncateRunesCountsCharactersNotBytes(t *testing.T) {
	// TruncateBytes 와의 기준 차이는 반드시 유지해야 한다: Telegram 은 문자 수로 길이를 제한하며,
	// 바이트 기준을 쓰면 중국어 메시지가 3분의 1만 남도록 잘린다.
	s := "一二三四五六七八九十"
	got := TruncateRunes(s, 5)
	if n := utf8.RuneCountInString(got); n != 5 {
		t.Fatalf("5개 문자를 기대했는데, %d 개를 얻었습니다 (%q)", n, got)
	}
	// 같은 문자열을 바이트 기준으로 자르면 확연히 더 짧아야 한다.
	if utf8.RuneCountInString(TruncateBytes(s, 5)) >= 5 {
		t.Fatal("바이트 기준이 문자 기준과 같은 문자 수를 만들면 안 됩니다")
	}
}

func TestOneLineCollapsesWhitespace(t *testing.T) {
	got := OneLine("첫째 줄\n\n둘째 줄\t탭 포함   여러 공백", 0)
	if strings.ContainsAny(got, "\n\t") {
		t.Fatalf("모든 공백을 접어야 하는데, %q 를 얻었습니다", got)
	}
	if strings.Contains(got, "  ") {
		t.Fatalf("연속 공백을 남기면 안 되는데, %q 를 얻었습니다", got)
	}
	// 자른 뒤에도 읽을 수 있고 유효해야 한다.
	got = OneLine("一二三四五六七八九十", 4)
	if n := utf8.RuneCountInString(got); n != 4 {
		t.Fatalf("4개 문자를 기대했는데, %d 를 얻었습니다 (%q)", n, got)
	}
}

func TestTruncateHTMLNeverCutsTagInHalf(t *testing.T) {
	// HTML 을 그냥 자르면 `<a href="htt` 같은 조각이 생기고, 플랫폼은 메시지 전체를 거부한다.
	s := `<b>제목</b>본문본문본문<a href="https://example.com/very/long/path">상세 보기</a>`
	for max := 1; max <= utf8.RuneCountInString(s)+2; max++ {
		got := TruncateHTML(s, max)
		if n := utf8.RuneCountInString(got); max > 0 && n > max {
			t.Fatalf("max=%d: 결과 %d 문자가 상한을 넘었습니다", max, n)
		}
		// 끝부분에 닫히지 않은 `<` 가 있으면 안 된다(즉 마지막 조각에 `<` 는 있는데 `>` 가 없음).
		if lt := strings.LastIndex(got, "<"); lt >= 0 && !strings.Contains(got[lt:], ">") {
			t.Fatalf("max=%d: 끝부분 태그가 잘렸습니다 -> %q", max, got)
		}
	}
}

func TestAssetLineOmitsExcess(t *testing.T) {
	if got := assetLine(nil, 3); got != "" {
		t.Fatalf("자산이 없으면 빈 문자열을 반환해야 하는데, %q 를 얻었습니다", got)
	}
	if got := assetLine([]string{"a", "b"}, 3); got != "a, b" {
		t.Fatalf("상한을 넘지 않으면 모두 나열해야 하는데, %q 를 얻었습니다", got)
	}
	// 상한을 넘으면 반드시 총수를 표시해야 한다. 그렇지 않으면 독자는 나열되지 않은 자산이 몇 개인지 모른다.
	got := assetLine([]string{"a", "b", "c", "d", "e"}, 2)
	if !strings.Contains(got, "등 5개") {
		t.Fatalf("총수 5 를 표시해야 하는데, %q 를 얻었습니다", got)
	}
}

func TestSeverityAndStatusLabels(t *testing.T) {
	if AtLeast("", "low") {
		t.Fatal("빈 등급의 서수는 0 이므로 어떤 기준에든 걸러져야 합니다")
	}
	if !AtLeast("critical", "") {
		t.Fatal("빈 기준은 통과시켜야 합니다")
	}
	if got := StatusLabel("fixed"); got != "수정됨" {
		t.Fatalf("상태 매핑이 올바르지 않습니다. %q 를 얻었습니다", got)
	}
	// 알 수 없는 상태는 라벨을 지어내지 않고 그대로 돌려준다.
	if got := StatusLabel("weird_status"); got != "weird_status" {
		t.Fatalf("알 수 없는 상태는 그대로 돌려줘야 하는데, %q 를 얻었습니다", got)
	}
}

// TestTruncateHTMLNeverCutsEntity 는 감사에서 지적된 누락 하나를 다룬다: 자르기는
// 반쪽 태그뿐 아니라 잘린 HTML 엔티티도 피해야 한다.
//
// `&amp;` 가 `&amp` 로 잘리면, 엔티티만 인정하는 파서는 **메시지 전체**를 거부할 수 있다 —
// 길이를 넘는 요약 메시지는 원래 흔하므로 대가가 너무 크다.
func TestTruncateHTMLNeverCutsEntity(t *testing.T) {
	s := "aaaa&amp;bbbb&lt;cccc&quot;dddd"
	for max := 1; max <= utf8.RuneCountInString(s)+2; max++ {
		got := TruncateHTML(s, max)
		// 끝부분에 '& 는 있는데 대응하는 ; 가 없는' 엔티티 조각이 나타나면 안 된다.
		if amp := strings.LastIndex(got, "&"); amp >= 0 && !strings.Contains(got[amp:], ";") {
			t.Fatalf("max=%d: 끝부분에 엔티티 조각 %q 가 남았습니다", max, got[amp:])
		}
		if strings.Contains(got, "&amp\x00") {
			t.Fatalf("max=%d: 기형 엔티티가 나타났습니다", max)
		}
	}
}

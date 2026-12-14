package notify

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// 이 파일은 범용 Webhook 템플릿의 **능력 경계**를 고정한다.
//
// 이곳은 패키지 전체에서 유일하게 '사용자가 제공한 문자열이 코드로 평가되는' 곳이므로, 무엇을 할 수 있고
// 무엇을 할 수 없는지 분명히 하고 테스트로 그 성질을 고정해야 한다 — 그렇지 않으면 나중에 누군가 무심코 템플릿 컨텍스트에
// 메서드를 추가하거나 FuncMap 에 readFile 을 넣는 순간 능력 범위가 조용히 넓어지는데, diff 상으로는
// 무해한 작은 함수 하나로 보일 뿐이다.

// TestTemplateContextHasNoMethods 가 가장 중요한 테스트다.
//
// text/template 은 내보낸 메서드를 호출한다({{.Foo}} 는 필드도 읽고 메서드도 호출한다). 그래서 템플릿 컨텍스트가
// 내보낸 메서드를 가진 **어떤** 타입에라도 닿으면, 그 메서드들을 템플릿 작성자에게 노출하는 셈이다.
// 이 기능의 컨텍스트는 일부러 모두 순수 데이터다(내보낸 필드만 있고 메서드는 0개).
//
// 이 테스트가 실패하면: 누군가 webhookTemplateData / webhookItem 에 메서드를 추가했다는 뜻이다.
// 통과시키기로 결정하기 전에, 그 메서드로 템플릿이 노출되면 안 되는 것을 읽을 수 있는지 먼저 따져 보라.
func TestTemplateContextHasNoMethods(t *testing.T) {
	for _, v := range []any{webhookTemplateData{}, webhookItem{}} {
		typ := reflect.TypeOf(v)
		if n := typ.NumMethod(); n != 0 {
			var names []string
			for i := 0; i < n; i++ {
				names = append(names, typ.Method(i).Name)
			}
			t.Fatalf("%s 가 %d 개의 메서드(%s)를 노출합니다: text/template 이 이를 호출할 수 있으므로, "+
				"이 메서드들의 능력을 템플릿 작성자에게 열어 주는 셈입니다", typ.Name(), n, strings.Join(names, ", "))
		}
	}
}

// TestTemplateFuncsAreMinimal 은 템플릿에 노출되는 함수 집합을 고정한다.
//
// FuncMap 에 함수가 하나 늘 때마다 능력이 하나 는다. 현재는 json / jsons 뿐이며, 값을 JSON 조각으로
// 직렬화하는 역할만 한다 — 파일을 읽을 수도, 요청을 보낼 수도, 명령을 실행할 수도 없다.
func TestTemplateFuncsAreMinimal(t *testing.T) {
	var got []string
	for name := range webhookTemplateFuncs {
		got = append(got, name)
	}
	sort.Strings(got)
	want := []string{"json", "jsons"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("템플릿 함수 집합이 바뀌었습니다: %v 를 얻었고, 기대값은 %v 입니다. 함수를 추가하기 전에 능력 범위를 넓히지 않는지 확인하세요"+
			"(파일 읽기/쓰기 불가, 네트워크 요청 불가, 명령 실행 불가)", got, want)
	}
}

// TestTemplateCannotReachUnknownData 는 템플릿 안의 범위 밖 접근을 다룬다:
// 존재하지 않는 것에 접근하면 무언가를 돌려주지 말고 반드시 실패해야 하며, 실패 메시지에 내부 데이터가 실려 나가면 안 된다.
func TestTemplateCannotReachUnknownData(t *testing.T) {
	_, err := renderWebhookBody(`{"x": {{.Environment}}, "y": {{.Env}}}`, singleMsg())
	if err == nil {
		t.Fatal("존재하지 않는 필드에 접근하면 오류를 내야 합니다")
	}
	// 오류에 템플릿 컨텍스트의 실제 내용(취약점 제목/개요)이 나타나면 안 된다.
	for _, leak := range []string{"SQL 인젝션", "파라미터 id"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("템플릿 오류가 메시지 내용 %q 를 노출했습니다: %v", leak, err)
		}
	}
}

// TestTemplateRenderFailsPermanently 템플릿을 잘못 쓴 것은 설정 오류이므로 재시도해도 저절로 낫지 않는다.
// 재시도 가능으로 판정되면, 잘못된 템플릿 하나 때문에 전송할 때마다 백오프 세 바퀴를 헛돈다.
func TestTemplateRenderFailsPermanently(t *testing.T) {
	cfg := map[string]any{
		"url":           "https://example.com/hook",
		"body_template": `{{.Items.`,
	}
	if err := (webhookChannel{}).Validate(cfg); err == nil {
		t.Fatal("템플릿 문법 오류는 저장 시점에 바로 막혀야 합니다")
	}
	// 검증을 우회해 바로 전송하더라도 반복 재시도가 아니라 반드시 영구 실패로 판정해야 한다.
	_, err := (webhookChannel{}).Send(context.Background(), cfg, singleMsg())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("잘못된 템플릿은 영구 실패로 판정해야 하는데, %v 를 얻었습니다", err)
	}
}

// TestTemplateCanOnlyProduceJSON 은 '템플릿 렌더링 결과는 반드시 올바른 JSON 이어야 한다'는 제약을 다룬다.
// 덤으로 '템플릿으로 순수 텍스트를 만들어 다른 프로토콜을 건드리는' 식의 용도도 막는다.
func TestTemplateCanOnlyProduceJSON(t *testing.T) {
	// 올바른 템플릿은 통과한다.
	ok := map[string]any{"url": "https://example.com/hook", "body_template": `{"t":{{json .Title}}}`}
	if err := (webhookChannel{}).Validate(ok); err != nil {
		t.Fatalf("올바른 템플릿은 검증을 통과해야 합니다: %v", err)
	}
	// JSON 이 아닌 결과가 렌더링되면 반드시 거부해야 한다(그대로 내보내지 말 것).
	bad := map[string]any{"url": "http://127.0.0.1:1/hook", "body_template": `not json {{.Count}}`}
	_, err := (webhookChannel{}).Send(context.Background(), bad, singleMsg())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("JSON 이 아닌 결과를 렌더링하면 영구 실패로 판정해야 하는데, %v 를 얻었습니다", err)
	}
	if !strings.Contains(err.Error(), "올바른 JSON") {
		t.Errorf("오류 메시지가 JSON 문제임을 밝혀야 하는데, %v 를 얻었습니다", err)
	}
}

package server

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Autumn-27/artex/selfupdate"
)

// releaseCache 는 GitHub 할당량을 보호하는 계층이다: 인증 없는 API 는 60 회/시간/IP 뿐인데,
// 상단 바의 "새 버전 있음" 알림은 페이지 전체 로드마다 한 번 조회한다. 캐시가 제 역할을 못 하면 사용자가 탭을 몇 개 더
// 열기만 해도 할당량이 바닥나, 정작 업데이트하려 할 때 조회가 안 된다.

func newTestCache(fetch func(context.Context, *http.Client) (*selfupdate.Release, error)) *releaseCache {
	return &releaseCache{fetch: fetch}
}

func TestReleaseCacheServesFromCache(t *testing.T) {
	calls := 0
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		calls++
		return &selfupdate.Release{TagName: "v0.3.8"}, nil
	})

	for range 5 {
		rel, err := c.get(t.Context(), nil, false)
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if rel.TagName != "v0.3.8" {
			t.Fatalf("TagName = %q", rel.TagName)
		}
	}
	if calls != 1 {
		t.Errorf("5 회 조회에서 원본 조회는 1 회여야 함, 실제 %d 회", calls)
	}
}

func TestReleaseCacheForceBypasses(t *testing.T) {
	calls := 0
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		calls++
		return &selfupdate.Release{TagName: "v0.3.8"}, nil
	})

	if _, err := c.get(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}
	// 사용자가 「업데이트 확인」을 누르면 실시간 결과를 받아야 한다. 그러지 않으면 막 배포된 버전은 캐시가 만료될 때까지 보이지 않는다.
	if _, err := c.get(t.Context(), nil, true); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("force 는 캐시를 우회해야 함, 원본 조회 2 회 기대, 실제 %d 회", calls)
	}
}

func TestReleaseCacheExpiresAfterTTL(t *testing.T) {
	calls := 0
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		calls++
		return &selfupdate.Release{TagName: "v0.3.8"}, nil
	})

	if _, err := c.get(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}
	// 저장 시각을 막 만료된 시점으로 당겨 TTL 만료를 흉내 낸다.
	c.at = time.Now().Add(-releaseTTL - time.Second)
	if _, err := c.get(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("TTL 만료 후 원본을 다시 조회해야 함, 2 회 기대, 실제 %d 회", calls)
	}
}

func TestReleaseCacheUsesShorterTTLForErrors(t *testing.T) {
	calls := 0
	c := newTestCache(func(context.Context, *http.Client) (*selfupdate.Release, error) {
		calls++
		return nil, errors.New("github 에 연결할 수 없음")
	})

	if _, err := c.get(t.Context(), nil, false); err == nil {
		t.Fatal("오류 반환을 기대함")
	}
	// 실패 결과도 잠깐 캐시해야 한다. 그러지 않으면 GitHub 에 연결할 수 없을 때 페이지 로드마다 타임아웃을 헛되이 기다린다.
	if _, err := c.get(t.Context(), nil, false); err == nil {
		t.Fatal("오류 반환을 기대함")
	}
	if calls != 1 {
		t.Errorf("오류는 짧게 캐시되어야 함, 원본 조회 1 회 기대, 실제 %d 회", calls)
	}

	// 단 오류 TTL 은 성공 TTL 보다 확실히 짧아야 네트워크 복구 후 빨리 스스로 회복된다.
	if releaseErrTTL >= releaseTTL {
		t.Fatalf("오류 TTL(%v)은 성공 TTL(%v)보다 짧아야 함", releaseErrTTL, releaseTTL)
	}
	c.at = time.Now().Add(-releaseErrTTL - time.Second)
	if _, err := c.get(t.Context(), nil, false); err == nil {
		t.Fatal("오류 반환을 기대함")
	}
	if calls != 2 {
		t.Errorf("오류 TTL 만료 후 재시도해야 함, 2 회 기대, 실제 %d 회", calls)
	}
}

func TestReleaseCacheDoesNotPoisonOnCallerCancel(t *testing.T) {
	good := &selfupdate.Release{TagName: "v0.3.8"}
	c := newTestCache(func(ctx context.Context, _ *http.Client) (*selfupdate.Release, error) {
		return good, nil
	})
	if _, err := c.get(t.Context(), nil, false); err != nil {
		t.Fatal(err)
	}

	// 방문자가 탭을 닫으면 요청이 취소된다. 그것은 GitHub 문제가 아니므로 "취소됨"을 절대
	// 캐시에 쓰면 안 된다 — 그러면 이후 30 분 동안 모든 방문자가 영문 모를 오류를 받게 된다.
	c.fetch = func(ctx context.Context, _ *http.Client) (*selfupdate.Release, error) {
		return nil, ctx.Err()
	}
	c.at = time.Now().Add(-releaseTTL - time.Second) // 캐시를 만료시켜 원본 조회를 강제

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.get(ctx, nil, false); err == nil {
		t.Fatal("호출자가 취소했으면 오류를 그대로 전달해야 함")
	}

	// 핵심 불변식: 취소된 그 호출은 아무 흔적도 남기지 않는다 — 캐시에 "취소됨" 오류도 없고,
	// 이전의 정상 결과도 그대로 유지된다.
	if c.err != nil {
		t.Fatalf("취소 오류는 캐시에 쓰이면 안 됨, 실제 %v", c.err)
	}
	if c.rel == nil || c.rel.TagName != "v0.3.8" {
		t.Fatalf("캐시는 이전 정상 결과를 유지해야 함, 실제 %+v", c.rel)
	}

	// 그 취소로 새 데이터를 얻지 못했으므로 다음 방문자는 원본을 다시 조회해야 하고 — 결과도 정상적으로 받아야 하며,
	// 이전 취소에 휘말리지 않아야 한다.
	c.fetch = func(context.Context, *http.Client) (*selfupdate.Release, error) {
		return good, nil
	}
	rel, err := c.get(t.Context(), nil, false)
	if err != nil {
		t.Fatalf("취소 후의 정상 요청은 오류가 나면 안 됨: %v", err)
	}
	if rel == nil || rel.TagName != "v0.3.8" {
		t.Fatalf("정상 결과를 받아야 함, 실제 %+v", rel)
	}
}

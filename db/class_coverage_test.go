package db

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestDimensionsForAsset(t *testing.T) {
	keys := func(dims []testDimension) []string {
		out := make([]string, 0, len(dims))
		for _, dim := range dims {
			out = append(out, dim.key)
		}
		return out
	}
	cases := []struct {
		name                       string
		assetType, url, serviceTyp string
		want                       string
	}{
		{"http service", "service", "https://shop.example.test", "http", "auth,authz,injection,xss,ssrf,file,logic,exposure"},
		{"endpoint", "endpoint", "https://shop.example.test/api/orders", "", "authz,injection,xss,ssrf,file,logic"},
		{"app", "app", "", "", "auth,authz,logic,exposure"},
		{"ip host", "ip", "", "", "service,exposure"},
		{"subdomain without url", "subdomain", "", "", "service,exposure"},
	}
	for _, c := range cases {
		if got := strings.Join(keys(dimensionsForAsset(c.assetType, c.url, c.serviceTyp)), ","); got != c.want {
			t.Fatalf("%s: dimensions = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestTestedDimensions(t *testing.T) {
	webDims := dimensionsForAsset("service", "https://shop.example.test", "http")
	cases := []struct {
		text    string
		want    []string
		mustNot []string
	}{
		{"SQL 인젝션 테스트함, 발견되지 않음", []string{"injection"}, nil},
		{"found an IDOR and a stored XSS", []string{"authz", "xss"}, nil},
		{"source code review only", nil, []string{"injection"}},
		{"description of the page", nil, []string{"xss"}},
		{"SSRF via 169.254.169.254 metadata", []string{"ssrf"}, nil},
	}
	for _, c := range cases {
		got := testedDimensions(c.text, webDims)
		set := map[string]bool{}
		for _, key := range got {
			set[key] = true
		}
		for _, want := range c.want {
			if !set[want] {
				t.Fatalf("%q: missing %q in %v", c.text, want, got)
			}
		}
		for _, avoid := range c.mustNot {
			if set[avoid] {
				t.Fatalf("%q: unexpected %q in %v", c.text, avoid, got)
			}
		}
	}
}

// TestTaskClassCoverage exercises the matrix end to end: scope selects the
// assets, a fact attests one dimension and a finding another, and the remaining
// web dimensions stay in Missing. Negative facts count as tested by design.
func TestTaskClassCoverage(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) - skipping", err)
	}
	defer d.Close()

	task, err := d.CreateTask("class coverage", "cover the login flow", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	assets := d.Assets()
	host := fmt.Sprintf("coverage-%d.example.test", time.Now().UnixNano())
	webURL := "https://" + host + "/login"
	webID, err := assets.UpsertHTTPService(UpsertHTTPServiceReq{URL: webURL, TaskID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := assets.AddAutoScope(task.ID, "service", host, webURL, ""); err != nil {
		t.Fatal(err)
	}
	ipID, err := assets.UpsertIP(UpsertIPReq{IP: "203.0.113.77", TaskID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := assets.AddAutoScope(task.ID, "ip", "", "", "203.0.113.77"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM findings WHERE task_id=$1`, task.ID)
		_, _ = d.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID)
		_, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, task.ExplorationID)
		_, _ = d.Exec(`DELETE FROM assets WHERE id IN ($1,$2)`, webID, ipID)
		_, _ = d.Exec(`DELETE FROM assets WHERE domain=$1`, host)
	})

	store := d.Exploration(task.ExplorationID)
	if _, err := store.AddNode(KindFact, map[string]any{
		"summary": "SQL 인젝션 테스트함, 발견되지 않음", "detail": "sqlmap on /login returned no injectable parameter",
		"confidence": "observed",
	}, 0, "confirmed", "worker", []int64{webID}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordFinding(context.Background(), RecordFindingInput{
		TaskID: task.ID, ExplorationID: task.ExplorationID,
		VulnClass: "권한 우회 접근", Name: "IDOR in order lookup", Severity: SeverityHigh,
		Summary: "order id is not scoped to the caller", Worker: "worker",
		AssetIDs: []int64{webID},
	}); err != nil {
		t.Fatal(err)
	}

	cov, err := assets.TaskClassCoverage(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	// UpsertHTTPService also derives the subdomain asset, which the subdomain scope
	// pulls in: the web service, the derived subdomain, and the raw IP.
	if cov.AssetsTotal != 3 {
		t.Fatalf("assets total = %d, want 3 (%+v)", cov.AssetsTotal, cov)
	}
	if cov.AssetsWithGaps != 3 || len(cov.Assets) != 3 {
		t.Fatalf("assets with gaps = %d / %d, want 3 (%+v)", cov.AssetsWithGaps, len(cov.Assets), cov.Assets)
	}
	byID := map[int64]AssetClassCoverage{}
	for _, asset := range cov.Assets {
		byID[asset.AssetID] = asset
	}
	web := byID[webID]
	if !containsClass(web.Tested, "injection") || !containsClass(web.Tested, "authz") {
		t.Fatalf("web tested = %v, want injection+authz", web.Tested)
	}
	if containsClass(web.Missing, "injection") || containsClass(web.Missing, "authz") {
		t.Fatalf("web missing still contains attested dimensions: %v", web.Missing)
	}
	if !containsClass(web.Missing, "xss") || !containsClass(web.Missing, "ssrf") {
		t.Fatalf("web missing = %v, want xss+ssrf", web.Missing)
	}
	hostAsset := byID[ipID]
	if len(hostAsset.Tested) != 0 || !containsClass(hostAsset.Missing, "service") || !containsClass(hostAsset.Missing, "exposure") {
		t.Fatalf("host asset coverage = %+v", hostAsset)
	}
	for _, dim := range cov.Dimensions {
		switch dim.Key {
		case "injection", "authz":
			if dim.Tested != 1 {
				t.Fatalf("dimension %s tested = %d, want 1", dim.Key, dim.Tested)
			}
		}
	}
}

func containsClass(classes []string, want string) bool {
	for _, class := range classes {
		if class == want {
			return true
		}
	}
	return false
}

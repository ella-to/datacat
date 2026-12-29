package report

import (
	"strings"
	"testing"
	"time"

	"ella.to/datacat/internal/logparse"
	"ella.to/datacat/internal/query"
	"ella.to/datacat/internal/source"
	"ella.to/datacat/internal/store"
)

func load(t *testing.T, lines ...string) *store.Store {
	t.Helper()
	p, err := logparse.NewParser("auto")
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(100_000)
	var batch []logparse.Record
	for _, l := range lines {
		var r logparse.Record
		if err := p.Parse(l, &r); err != nil {
			t.Fatalf("%s: %v", l, err)
		}
		batch = append(batch, r)
	}
	st.Add(batch)
	return st
}

func TestReport(t *testing.T) {
	st := load(t, source.DemoLines(20_000, 3*time.Hour)...)
	txt := Build(st, Options{Title: "prod", Sources: []source.Snapshot{{Name: "web1", State: source.Streaming, Lines: 20_000, Bad: 3}}})
	for _, want := range []string{"# Access log report: prod", "web1, streaming, 20000 lines read, 3 did not parse",
		"## Totals", "## Over time", "## By domain", "## Slowest endpoints", "185.220.101.7", "/v1/orders", "## Latest 5xx log lines"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(txt, "Not logged") || strings.Contains(txt, "Countries") {
		t.Errorf("unexpected section:\n%s", txt)
	}

	f, _ := query.ParseFilter("host = blog.example.com")
	txt = Build(st, Options{Filter: f, FilterBy: "host = blog.example.com"})
	if !strings.Contains(txt, "Filter: host = blog.example.com") || strings.Contains(txt, "/v1/orders") {
		t.Errorf("filter not applied:\n%s", txt)
	}
}

func TestReportWithoutTimingOrDomain(t *testing.T) {
	st := load(t,
		`1.1.1.1 - - [27/Nov/2026:10:00:01 +0000] "GET /a?token=s3cret&x=1 HTTP/1.1" 500 10 "https://e.com/?key=s3cret" "curl/8"`,
		`1.1.1.2 - - [27/Nov/2026:10:05:01 +0000] "GET /b HTTP/1.1" 200 10 "-" "curl/8"`)
	txt := Build(st, Options{})
	if !strings.Contains(txt, "Not logged: request time") || !strings.Contains(txt, "Not logged: domain") {
		t.Errorf("missing fields not mentioned:\n%s", txt)
	}
	if strings.Contains(txt, "p95(rt)") || strings.Contains(txt, "By domain") {
		t.Errorf("shows fields that are not logged:\n%s", txt)
	}
	if strings.Contains(txt, "s3cret") || !strings.Contains(txt, "/a?token=***&x=***") {
		t.Errorf("query string values not masked:\n%s", txt)
	}
}

func TestEmptyReport(t *testing.T) {
	txt := Build(store.New(10), Options{Title: "x", Sources: []source.Snapshot{{Name: "web1", State: source.Failed, Err: "no route"}}})
	if !strings.Contains(txt, "No records loaded yet") || !strings.Contains(txt, "no route") {
		t.Error(txt)
	}
}

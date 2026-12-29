package query

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"ella.to/datacat/internal/logparse"
	"ella.to/datacat/internal/store"
)

func mkStore(t *testing.T, lines ...string) *store.Store {
	t.Helper()
	p, _ := logparse.NewParser("datacat")
	s := store.New(1000)
	var batch []logparse.Record
	for _, l := range lines {
		var r logparse.Record
		if err := p.Parse(l, &r); err != nil {
			t.Fatalf("%s: %v", l, err)
		}
		batch = append(batch, r)
	}
	s.Add(batch)
	return s
}

func line(ts, method, path string, status int, host string, rt float64) string {
	return `1.1.1.1 - - [26/Nov/2026:` + ts + ` +0000] "` + method + ` ` + path + ` HTTP/1.1" ` + itoa(status) + ` 100 "-" "Mozilla/5.0 Chrome" "` + host + `" ` + ftoa(rt) + ` -`
}

func itoa(n int) string     { return strconv.Itoa(n) }
func ftoa(f float64) string { return strconv.FormatFloat(f, 'f', 3, 64) }

func run(t *testing.T, s *store.Store, q string) *Result {
	t.Helper()
	pq, err := Parse(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return Exec(s, pq, Options{Buckets: 10})
}

func TestQueries(t *testing.T) {
	s := mkStore(t,
		line("10:00:00", "GET", "/a", 200, "x.com", 0.5),
		line("10:00:10", "GET", "/a", 200, "x.com", 0.5),
		line("10:00:20", "POST", "/b", 500, "y.com", 0.5),
		line("10:00:30", "GET", "/wp-login.php", 404, "y.com", 0.5),
		line("10:00:40", "GET", "/a", 503, "y.com", 0.5),
	)
	cases := []struct {
		q    string
		want float64
	}{
		{"count", 5},
		{"status >= 500 | count", 2},
		{"status = 5xx | count", 2},
		{"status != 5xx count", 3}, // stage without a pipe
		{"status = 404 | top ip", 1},
		{"host = y.com and not method = POST | count", 2},
		{"method in (POST, PUT) | count", 1},
		{`path = "/w*"` + " | count", 1},
		{`path ~ "^/a$" or status = 404 | count`, 4},
		{"wp-login | count", 1},
		{"(host = x.com or host = y.com) status < 400 | count", 2},
		{"stats pct(status >= 500)", 40},
		{"stats distinct(path)", 3},
		{"stats sum(bytes)", 500},
		{"stats p50(rt)", 0.5},
	}
	for _, c := range cases {
		r := run(t, s, c.q)
		if got := r.Rows[0].Vals[0]; got != c.want {
			t.Errorf("%s = %v, want %v", c.q, got, c.want)
		}
	}

	r := run(t, s, "top host")
	if len(r.Rows) != 2 || r.Rows[0].Key != "y.com" || r.Rows[0].Vals[0] != 3 || r.Total[0] != 5 {
		t.Fatalf("top host: %+v", r)
	}
	r = run(t, s, "timeseries by class every 10s")
	if len(r.Series) != 3 || r.Step != int64(10*time.Second) {
		t.Fatalf("timeseries: %+v", r)
	}
	var sum float64
	for _, ser := range r.Series {
		for _, v := range ser.Vals {
			sum += v
		}
	}
	if sum != 5 {
		t.Fatalf("timeseries sum %v", sum)
	}
	r = run(t, s, "trend host")
	if len(r.Rows) != 1 || r.Rows[0].Key != "y.com" {
		t.Fatalf("trend: %+v", r.Rows)
	}
	r = run(t, s, "status >= 400 | tail 2")
	if len(r.Lines) != 2 || !strings.Contains(r.Lines[0].Raw, "503") {
		t.Fatalf("tail: %+v", r.Lines)
	}
}

func TestParseErrors(t *testing.T) {
	for _, q := range []string{"status >", "top", "stats p95(path)", "count | status = 1", "timeseries every x", `path ~ "("`, "stats pct(status"} {
		if _, err := Parse(q); err == nil {
			t.Errorf("%q: expected error", q)
		}
	}
}

// Queries come from half-typed filter boxes and from MCP clients; none may
// panic, whatever they contain.
func TestNoPanics(t *testing.T) {
	s := mkStore(t, line("10:00:00", "GET", "/a", 200, "x.com", 0.5), line("10:05:00", "GET", "/b", 500, "x.com", 0.5))
	words := []string{"status", "in", "(", ")", ",", "500", "-5", "0", "=", ">=", "~", "!", "not", "and", "or", "|", "*", "path",
		"count", "stats", "top", "timeseries", "trend", "tail", "by", "limit", "every", "1m", "p95", "pct", "asc", "down", `"x"`}
	try := func(q string) {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("%q: panic: %v", q, r)
			}
		}()
		if pq, err := Parse(q); err == nil {
			Exec(s, pq, Options{})
		}
	}
	for _, a := range words {
		try(a)
		for _, b := range words {
			try(a + " " + b)
			for _, c := range words {
				try(a + " " + b + " " + c)
				try("status in " + a + " " + b + " " + c)
				try("stats " + a + " " + b + " " + c)
			}
		}
	}
	for _, q := range []string{"top path -5", "top path 0", "tail limit 0"} {
		if _, err := Parse(q); err == nil {
			t.Errorf("%q: expected error", q)
		}
	}
}

// A chart zoomed to a range keeps it after those records were evicted.
func TestRangeOlderThanData(t *testing.T) {
	s := mkStore(t, line("10:00:00", "GET", "/a", 200, "x.com", 0.5), line("10:05:00", "GET", "/b", 500, "x.com", 0.5))
	old := s.Info().MinT - int64(time.Hour)
	for _, src := range []string{"count", "top path", "timeseries by path", "trend path", "tail"} {
		q, err := Parse(src)
		if err != nil {
			t.Fatal(err)
		}
		if r := Exec(s, q, Options{From: old, To: old + int64(time.Minute)}); r.Matched != 0 {
			t.Errorf("%s: matched %d records outside the range", src, r.Matched)
		}
	}
}

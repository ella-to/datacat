package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"ella.to/datacat/internal/logparse"
	"ella.to/datacat/internal/source"
	"ella.to/datacat/internal/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func start(t *testing.T, token string) *Server {
	t.Helper()
	p, _ := logparse.NewParser("auto")
	st := store.New(100_000)
	var batch []logparse.Record
	for _, l := range source.DemoLines(20_000, 3*time.Hour) {
		var r logparse.Record
		if err := p.Parse(l, &r); err != nil {
			t.Fatal(err)
		}
		batch = append(batch, r)
	}
	st.Add(batch)
	s, err := New(Config{Addr: "0", Token: token, Title: "prod", Filter: "bot = no", Store: st, Sources: func() []source.Snapshot {
		return []source.Snapshot{{Name: "web1", State: source.Streaming, Lines: 20_000, Format: "datacat"}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return s
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, s *Server, token string) (*mcp.ClientSession, error) {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	tr := &mcp.StreamableClientTransport{Endpoint: s.URL()}
	if token != "" {
		tr.HTTPClient = &http.Client{Transport: bearer(token)}
	}
	cs, err := c.Connect(t.Context(), tr, nil)
	if err == nil {
		t.Cleanup(func() { cs.Close() })
	}
	return cs, err
}

func TestTools(t *testing.T) {
	s := start(t, "")
	cs, err := connect(t, s, "")
	if err != nil {
		t.Fatal(err)
	}
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil || len(tools.Tools) != 3 {
		t.Fatalf("tools: %v %v", tools, err)
	}
	for _, tl := range tools.Tools {
		if n := len(tl.Description); n > 4096 {
			t.Errorf("%s: description of %d bytes gets cut by Claude Code", tl.Name, n)
		}
		if !tl.Annotations.ReadOnlyHint {
			t.Errorf("%s: not marked read-only", tl.Name)
		}
	}
	if len(instructions) > 4096 {
		t.Error("instructions too long")
	}

	const wantErr = true
	cases := []struct {
		tool  string
		args  map[string]any
		want  string
		isErr bool
	}{
		{"summary", nil, "## Failing paths", false},
		{"summary", map[string]any{"filter": "host = blog.example.com", "window": "1h"}, "Filter: host = blog.example.com", false},
		{"summary", map[string]any{"filter": "top path"}, "can't contain a stage", wantErr},
		{"status", nil, "Source web1: streaming, 20000 lines", false},
		{"status", nil, "Field rt (request time, from $request_time): logged", false},
		{"status", nil, "bot = no", false},
		{"query", map[string]any{"query": "count"}, "20000", false},
		{"query", map[string]any{"query": "top path 3"}, "the first 3 are shown", false},
		{"query", map[string]any{"query": "timeseries by host", "window": "30m"}, "api.example.com", false},
		{"query", map[string]any{"query": "status = 404 | tail 3"}, `" 404 `, false},
		{"query", map[string]any{"query": "tail 5000"}, "older ones left out for length", false},
		{"query", map[string]any{"query": "timeseries by ip every 6s limit 40"}, "cut here", false},
		{"query", map[string]any{"query": "status = 299 | top path"}, "0 matching requests", false},
		{"query", map[string]any{"query": "top country"}, "IP locations are off", false},
		{"query", map[string]any{"query": "status in"}, "expected (", wantErr},
		{"query", map[string]any{"query": "count", "window": "soon"}, "not a duration", wantErr},
		{"query", map[string]any{"query": "count", "to": "2001-01-01"}, "records in memory span", wantErr},
		{"query", map[string]any{"query": "count", "from": "2101-01-01"}, "records in memory span", wantErr},
		{"query", map[string]any{"query": "count", "from": time.Now().Add(-time.Hour).Format(time.RFC3339), "to": time.Now().Add(-2 * time.Hour).Format(time.RFC3339)}, "is after to", wantErr},
		{"query", map[string]any{}, "query", wantErr},
	}
	for _, c := range cases {
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: c.tool, Arguments: c.args})
		if err != nil {
			t.Errorf("%s %v: %v", c.tool, c.args, err)
			continue
		}
		txt := res.Content[0].(*mcp.TextContent).Text
		if res.IsError != c.isErr || !strings.Contains(txt, c.want) {
			t.Errorf("%s %v: error=%v, want %q in\n%.600s", c.tool, c.args, res.IsError, c.want, txt)
		}
		if len(txt) > 50_000 {
			t.Errorf("%s %v: result of %d bytes", c.tool, c.args, len(txt))
		}
	}
	if s.Calls() == 0 {
		t.Error("calls not counted")
	}

	p, err := cs.GetPrompt(t.Context(), &mcp.GetPromptParams{Name: "investigate", Arguments: map[string]string{"focus": "slow checkout"}})
	if err != nil || !strings.Contains(p.Messages[0].Content.(*mcp.TextContent).Text, "Focus on: slow checkout") {
		t.Errorf("prompt: %+v %v", p, err)
	}
}

func TestRange(t *testing.T) {
	st := store.New(10)
	t0 := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	st.Add([]logparse.Record{{Time: t0.UnixNano()}, {Time: t0.Add(2 * time.Hour).UnixNano()}})
	s := &Server{cfg: Config{Store: st}}
	for _, c := range []struct {
		in       scope
		from, to time.Duration // after t0
	}{
		{scope{}, 0, 2 * time.Hour},
		{scope{Window: "30m"}, 90 * time.Minute, 2 * time.Hour},
		{scope{Window: "7d"}, 0, 2 * time.Hour},
		{scope{Window: "30m", To: "2026-11-27T11:00:00Z"}, 30 * time.Minute, time.Hour},
		{scope{From: "2026-11-27T10:15:00Z", To: "2026-11-27T10:20:00Z", Window: "1h"}, 15 * time.Minute, 20 * time.Minute},
	} {
		from, to, err := s.resolve(c.in)
		if err != nil || from != t0.Add(c.from).UnixNano() || to != t0.Add(c.to).UnixNano() {
			t.Errorf("%+v: %s to %s, %v", c.in, stamp(from), stamp(to), err)
		}
	}
}

func TestMissingFieldNote(t *testing.T) {
	st := store.New(10)
	st.Add([]logparse.Record{{Time: 1e18, Path: "/a", Status: 200, RT: -1, URT: -1}})
	s := &Server{cfg: Config{Store: st}}
	for q, want := range map[string]bool{"stats p95(rt)": true, "rt > 1s | tail": true, "top host": true, "top path": false} {
		txt, err := s.query(queryArgs{Query: q})
		if err != nil || strings.Contains(txt, "these logs have no") != want {
			t.Errorf("%s: %v\n%s", q, err, txt)
		}
	}
}

func TestAccess(t *testing.T) {
	if s, err := New(Config{Addr: "0.0.0.0:0"}); err == nil {
		s.ln.Close()
		t.Error("listens on every interface without a token")
	}

	s := start(t, "sesame")
	if _, err := connect(t, s, "wrong"); err == nil {
		t.Error("wrong token accepted")
	}
	cs, err := connect(t, s, "sesame")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.ListTools(t.Context(), nil); err != nil {
		t.Error(err)
	}

	// a web page must not get through the user's browser, neither directly
	// nor by pointing its own host name at 127.0.0.1
	open := start(t, "")
	post := func(host, origin string) int {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
		r, _ := http.NewRequest("POST", open.URL(), strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		if host != "" {
			r.Host = host
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if c := post("", ""); c != 200 {
		t.Errorf("plain request: %d", c)
	}
	if c := post("", "https://evil.example"); c != 403 {
		t.Errorf("cross-origin request: %d", c)
	}
	if c := post("evil.example", "http://evil.example"); c != 403 {
		t.Errorf("rebound host: %d", c)
	}
}

func TestPortInUse(t *testing.T) {
	s := start(t, "")
	addr := strings.TrimSuffix(strings.TrimPrefix(s.URL(), "http://"), "/mcp")
	if _, err := New(Config{Addr: addr}); err == nil || !strings.Contains(fmt.Sprint(err), "-mcp=PORT") {
		t.Errorf("err = %v", err)
	}
}

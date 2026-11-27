package ui

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"ella.to/datacat/internal/config"
	"ella.to/datacat/internal/logparse"
	"ella.to/datacat/internal/source"
	"ella.to/datacat/internal/store"
	"ella.to/microui"
	"ella.to/microui/renderer"
)

type harness struct {
	t    *testing.T
	term *renderer.Terminal
	ctx  *microui.Context
	app  *App
}

func newHarness(t *testing.T, w, h int, cfg *config.Config) *harness {
	t.Helper()
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	st := store.New(cfg.MaxRecords)
	p, _ := logparse.NewParser("auto")
	var batch []logparse.Record
	for _, l := range source.DemoLines(50000, 3*time.Hour) {
		var r logparse.Record
		if err := p.Parse(l, &r); err != nil {
			t.Fatal(err)
		}
		r.Source = "demo"
		batch = append(batch, r)
	}
	st.Add(batch)
	term := renderer.NewHeadless(w, h)
	ctx := microui.New()
	renderer.Connect(ctx, term)
	style := term.Style()
	ctx.Style = &style
	app := New(cfg, st, nil, term.Size, func() {})
	app.Setup(ctx)
	return &harness{t: t, term: term, ctx: ctx, app: app}
}

func (h *harness) frame() {
	h.ctx.Begin()
	h.app.UI(h.ctx)
	h.ctx.End()
	renderer.Draw(h.term, h.ctx, h.term.BG)
}

// settle renders, lets the worker compute, renders again.
func (h *harness) settle() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.app.Work(ctx); close(done) }()
	for range 4 {
		h.frame()
		h.app.update(func(*view) {})
		time.Sleep(150 * time.Millisecond)
	}
	h.frame()
	cancel()
	<-done
}

func (h *harness) click(x, y int) {
	h.ctx.InputMouseMove(x, y)
	h.frame()
	h.ctx.InputMouseMove(x, y)
	h.frame()
	h.ctx.InputMouseDown(x, y, microui.MouseLeft)
	h.frame()
	h.ctx.InputMouseUp(x, y, microui.MouseLeft)
	h.frame()
}

func (h *harness) dump(name string) string {
	txt := h.term.Text()
	if os.Getenv("DATACAT_DUMP") != "" {
		os.WriteFile(os.Getenv("DATACAT_DUMP")+"/"+name+".txt", []byte(txt), 0o644)
	}
	return txt
}

func TestEveryTabRenders(t *testing.T) {
	h := newHarness(t, 160, 48, &config.Config{Window: "all"})
	for i, tab := range h.app.tabs {
		h.app.setTab(i)
		h.settle()
		txt := h.dump(tab.Name)
		if !strings.Contains(txt, tab.Name) {
			t.Errorf("tab %s missing its name", tab.Name)
		}
		for _, w := range tabWidgets(&h.app.tabs[i]) {
			if w.Title != "" && w.Title != "Result" && !strings.Contains(txt, w.Title[:min(len(w.Title), 10)]) {
				t.Errorf("tab %s: widget %q not drawn", tab.Name, w.Title)
			}
		}
	}
}

func TestDrillDownFromTable(t *testing.T) {
	h := newHarness(t, 160, 48, &config.Config{Window: "all"})
	h.settle()
	lines := strings.Split(h.term.Text(), "\n")
	for y, l := range lines {
		if x := strings.Index(l, "api.example.com"); x >= 0 && strings.Contains(l, "%") {
			h.click(len([]rune(l[:x]))+2, y)
			break
		}
	}
	if h.app.filterText != `host = "api.example.com"` {
		t.Fatalf("filter = %q", h.app.filterText)
	}
	h.settle()
	h.dump("drilled")
}

func TestExplore(t *testing.T) {
	h := newHarness(t, 140, 40, &config.Config{Window: "all"})
	h.app.setTab(len(h.app.tabs) - 1)
	h.settle()
	if !strings.Contains(h.term.Text(), "Examples") {
		t.Fatal(h.term.Text())
	}
	h.app.queryText = "stats count, p95(rt) by host"
	h.app.runExplore()
	h.settle()
	txt := h.dump("explore")
	if !strings.Contains(txt, "api.example.com") || !strings.Contains(txt, "p95(rt)") {
		t.Fatal(txt)
	}
	h.app.queryText = "top"
	h.app.runExplore()
	h.settle()
	if !strings.Contains(h.term.Text(), "top needs a field") {
		t.Fatal(h.term.Text())
	}
}

// Package ui is datacat's terminal dashboard, built on ella.to/microui.
//
// Threads: the UI goroutine owns every App field except those under mu.
// A worker goroutine recomputes the active tab's widgets whenever the data,
// the window, the filter or a widget's width changes, and publishes results
// under mu. Sources write to the store on their own goroutines.
package ui

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"ella.to/datacat/internal/clipboard"
	"ella.to/datacat/internal/config"
	"ella.to/datacat/internal/query"
	"ella.to/datacat/internal/source"
	"ella.to/datacat/internal/store"
	"ella.to/microui"
)

var windows = []string{"5m", "15m", "1h", "6h", "24h", "7d", "all"}

// view is what the worker should compute; guarded by App.mu.
type view struct {
	gen     uint64
	widgets []*config.Widget
	window  time.Duration // <= 0: everything
	filter  query.Expr
	widths  map[*config.Widget]int
	paused  bool
	zoom    [2]int64 // absolute unix-ns range picked on a chart; zero: follow window

	report   bool   // the Report tab is open: write the report too
	filterBy string // filter's source text, for the report's heading
}

// App is the dashboard.
type App struct {
	cfg     *config.Config
	store   *store.Store
	runners []*source.Runner
	size    func() (int, int)
	quit    func()
	refresh time.Duration

	tabs    []config.Tab
	active  int
	win     int
	paused  bool
	explore *config.Widget
	zoom    [2]int64 // see view.zoom
	drag    struct { // chart range selection in progress
		w  *config.Widget
		x0 int // plot column where the drag started
	}

	filterText string
	filterErr  string
	filterID   microui.ID
	queryText  string
	queryID    microui.ID
	history    []string

	colors map[*config.Widget]map[string]int // series name -> palette slot, so color follows the entity
	widths map[*config.Widget]int            // measured this frame
	kick   chan struct{}

	mcpURL   string // "" when the MCP server is off
	mcpCalls func() uint64

	copyText func(string) (viaTerminal bool, err error)
	copied   string // outcome of the last copy, shown on the Report tab
	copiedAt time.Time

	mu      sync.Mutex
	view    view
	report  []string // the Report tab's text, by line
	results map[*config.Widget]*query.Result
	busy    time.Duration // last worker pass duration
}

// New builds the dashboard. size reports the terminal size; quit stops it.
func New(cfg *config.Config, st *store.Store, runners []*source.Runner, size func() (int, int), quit func()) *App {
	refresh, _ := query.ParseDuration(cfg.Refresh)
	a := &App{
		cfg: cfg, store: st, runners: runners, size: size, quit: quit,
		refresh:  refresh,
		colors:   map[*config.Widget]map[string]int{},
		widths:   map[*config.Widget]int{},
		kick:     make(chan struct{}, 1),
		results:  map[*config.Widget]*query.Result{},
		copyText: func(s string) (bool, error) { return clipboard.Copy(s, os.Stdout) },
	}
	a.tabs = append(a.tabs, cfg.Tabs...)
	a.tabs = append(a.tabs, config.Tab{Name: "Report"})
	a.tabs = append(a.tabs, config.Tab{Name: "Explore", Rows: []config.Row{{Widgets: []config.Widget{{Title: "Result"}}}}})
	a.explore = &a.tabs[len(a.tabs)-1].Rows[0].Widgets[0]
	a.win = 2
	for i, w := range windows {
		if w == cfg.Window {
			a.win = i
		}
	}
	a.filterText = cfg.Filter
	f, _ := query.ParseFilter(cfg.Filter)
	a.view = view{filter: f, filterBy: cfg.Filter, window: windowDur(windows[a.win]), widths: map[*config.Widget]int{}}
	a.view.widgets = tabWidgets(&a.tabs[0])
	return a
}

// SetMCP tells the dashboard that an MCP server runs at url, so it can show
// how to connect and how many calls it served.
func (a *App) SetMCP(url string, calls func() uint64) { a.mcpURL, a.mcpCalls = url, calls }

func windowDur(s string) time.Duration {
	if s == "all" {
		return 0
	}
	d, _ := query.ParseDuration(s)
	return d
}

func tabWidgets(t *config.Tab) []*config.Widget {
	var ws []*config.Widget
	for ri := range t.Rows {
		for wi := range t.Rows[ri].Widgets {
			ws = append(ws, &t.Rows[ri].Widgets[wi])
		}
	}
	return ws
}

// update changes the view and wakes the worker.
func (a *App) update(fn func(v *view)) {
	a.mu.Lock()
	fn(&a.view)
	a.view.gen++
	a.mu.Unlock()
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// ---- worker ----------------------------------------------------------------

// Work recomputes widgets until ctx is done. Run it on its own goroutine.
func (a *App) Work(ctx context.Context) {
	t := time.NewTicker(a.refresh)
	defer t.Stop()
	var lastGen, lastVer, lastGeo uint64 = ^uint64(0), ^uint64(0), ^uint64(0)
	var nextReport time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.kick:
		}
		a.mu.Lock()
		v := a.view
		widths := make(map[*config.Widget]int, len(v.widths))
		for k, w := range v.widths {
			widths[k] = w
		}
		a.mu.Unlock()
		info := a.store.Info()
		geoVer := query.Geo().Version() // new locations change geo widgets without new records
		if v.paused && v.gen == lastGen || v.gen == lastGen && info.Version == lastVer && geoVer == lastGeo {
			continue
		}
		if v.report && v.gen == lastGen && time.Now().Before(nextReport) {
			continue
		}
		start := time.Now()
		out := make(map[*config.Widget]*query.Result, len(v.widgets))
		for _, w := range v.widgets {
			if w.Compiled == nil {
				continue
			}
			o := query.Options{Global: v.filter, Buckets: max(widths[w], 10)}
			win := v.window
			if w.Win != 0 {
				win = w.Win
			}
			o.From, o.To = v.span(win, info)
			out[w] = query.Exec(a.store, w.Compiled, o)
		}
		var rep []string
		if v.report {
			rep = a.buildReport(v, info)
			if info.Len > 0 {
				nextReport = time.Now().Add(reportEvery)
			}
		}
		a.mu.Lock()
		for k, r := range out {
			a.results[k] = r
		}
		if rep != nil {
			a.report = rep
		}
		a.busy = time.Since(start)
		a.mu.Unlock()
		lastGen, lastVer, lastGeo = v.gen, info.Version, geoVer
	}
}

// span is the time range to query for a window ending at the newest record,
// unless a zoom pins it.
func (v *view) span(win time.Duration, info store.Info) (from, to int64) {
	switch {
	case v.zoom[1] != 0:
		return v.zoom[0], v.zoom[1]
	case win > 0:
		return info.MaxT - int64(win), info.MaxT
	}
	return 0, info.MaxT
}

// ---- styling ---------------------------------------------------------------

// Palette: the dataviz reference instance, dark mode.
var (
	colSurface = microui.Hex(0x191919)
	colPanel   = microui.Hex(0x212121)
	colText    = microui.Hex(0xefefef)
	colText2   = microui.Hex(0x9c9c9c)
	colGrid    = microui.Hex(0x383838)
	colAccent  = microui.Hex(0x338ced)
	colOther   = microui.Hex(0x6b6b6b)

	series = []microui.Color{
		microui.Hex(0x338ced), microui.Hex(0xe76624), microui.Hex(0x00a888), microui.Hex(0xd28e05),
		microui.Hex(0xe24d8b), microui.Hex(0x0aac23), microui.Hex(0x9887ef), microui.Hex(0xeb6263),
	}
	statusGood     = microui.Hex(0x0aac23)
	statusWarning  = microui.Hex(0xfbb315)
	statusSerious  = microui.Hex(0xf18a59)
	statusCritical = microui.Hex(0xdc3c3d)
)

// Setup installs datacat's theme; pass it to renderer.WithSetup.
func (a *App) Setup(ctx *microui.Context) {
	c := &ctx.Style.Colors
	c[microui.ColorText] = colText
	c[microui.ColorBorder] = microui.Color{}
	c[microui.ColorWindowBG] = colSurface
	c[microui.ColorPanelBG] = colPanel
	c[microui.ColorButton] = microui.Hex(0x2a2a2a)
	c[microui.ColorButtonHover] = microui.Hex(0x363636)
	c[microui.ColorButtonFocus] = microui.Hex(0x424242)
	c[microui.ColorBase] = microui.Hex(0x2a2a2a)
	c[microui.ColorBaseHover] = microui.Hex(0x303030)
	c[microui.ColorBaseFocus] = microui.Hex(0x363636)
	c[microui.ColorScrollBase] = microui.Hex(0x262626)
	c[microui.ColorScrollThumb] = microui.Hex(0x4a4a4a)
	c[microui.ColorSelection] = colAccent.WithAlpha(110)
}

// ---- frame -----------------------------------------------------------------

// UI builds one frame.
func (a *App) UI(ctx *microui.Context) {
	w, h := a.size()
	screen := microui.Rect{W: w, H: h}
	const opt = microui.OptNoTitle | microui.OptNoResize | microui.OptNoScroll | microui.OptNoFrame
	if !ctx.BeginWindowEx("datacat", screen, opt).Active() {
		return
	}
	defer ctx.EndWindow()
	win := ctx.GetCurrentContainer()
	win.Rect = screen
	ctx.DrawRect(screen, colSurface)

	a.mu.Lock()
	results := a.results
	busy := a.busy
	a.mu.Unlock()
	info := a.store.Info()
	clear(a.widths)

	pad := ctx.Style.Padding
	top := win.Body.Y + pad
	bottom := win.Body.Y + win.Body.H - pad // exclusive

	sp := ctx.Style.Spacing
	ctx.Style.Spacing = 0
	a.headerRow(ctx, info)
	a.controlsRow(ctx) // ends with spacing restored
	ctx.Style.Spacing = sp

	bodyTop := top + 2 + sp
	bodyBottom := bottom - 1 - sp // keep the footer row
	switch {
	case a.isExplore():
		a.exploreTab(ctx, results, bodyBottom-bodyTop)
	case a.isReport():
		a.reportTab(ctx, bodyBottom-bodyTop)
	default:
		a.tabBody(ctx, &a.tabs[a.active], results, bodyBottom-bodyTop)
	}

	ctx.LayoutSetNext(microui.Rect{X: win.Body.X + pad, Y: bottom - 1, W: win.Body.W - 2*pad, H: 1}, false)
	a.footer(ctx, info, busy)

	a.keys(ctx)
	a.syncWidths()
}

// the last two tabs are built in, after the configured ones
func (a *App) reportIndex() int { return len(a.tabs) - 2 }
func (a *App) isReport() bool   { return a.active == a.reportIndex() }
func (a *App) isExplore() bool  { return a.active == len(a.tabs)-1 }

// syncWidths tells the worker about chart widths that changed this frame.
func (a *App) syncWidths() {
	a.mu.Lock()
	changed := false
	for k, w := range a.widths {
		if a.view.widths[k] != w {
			changed = true
			break
		}
	}
	a.mu.Unlock()
	if changed {
		a.update(func(v *view) {
			for k, w := range a.widths {
				v.widths[k] = w
			}
		})
	}
}

func (a *App) setTab(i int) {
	if i < 0 || i >= len(a.tabs) || i == a.active {
		return
	}
	a.active = i
	a.drag.w = nil
	ws := tabWidgets(&a.tabs[i])
	report := a.isReport()
	a.update(func(v *view) { v.widgets, v.report = ws, report })
}

func (a *App) setWindow(i int) {
	a.win = (i + len(windows)) % len(windows)
	a.zoom = [2]int64{}
	d := windowDur(windows[a.win])
	a.update(func(v *view) { v.window, v.zoom = d, [2]int64{} })
}

// setZoom pins every widget to the absolute range [from, to) (unix ns), as
// picked by dragging across a chart. A zero range goes back to the window.
func (a *App) setZoom(from, to int64) {
	a.zoom = [2]int64{from, to}
	z := a.zoom
	a.update(func(v *view) { v.zoom = z })
}

func (a *App) zoomed() bool { return a.zoom[1] != 0 }

// zoomLabel describes the pinned range, e.g. "Jan 02 15:04 → 15:30".
func (a *App) zoomLabel() string {
	from, to := time.Unix(0, a.zoom[0]), time.Unix(0, a.zoom[1])
	return rangeLabel(from, to)
}

func rangeLabel(from, to time.Time) string {
	d := to.Sub(from)
	lf, lt := "15:04", "15:04"
	if d < 10*time.Minute {
		lf, lt = "15:04:05", "15:04:05"
	}
	if from.YearDay() != to.YearDay() || from.Year() != to.Year() {
		lf, lt = "Jan 02 "+lf, "Jan 02 "+lt
	}
	return from.Format(lf) + " → " + to.Format(lt) + " (" + shortDur(d) + ")"
}

func (a *App) setPaused(p bool) {
	a.paused = p
	a.update(func(v *view) { v.paused = p })
}

func (a *App) applyFilter() {
	f, err := query.ParseFilter(a.filterText)
	if err != nil {
		a.filterErr = err.Error()
		return
	}
	a.filterErr = ""
	src := strings.TrimSpace(a.filterText)
	a.update(func(v *view) { v.filter, v.filterBy = f, src })
}

// drill narrows the global filter to field = value (a click on a table row).
func (a *App) drill(field, value string) {
	cond := field + " = " + strconv.Quote(value)
	if strings.TrimSpace(a.filterText) == "" {
		a.filterText = cond
	} else {
		a.filterText = "(" + a.filterText + ") and " + cond
	}
	a.applyFilter()
}

func (a *App) runExplore() {
	q := strings.TrimSpace(a.queryText)
	if q == "" {
		a.explore.Compiled, a.explore.Err = nil, nil
	} else {
		a.explore.Compiled, a.explore.Err = query.Parse(q)
		if a.explore.Err == nil && (len(a.history) == 0 || a.history[len(a.history)-1] != q) {
			a.history = append(a.history, q)
		}
	}
	a.explore.Title = q
	a.mu.Lock()
	delete(a.results, a.explore)
	a.mu.Unlock()
	a.update(func(*view) {})
}

func (a *App) keys(ctx *microui.Context) {
	k := ctx.KeyPressed()
	if ctx.Focus() != 0 {
		if k&microui.KeyEscape != 0 {
			ctx.SetFocus(0)
		}
		return
	}
	switch {
	case k&microui.KeyTab != 0 && (k|ctx.KeyDown())&microui.KeyShift != 0, k&microui.KeyLeft != 0:
		a.setTab((a.active - 1 + len(a.tabs)) % len(a.tabs))
	case k&microui.KeyTab != 0, k&microui.KeyRight != 0:
		a.setTab((a.active + 1) % len(a.tabs))
	case k&microui.KeyEscape != 0 && a.zoomed():
		a.setZoom(0, 0)
	case k&microui.KeyEscape != 0:
		if a.filterText != "" {
			a.filterText = ""
			a.applyFilter()
		}
	}
	for _, r := range ctx.TextInput() {
		switch {
		case r >= '1' && r <= '9':
			a.setTab(int(r - '1'))
		case r == '0':
			a.setTab(len(a.tabs) - 1)
		case r == 'q':
			a.quit()
		case r == '/' || r == 'f':
			ctx.SetFocus(a.filterID)
		case r == 'e':
			a.setTab(len(a.tabs) - 1)
			ctx.SetFocus(a.queryID)
		case r == 'r':
			a.setTab(a.reportIndex())
		case r == 'c' && a.isReport():
			a.copyReport()
		case r == 'w' || r == ']':
			a.setWindow(a.win + 1)
		case r == 'W' || r == '[':
			a.setWindow(a.win - 1)
		case r == 'z':
			a.setZoom(0, 0)
		case r == 'p' || r == ' ':
			a.setPaused(!a.paused)
		}
	}
}

// ---- header, controls, footer ----------------------------------------------

func (a *App) headerRow(ctx *microui.Context, info store.Info) {
	title := " " + a.cfg.Title + " "
	widths := []int{len([]rune(title)) + 1}
	for _, t := range a.tabs[:min(len(a.tabs), 14)] {
		widths = append(widths, len([]rune(t.Name))+4)
	}
	widths = append(widths, -1)
	ctx.LayoutRow(widths, 1)
	r := ctx.LayoutNext()
	ctx.DrawRect(microui.Rect{X: r.X, Y: r.Y, W: r.W - 1, H: 1}, colAccent)
	ctx.DrawText(ctx.Style.Font, title, microui.Vec2{X: r.X, Y: r.Y}, microui.Hex(0xffffff))
	for i, t := range a.tabs[:min(len(a.tabs), 14)] {
		ctx.PushID(i)
		label := fmt.Sprintf("%d %s", (i+1)%10, t.Name)
		switch i {
		case a.reportIndex():
			label = "r " + t.Name
		case len(a.tabs) - 1:
			label = "0 " + t.Name
		}
		if chip(ctx, label, i == a.active) {
			a.setTab(i)
		}
		ctx.PopID()
	}
	r = ctx.LayoutNext()
	txt := rangeText(info)
	if textW(txt) > r.W {
		txt = compactRangeText(info)
	}
	if textW(txt) <= r.W {
		ctx.DrawText(ctx.Style.Font, txt, microui.Vec2{X: r.X + r.W - textW(txt), Y: r.Y}, colText2)
	}
}

// placeholder draws hint text inside the last (empty, unfocused) textbox.
func placeholder(ctx *microui.Context, s string) {
	r := ctx.LastRect
	ctx.PushClipRect(r)
	ctx.DrawText(ctx.Style.Font, s, microui.Vec2{X: r.X + 1, Y: r.Y}, colGrid.Lerp(colText2, 0.5))
	ctx.PopClipRect()
}

func compactRangeText(info store.Info) string {
	if info.Len == 0 {
		return "waiting… "
	}
	return fmt.Sprintf("%s · %s ", query.Human(float64(info.Len)), shortDur(time.Duration(info.MaxT-info.MinT)))
}

func (a *App) controlsRow(ctx *microui.Context) {
	widths := []int{8, 0}
	chips := 0
	for _, w := range windows {
		widths = append(widths, len(w)+2)
		chips += len(w) + 2
	}
	pauseLabel := "pause"
	if a.paused {
		pauseLabel = "paused"
	}
	zoomChip := ""
	if a.zoomed() {
		zoomChip = "⌕ " + a.zoomLabel() + " ×"
		widths = append(widths[:2], append([]int{textW(zoomChip) + 2}, widths[2:]...)...)
		chips += textW(zoomChip) + 2
	}
	widths = append(widths, 8)
	widths[1] = -(chips + 8 + 2)
	ctx.LayoutRow(widths, 1)
	ctx.Label("filter")
	old := ctx.Style.Colors[microui.ColorText]
	if a.filterErr != "" {
		ctx.Style.Colors[microui.ColorText] = statusCritical
	}
	res := ctx.Textbox(&a.filterText)
	ctx.Style.Colors[microui.ColorText] = old
	a.filterID = ctx.LastID()
	if res.Changed() || res.Submitted() {
		a.applyFilter()
	}
	if a.filterText == "" && ctx.Focus() != a.filterID {
		placeholder(ctx, "/ to filter all widgets, e.g.  host = api.example.com  status >= 500  bot = no")
	}
	if zoomChip != "" && chip(ctx, zoomChip, true) {
		a.setZoom(0, 0)
	}
	for i, w := range windows {
		ctx.PushID(100 + i)
		if chip(ctx, w, i == a.win && !a.zoomed()) {
			a.setWindow(i)
		}
		ctx.PopID()
	}
	// the caller lays the header out with zero spacing; restoring it for the
	// row's last cell leaves one blank line before the widgets
	ctx.Style.Spacing = 1
	if chip(ctx, pauseLabel, a.paused) {
		a.setPaused(!a.paused)
	}
}

func rangeText(info store.Info) string {
	if info.Len == 0 {
		return "waiting for data… "
	}
	from, to := time.Unix(0, info.MinT), time.Unix(0, info.MaxT)
	layout := "Jan 02 15:04:05"
	if from.Year() != to.Year() {
		layout = "2006-01-02 15:04"
	}
	return fmt.Sprintf("%s records  %s → %s  (%s) ", query.Human(float64(info.Len)), from.Format(layout), to.Format(layout), shortDur(to.Sub(from)))
}

func shortDur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
}

type span struct {
	s string
	c microui.Color
}

func drawSpans(ctx *microui.Context, x, y, maxX int, spans []span) int {
	for _, s := range spans {
		if x >= maxX {
			break
		}
		ctx.DrawText(ctx.Style.Font, s.s, microui.Vec2{X: x, Y: y}, s.c)
		x += textW(s.s)
	}
	return x
}

func (a *App) footer(ctx *microui.Context, info store.Info, busy time.Duration) {
	r := ctx.LayoutNext()
	ctx.PushClipRect(r)
	defer ctx.PopClipRect()
	var sp []span
	for _, rn := range a.runners {
		s := rn.Status.Snapshot()
		c := colOther
		switch s.State {
		case source.Streaming:
			c = statusGood
		case source.Connecting, source.Retrying:
			c = statusWarning
		case source.Failed:
			c = statusCritical
		}
		sp = append(sp, span{"● ", c}, span{s.Name + " ", colText}, span{string(s.State), colText2})
		if s.Lines > 0 {
			sp = append(sp, span{" " + query.Human(float64(s.Lines)), colText2})
		}
		if s.Bad > 0 {
			sp = append(sp, span{fmt.Sprintf(" (%s unparsed)", query.Human(float64(s.Bad))), statusSerious})
		}
		if s.Err != "" && s.State != source.Streaming {
			sp = append(sp, span{" " + s.Err, statusSerious})
		}
		sp = append(sp, span{"   ", colText})
	}
	sp = append(sp, geoSpans()...)
	if a.mcpURL != "" {
		sp = append(sp, span{"● ", statusGood}, span{"mcp ", colText}, span{fmt.Sprintf("%d calls   ", a.mcpCalls()), colText2})
	}
	if a.filterErr != "" {
		sp = append(sp, span{"filter: " + a.filterErr + "   ", statusCritical})
	}
	end := drawSpans(ctx, r.X, r.Y, r.X+r.W, sp)
	help := fmt.Sprintf("1-9 tabs  / filter  e explore  r report  w window  drag chart to zoom  z unzoom  p pause  q quit   %s", busy.Round(time.Millisecond))
	if x := r.X + r.W - textW(help); x > end+2 {
		ctx.DrawText(ctx.Style.Font, help, microui.Vec2{X: x, Y: r.Y}, colGrid.Lerp(colText2, 0.6))
	}
}

// geoSpans shows the IP location lookups: resolved count, the queue, and
// rate-limit waits or errors.
func geoSpans() []span {
	r := query.Geo()
	if r == nil {
		return nil
	}
	s := r.Stats()
	c := statusGood
	detail := query.Human(float64(s.Resolved)) + " located"
	if s.Pending > 0 {
		c = statusWarning
		detail += fmt.Sprintf(", %s queued", query.Human(float64(s.Pending)))
	}
	if d := time.Until(s.Wait); d > 0 && s.Pending > 0 {
		detail += fmt.Sprintf(" (rate limit, %s)", d.Round(time.Second))
	}
	sp := []span{{"● ", c}, {"geo ", colText}, {detail, colText2}}
	if s.Err != "" {
		sp = append(sp, span{" " + s.Err, statusSerious})
	}
	return append(sp, span{"   ", colText})
}

// chip is a flat, clickable label (tabs, window presets).
func chip(ctx *microui.Context, label string, active bool) bool {
	id := ctx.GetID(label)
	r := ctx.LayoutNext()
	ctx.UpdateControl(id, r, 0)
	clicked := ctx.MousePressed() == microui.MouseLeft && ctx.Focus() == id
	switch {
	case active:
		ctx.DrawRect(microui.Rect{X: r.X, Y: r.Y, W: r.W - 1, H: r.H}, colAccent.WithAlpha(150))
	case ctx.Hover() == id:
		ctx.DrawRect(microui.Rect{X: r.X, Y: r.Y, W: r.W - 1, H: r.H}, ctx.Style.Colors[microui.ColorButtonHover])
	}
	c := colText2
	if active {
		c = colText
	}
	ctx.DrawText(ctx.Style.Font, label, microui.Vec2{X: r.X + 1, Y: r.Y}, c)
	return clicked
}

// ---- tab body --------------------------------------------------------------

func (a *App) tabBody(ctx *microui.Context, t *config.Tab, results map[*config.Widget]*query.Result, avail int) {
	sp := ctx.Style.Spacing
	fixed, flex := 0, 0
	for _, r := range t.Rows {
		if r.Height > 0 {
			fixed += r.Height
		} else {
			flex++
		}
	}
	avail -= sp * max(len(t.Rows)-1, 0)
	flexH, extra := 0, 0
	if flex > 0 {
		left := max(avail-fixed, flex*3)
		flexH, extra = left/flex, left%flex
	}
	win := ctx.GetCurrentContainer()
	totalW := win.Body.W - 2*ctx.Style.Padding

	ctx.PushID(a.active)
	defer ctx.PopID()
	for ri := range t.Rows {
		row := &t.Rows[ri]
		h := row.Height
		if h <= 0 {
			h = flexH
			if extra > 0 {
				h++
				extra--
			}
		}
		ctx.LayoutRow(splitWidths(totalW, sp, row.Widgets), h)
		for wi := range row.Widgets {
			w := &row.Widgets[wi]
			ctx.PushID(ri*100 + wi)
			a.widget(ctx, w, results[w])
			ctx.PopID()
		}
	}
}

func splitWidths(total, sp int, ws []config.Widget) []int {
	sum := 0
	for _, w := range ws {
		sum += w.Width
	}
	avail := total - sp*(len(ws)-1)
	out := make([]int, len(ws))
	used := 0
	for i, w := range ws {
		if i == len(ws)-1 {
			out[i] = avail - used
			break
		}
		out[i] = avail * w.Width / max(sum, 1)
		used += out[i]
	}
	return out
}

// ---- explore tab -----------------------------------------------------------

var examples = []string{
	"top path",
	"status >= 500 | top path",
	"timeseries by host",
	"timeseries p95(rt) every 1m",
	"stats count, pct(status >= 500), p95(rt) by host",
	"trend path2",
	"bot = no | top refhost",
	"status = 404 | stats count, distinct(path) by ip",
	"path ~ \"^/api/\" and method in (POST, PUT) | tail",
	"stats sum(bytes), count by ext",
	"timeseries rate by method every 5m",
	"top country",
	"status = 404 | stats count, distinct(ip) by org",
	"stats count by hour asc limit 24",
}

func (a *App) exploreTab(ctx *microui.Context, results map[*config.Widget]*query.Result, avail int) {
	ctx.LayoutRow([]int{8, -12, -1}, 1)
	ctx.Label("query")
	res := ctx.Textbox(&a.queryText)
	a.queryID = ctx.LastID()
	if res.Submitted() {
		a.runExplore()
		ctx.SetFocus(a.queryID)
	}
	if a.queryText == "" && ctx.Focus() != a.queryID {
		placeholder(ctx, "type a query and press Enter, e.g.  status >= 500 | top path")
	}
	if chip(ctx, " run ⏎", false) {
		a.runExplore()
	}
	h := avail - 1 - ctx.Style.Spacing
	if a.explore.Compiled == nil && a.explore.Err == nil {
		ctx.LayoutRow([]int{-1}, h)
		a.exploreHelp(ctx)
		return
	}
	ctx.LayoutRow([]int{-1}, h)
	ctx.PushID("explore")
	a.widget(ctx, a.explore, results[a.explore])
	ctx.PopID()
}

func (a *App) exploreHelp(ctx *microui.Context) {
	ctx.BeginPanel("help")
	defer ctx.EndPanel()
	ctx.LayoutRow([]int{-1}, 1)
	ctx.Label("Examples (click to run):")
	for i, ex := range append(append([]string{}, examples...), reversed(a.history)...) {
		ctx.PushID(i)
		id := ctx.GetID("ex")
		r := ctx.LayoutNext()
		ctx.UpdateControl(id, r, 0)
		if ctx.Hover() == id {
			ctx.DrawRect(r, ctx.Style.Colors[microui.ColorButtonHover])
		}
		prefix := "  "
		if i >= len(examples) {
			prefix = "↺ "
		}
		ctx.DrawText(ctx.Style.Font, prefix+ex, microui.Vec2{X: r.X + 1, Y: r.Y}, colAccent)
		if ctx.MousePressed() == microui.MouseLeft && ctx.Focus() == id {
			a.queryText = ex
			a.runExplore()
		}
		ctx.PopID()
	}
	ctx.Label("")
	for _, line := range strings.Split(query.Help(), "\n") {
		ctx.Label(line)
	}
	for _, rn := range a.runners {
		s := rn.Status.Snapshot()
		format := s.Format
		if format == "" {
			format = "(detecting)"
		}
		ctx.Label(fmt.Sprintf("source %s: format %s, %d lines, %d unparsed", s.Name, format, s.Lines, s.Bad))
		if s.BadSample != "" {
			ctx.Label("  last unparsed: " + s.BadSample)
		}
	}
}

func reversed(s []string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[len(s)-1-i] = v
	}
	return out
}

package ui

import (
	"fmt"
	"math"
	"strings"
	"time"

	"ella.to/datacat/internal/config"
	"ella.to/datacat/internal/query"
	"ella.to/microui"
	"ella.to/microui/renderer"
)

func textW(s string) int { return renderer.StringWidth(s) }

// ellipsize cuts s to at most w cells.
func ellipsize(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if textW(s) <= w {
		return s
	}
	rs := []rune(s)
	for len(rs) > 0 && textW(string(rs))+1 > w {
		rs = rs[:len(rs)-1]
	}
	return string(rs) + "…"
}

func scrollable(w *config.Widget) bool {
	if w.Compiled == nil {
		return false
	}
	st := w.Compiled.Stage
	return st.Kind == query.StageTail || st.Kind == query.StageTrend || st.Kind == query.StageStats && st.By != ""
}

// widget draws one dashboard panel in the next layout cell.
func (a *App) widget(ctx *microui.Context, w *config.Widget, res *query.Result) {
	var opt microui.Option
	if !scrollable(w) {
		opt = microui.OptNoScroll
	}
	ctx.BeginPanelEx("w", opt)
	defer ctx.EndPanel()
	// rows inside a widget are dense; restore spacing for the outer layout
	sp := ctx.Style.Spacing
	ctx.Style.Spacing = 0
	defer func() { ctx.Style.Spacing = sp }()
	cnt := ctx.GetCurrentContainer()
	r, body := cnt.Rect, cnt.Body
	font := ctx.Style.Font

	meta := ""
	if res != nil {
		meta = a.meta(w, res)
	}
	tw := r.W - 2 - textW(meta) - 1
	ctx.DrawText(font, ellipsize(w.Title, tw), microui.Vec2{X: r.X + 1, Y: r.Y}, colText)
	if meta != "" {
		ctx.DrawText(font, meta, microui.Vec2{X: r.X + r.W - 1 - textW(meta), Y: r.Y}, colText2)
	}
	inner := microui.Rect{X: body.X + 1, Y: body.Y + 1, W: body.W - 2, H: body.H - 1}
	if inner.W <= 0 || inner.H <= 0 {
		return
	}
	switch {
	case w.Err != nil:
		ctx.LayoutRow([]int{-1}, -1)
		ctx.LayoutNext()
		drawWrapped(ctx, w.Err.Error(), inner, statusCritical)
	case res == nil:
		ctx.LayoutRow([]int{-1}, -1)
		ctx.LayoutNext()
		ctx.DrawText(font, "…", microui.Vec2{X: inner.X, Y: inner.Y}, colText2)
	default:
		switch res.Kind {
		case query.StageStats:
			if w.Compiled.Stage.By == "" {
				ctx.LayoutRow([]int{-1}, -1)
				ctx.LayoutNext()
				a.statTile(ctx, w, res, inner)
			} else {
				a.table(ctx, w, res, inner)
			}
		case query.StageTimeseries:
			ctx.LayoutRow([]int{-1}, -1)
			ctx.LayoutNext()
			a.chart(ctx, w, res, inner)
		case query.StageTrend:
			a.trend(ctx, w, res, inner)
		case query.StageTail:
			a.tail(ctx, res, inner)
		}
	}
}

func (a *App) meta(w *config.Widget, res *query.Result) string {
	switch res.Kind {
	case query.StageStats:
		if w.Compiled.Stage.By == "" {
			return deltaText(res.Spark)
		}
		if res.Groups > len(res.Rows) {
			return fmt.Sprintf("%d of %s", len(res.Rows), query.Human(float64(res.Groups)))
		}
	case query.StageTimeseries:
		return "per " + shortDur(time.Duration(res.Step))
	case query.StageTail:
		return query.Human(float64(len(res.Lines))) + " lines"
	case query.StageTrend:
		return "vs first half"
	}
	return ""
}

// deltaText compares the newer half of a sparkline to the older half. The
// first and last buckets are usually partial, so they are left out.
func deltaText(sp []float64) string {
	if len(sp) < 6 {
		return ""
	}
	sp = sp[1 : len(sp)-1]
	h := len(sp) / 2
	var a, b float64
	for i, v := range sp {
		if i < h {
			a += v
		} else if i >= len(sp)-h {
			b += v
		}
	}
	if a == 0 {
		return ""
	}
	d := (b - a) / a * 100
	switch {
	case math.Abs(d) < 0.5:
		return "= 0%"
	case d > 0:
		return fmt.Sprintf("▲ %.0f%%", d)
	}
	return fmt.Sprintf("▼ %.0f%%", -d)
}

func drawWrapped(ctx *microui.Context, s string, r microui.Rect, c microui.Color) {
	y := r.Y
	for _, para := range strings.Split(s, "\n") {
		rs := []rune(para)
		for len(rs) > 0 && y < r.Y+r.H {
			n := min(len(rs), r.W)
			ctx.DrawText(ctx.Style.Font, string(rs[:n]), microui.Vec2{X: r.X, Y: y}, c)
			rs = rs[n:]
			y++
		}
	}
}

// ---- stat tiles ------------------------------------------------------------

func (a *App) statTile(ctx *microui.Context, w *config.Widget, res *query.Result, in microui.Rect) {
	aggs := w.Compiled.Stage.Aggs
	n := len(aggs)
	colW := in.W / n
	font := ctx.Style.Font
	big := in.H >= 3
	for i, g := range aggs {
		s := query.FormatValue(res.Rows[0].Vals[i], g.Unit(w.Unit))
		if bigWidth(s) > colW-1 {
			big = false
		}
	}
	if n > 1 && in.H < 4 {
		big = false
	}
	for i, g := range aggs {
		x := in.X + i*colW
		y := in.Y
		s := query.FormatValue(res.Rows[0].Vals[i], g.Unit(w.Unit))
		if n > 1 {
			ctx.DrawText(font, ellipsize(g.Label(), colW-1), microui.Vec2{X: x, Y: y}, colText2)
			y++
		}
		if big {
			drawBig(ctx, s, x, y, colText)
		} else {
			ctx.DrawText(font, s, microui.Vec2{X: x, Y: y}, colText)
		}
	}
	// sparkline of the first aggregation under the number(s)
	top := in.Y + 1
	if big {
		top = in.Y + 3
	}
	if n > 1 {
		top++
	}
	if h := in.Y + in.H - top; h >= 1 && len(res.Spark) > 1 {
		r := microui.Rect{X: in.X, Y: top, W: in.W, H: h}
		a.widths[w] = r.W
		drawBars(ctx, [][]float64{res.Spark}, []microui.Color{colAccent}, r, maxOf(res.Spark), false)
	}
}

func maxOf(v []float64) float64 {
	m := 0.0
	for _, x := range v {
		m = max(m, x)
	}
	return m
}

// ---- tables ----------------------------------------------------------------

func (a *App) table(ctx *microui.Context, w *config.Widget, res *query.Result, in microui.Rect) {
	st := w.Compiled.Stage
	font := ctx.Style.Font
	share := st.Aggs[0].Fn == "count" && len(res.Total) > 0 && res.Total[0] > 0

	// format every cell first to size the columns
	cells := make([][]string, len(res.Rows))
	colW := make([]int, len(res.Cols))
	for i, c := range res.Cols {
		colW[i] = textW(c)
	}
	for ri, row := range res.Rows {
		cells[ri] = make([]string, len(row.Vals))
		for i, v := range row.Vals {
			cells[ri][i] = query.FormatValue(v, st.Aggs[i].Unit(w.Unit))
			colW[i] = max(colW[i], textW(cells[ri][i]))
		}
	}
	valsW := 0
	for i := range colW {
		colW[i] += 2
		valsW += colW[i]
	}
	if share {
		valsW += 7
	}
	keyW := max(in.W-valsW, 6)
	maxV := 0.0
	for _, row := range res.Rows {
		maxV = max(maxV, row.Vals[0])
	}

	ctx.PushClipRect(in)
	defer ctx.PopClipRect()
	ctx.LayoutRow([]int{-1}, 1)
	// header
	r := ctx.LayoutNext()
	r.X, r.W = in.X, in.W
	ctx.DrawText(font, st.By, microui.Vec2{X: r.X, Y: r.Y}, colText2)
	x := r.X + keyW
	for i, c := range res.Cols {
		x += colW[i]
		ctx.DrawText(font, c, microui.Vec2{X: x - textW(c), Y: r.Y}, colText2)
	}
	if share {
		ctx.DrawText(font, "share", microui.Vec2{X: x + 2, Y: r.Y}, colText2)
	}
	if len(res.Rows) == 0 {
		r = ctx.LayoutNext()
		ctx.DrawText(font, "no matching requests", microui.Vec2{X: in.X, Y: r.Y}, colText2)
		return
	}
	for ri, row := range res.Rows {
		ctx.PushID(ri)
		id := ctx.GetID("row")
		r := ctx.LayoutNext()
		r.X, r.W = in.X, in.W
		ctx.UpdateControl(id, r, 0)
		if maxV > 0 {
			bw := int(math.Round(row.Vals[0] / maxV * float64(keyW-1)))
			ctx.DrawRect(microui.Rect{X: r.X, Y: r.Y, W: max(bw, 1), H: 1}, colAccent.WithAlpha(60))
		}
		if ctx.Hover() == id {
			ctx.DrawRect(r, microui.Hex(0xffffff).WithAlpha(24))
		}
		key := row.Key
		if key == "" {
			key = "(empty)"
		}
		ctx.DrawText(font, ellipsize(key, keyW-1), microui.Vec2{X: r.X, Y: r.Y}, colText)
		x := r.X + keyW
		for i, c := range cells[ri] {
			x += colW[i]
			ctx.DrawText(font, c, microui.Vec2{X: x - textW(c), Y: r.Y}, colText)
		}
		if share {
			pct := fmt.Sprintf("%5.1f%%", row.Vals[0]/res.Total[0]*100)
			ctx.DrawText(font, pct, microui.Vec2{X: x + 1, Y: r.Y}, colText2)
		}
		if ctx.MousePressed() == microui.MouseLeft && ctx.Focus() == id {
			a.drill(st.By, row.Key)
		}
		ctx.PopID()
	}
}

// ---- trend -----------------------------------------------------------------

func (a *App) trend(ctx *microui.Context, w *config.Widget, res *query.Result, in microui.Rect) {
	st := w.Compiled.Stage
	font := ctx.Style.Font
	const sparkW, nowW, chgW = 12, 8, 9
	keyW := max(in.W-sparkW-nowW-chgW-1, 6)
	ctx.PushClipRect(in)
	defer ctx.PopClipRect()
	ctx.LayoutRow([]int{-1}, 1)
	r := ctx.LayoutNext()
	ctx.DrawText(font, st.By, microui.Vec2{X: in.X, Y: r.Y}, colText2)
	ctx.DrawText(font, "now", microui.Vec2{X: in.X + keyW + sparkW + 1 + nowW - 3, Y: r.Y}, colText2)
	ctx.DrawText(font, "change", microui.Vec2{X: in.X + in.W - 6, Y: r.Y}, colText2)
	if len(res.Rows) == 0 {
		r = ctx.LayoutNext()
		word := "rising"
		if st.Down {
			word = "falling"
		}
		ctx.DrawText(font, "nothing "+word+" in this window", microui.Vec2{X: in.X, Y: r.Y}, colText2)
		return
	}
	for ri, row := range res.Rows {
		ctx.PushID(ri)
		id := ctx.GetID("row")
		r := ctx.LayoutNext()
		r.X, r.W = in.X, in.W
		ctx.UpdateControl(id, r, 0)
		if ctx.Hover() == id {
			ctx.DrawRect(r, microui.Hex(0xffffff).WithAlpha(24))
		}
		key := row.Key
		if key == "" {
			key = "(empty)"
		}
		ctx.DrawText(font, ellipsize(key, keyW-1), microui.Vec2{X: r.X, Y: r.Y}, colText)
		drawBars(ctx, [][]float64{row.Spark}, []microui.Color{colAccent}, microui.Rect{X: r.X + keyW, Y: r.Y, W: sparkW, H: 1}, maxOf(row.Spark), false)
		now := query.Human(row.Vals[0])
		ctx.DrawText(font, now, microui.Vec2{X: r.X + keyW + sparkW + 1 + nowW - textW(now), Y: r.Y}, colText)
		chg := "new"
		if !math.IsInf(row.Vals[2], 1) {
			arrow := "▲"
			if row.Vals[2] < 0 {
				arrow = "▼"
			}
			chg = fmt.Sprintf("%s %s%%", arrow, query.Human(math.Abs(math.Round(row.Vals[2]))))
		}
		ctx.DrawText(font, chg, microui.Vec2{X: r.X + r.W - textW(chg), Y: r.Y}, colText2)
		if ctx.MousePressed() == microui.MouseLeft && ctx.Focus() == id {
			a.drill(st.By, row.Key)
		}
		ctx.PopID()
	}
}

// ---- tail ------------------------------------------------------------------

func classColor(status int) microui.Color {
	switch status / 100 {
	case 2:
		return statusGood
	case 3:
		return colAccent
	case 4:
		return statusWarning
	case 5:
		return statusCritical
	}
	return colOther
}

func (a *App) tail(ctx *microui.Context, res *query.Result, in microui.Rect) {
	font := ctx.Style.Font
	ctx.PushClipRect(in)
	defer ctx.PopClipRect()
	ctx.LayoutRow([]int{-1}, 1)
	if len(res.Lines) == 0 {
		r := ctx.LayoutNext()
		ctx.DrawText(font, "no matching requests", microui.Vec2{X: in.X, Y: r.Y}, colText2)
		return
	}
	for _, l := range res.Lines {
		r := ctx.LayoutNext()
		if r.Y+r.H < in.Y || r.Y > in.Y+in.H {
			continue // off screen: reserve the row, skip the drawing
		}
		ctx.DrawText(font, "●", microui.Vec2{X: in.X, Y: r.Y}, classColor(l.Status))
		ctx.DrawText(font, l.Raw, microui.Vec2{X: in.X + 2, Y: r.Y}, colText)
	}
}

// ---- charts ----------------------------------------------------------------

func (a *App) seriesColor(w *config.Widget, s query.Series) microui.Color {
	if s.Other {
		return colOther
	}
	if w.Compiled.Stage.By == "class" {
		switch s.Name {
		case "2xx":
			return statusGood
		case "3xx":
			return colAccent
		case "4xx":
			return statusWarning
		case "5xx":
			return statusCritical
		}
		return colOther
	}
	if w.Compiled.Stage.By == "" {
		return colAccent
	}
	m := a.colors[w]
	if m == nil {
		m = map[string]int{}
		a.colors[w] = m
	}
	slot, ok := m[s.Name]
	if !ok {
		slot = len(m)
		m[s.Name] = slot
	}
	if slot >= len(series) {
		return colOther
	}
	return series[slot]
}

func timeLabel(t time.Time, span time.Duration) string {
	switch {
	case span > 3*24*time.Hour:
		return t.Format("Jan 02")
	case span > 20*time.Hour:
		return t.Format("Jan 02 15:04")
	case span < 5*time.Minute:
		return t.Format("15:04:05")
	}
	return t.Format("15:04")
}

func (a *App) chart(ctx *microui.Context, w *config.Widget, res *query.Result, in microui.Rect) {
	st := w.Compiled.Stage
	agg := st.Aggs[0]
	unit := agg.Unit(w.Unit)
	font := ctx.Style.Font
	stack := agg.Fn == "count" || agg.Fn == "sum" || agg.Fn == "rate"
	multi := st.By != ""

	nb := 0
	if len(res.Series) > 0 {
		nb = len(res.Series[0].Vals)
	}
	if nb == 0 || in.H < 3 {
		ctx.DrawText(font, "no data", microui.Vec2{X: in.X, Y: in.Y}, colText2)
		return
	}
	colors := make([]microui.Color, len(res.Series))
	vals := make([][]float64, len(res.Series))
	for i, s := range res.Series {
		colors[i] = a.seriesColor(w, s)
		vals[i] = s.Vals
	}
	maxY := 0.0
	for b := range nb {
		sum := 0.0
		for _, v := range vals {
			if stack {
				sum += v[b]
			} else {
				sum = max(sum, v[b])
			}
		}
		maxY = max(maxY, sum)
	}
	maxY = niceCeil(maxY)
	labels := []string{query.FormatValue(maxY, unit), query.FormatValue(maxY/2, unit), "0"}
	axisW := 0
	for _, l := range labels {
		axisW = max(axisW, textW(l))
	}
	axisW++
	legendH := 0
	if multi {
		legendH = 1
	}
	plot := microui.Rect{X: in.X + axisW, Y: in.Y + legendH, W: in.W - axisW, H: in.H - legendH - 1}
	if plot.W < 4 || plot.H < 1 {
		return
	}
	a.widths[w] = plot.W

	// buckets -> columns: show the newest plot.W buckets, stretch if fewer
	off, n := max(nb-plot.W, 0), min(nb, plot.W)
	bucketAt := func(col int) int { return off + col*n/plot.W }
	cols := make([][]float64, len(vals))
	for i, v := range vals {
		cols[i] = make([]float64, plot.W)
		for c := range plot.W {
			cols[i][c] = v[bucketAt(c)]
		}
	}

	// y axis
	ctx.DrawText(font, labels[0], microui.Vec2{X: plot.X - 1 - textW(labels[0]), Y: plot.Y}, colText2)
	if plot.H >= 5 {
		ctx.DrawText(font, labels[1], microui.Vec2{X: plot.X - 1 - textW(labels[1]), Y: plot.Y + plot.H/2}, colText2)
	}
	ctx.DrawText(font, "0", microui.Vec2{X: plot.X - 2, Y: plot.Y + plot.H - 1}, colText2)
	// grid line at the top value, recessive
	ctx.DrawText(font, strings.Repeat("┄", plot.W), microui.Vec2{X: plot.X, Y: plot.Y}, colGrid)

	if stack {
		drawBars(ctx, cols, colors, plot, maxY, false)
	} else {
		drawPoints(ctx, cols, colors, plot, maxY)
	}

	// x axis: time labels at both ends and the middle
	tspan := time.Duration(res.Step) * time.Duration(n)
	tAt := func(col int) time.Time { return time.Unix(0, res.From+int64(bucketAt(col))*res.Step) }
	y := plot.Y + plot.H
	l0 := timeLabel(tAt(0), tspan)
	l2 := timeLabel(tAt(plot.W-1), tspan)
	ctx.DrawText(font, l0, microui.Vec2{X: plot.X, Y: y}, colText2)
	ctx.DrawText(font, l2, microui.Vec2{X: plot.X + plot.W - textW(l2), Y: y}, colText2)
	if l1 := timeLabel(tAt(plot.W/2), tspan); plot.W > textW(l0)+textW(l1)+textW(l2)+6 {
		ctx.DrawText(font, l1, microui.Vec2{X: plot.X + plot.W/2 - textW(l1)/2, Y: y}, colText2)
	}

	// hover: crosshair column + values for that bucket in the legend row
	hover := -1
	m := ctx.MousePos()
	if ctx.MouseOver(plot) {
		hover = m.X - plot.X
		ctx.DrawRect(microui.Rect{X: m.X, Y: plot.Y, W: 1, H: plot.H}, microui.Hex(0xffffff).WithAlpha(40))
	}

	// drag across the plot to pin every widget to the selected time range
	id := ctx.GetID("plot")
	ctx.UpdateControl(id, plot, 0)
	if ctx.Focus() == id && ctx.MousePressed() == microui.MouseLeft {
		a.drag.w, a.drag.x0 = w, m.X-plot.X
	}
	selecting := ""
	if a.drag.w == w {
		cur := min(max(m.X-plot.X, 0), plot.W-1)
		lo, hi := min(a.drag.x0, cur), max(a.drag.x0, cur)
		from, to := tAt(lo).UnixNano(), tAt(hi).UnixNano()+res.Step
		if ctx.MouseDown()&microui.MouseLeft != 0 {
			ctx.DrawRect(microui.Rect{X: plot.X + lo, Y: plot.Y, W: hi - lo + 1, H: plot.H}, colAccent.WithAlpha(70))
			selecting = rangeLabel(time.Unix(0, from), time.Unix(0, to))
			hover = cur
		} else {
			a.drag.w = nil
			if hi > lo {
				a.setZoom(from, to)
			}
		}
	}

	ly := in.Y
	if !multi {
		if hover < 0 {
			return
		}
		// single series: the hovered value replaces the x-axis row
		ly = y
		ctx.DrawRect(microui.Rect{X: plot.X, Y: y, W: plot.W, H: 1}, colPanel)
	}
	var sp []span
	switch {
	case selecting != "":
		sp = append(sp, span{"⇔ " + selecting + "  ", colText}, span{"release to zoom", colText2})
	case hover >= 0:
		sp = append(sp, span{timeLabel(tAt(hover), tspan) + "  ", colText})
	}
	for i, s := range res.Series {
		if selecting != "" {
			break
		}
		label := s.Name
		if label == "" {
			label = "(empty)"
		}
		if hover >= 0 {
			label += " " + query.FormatValue(cols[i][hover], unit)
		}
		if multi {
			sp = append(sp, span{"■ ", colors[i]})
		}
		sp = append(sp, span{label + "  ", colText2})
	}
	ctx.PushClipRect(microui.Rect{X: in.X, Y: ly, W: in.W, H: 1})
	drawSpans(ctx, in.X, ly, in.X+in.W, sp)
	ctx.PopClipRect()
}

// niceCeil rounds v up to 1, 2 or 5 times a power of ten.
func niceCeil(v float64) float64 {
	if v <= 0 {
		return 1
	}
	p := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 2.5, 5, 10} {
		if v <= m*p {
			return m * p
		}
	}
	return 10 * p
}

var eighths = []rune(" ▁▂▃▄▅▆▇█")

type cell struct {
	r rune
	c int // color index, -1 empty
}

// drawBars draws stacked columns, one per value, scaled to maxY over r.H rows
// with eighth-cell resolution at the top of each stack. With alignRight the
// columns hug the right edge when there are fewer values than columns.
func drawBars(ctx *microui.Context, cols [][]float64, colors []microui.Color, r microui.Rect, maxY float64, alignRight bool) {
	if len(cols) == 0 || maxY <= 0 || r.W <= 0 || r.H <= 0 {
		return
	}
	n := len(cols[0])
	x0 := r.X
	if n > r.W {
		for i := range cols {
			cols[i] = cols[i][n-r.W:]
		}
		n = r.W
	} else if alignRight {
		x0 = r.X + r.W - n
	} else if n < r.W {
		// stretch
		for i := range cols {
			s := make([]float64, r.W)
			for c := range r.W {
				s[c] = cols[i][c*n/r.W]
			}
			cols[i] = s
		}
		n = r.W
	}
	grid := make([][]cell, r.H)
	for y := range grid {
		grid[y] = make([]cell, n)
		for x := range grid[y] {
			grid[y][x].c = -1
		}
	}
	scale := float64(r.H*8) / maxY
	bounds := make([]int, len(cols))
	for x := range n {
		cum := 0.0
		for i := range cols {
			cum += cols[i][x]
			bounds[i] = int(math.Round(cum * scale))
		}
		top := bounds[len(bounds)-1]
		if top == 0 && cum > 0 {
			top, bounds[len(bounds)-1] = 1, 1 // never hide a non-zero value
		}
		cover := func(e int) int {
			for i, b := range bounds {
				if e < b {
					return i
				}
			}
			return len(bounds) - 1
		}
		for k := range r.H {
			lo := k * 8
			if top <= lo {
				break
			}
			row := r.H - 1 - k
			if top < lo+8 {
				grid[row][x] = cell{eighths[top-lo], cover(top - 1)}
			} else {
				grid[row][x] = cell{'█', cover(lo + 4)}
			}
		}
	}
	paintGrid(ctx, grid, colors, x0, r.Y)
}

// drawPoints plots each series as a dot per column (for values that don't
// add up, like percentiles, where stacking would lie).
func drawPoints(ctx *microui.Context, cols [][]float64, colors []microui.Color, r microui.Rect, maxY float64) {
	grid := make([][]cell, r.H)
	for y := range grid {
		grid[y] = make([]cell, r.W)
		for x := range grid[y] {
			grid[y][x].c = -1
		}
	}
	single := len(cols) == 1
	for i := range cols {
		for x := range min(len(cols[i]), r.W) {
			v := cols[i][x]
			if v <= 0 {
				continue
			}
			e := min(int(math.Round(v/maxY*float64(r.H*8))), r.H*8)
			if single {
				// one series: a filled area reads best
				for k := 0; k*8 < e; k++ {
					g := '█'
					if e-k*8 < 8 {
						g = eighths[e-k*8]
					}
					grid[r.H-1-k][x] = cell{g, i}
				}
				continue
			}
			row := r.H - 1 - min(max((e-1)/8, 0), r.H-1)
			grid[row][x] = cell{'•', i}
		}
	}
	paintGrid(ctx, grid, colors, r.X, r.Y)
}

// paintGrid draws runs of same-colored cells as single text commands.
func paintGrid(ctx *microui.Context, grid [][]cell, colors []microui.Color, x0, y0 int) {
	font := ctx.Style.Font
	var b strings.Builder
	for y, row := range grid {
		for x := 0; x < len(row); {
			c := row[x].c
			if c < 0 {
				x++
				continue
			}
			start := x
			b.Reset()
			for x < len(row) && row[x].c == c {
				b.WriteRune(row[x].r)
				x++
			}
			ctx.DrawText(font, b.String(), microui.Vec2{X: x0 + start, Y: y0 + y}, colors[c])
		}
	}
}

// ---- big digits ------------------------------------------------------------

var bigFont = map[rune][3]string{
	'0': {"█▀█", "█ █", "▀▀▀"},
	'1': {"▀█ ", " █ ", "▀▀▀"},
	'2': {"▀▀█", "█▀▀", "▀▀▀"},
	'3': {"▀▀█", " ▀█", "▀▀▀"},
	'4': {"█ █", "▀▀█", "  ▀"},
	'5': {"█▀▀", "▀▀█", "▀▀▀"},
	'6': {"█▀▀", "█▀█", "▀▀▀"},
	'7': {"▀▀█", "  █", "  ▀"},
	'8': {"█▀█", "█▀█", "▀▀▀"},
	'9': {"█▀█", "▀▀█", "▀▀▀"},
	'.': {" ", " ", "▀"},
	'-': {"   ", "▀▀▀", "   "},
}

// splitBig separates the leading number from its unit suffix.
func splitBig(s string) (num, suffix string) {
	i := 0
	for _, r := range s {
		if _, ok := bigFont[r]; !ok {
			break
		}
		i += len(string(r))
	}
	return s[:i], s[i:]
}

func bigWidth(s string) int {
	num, suf := splitBig(s)
	w := 0
	for _, r := range num {
		w += len([]rune(bigFont[r][0])) + 1
	}
	return w + textW(suf)
}

// drawBig renders s three rows tall: digits in block glyphs, the unit suffix
// in normal text on the baseline.
func drawBig(ctx *microui.Context, s string, x, y int, c microui.Color) {
	num, suf := splitBig(s)
	font := ctx.Style.Font
	for _, r := range num {
		g := bigFont[r]
		for row := range 3 {
			ctx.DrawText(font, g[row], microui.Vec2{X: x, Y: y + row}, c)
		}
		x += len([]rune(g[0])) + 1
	}
	ctx.DrawText(font, suf, microui.Vec2{X: x, Y: y + 2}, c)
}

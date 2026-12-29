package ui

import (
	"fmt"
	"strings"
	"time"

	"ella.to/datacat/internal/report"
	"ella.to/datacat/internal/source"
	"ella.to/datacat/internal/store"
	"ella.to/microui"
)

// reportEvery spaces out report updates while the tab is open: the report
// runs many queries, and text that changes constantly can't be read.
const reportEvery = 10 * time.Second

// Snapshots returns the current state of every source.
func Snapshots(runners []*source.Runner) []source.Snapshot {
	out := make([]source.Snapshot, len(runners))
	for i, r := range runners {
		out[i] = r.Status.Snapshot()
	}
	return out
}

func (a *App) buildReport(v view, info store.Info) []string {
	from, to := v.span(v.window, info)
	text := report.Build(a.store, report.Options{
		Title: a.cfg.Title, From: from, To: to, Filter: v.filter, FilterBy: v.filterBy, Sources: Snapshots(a.runners),
	})
	return strings.Split(strings.TrimRight(text, "\n"), "\n")
}

func (a *App) reportText() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.report
}

// copyReport puts the text on screen on the clipboard.
func (a *App) copyReport() {
	lines := a.reportText()
	if len(lines) == 0 {
		return
	}
	text := strings.Join(lines, "\n") + "\n"
	viaTerminal, err := a.copyText(text)
	switch {
	case err != nil:
		a.copied = "copy failed: " + err.Error()
	case viaTerminal:
		a.copied = "sent to your terminal's clipboard (if nothing arrives, use: datacat report)"
	default:
		a.copied = fmt.Sprintf("copied %.1f KB", float64(len(text))/1024)
	}
	a.copiedAt = time.Now()
}

func (a *App) reportTab(ctx *microui.Context, avail int) {
	ctx.LayoutRow([]int{10, -1}, 1)
	if chip(ctx, "c copy", true) {
		a.copyReport()
	}
	note := "a summary to paste into an LLM; it follows the window and filter above"
	if a.mcpURL != "" {
		note = "or connect one:  claude mcp add --transport http datacat " + a.mcpURL
	}
	if time.Since(a.copiedAt) < 5*time.Second {
		note = a.copied
	}
	r := ctx.LayoutNext()
	ctx.DrawText(ctx.Style.Font, ellipsize(note, r.W), microui.Vec2{X: r.X, Y: r.Y}, colText2)

	ctx.LayoutRow([]int{-1}, avail-1-ctx.Style.Spacing)
	ctx.BeginPanel("report")
	defer ctx.EndPanel()
	sp := ctx.Style.Spacing
	ctx.Style.Spacing = 0
	defer func() { ctx.Style.Spacing = sp }()
	body := ctx.GetCurrentContainer().Body
	ctx.LayoutRow([]int{-1}, 1)
	lines := a.reportText()
	if lines == nil {
		lines = []string{"…"}
	}
	for _, l := range lines {
		r := ctx.LayoutNext()
		if r.Y < body.Y || r.Y >= body.Y+body.H {
			continue // off screen: reserve the row, skip the drawing
		}
		c := colText
		if strings.HasPrefix(l, "#") {
			c = colAccent
		}
		ctx.DrawText(ctx.Style.Font, l, microui.Vec2{X: r.X, Y: r.Y}, c)
	}
}

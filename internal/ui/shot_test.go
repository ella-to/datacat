package ui

// Screenshots for the README. Run scripts/screenshots.sh; it sets
// DATACAT_SHOTS, which makes TestScreenshots render every tab over demo
// traffic into HTML files that headless Chrome turns into PNGs.

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ella.to/datacat/internal/config"
	"ella.to/datacat/internal/geo"
	"ella.to/datacat/internal/query"
	"ella.to/microui"
	"ella.to/microui/renderer"
)

func TestScreenshots(t *testing.T) {
	dir := os.Getenv("DATACAT_SHOTS")
	if dir == "" {
		t.Skip("set DATACAT_SHOTS=dir to render the README screenshots")
	}
	// demo IPs are synthetic, so locate them with a deterministic fake
	// instead of a real service
	srv := httptest.NewServer(http.HandlerFunc(fakeGeo))
	defer srv.Close()
	gc := &geo.Config{Provider: "ip-api", URL: srv.URL, Cache: "off", RateLimit: 60000}
	res, err := geo.New(*gc)
	if err != nil {
		t.Fatal(err)
	}
	query.SetGeo(res)
	defer query.SetGeo(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go res.Run(ctx)

	const cols, rows = 160, 46
	h := newHarness(t, cols, rows, &config.Config{Title: "datacat", Window: "all", Geo: gc})
	shoot := func(name string) {
		h.settle()
		for deadline := time.Now().Add(5 * time.Second); !res.Idle() && time.Now().Before(deadline); {
			time.Sleep(10 * time.Millisecond)
		}
		h.settle()
		rec := newRecorder(cols, rows)
		h.ctx.Begin()
		h.app.UI(h.ctx)
		h.ctx.End()
		renderer.Draw(rec, h.ctx, h.term.BG)
		if err := os.WriteFile(filepath.Join(dir, name+".html"), []byte(rec.html()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// visit the Geo tab first so every shot's footer shows IPs located
	h.app.setTab(h.app.reportIndex() - 1)
	h.settle()
	for i, tab := range h.app.tabs[:len(h.app.tabs)-1] {
		h.app.setTab(i)
		shoot(strings.ToLower(tab.Name))
	}
	h.app.setTab(len(h.app.tabs) - 1)
	h.app.queryText = "status >= 400 | timeseries by status every 5m limit 6"
	h.app.runExplore()
	shoot("explore")
}

var fakePlaces = []struct {
	w                                  int
	country, cc, region, city, org, as string
}{
	{22, "United States", "US", "Virginia", "Ashburn", "Amazon.com, Inc.", "AS14618"},
	{10, "United States", "US", "California", "San Francisco", "Comcast Cable", "AS7922"},
	{12, "Germany", "DE", "Hesse", "Frankfurt am Main", "Deutsche Telekom AG", "AS3320"},
	{9, "United Kingdom", "GB", "England", "London", "British Telecommunications PLC", "AS2856"},
	{7, "France", "FR", "Île-de-France", "Paris", "Orange S.A.", "AS3215"},
	{7, "Netherlands", "NL", "North Holland", "Amsterdam", "DigitalOcean, LLC", "AS14061"},
	{6, "Canada", "CA", "Ontario", "Toronto", "Rogers Communications", "AS812"},
	{6, "Japan", "JP", "Tokyo", "Tokyo", "NTT Communications", "AS4713"},
	{5, "India", "IN", "Maharashtra", "Mumbai", "Reliance Jio Infocomm", "AS55836"},
	{5, "Brazil", "BR", "São Paulo", "São Paulo", "Claro S.A.", "AS28573"},
	{4, "Australia", "AU", "New South Wales", "Sydney", "Telstra Corporation", "AS1221"},
	{4, "Singapore", "SG", "Singapore", "Singapore", "Google LLC", "AS15169"},
	{3, "Sweden", "SE", "Stockholm", "Stockholm", "Telia Company AB", "AS1299"},
}

// fakeGeo answers like ip-api's batch endpoint, placing each IP by a hash.
func fakeGeo(w http.ResponseWriter, r *http.Request) {
	var ips []string
	json.NewDecoder(r.Body).Decode(&ips)
	total := 0
	for _, p := range fakePlaces {
		total += p.w
	}
	out := make([]map[string]string, len(ips))
	for i, ip := range ips {
		f := fnv.New32a()
		f.Write([]byte(ip))
		n := int(f.Sum32() % uint32(total))
		p := fakePlaces[0]
		for _, c := range fakePlaces {
			if n < c.w {
				p = c
				break
			}
			n -= c.w
		}
		out[i] = map[string]string{"status": "success", "query": ip, "country": p.country, "countryCode": p.cc,
			"regionName": p.region, "city": p.city, "org": p.org, "as": p.as + " " + p.org}
	}
	json.NewEncoder(w).Encode(out)
}

// recorder is a Renderer that keeps the colors of every cell, which the
// headless terminal does not expose, so a frame can be exported as HTML.
// Compositing follows the terminal renderer.
type recorder struct {
	w, h  int
	cells []recCell
	clip  microui.Rect
}

type recCell struct {
	ch     rune
	fg, bg microui.Color
}

func newRecorder(w, h int) *recorder {
	return &recorder{w: w, h: h, cells: make([]recCell, w*h)}
}

func (r *recorder) bounds() microui.Rect                   { return microui.Rect{W: r.w, H: r.h} }
func (r *recorder) TextWidth(_ microui.Font, s string) int { return renderer.StringWidth(s) }
func (r *recorder) TextHeight(microui.Font) int            { return 1 }
func (r *recorder) Size() (int, int)                       { return r.w, r.h }
func (r *recorder) SetClip(rect microui.Rect)              { r.clip = rect.Intersect(r.bounds()) }
func (r *recorder) Present()                               {}
func (r *recorder) at(x, y int) *recCell                   { return &r.cells[y*r.w+x] }
func (r *recorder) DrawIcon(_ microui.Icon, rect microui.Rect, c microui.Color) {
	r.DrawText(nil, "•", microui.Vec2{X: rect.X + (rect.W-1)/2, Y: rect.Y + (rect.H-1)/2}, c)
}

func (r *recorder) Clear(bg microui.Color) {
	bg = bg.WithAlpha(255)
	for i := range r.cells {
		r.cells[i] = recCell{ch: ' ', fg: bg, bg: bg}
	}
	r.clip = r.bounds()
}

func (r *recorder) FillRect(rect microui.Rect, c microui.Color) {
	rc := rect.Intersect(r.clip).Intersect(r.bounds())
	if rc.Empty() {
		return
	}
	for y := rc.Y; y < rc.Y+rc.H; y++ {
		for x := rc.X; x < rc.X+rc.W; x++ {
			cell := r.at(x, y)
			if c.A == 255 {
				*cell = recCell{ch: ' ', fg: c, bg: c}
				continue
			}
			cell.bg = blendColor(cell.bg, c)
			cell.fg = blendColor(cell.fg, c)
		}
	}
}

func (r *recorder) DrawText(_ microui.Font, s string, pos microui.Vec2, c microui.Color) {
	clip := r.clip.Intersect(r.bounds())
	if pos.Y < clip.Y || pos.Y >= clip.Y+clip.H {
		return
	}
	x := pos.X
	for _, ch := range s {
		w := renderer.StringWidth(string(ch))
		if w == 0 {
			continue
		}
		if x >= clip.X+clip.W {
			return
		}
		if x >= clip.X && x+w <= clip.X+clip.W {
			cell := r.at(x, pos.Y)
			cell.ch = ch
			cell.fg = blendColor(cell.bg, c)
			if w == 2 {
				next := r.at(x+1, pos.Y)
				next.ch = 0
				next.bg = cell.bg
			}
		}
		x += w
	}
}

func blendColor(dst, src microui.Color) microui.Color {
	switch src.A {
	case 255:
		return src
	case 0:
		return dst
	}
	a := uint32(src.A)
	mix := func(d, s uint8) uint8 { return uint8((uint32(s)*a + uint32(d)*(255-a) + 127) / 255) }
	return microui.Color{R: mix(dst.R, src.R), G: mix(dst.G, src.G), B: mix(dst.B, src.B), A: 255}
}

func hexColor(c microui.Color) string { return fmt.Sprintf("#%02x%02x%02x", c.R, c.G, c.B) }

// Cell metrics in CSS pixels. Block elements are painted as gradients
// rather than glyphs, so bars and charts have no gaps between rows.
const cellW, cellH = 8.4, 18.0

func (r *recorder) html() string {
	var b strings.Builder
	fmt.Fprintf(&b, `<!doctype html><meta charset="utf-8"><style>
html,body{margin:0;background:transparent}
body{padding:48px}
.win{display:inline-block;border-radius:10px;overflow:hidden;background:%s;
 box-shadow:0 24px 60px rgba(0,0,0,.45),0 0 0 1px rgba(255,255,255,.07)}
.bar{height:30px;background:#2b2b2b;display:flex;align-items:center;gap:8px;padding:0 13px;
 font:13px -apple-system,BlinkMacSystemFont,sans-serif;color:#9c9c9c}
.dot{width:12px;height:12px;border-radius:50%%}
.t{flex:1;text-align:center;margin-right:60px}
.term{padding:10px 12px}
.r{display:flex;height:%gpx}
.r>i{font:normal 14px/%gpx "SF Mono",Menlo,monospace;flex:none;height:%gpx;text-align:center;overflow:hidden;white-space:pre}
</style><div class="win"><div class="bar"><span class="dot" style="background:#ff5f57"></span><span class="dot" style="background:#febc2e"></span><span class="dot" style="background:#28c840"></span><span class="t">datacat — demo</span></div><div class="term">`,
		hexColor(r.cells[0].bg), cellH, cellH, cellH)
	for y := 0; y < r.h; y++ {
		b.WriteString(`<div class="r">`)
		for x := 0; x < r.w; {
			c := r.cells[y*r.w+x]
			if c.ch == 0 { // continuation of a wide glyph
				x++
				continue
			}
			if c.ch == ' ' { // merge a run of blanks on one background
				n := 1
				for x+n < r.w && r.cells[y*r.w+x+n].ch == ' ' && r.cells[y*r.w+x+n].bg == c.bg {
					n++
				}
				fmt.Fprintf(&b, `<i style="width:%gpx;background:%s"></i>`, float64(n)*cellW, hexColor(c.bg))
				x += n
				continue
			}
			w := 1
			if x+1 < r.w && r.cells[y*r.w+x+1].ch == 0 {
				w = 2
			}
			fg, bg := hexColor(c.fg), hexColor(c.bg)
			style := fmt.Sprintf("width:%gpx;background:%s;color:%s", float64(w)*cellW, bg, fg)
			text := html.EscapeString(string(c.ch))
			switch {
			case c.ch == '█':
				style, text = fmt.Sprintf("width:%gpx;background:%s", cellW, fg), ""
			case c.ch == '▀':
				style = fmt.Sprintf("width:%gpx;background:linear-gradient(to bottom,%s 50%%,%s 50%%)", cellW, fg, bg)
				text = ""
			case c.ch >= '▁' && c.ch <= '▇':
				pct := float64(c.ch-'▁'+1) * 12.5
				style = fmt.Sprintf("width:%gpx;background:linear-gradient(to top,%s %g%%,%s %g%%)", cellW, fg, pct, bg, pct)
				text = ""
			}
			fmt.Fprintf(&b, `<i style="%s">%s</i>`, style, text)
			x += w
		}
		b.WriteString("</div>\n")
	}
	b.WriteString("</div></div>")
	return b.String()
}

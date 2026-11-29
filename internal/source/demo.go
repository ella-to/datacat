package source

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"time"
)

// Demo traffic: a few domains with shifting popularity, a scanner, errors and
// latency spikes, so every default widget has something to show.
var (
	demoHosts = []string{"example.com", "api.example.com", "blog.example.com", "shop.example.com", "status.example.com"}
	demoPaths = map[string][]string{
		"example.com":        {"/", "/pricing", "/about", "/login", "/signup", "/static/app.js", "/static/app.css", "/favicon.ico", "/robots.txt"},
		"api.example.com":    {"/v1/users", "/v1/users/42", "/v1/orders", "/v1/orders/7/items", "/v1/search", "/v1/auth/token", "/healthz"},
		"blog.example.com":   {"/", "/posts/hello-world", "/posts/go-1-27-generic-methods", "/posts/tuning-nginx", "/feed.xml", "/tags/go"},
		"shop.example.com":   {"/", "/cart", "/checkout", "/products/12", "/products/31", "/api/cart"},
		"status.example.com": {"/", "/api/status"},
	}
	demoProbes = []string{"/wp-login.php", "/.env", "/.git/config", "/phpmyadmin/", "/xmlrpc.php", "/admin.php", "/wp-admin/setup-config.php"}
	demoUAs    = []string{
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_5) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1",
		"Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0",
		"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)",
		"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko; compatible; GPTBot/1.2; +https://openai.com/gptbot)",
		"curl/8.7.1",
		"Go-http-client/2.0",
	}
	demoRefs = []string{"-", "-", "-", "https://www.google.com/", "https://news.ycombinator.com/", "https://example.com/", "https://t.co/abc", "https://duckduckgo.com/"}
)

type demoGen struct {
	rng   *rand.Rand
	ips   []string
	start time.Time
}

func newDemoGen() *demoGen {
	g := &demoGen{rng: rand.New(rand.NewPCG(1, 2)), start: time.Now()}
	for range 300 {
		g.ips = append(g.ips, fmt.Sprintf("%d.%d.%d.%d", 20+g.rng.IntN(180), g.rng.IntN(256), g.rng.IntN(256), 1+g.rng.IntN(254)))
	}
	return g
}

// rate is requests per second at t: a daily-ish wave plus noise.
func (g *demoGen) rate(t time.Time) float64 {
	ph := float64(t.Unix()%3600) / 3600 * 2 * math.Pi
	return 25 + 12*math.Sin(ph)
}

func (g *demoGen) line(t time.Time) string {
	r := g.rng
	// the blog gets more popular as time goes on (a post went viral)
	weights := []float64{4, 5, 1 + 6*max(0, float64(t.Sub(g.start.Add(-2*time.Hour)))/float64(3*time.Hour)), 2, 0.5}
	host := demoHosts[pick(r, weights)]
	path := demoPaths[host][zipf(r, len(demoPaths[host]))]
	ip := g.ips[zipf(r, len(g.ips))]
	ua := demoUAs[zipf(r, len(demoUAs))]
	method := "GET"
	status := 200
	rt := 0.005 + r.ExpFloat64()*0.04
	bytes := 200 + r.IntN(30000)
	switch {
	case strings.HasPrefix(path, "/v1/") && r.IntN(4) == 0:
		method = "POST"
		status = 201
	case path == "/checkout" && r.IntN(3) == 0:
		method = "POST"
	}
	if strings.Contains(path, "static") || path == "/favicon.ico" {
		if r.IntN(3) == 0 {
			status, bytes = 304, 0
		}
	}
	// a scanner hammering for vulnerable files
	if r.IntN(25) == 0 {
		ip, ua, host = "185.220.101.7", "Mozilla/5.0 zgrab/0.x", demoHosts[r.IntN(2)]
		path, status, bytes = demoProbes[r.IntN(len(demoProbes))], 404, 162
	}
	// the orders endpoint degrades periodically
	if path == "/v1/orders" && t.Minute()%20 < 4 {
		rt += 1.5 + r.Float64()*2
		if r.IntN(3) == 0 {
			status = 502
		}
	}
	if r.IntN(150) == 0 {
		status = 500
	}
	if r.IntN(60) == 0 {
		status = 404
	}
	return fmt.Sprintf(`%s - - [%s] "%s %s HTTP/1.1" %d %d "%s" "%s" "%s" %.3f %.3f`,
		ip, t.Format("02/Jan/2006:15:04:05 -0700"), method, path, status, bytes,
		demoRefs[r.IntN(len(demoRefs))], ua, host, rt, rt*0.9)
}

func pick(r *rand.Rand, w []float64) int {
	var sum float64
	for _, x := range w {
		sum += x
	}
	v := r.Float64() * sum
	for i, x := range w {
		if v < x {
			return i
		}
		v -= x
	}
	return len(w) - 1
}

// zipf picks an index in [0, n) favoring small indexes.
func zipf(r *rand.Rand, n int) int {
	return min(int(math.Floor(math.Pow(r.Float64(), 2.2)*float64(n))), n-1)
}

// runDemo backfills the last few hours and then emits live traffic.
func (r *Runner) runDemo(ctx context.Context) error {
	g := newDemoGen()
	k := &sink{r: r, last: time.Now()}
	r.Status.set(Streaming, nil)
	now := time.Now()
	for t := now.Add(-3 * time.Hour); t.Before(now); {
		k.line([]byte(g.line(t)))
		t = t.Add(time.Duration(float64(time.Second) / g.rate(t) * g.rng.ExpFloat64()))
	}
	k.flush()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case t := <-tick.C:
			n := int(g.rate(t)/10 + g.rng.Float64())
			for range n {
				k.line([]byte(g.line(t)))
			}
			k.flush()
		}
	}
}

// DemoLines returns n synthetic log lines spread over span and ending now
// (for tests and docs). Their density follows the same traffic wave as the
// live demo.
func DemoLines(n int, span time.Duration) []string {
	g := newDemoGen()
	start := time.Now().Add(-span)
	// cumulative expected requests per second of the span, inverted below to
	// place line i where i/n of the traffic has happened
	secs := max(int(span/time.Second), 1)
	cum := make([]float64, secs+1)
	for s := range secs {
		cum[s+1] = cum[s] + g.rate(start.Add(time.Duration(s)*time.Second))
	}
	out := make([]string, n)
	j := 0
	for i := range n {
		target := cum[secs] * float64(i) / float64(n)
		for j < secs-1 && cum[j+1] < target {
			j++
		}
		frac := (target - cum[j]) / (cum[j+1] - cum[j])
		out[i] = g.line(start.Add(time.Duration((float64(j) + frac) * float64(time.Second))))
	}
	return out
}

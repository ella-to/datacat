package query

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ella.to/datacat/internal/geo"
)

func TestGeoFields(t *testing.T) {
	l := line("10:00:00", "GET", "/", 200, "a.com", 0.1)
	s := mkStore(t,
		l, l, // 1.1.1.1 twice
		strings.Replace(l, "1.1.1.1", "2.2.2.2", 1),
		strings.Replace(l, "1.1.1.1", "10.0.0.1", 1),
	)

	SetGeo(nil)
	if r := run(t, s, "top country"); r.Rows[0].Key != "(geo off)" {
		t.Fatalf("without geo: %q", r.Rows[0].Key)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ips []string
		json.NewDecoder(r.Body).Decode(&ips)
		out := []map[string]string{}
		for _, ip := range ips {
			c := map[string]string{"1.1.1.1": "Australia", "2.2.2.2": "France"}[ip]
			out = append(out, map[string]string{"status": "success", "query": ip, "country": c, "city": "X", "as": "AS1 Net"})
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	res, err := geo.New(geo.Config{Provider: "ip-api", URL: srv.URL, Cache: "off", RateLimit: 60000})
	if err != nil {
		t.Fatal(err)
	}
	SetGeo(res)
	defer SetGeo(nil)

	if r := run(t, s, "top country"); r.Rows[0].Key != "(pending)" {
		t.Fatalf("first pass should queue: %+v", r.Rows)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go res.Run(ctx)
	for deadline := time.Now().Add(5 * time.Second); !res.Idle(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("geo never resolved")
		}
	}
	got := map[string]float64{}
	for _, row := range run(t, s, "top country").Rows {
		got[row.Key] = row.Vals[0]
	}
	if got["Australia"] != 2 || got["France"] != 1 || got["(private)"] != 1 {
		t.Fatalf("top country = %v", got)
	}
	if r := run(t, s, "country = France | count"); r.Rows[0].Vals[0] != 1 {
		t.Fatalf("filter on country: %v", r.Rows[0].Vals)
	}
	if r := run(t, s, "stats distinct(asn)"); r.Rows[0].Vals[0] != 2 { // AS1 and (private)
		t.Fatalf("distinct asn: %v", r.Rows[0].Vals)
	}
}

package geo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeIPAPI mimics ip-api.com's batch endpoint and records request sizes.
type fakeIPAPI struct {
	mu      sync.Mutex
	batches []int
	seen    map[string]int
	rl      string // X-Rl header to send
}

func (f *fakeIPAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var ips []string
	if err := json.NewDecoder(r.Body).Decode(&ips); err != nil || r.Method != http.MethodPost {
		http.Error(w, "bad", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.batches = append(f.batches, len(ips))
	for _, ip := range ips {
		f.seen[ip]++
	}
	rl := f.rl
	f.mu.Unlock()
	out := make([]map[string]string, len(ips))
	for i, ip := range ips {
		if ip == "8.8.4.4" {
			out[i] = map[string]string{"status": "fail", "message": "invalid query", "query": ip}
			continue
		}
		out[i] = map[string]string{
			"status": "success", "query": ip, "country": "Testland", "countryCode": "TL",
			"regionName": "North", "city": "City-" + ip, "isp": "Test ISP", "org": "", "as": "AS64500 Test Net",
		}
	}
	if rl != "" {
		w.Header().Set("X-Rl", rl)
		w.Header().Set("X-Ttl", "1")
	}
	json.NewEncoder(w).Encode(out)
}

func newFake(t *testing.T) (*fakeIPAPI, *httptest.Server) {
	f := &fakeIPAPI{seen: map[string]int{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func waitIdle(t *testing.T, r *Resolver) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !r.Idle() {
		if time.Now().After(deadline) {
			t.Fatalf("resolver never drained: %+v", r.Stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func init() { gather = time.Millisecond }

func TestDedupeAndBatching(t *testing.T) {
	f, srv := newFake(t)
	r, err := New(Config{Provider: "ip-api", URL: srv.URL, Cache: "off", RateLimit: 60000})
	if err != nil {
		t.Fatal(err)
	}
	// 250 distinct public IPs, each looked up many times before anything runs
	for range 5 {
		for i := range 250 {
			if _, st := r.Lookup(fmt.Sprintf("1.2.%d.%d", i/200, i%200+1)); st != Pending {
				t.Fatalf("state = %v, want Pending", st)
			}
		}
	}
	if s := r.Stats(); s.Pending != 250 {
		t.Fatalf("pending = %d, want 250 (deduplicated)", s.Pending)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)
	waitIdle(t, r)

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.batches) != 3 || f.batches[0] != 100 || f.batches[2] != 50 {
		t.Fatalf("batches = %v, want [100 100 50]", f.batches)
	}
	for ip, n := range f.seen {
		if n != 1 {
			t.Fatalf("%s sent %d times", ip, n)
		}
	}
	loc, st := r.Lookup("1.2.0.7")
	want := Location{Country: "Testland", CC: "TL", Region: "North", City: "City-1.2.0.7", Org: "Test ISP", ASN: "AS64500"}
	if st != Resolved || loc != want {
		t.Fatalf("got %+v %v, want %+v", loc, st, want)
	}
	if r.Version() == 0 {
		t.Fatal("version did not move")
	}
}

func TestLocalAddressesNeverSent(t *testing.T) {
	f, srv := newFake(t)
	r, _ := New(Config{Provider: "ip-api", URL: srv.URL, Cache: "off", RateLimit: 60000})
	cases := map[string]State{
		"10.0.0.1": Private, "192.168.1.5": Private, "127.0.0.1": Private, "::1": Private,
		"fe80::1": Private, "100.64.3.4": Private, "::ffff:10.1.2.3": Private,
		"-": Unknown, "": Unknown, "not-an-ip": Unknown,
		"8.8.4.4": Pending,
	}
	for ip, want := range cases {
		if _, st := r.Lookup(ip); st != want {
			t.Errorf("%q: state %v, want %v", ip, st, want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)
	waitIdle(t, r)
	if _, st := r.Lookup("8.8.4.4"); st != Unknown {
		t.Errorf("failed lookup: state %v, want Unknown", st)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.seen) != 1 {
		t.Fatalf("sent %v, want only 8.8.4.4", f.seen)
	}
}

func TestRateLimitHeaderPauses(t *testing.T) {
	f, srv := newFake(t)
	f.rl = "0" // window exhausted: must wait X-Ttl before the next request
	r, _ := New(Config{Provider: "ip-api", URL: srv.URL, Cache: "off", RateLimit: 60000})
	for i := range 150 {
		r.Lookup(fmt.Sprintf("5.5.%d.%d", i/200, i%200+1))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)
	time.Sleep(300 * time.Millisecond)
	f.mu.Lock()
	n := len(f.batches)
	f.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d requests during the pause, want 1", n)
	}
	if s := r.Stats(); s.Pending != 50 || time.Until(s.Wait) <= 0 || r.Idle() {
		t.Fatalf("stats %+v: want 50 pending and a wait", s)
	}
}

func TestServerErrorRetries(t *testing.T) {
	var calls atomic.Int32
	f := &fakeIPAPI{seen: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()
	r, _ := New(Config{Provider: "ip-api", URL: srv.URL, Cache: "off", RateLimit: 60000})
	r.Lookup("9.9.9.9")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)
	deadline := time.Now().Add(time.Second)
	for r.Stats().Err == "" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if s := r.Stats(); s.Err == "" || s.Pending != 1 {
		t.Fatalf("after a 500: %+v, want an error and the IP re-queued", s)
	}
}

func TestCachePersists(t *testing.T) {
	f, srv := newFake(t)
	path := filepath.Join(t.TempDir(), "geo.json")
	cfg := Config{Provider: "ip-api", URL: srv.URL, Cache: path, RateLimit: 60000}
	r, _ := New(cfg)
	r.Lookup("3.3.3.3")
	r.Lookup("8.8.4.4") // provider says unknown: cached too, so it is not asked again
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	waitIdle(t, r)
	cancel()
	<-done // Run saves on exit

	r2, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if loc, st := r2.Lookup("3.3.3.3"); st != Resolved || loc.City != "City-3.3.3.3" {
		t.Fatalf("after reload: %+v %v", loc, st)
	}
	if _, st := r2.Lookup("8.8.4.4"); st != Unknown {
		t.Fatalf("unknown not cached: %v", st)
	}
	if s := r2.Stats(); s.Resolved != 1 || s.Pending != 0 {
		t.Fatalf("stats after reload %+v", s)
	}

	// expired entries are dropped
	cfg.CacheTTL = "1ns"
	r3, _ := New(cfg)
	if _, st := r3.Lookup("3.3.3.3"); st != Pending {
		t.Fatalf("expired entry still used: %v", st)
	}
	_ = f
}

func TestIPInfoLite(t *testing.T) {
	var gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.URL.Query().Get("token")
		var ips []string
		json.NewDecoder(r.Body).Decode(&ips)
		out := map[string]any{}
		for _, ip := range ips {
			out[ip] = map[string]any{"ip": ip, "country": "Germany", "country_code": "DE", "asn": "AS3320", "as_name": "Deutsche Telekom AG"}
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	if _, err := New(Config{Provider: "ipinfo", Cache: "off"}); err == nil {
		t.Fatal("ipinfo without a token should fail")
	}
	t.Setenv("TEST_IPINFO_TOKEN", "secret")
	r, err := New(Config{Provider: "ipinfo", Key: "$TEST_IPINFO_TOKEN", URL: srv.URL, Cache: "off", RateLimit: 60000})
	if err != nil {
		t.Fatal(err)
	}
	r.Lookup("80.1.1.1")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)
	waitIdle(t, r)
	loc, st := r.Lookup("80.1.1.1")
	if st != Resolved || loc.CC != "DE" || loc.Country != "Germany" || loc.Org != "Deutsche Telekom AG" || loc.City != "" {
		t.Fatalf("got %+v %v", loc, st)
	}
	if gotToken != "secret" {
		t.Fatalf("token %q", gotToken)
	}
}

func TestValidate(t *testing.T) {
	for _, c := range []Config{{Provider: "nope"}, {Provider: "ip-api", CacheTTL: "soon"}, {Provider: "ip-api", RateLimit: -1}} {
		if c.Validate() == nil {
			t.Errorf("%+v: want an error", c)
		}
	}
	for _, c := range []Config{{}, {Provider: "off"}, {Provider: "ip-api", CacheTTL: "7d"}} {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestNilResolver(t *testing.T) {
	var r *Resolver
	if _, st := r.Lookup("1.1.1.1"); st != Off || r.Version() != 0 {
		t.Fatal("nil resolver should report Off")
	}
}

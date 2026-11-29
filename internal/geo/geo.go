// Package geo resolves client IPs to a country, city and network owner using
// an online lookup service.
//
// Lookups are lazy and deduplicated: the query engine asks for an IP's
// location while scanning records; an IP that has never been seen is put in a
// pending set (each address at most once, however many requests it made) and
// a background worker resolves the set in batches, paced to stay inside the
// provider's free tier. Results are cached in memory and on disk, so a
// restart does not spend the quota again.
package geo

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config is the "geo" section of the dashboard config.
type Config struct {
	// Provider is the lookup service: "ip-api" (free, no key needed),
	// "ipinfo" (free IPinfo Lite with a token; country and network only)
	// or "off".
	Provider string `json:"provider,omitempty"`
	// Key is the API key or token. "$NAME" or "${NAME}" reads it from the
	// environment so it can stay out of the file. For ip-api a key switches
	// to the paid pro endpoint (HTTPS, no rate limit).
	Key string `json:"key,omitempty"`
	// RateLimit caps requests per minute; 0 uses the provider's free-tier
	// limit. Each request resolves a whole batch of IPs.
	RateLimit int `json:"rate_limit,omitempty"`
	// Cache is the file resolved IPs are kept in between runs. Empty uses
	// the user cache directory; "off" keeps them in memory only.
	Cache string `json:"cache,omitempty"`
	// CacheTTL is how long a cached location stays valid (default 30d).
	CacheTTL string `json:"cache_ttl,omitempty"`
	// URL overrides the provider's endpoint (testing, self-hosted mirrors).
	URL string `json:"url,omitempty"`
}

// Enabled reports whether c turns lookups on.
func (c *Config) Enabled() bool {
	return c != nil && c.Provider != "" && c.Provider != "off"
}

// State tells whether an IP's location is known.
type State uint8

const (
	Off      State = iota // geo lookups are not configured
	Pending               // queued, not resolved yet
	Resolved              // Location is filled in
	Private               // private, loopback or reserved address; never looked up
	Unknown               // invalid address, or the provider had no answer
)

// Location is what a provider knows about an IP. Fields a provider does not
// supply are empty.
type Location struct {
	Country string `json:"country,omitempty"`
	CC      string `json:"cc,omitempty"` // ISO 3166 alpha-2 country code
	Region  string `json:"region,omitempty"`
	City    string `json:"city,omitempty"`
	Org     string `json:"org,omitempty"` // ISP or organisation owning the network
	ASN     string `json:"asn,omitempty"` // "AS15169"
}

type entry struct {
	loc   Location
	state State
	at    int64 // unix seconds when resolved
}

// Stats is a snapshot of the resolver's counters.
type Stats struct {
	Provider string
	Resolved int    // IPs with a known location (cached included)
	Pending  int    // IPs waiting for a lookup
	Requests uint64 // HTTP requests made this run
	Err      string // last error, cleared by the next successful request
	Wait     time.Time
}

// Resolver resolves and caches IP locations. Lookup is safe for concurrent
// use and cheap for IPs already seen.
type Resolver struct {
	cfg      Config
	p        provider
	client   *http.Client
	interval time.Duration // minimum gap between requests
	ttl      time.Duration
	cache    string // file path, "" for none

	mu       sync.RWMutex
	known    map[string]entry
	resolved int                 // entries in known with state Resolved
	pending  map[string]struct{} // the dedupe set: IPs queued at most once
	queue    []string            // pending IPs in arrival order
	dirty    bool                // known changed since the last save
	err      string
	wait     time.Time // no requests before this (rate limited)

	wake     chan struct{}
	version  atomic.Uint64
	requests atomic.Uint64
}

// Validate checks c without touching the disk or network.
func (c Config) Validate() error {
	if !c.Enabled() {
		return nil
	}
	if _, err := newProvider(c); err != nil {
		return err
	}
	if c.RateLimit < 0 {
		return fmt.Errorf("geo: rate_limit must be positive")
	}
	_, err := c.ttl()
	return err
}

func (c Config) ttl() (time.Duration, error) {
	if c.CacheTTL == "" {
		return 30 * 24 * time.Hour, nil
	}
	d, err := parseDays(c.CacheTTL)
	if err != nil {
		return 0, fmt.Errorf("geo: cache_ttl: %w", err)
	}
	return d, nil
}

// New validates c and loads the on-disk cache. It does no network I/O; call
// Run to start resolving.
func New(c Config) (*Resolver, error) {
	p, err := newProvider(c)
	if err != nil {
		return nil, err
	}
	ttl, err := c.ttl()
	if err != nil {
		return nil, err
	}
	rpm := c.RateLimit
	if rpm <= 0 {
		rpm = p.perMinute()
	}
	r := &Resolver{
		cfg:      c,
		p:        p,
		client:   &http.Client{Timeout: 20 * time.Second},
		interval: time.Minute / time.Duration(rpm),
		ttl:      ttl,
		known:    map[string]entry{},
		pending:  map[string]struct{}{},
		wake:     make(chan struct{}, 1),
	}
	switch c.Cache {
	case "off", "-":
	case "":
		if dir, err := os.UserCacheDir(); err == nil {
			r.cache = filepath.Join(dir, "datacat", "geo-"+p.name()+".json")
		}
	default:
		r.cache = expandHome(c.Cache)
	}
	if r.cache != "" {
		if err := r.load(); err != nil {
			r.err = "cache: " + err.Error()
		}
	}
	return r, nil
}

// parseDays parses a Go duration, also accepting a "d" (day) suffix.
func parseDays(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		var days int
		if _, err := fmt.Sscanf(n, "%d", &days); err != nil || days <= 0 {
			return 0, fmt.Errorf("%q is not a duration", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%q is not a duration", s)
	}
	return d, nil
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return p
}

// Lookup returns what is known about ip. An IP seen for the first time is
// queued for resolution and reported as Pending.
func (r *Resolver) Lookup(ip string) (Location, State) {
	if r == nil {
		return Location{}, Off
	}
	r.mu.RLock()
	e, ok := r.known[ip]
	_, queued := r.pending[ip]
	r.mu.RUnlock()
	if ok {
		return e.loc, e.state
	}
	if queued {
		return Location{}, Pending
	}
	return r.miss(ip)
}

func (r *Resolver) miss(ip string) (Location, State) {
	st := classify(ip)
	// ip usually points into a whole log line; don't let the map pin it
	ip = strings.Clone(ip)
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.known[ip]; ok {
		return e.loc, e.state
	}
	if st != Pending {
		// decided locally: remember it, but it costs no request and is not
		// worth persisting
		r.known[ip] = entry{state: st}
		return Location{}, st
	}
	if _, ok := r.pending[ip]; !ok {
		r.pending[ip] = struct{}{}
		r.queue = append(r.queue, ip)
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
	return Location{}, Pending
}

// classify decides addresses that never need a lookup.
func classify(ip string) State {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return Unknown
	}
	a = a.Unmap()
	if a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsUnspecified() ||
		a.IsMulticast() || a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() || isReserved(a) {
		return Private
	}
	return Pending
}

var reserved = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), // documentation
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001:db8::/32"),
}

func isReserved(a netip.Addr) bool {
	for _, p := range reserved {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Version changes whenever a lookup completes, so callers can recompute.
func (r *Resolver) Version() uint64 {
	if r == nil {
		return 0
	}
	return r.version.Load()
}

// Stats returns the resolver counters.
func (r *Resolver) Stats() Stats {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return Stats{Provider: r.p.name(), Resolved: r.resolved, Pending: len(r.pending), Requests: r.requests.Load(), Err: r.err, Wait: r.wait}
}

// Idle reports whether nothing is queued or in flight.
func (r *Resolver) Idle() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.pending) == 0
}

// gather is how long the worker lets a burst of new IPs accumulate before
// sending, so one query scan fills a batch instead of spending a request on
// the first few addresses.
var gather = 250 * time.Millisecond

// Run resolves queued IPs until ctx is done, then saves the cache.
func (r *Resolver) Run(ctx context.Context) {
	defer r.save()
	saveTick := time.NewTicker(30 * time.Second)
	defer saveTick.Stop()
	var last time.Time
	backoff := time.Duration(0)
	for {
		r.mu.RLock()
		n, wait := len(r.queue), r.wait
		r.mu.RUnlock()
		if n == 0 {
			select {
			case <-ctx.Done():
				return
			case <-r.wake:
				t := time.NewTimer(gather)
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			case <-saveTick.C:
				r.save()
			}
			continue
		}
		next := last.Add(r.interval)
		if wait.After(next) {
			next = wait
		}
		if d := time.Until(next); d > 0 {
			t := time.NewTimer(d)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-saveTick.C:
				r.save()
			case <-t.C:
			}
			t.Stop()
			continue
		}

		batch := r.take(r.p.batchSize())
		last = time.Now()
		r.requests.Add(1)
		res, pause, err := r.p.lookup(ctx, r.client, batch)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			backoff = min(max(backoff*2, 5*time.Second), 5*time.Minute)
			pause = max(pause, backoff)
		} else {
			backoff = 0
		}
		r.finish(batch, res, err, pause)
	}
}

// take moves up to n IPs off the queue; they stay in the pending set until
// finish so concurrent Lookups do not queue them again.
func (r *Resolver) take(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	n = min(n, len(r.queue))
	batch := append([]string(nil), r.queue[:n]...)
	r.queue = r.queue[n:]
	if len(r.queue) == 0 {
		r.queue = nil // let the backing array go
	}
	return batch
}

func (r *Resolver) finish(batch []string, res map[string]entry, err error, pause time.Duration) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if pause > 0 {
		r.wait = now.Add(pause)
	}
	if err != nil {
		// put the batch back in front and try again later
		r.queue = append(batch, r.queue...)
		r.err = err.Error()
		return
	}
	r.err = ""
	for _, ip := range batch {
		e, ok := res[ip]
		if !ok {
			e = entry{state: Unknown}
		}
		e.at = now.Unix()
		if e.state == Resolved {
			r.resolved++
		}
		r.known[ip] = e
		delete(r.pending, ip)
	}
	r.dirty = true
	r.version.Add(1)
}

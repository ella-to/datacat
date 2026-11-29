package geo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// provider is one lookup service. lookup resolves a batch and returns the
// entries it learned, plus how long to pause before the next request when
// the service asked for it (rate limit exhausted).
type provider interface {
	name() string
	batchSize() int
	perMinute() int // default request rate
	lookup(ctx context.Context, c *http.Client, ips []string) (map[string]entry, time.Duration, error)
}

// Providers lists the supported provider names, for help text.
var Providers = []string{"ip-api", "ipinfo"}

func newProvider(c Config) (provider, error) {
	key := c.Key
	if strings.HasPrefix(key, "$") {
		key = os.ExpandEnv(key)
	}
	if key == "" {
		key = os.Getenv("DATACAT_GEO_KEY")
	}
	switch c.Provider {
	case "ip-api", "ip-api.com":
		p := &ipAPI{key: key, url: c.URL}
		if p.url == "" {
			p.url = "http://ip-api.com/batch" // the free endpoint has no TLS
			if key != "" {
				p.url = "https://pro.ip-api.com/batch"
			}
		}
		return p, nil
	case "ipinfo", "ipinfo.io":
		if key == "" {
			return nil, fmt.Errorf("geo: ipinfo needs a token (free at ipinfo.io); set \"key\"")
		}
		p := &ipinfo{key: key, url: c.URL}
		if p.url == "" {
			p.url = "https://api.ipinfo.io/batch/lite"
		}
		return p, nil
	}
	return nil, fmt.Errorf("geo: unknown provider %q (%s, or off)", c.Provider, strings.Join(Providers, ", "))
}

// post sends a JSON body and decodes a JSON reply into out.
func post(ctx context.Context, c *http.Client, u string, body, out any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "datacat")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(data))
		if len(msg) > 120 {
			msg = msg[:120] + "…"
		}
		return resp, fmt.Errorf("%s: %s %s", hostOf(u), resp.Status, msg)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return resp, fmt.Errorf("%s: bad reply: %w", hostOf(u), err)
	}
	return resp, nil
}

func hostOf(u string) string {
	if p, err := url.Parse(u); err == nil && p.Host != "" {
		return p.Host
	}
	return u
}

// ---- ip-api.com ----------------------------------------------------------

// ipAPI is ip-api.com's batch endpoint: up to 100 IPs per request, 15
// requests per minute on the free tier (non-commercial use, plain HTTP).
// With a key it uses the pro endpoint, which is unlimited and uses HTTPS.
type ipAPI struct {
	key string
	url string
}

func (p *ipAPI) name() string   { return "ip-api" }
func (p *ipAPI) batchSize() int { return 100 }
func (p *ipAPI) perMinute() int {
	if p.key != "" {
		return 600
	}
	return 15
}

type ipAPIResult struct {
	Status      string `json:"status"`
	Message     string `json:"message"`
	Query       string `json:"query"`
	Country     string `json:"country"`
	CountryCode string `json:"countryCode"`
	RegionName  string `json:"regionName"`
	City        string `json:"city"`
	ISP         string `json:"isp"`
	Org         string `json:"org"`
	AS          string `json:"as"` // "AS15169 Google LLC"
}

func (p *ipAPI) lookup(ctx context.Context, c *http.Client, ips []string) (map[string]entry, time.Duration, error) {
	q := url.Values{"fields": {"status,message,query,country,countryCode,regionName,city,isp,org,as"}}
	if p.key != "" {
		q.Set("key", p.key)
	}
	var out []ipAPIResult
	resp, err := post(ctx, c, p.url+"?"+q.Encode(), ips, &out)
	pause := time.Duration(0)
	if resp != nil && p.key == "" {
		// the free tier says how many requests are left in this window;
		// at zero we must wait out X-Ttl or get banned
		ttl, _ := strconv.Atoi(resp.Header.Get("X-Ttl"))
		if resp.Header.Get("X-Rl") == "0" || resp.StatusCode == http.StatusTooManyRequests {
			pause = time.Duration(max(ttl, 1)+1) * time.Second
			if ttl == 0 && resp.StatusCode == http.StatusTooManyRequests {
				pause = time.Minute
			}
		}
	}
	if err != nil {
		return nil, pause, err
	}
	res := make(map[string]entry, len(out))
	for i, r := range out {
		ip := r.Query
		if ip == "" && i < len(ips) {
			ip = ips[i]
		}
		if r.Status != "success" {
			st := Unknown
			if strings.Contains(r.Message, "private") || strings.Contains(r.Message, "reserved") {
				st = Private
			}
			res[ip] = entry{state: st}
			continue
		}
		org := r.Org
		if org == "" {
			org = r.ISP
		}
		asn, _, _ := strings.Cut(r.AS, " ")
		res[ip] = entry{state: Resolved, loc: Location{
			Country: r.Country, CC: r.CountryCode, Region: r.RegionName, City: r.City, Org: org, ASN: asn,
		}}
	}
	return res, pause, nil
}

// ---- ipinfo.io Lite --------------------------------------------------------

// ipinfo is IPinfo Lite: free with a token, no request quota, up to 1000 IPs
// per batch, but only country and network (no region or city).
type ipinfo struct {
	key string
	url string
}

func (p *ipinfo) name() string   { return "ipinfo" }
func (p *ipinfo) batchSize() int { return 1000 }
func (p *ipinfo) perMinute() int { return 60 }

type ipinfoResult struct {
	Country     string `json:"country"`
	CountryCode string `json:"country_code"`
	ASN         string `json:"asn"`
	ASName      string `json:"as_name"`
	Bogon       bool   `json:"bogon"`
}

func (p *ipinfo) lookup(ctx context.Context, c *http.Client, ips []string) (map[string]entry, time.Duration, error) {
	var out map[string]json.RawMessage
	resp, err := post(ctx, c, p.url+"?"+url.Values{"token": {p.key}}.Encode(), ips, &out)
	if err != nil {
		pause := time.Duration(0)
		if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
			pause = time.Minute
		}
		return nil, pause, err
	}
	res := make(map[string]entry, len(out))
	for ip, raw := range out {
		var r ipinfoResult
		if json.Unmarshal(raw, &r) != nil { // an error string instead of an object
			res[ip] = entry{state: Unknown}
			continue
		}
		switch {
		case r.Bogon:
			res[ip] = entry{state: Private}
		case r.CountryCode == "" && r.ASN == "":
			res[ip] = entry{state: Unknown}
		default:
			res[ip] = entry{state: Resolved, loc: Location{Country: r.Country, CC: r.CountryCode, Org: r.ASName, ASN: r.ASN}}
		}
	}
	return res, 0, nil
}

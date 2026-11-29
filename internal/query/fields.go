package query

import (
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"ella.to/datacat/internal/geo"
	"ella.to/datacat/internal/logparse"
)

// fieldKind tells the evaluator how to compare a field.
type fieldKind int

const (
	kindString fieldKind = iota
	kindNumber
)

type fieldDef struct {
	kind fieldKind
	str  func(r *logparse.Record) string
	num  func(r *logparse.Record) (float64, bool)
	doc  string
}

func strField(doc string, f func(r *logparse.Record) string) fieldDef {
	return fieldDef{kind: kindString, str: f, doc: doc}
}

func numField(doc string, f func(r *logparse.Record) (float64, bool)) fieldDef {
	return fieldDef{
		kind: kindNumber, num: f, doc: doc,
		str: func(r *logparse.Record) string {
			v, ok := f(r)
			if !ok {
				return "-"
			}
			return strconv.FormatFloat(v, 'f', -1, 64)
		},
	}
}

// Fields are the names usable in filters, by and aggregations. Names not in
// this table resolve to extra log_format variables ($http_x_forwarded_for
// becomes the field http_x_forwarded_for).
var Fields = map[string]fieldDef{
	"ip":      strField("client address ($remote_addr)", func(r *logparse.Record) string { return r.IP }),
	"user":    strField("$remote_user", func(r *logparse.Record) string { return r.User }),
	"method":  strField("GET, POST, ...", func(r *logparse.Record) string { return r.Method }),
	"path":    strField("request path without query string", func(r *logparse.Record) string { return r.Path }),
	"query":   strField("query string", func(r *logparse.Record) string { return r.Query }),
	"uri":     strField("path plus query string", uri),
	"proto":   strField("HTTP/1.1, HTTP/2.0, ...", func(r *logparse.Record) string { return r.Proto }),
	"host":    strField("domain ($host / $http_host / $server_name)", func(r *logparse.Record) string { return r.Host }),
	"referer": strField("$http_referer", func(r *logparse.Record) string { return r.Referer }),
	"refhost": strField("domain of the referer", refHost),
	"ua":      strField("$http_user_agent", func(r *logparse.Record) string { return r.UA }),
	"agent":   strField("user-agent family: chrome, firefox, safari, bot, curl, ...", func(r *logparse.Record) string { return AgentFamily(r.UA) }),
	"bot":     strField("yes when the user agent looks automated", func(r *logparse.Record) string { return yesNo(isBot(r.UA)) }),
	"ext":     strField("file extension of the path (php, js, ...)", ext),
	"class":   strField("status class: 2xx, 3xx, 4xx, 5xx", class),
	"source":  strField("name of the source the line came from", func(r *logparse.Record) string { return r.Source }),
	"line":    strField("the raw log line", func(r *logparse.Record) string { return r.Raw }),
	"status":  numField("HTTP status code", func(r *logparse.Record) (float64, bool) { return float64(r.Status), r.Status > 0 }),
	"bytes":   numField("response body bytes", func(r *logparse.Record) (float64, bool) { return float64(r.Bytes), true }),
	"rt":      numField("request time, seconds ($request_time)", func(r *logparse.Record) (float64, bool) { return r.RT, r.RT >= 0 }),
	"urt":     numField("upstream time, seconds", func(r *logparse.Record) (float64, bool) { return r.URT, r.URT >= 0 }),
	"hour":    numField("hour of day, local time", func(r *logparse.Record) (float64, bool) { return float64(time.Unix(0, r.Time).Hour()), r.Time > 0 }),
	"weekday": numField("day of week, 0 = Sunday", func(r *logparse.Record) (float64, bool) { return float64(time.Unix(0, r.Time).Weekday()), r.Time > 0 }),
	"depth": numField("number of path segments", func(r *logparse.Record) (float64, bool) {
		return float64(strings.Count(strings.Trim(r.Path, "/"), "/") + 1), true
	}),
	"path1": strField("first path segment, /api/users/7 -> /api", func(r *logparse.Record) string { return pathPrefix(r.Path, 1) }),
	"path2": strField("first two path segments, /api/users/7 -> /api/users", func(r *logparse.Record) string { return pathPrefix(r.Path, 2) }),

	"country": geoField("country of the client IP (needs \"geo\" in the config)", func(l *geo.Location) string { return l.Country }),
	"cc":      geoField("ISO country code of the client IP: US, DE, ...", func(l *geo.Location) string { return l.CC }),
	"region":  geoField("region / state of the client IP (ip-api only)", func(l *geo.Location) string { return l.Region }),
	"city":    geoField("city of the client IP (ip-api only)", func(l *geo.Location) string { return l.City }),
	"org":     geoField("ISP or organisation owning the client IP", func(l *geo.Location) string { return l.Org }),
	"asn":     geoField("autonomous system of the client IP: AS15169, ...", func(l *geo.Location) string { return l.ASN }),
}

// geoResolver backs the location fields; nil until SetGeo.
var geoResolver atomic.Pointer[geo.Resolver]

// SetGeo installs the resolver used by country, city and the other location
// fields. With none installed they read "(geo off)".
func SetGeo(r *geo.Resolver) { geoResolver.Store(r) }

// Geo returns the installed resolver, or nil.
func Geo() *geo.Resolver { return geoResolver.Load() }

// GeoFields are the location field names, for help text.
var GeoFields = []string{"country", "cc", "region", "city", "org", "asn"}

// geoField reads a location attribute of the record's IP. Unresolved IPs get
// a placeholder that groups them visibly in top/stats instead of vanishing.
func geoField(doc string, f func(l *geo.Location) string) fieldDef {
	return strField(doc, func(r *logparse.Record) string {
		loc, st := geoResolver.Load().Lookup(r.IP)
		switch st {
		case geo.Off:
			return "(geo off)"
		case geo.Pending:
			return "(pending)"
		case geo.Private:
			return "(private)"
		case geo.Resolved:
			if v := f(&loc); v != "" {
				return v
			}
		}
		return "(unknown)"
	})
}

// Doc describes the field.
func (f fieldDef) Doc() string { return f.doc }

func lookupField(name string) fieldDef {
	if f, ok := Fields[name]; ok {
		return f
	}
	return strField("", func(r *logparse.Record) string {
		if v, ok := r.Extra[name]; ok {
			return v
		}
		return ""
	})
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func uri(r *logparse.Record) string {
	if r.Query == "" {
		return r.Path
	}
	return r.Path + "?" + r.Query
}

func class(r *logparse.Record) string {
	switch r.Status / 100 {
	case 1:
		return "1xx"
	case 2:
		return "2xx"
	case 3:
		return "3xx"
	case 4:
		return "4xx"
	case 5:
		return "5xx"
	}
	return "-"
}

func ext(r *logparse.Record) string {
	p := r.Path
	slash := strings.LastIndexByte(p, '/')
	dot := strings.LastIndexByte(p, '.')
	if dot <= slash || dot == len(p)-1 {
		return ""
	}
	return strings.ToLower(p[dot+1:])
}

func refHost(r *logparse.Record) string {
	s := r.Referer
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	} else {
		return ""
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	return s
}

func pathPrefix(p string, n int) string {
	idx := 0
	for range n {
		if idx >= len(p) {
			return p
		}
		k := strings.IndexByte(p[idx+1:], '/')
		if k < 0 {
			return p
		}
		idx += k + 1
	}
	return p[:idx]
}

var botWords = []string{"bot", "crawl", "spider", "slurp", "curl", "wget", "python", "go-http", "java/", "httpclient", "okhttp", "scrapy", "headless", "zgrab", "masscan", "nmap", "axios", "node-fetch", "libwww", "facebookexternalhit", "monitor", "uptime", "scan"}

func isBot(ua string) bool {
	if ua == "" {
		return true
	}
	l := strings.ToLower(ua)
	for _, w := range botWords {
		if strings.Contains(l, w) {
			return true
		}
	}
	return false
}

// AgentFamily classifies a user agent coarsely.
func AgentFamily(ua string) string {
	if ua == "" {
		return "(none)"
	}
	l := strings.ToLower(ua)
	switch {
	case strings.Contains(l, "curl"):
		return "curl"
	case strings.Contains(l, "wget"):
		return "wget"
	case strings.Contains(l, "googlebot"):
		return "googlebot"
	case strings.Contains(l, "bingbot"):
		return "bingbot"
	case strings.Contains(l, "gptbot"), strings.Contains(l, "claudebot"), strings.Contains(l, "ccbot"), strings.Contains(l, "perplexity"):
		return "ai-crawler"
	case isBot(ua):
		return "bot"
	case strings.Contains(l, "edg/"):
		return "edge"
	case strings.Contains(l, "opr/"), strings.Contains(l, "opera"):
		return "opera"
	case strings.Contains(l, "firefox"):
		return "firefox"
	case strings.Contains(l, "chrome"), strings.Contains(l, "crios"):
		return "chrome"
	case strings.Contains(l, "safari"):
		return "safari"
	}
	return "other"
}

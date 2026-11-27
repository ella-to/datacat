// Package logparse turns access-log lines into Records. Formats are written in
// nginx log_format syntax ("$remote_addr - $remote_user [$time_local] ..."),
// so the format string from nginx.conf can be pasted in as is.
package logparse

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Record is one parsed request. All string fields are substrings of Raw, so a
// record costs a single allocation for its text.
type Record struct {
	Time    int64 // unix nanoseconds
	Raw     string
	Source  string
	IP      string
	User    string
	Method  string
	Path    string // without the query string
	Query   string // without the leading '?'
	Proto   string
	Host    string
	Referer string
	UA      string
	Status  int
	Bytes   int64
	RT      float64 // request time in seconds, -1 when not logged
	URT     float64 // upstream response time in seconds, -1 when not logged
	Extra   map[string]string
}

// Presets maps names to nginx log_format strings. "auto" tries them in the
// order of AutoOrder.
var Presets = map[string]string{
	"combined":       `$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent "$http_referer" "$http_user_agent"`,
	"common":         `$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent`,
	"vhost_combined": `$host:$server_port $remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent "$http_referer" "$http_user_agent"`,
	"host_combined":  `$host $remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent "$http_referer" "$http_user_agent"`,
	// datacat is the recommended nginx format: combined plus host and timings.
	"datacat": `$remote_addr - $remote_user [$time_local] "$request" $status $body_bytes_sent "$http_referer" "$http_user_agent" "$host" $request_time $upstream_response_time`,
}

// AutoOrder lists presets from most to least specific.
var AutoOrder = []string{"datacat", "vhost_combined", "host_combined", "combined", "common"}

type token struct {
	lit  string // literal text, when name == ""
	name string
}

// Format is a compiled log format.
type Format struct {
	Spec   string
	tokens []token
}

// Compile compiles an nginx log_format string (or a preset name).
func Compile(spec string) (*Format, error) {
	if p, ok := Presets[spec]; ok {
		spec = p
	}
	f := &Format{Spec: spec}
	var lit strings.Builder
	flush := func() {
		if lit.Len() > 0 {
			f.tokens = append(f.tokens, token{lit: lit.String()})
			lit.Reset()
		}
	}
	for i := 0; i < len(spec); {
		c := spec[i]
		if c != '$' {
			lit.WriteByte(c)
			i++
			continue
		}
		j := i + 1
		braced := j < len(spec) && spec[j] == '{'
		if braced {
			j++
		}
		k := j
		for k < len(spec) && isIdent(spec[k]) {
			k++
		}
		if k == j {
			return nil, fmt.Errorf("log format: empty variable name at offset %d", i)
		}
		name := spec[j:k]
		if braced {
			if k >= len(spec) || spec[k] != '}' {
				return nil, fmt.Errorf("log format: unclosed ${ at offset %d", i)
			}
			k++
		}
		flush()
		if n := len(f.tokens); n > 0 && f.tokens[n-1].name != "" {
			return nil, fmt.Errorf("log format: $%s directly follows $%s with no separator", name, f.tokens[n-1].name)
		}
		f.tokens = append(f.tokens, token{name: name})
		i = k
	}
	flush()
	if len(f.tokens) == 0 {
		return nil, fmt.Errorf("log format: empty")
	}
	return f, nil
}

func isIdent(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// Parse parses line into r. When strict is set the line must be consumed
// exactly; otherwise trailing text after the last token is ignored.
func (f *Format) parse(line string, r *Record, strict bool, tc *timeCache) error {
	*r = Record{Raw: line, RT: -1, URT: -1}
	pos := 0
	for i, t := range f.tokens {
		if t.name == "" {
			if !strings.HasPrefix(line[pos:], t.lit) {
				return fmt.Errorf("expected %q at column %d", t.lit, pos)
			}
			pos += len(t.lit)
			continue
		}
		end := len(line)
		if i+1 < len(f.tokens) {
			next := f.tokens[i+1].lit
			k := strings.Index(line[pos:], next)
			if k < 0 {
				return fmt.Errorf("missing %q after $%s", next, t.name)
			}
			end = pos + k
		}
		if err := assign(r, t.name, line[pos:end], tc); err != nil {
			return err
		}
		pos = end
	}
	if strict && pos != len(line) {
		return fmt.Errorf("unexpected trailing text at column %d", pos)
	}
	return nil
}

// timeCache remembers the last parsed timestamp: consecutive lines usually
// share the same second, and time.Parse dominates parsing cost otherwise.
type timeCache struct {
	s string
	t int64
}

func assign(r *Record, name, v string, tc *timeCache) error {
	switch name {
	case "remote_addr":
		r.IP = v
	case "remote_user":
		r.User = v
	case "time_local":
		t, err := tc.parse(v, "02/Jan/2006:15:04:05 -0700")
		if err != nil {
			return fmt.Errorf("bad $time_local %q", v)
		}
		r.Time = t
	case "time_iso8601":
		t, err := tc.parse(v, time.RFC3339)
		if err != nil {
			return fmt.Errorf("bad $time_iso8601 %q", v)
		}
		r.Time = t
	case "msec":
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return fmt.Errorf("bad $msec %q", v)
		}
		r.Time = int64(f * 1e9)
	case "request":
		splitRequest(r, v)
	case "request_method":
		r.Method = v
	case "request_uri":
		r.Path, r.Query, _ = strings.Cut(v, "?")
	case "uri":
		r.Path = v
	case "args", "query_string":
		if v != "-" {
			r.Query = v
		}
	case "server_protocol":
		r.Proto = v
	case "status":
		n, err := strconv.Atoi(v)
		if err != nil || n < 100 || n > 999 {
			return fmt.Errorf("bad $status %q", v)
		}
		r.Status = n
	case "body_bytes_sent", "bytes_sent":
		n, _ := strconv.ParseInt(v, 10, 64)
		r.Bytes = n
	case "http_referer":
		if v != "-" {
			r.Referer = v
		}
	case "http_user_agent":
		if v != "-" {
			r.UA = v
		}
	case "host", "http_host", "server_name":
		if r.Host == "" && v != "-" {
			r.Host = v
		}
	case "request_time":
		r.RT = parseSeconds(v)
	case "upstream_response_time":
		r.URT = parseSeconds(v)
	default:
		if r.Extra == nil {
			r.Extra = make(map[string]string, 2)
		}
		r.Extra[name] = v
	}
	return nil
}

func (tc *timeCache) parse(v, layout string) (int64, error) {
	if v == tc.s && v != "" {
		return tc.t, nil
	}
	t, err := time.Parse(layout, v)
	if err != nil {
		return 0, err
	}
	tc.s, tc.t = v, t.UnixNano()
	return tc.t, nil
}

// parseSeconds reads "0.123", or the first figure of "0.010, 0.004 : 0.2".
func parseSeconds(v string) float64 {
	if i := strings.IndexAny(v, ", :"); i >= 0 {
		v = v[:i]
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return -1
	}
	return f
}

func splitRequest(r *Record, v string) {
	m, rest, ok := strings.Cut(v, " ")
	if !ok || m == "" || !isMethod(m) {
		r.Path = v // garbage such as TLS handshakes sent to port 80
		return
	}
	r.Method = m
	uri := rest
	if i := strings.LastIndexByte(rest, ' '); i >= 0 && strings.HasPrefix(rest[i+1:], "HTTP/") {
		uri, r.Proto = rest[:i], rest[i+1:]
	}
	r.Path, r.Query, _ = strings.Cut(uri, "?")
}

func isMethod(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 'A' || c > 'Z' {
			return false
		}
	}
	return len(s) <= 10
}

// Parser parses lines with a fixed format, or detects one with "auto".
// A Parser is not safe for concurrent use; give each source its own.
type Parser struct {
	fmt  *Format
	auto []*Format
	tc   timeCache
}

// NewParser returns a parser for spec: "auto", a preset name, or a
// log_format string.
func NewParser(spec string) (*Parser, error) {
	if spec == "" || spec == "auto" {
		p := &Parser{}
		for _, n := range AutoOrder {
			f, _ := Compile(n)
			p.auto = append(p.auto, f)
		}
		return p, nil
	}
	f, err := Compile(spec)
	if err != nil {
		return nil, err
	}
	return &Parser{fmt: f}, nil
}

// Detected returns the format in use, or "" while auto-detection is pending.
func (p *Parser) Detected() string {
	if p.fmt == nil {
		return ""
	}
	for name, spec := range Presets {
		if spec == p.fmt.Spec {
			return name
		}
	}
	return "custom"
}

// Parse parses one line (without its newline).
func (p *Parser) Parse(line string, r *Record) error {
	line = strings.TrimRight(line, "\r\n")
	if p.fmt != nil {
		return p.fmt.parse(line, r, false, &p.tc)
	}
	for _, f := range p.auto {
		if f.parse(line, r, true, &p.tc) == nil {
			p.fmt = f
			return nil
		}
	}
	// nothing matched exactly; fall back to the most permissive preset but
	// don't lock it in, a later line may identify the format
	return p.auto[len(p.auto)-2].parse(line, r, false, &p.tc)
}

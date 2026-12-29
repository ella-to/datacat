// Package query implements datacat's small log query language.
//
//	[filter] [| filter ...] [| stage]
//
// Filters:
//
//	status >= 500                 numeric comparison (= != > >= < <=)
//	status = 5xx                  status class shorthand
//	host = api.example.com        exact match; quote values with spaces
//	path = "/api/*"               glob (* matches anything)
//	ua ~ "(?i)bot"                regular expression (!~ negates)
//	method in (POST, PUT)         set membership
//	rt > 500ms   bytes > 1MB      units for durations and sizes
//	wp-login                      bare word: raw line contains it
//	a and b, a or b, not a, (a)   boolean logic; "and" may be omitted
//
// Stages (at most one, last):
//
//	count                         number of requests
//	count by host                 same as: top host
//	top path [limit] 20           most frequent values with share
//	stats count, p95(rt), sum(bytes) [by host] [limit N] [asc]
//	timeseries [agg] [by field] [every 1m] [limit N]
//	trend host [down] [limit N]   rising (or falling) values, 2nd half vs 1st half of the window
//	tail [N]                      latest matching lines
//
// Aggregations: count, rate (per second), sum(f), avg(f), min(f), max(f),
// p50(f) p75(f) p90(f) p95(f) p99(f), distinct(f), pct(condition) (share of
// matching requests in percent, e.g. pct(status >= 500)).
package query

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ella.to/datacat/internal/logparse"
)

// ---- lexer -----------------------------------------------------------------

type tokKind int

const (
	tEOF tokKind = iota
	tWord
	tString
	tOp
	tLParen
	tRParen
	tComma
	tPipe
	tStar
	tBang
)

type tok struct {
	kind tokKind
	s    string
	pos  int
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_./:-@%+?&#*$", r)
}

func lex(src string) ([]tok, error) {
	var out []tok
	rs := []rune(src)
	for i := 0; i < len(rs); {
		r := rs[i]
		switch {
		case unicode.IsSpace(r):
			i++
		case r == '(':
			out = append(out, tok{tLParen, "(", i})
			i++
		case r == ')':
			out = append(out, tok{tRParen, ")", i})
			i++
		case r == ',':
			out = append(out, tok{tComma, ",", i})
			i++
		case r == '|':
			out = append(out, tok{tPipe, "|", i})
			i++
		case r == '"' || r == '\'':
			q := r
			var b strings.Builder
			j := i + 1
			for ; j < len(rs) && rs[j] != q; j++ {
				if rs[j] == '\\' && j+1 < len(rs) && (rs[j+1] == q || rs[j+1] == '\\') {
					j++
				}
				b.WriteRune(rs[j])
			}
			if j >= len(rs) {
				return nil, fmt.Errorf("unterminated string at %d", i)
			}
			out = append(out, tok{tString, b.String(), i})
			i = j + 1
		case r == '=' || r == '<' || r == '>' || r == '~' || r == '!':
			j := i + 1
			if j < len(rs) && (rs[j] == '=' || rs[j] == '~') {
				j++
			}
			s := string(rs[i:j])
			if s == "!" {
				out = append(out, tok{tBang, s, i})
			} else {
				if s == "==" {
					s = "="
				}
				switch s {
				case "=", "!=", "<", "<=", ">", ">=", "~", "!~":
				default:
					return nil, fmt.Errorf("unknown operator %q at %d", s, i)
				}
				out = append(out, tok{tOp, s, i})
			}
			i = j
		case r == '*' && (i+1 == len(rs) || !isWordRune(rs[i+1])):
			out = append(out, tok{tStar, "*", i})
			i++
		case isWordRune(r):
			j := i
			for j < len(rs) && isWordRune(rs[j]) {
				j++
			}
			out = append(out, tok{tWord, string(rs[i:j]), i})
			i = j
		default:
			return nil, fmt.Errorf("unexpected %q at %d", r, i)
		}
	}
	return append(out, tok{tEOF, "", len(rs)}), nil
}

// ---- AST -------------------------------------------------------------------

// Expr is a compiled filter.
type Expr func(r *logparse.Record) bool

// StageKind is the shape of a query's result.
type StageKind int

const (
	StageTail StageKind = iota
	StageStats
	StageTimeseries
	StageTrend
)

// Agg is one aggregation, such as p95(rt).
type Agg struct {
	Fn    string // count rate sum avg min max pNN distinct
	Field string
	def   fieldDef
	q     float64 // quantile for pNN
	cond  Expr    // pct(cond)
	text  string  // pct's condition source, for the label
}

// Label is the column title, e.g. "p95(rt)".
func (a Agg) Label() string {
	switch a.Fn {
	case "count":
		return "count"
	case "rate":
		return "req/s"
	case "pct":
		return "% " + a.text
	}
	return a.Fn + "(" + a.Field + ")"
}

// Stage is the final aggregation step.
type Stage struct {
	Kind  StageKind
	Aggs  []Agg
	By    string
	by    fieldDef
	Limit int
	Every time.Duration
	Down  bool // trend: falling instead of rising
	Asc   bool // stats: ascending order
}

// Query is a parsed query.
type Query struct {
	Src    string
	Filter Expr // nil matches everything
	Stage  Stage
}

// ---- parser ----------------------------------------------------------------

type parser struct {
	src  []rune
	toks []tok
	i    int
}

func (p *parser) peek() tok { return p.toks[p.i] }

// next consumes a token. It stays on the final tEOF, so callers may peek
// again (for an error position) after running out of input.
func (p *parser) next() tok {
	t := p.toks[p.i]
	if t.kind != tEOF {
		p.i++
	}
	return t
}

func (p *parser) isWord(w string) bool {
	t := p.peek()
	return t.kind == tWord && strings.EqualFold(t.s, w)
}

func (p *parser) errf(format string, args ...any) error {
	return fmt.Errorf("at %d: %s", p.peek().pos, fmt.Sprintf(format, args...))
}

var stageWords = map[string]bool{"count": true, "stats": true, "top": true, "timeseries": true, "ts": true, "trend": true, "tail": true}

// Parse parses a query.
func Parse(src string) (*Query, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{src: []rune(src), toks: toks}
	q := &Query{Src: src, Stage: Stage{Kind: StageTail, Limit: 200}}
	var filters []Expr
	for {
		if p.peek().kind == tEOF {
			break
		}
		if p.atStage() {
			t := p.peek()
			if err := p.stage(&q.Stage); err != nil {
				return nil, err
			}
			if p.peek().kind != tEOF {
				return nil, p.errf("unexpected %q after %s stage", p.peek().s, strings.ToLower(t.s))
			}
			break
		}
		e, err := p.or()
		if err != nil {
			return nil, err
		}
		if e != nil {
			filters = append(filters, e)
		}
		switch {
		case p.peek().kind == tPipe:
			p.next()
		case p.peek().kind == tEOF, p.atStage():
		default:
			return nil, p.errf("unexpected %q", p.peek().s)
		}
	}
	q.Filter = And(filters...)
	return q, nil
}

// atStage reports whether the next token starts a stage: a stage word that
// isn't being used as a field ("count > 3", "top in (...)").
func (p *parser) atStage() bool {
	t := p.peek()
	if t.kind != tWord || !stageWords[strings.ToLower(t.s)] {
		return false
	}
	nt := p.toks[p.i+1]
	return nt.kind != tOp && !(nt.kind == tWord && strings.EqualFold(nt.s, "in"))
}

// ParseFilter parses a filter-only expression (no stage). Empty is nil.
func ParseFilter(src string) (Expr, error) {
	if strings.TrimSpace(src) == "" {
		return nil, nil
	}
	q, err := Parse(src)
	if err != nil {
		return nil, err
	}
	if q.Stage.Kind != StageTail || q.Stage.Limit != 200 {
		return nil, fmt.Errorf("a filter can't contain a stage")
	}
	return q.Filter, nil
}

// And combines filters; nil entries match everything.
func And(es ...Expr) Expr {
	var keep []Expr
	for _, e := range es {
		if e != nil {
			keep = append(keep, e)
		}
	}
	switch len(keep) {
	case 0:
		return nil
	case 1:
		return keep[0]
	}
	return func(r *logparse.Record) bool {
		for _, e := range keep {
			if !e(r) {
				return false
			}
		}
		return true
	}
}

func (p *parser) or() (Expr, error) {
	l, err := p.and()
	if err != nil {
		return nil, err
	}
	for p.isWord("or") {
		p.next()
		r, err := p.and()
		if err != nil {
			return nil, err
		}
		a, b := orAll(l), orAll(r)
		l = func(rec *logparse.Record) bool { return a(rec) || b(rec) }
	}
	return l, nil
}

func orAll(e Expr) Expr {
	if e == nil {
		return func(*logparse.Record) bool { return true }
	}
	return e
}

func (p *parser) and() (Expr, error) {
	var es []Expr
	for {
		if p.isWord("and") {
			p.next()
		}
		t := p.peek()
		if t.kind == tEOF || t.kind == tPipe || t.kind == tRParen || p.isWord("or") || p.atStage() {
			break
		}
		e, err := p.unary()
		if err != nil {
			return nil, err
		}
		es = append(es, e)
	}
	if len(es) == 0 {
		return nil, nil
	}
	return And(es...), nil
}

func (p *parser) unary() (Expr, error) {
	if p.isWord("not") || p.peek().kind == tBang {
		p.next()
		e, err := p.unary()
		if err != nil {
			return nil, err
		}
		e = orAll(e)
		return func(r *logparse.Record) bool { return !e(r) }, nil
	}
	return p.primary()
}

func (p *parser) primary() (Expr, error) {
	t := p.next()
	switch t.kind {
	case tLParen:
		e, err := p.or()
		if err != nil {
			return nil, err
		}
		if p.next().kind != tRParen {
			return nil, fmt.Errorf("at %d: missing )", t.pos)
		}
		return orAll(e), nil
	case tStar:
		return func(*logparse.Record) bool { return true }, nil
	case tString:
		s := t.s
		return func(r *logparse.Record) bool { return strings.Contains(r.Raw, s) }, nil
	case tWord:
		nt := p.peek()
		if nt.kind == tOp {
			p.next()
			v := p.next()
			if v.kind != tWord && v.kind != tString {
				return nil, fmt.Errorf("at %d: expected a value after %s", v.pos, nt.s)
			}
			return compileCmp(strings.ToLower(t.s), nt.s, v.s)
		}
		if nt.kind == tWord && strings.EqualFold(nt.s, "in") {
			p.next()
			vals, err := p.list()
			if err != nil {
				return nil, err
			}
			return compileIn(strings.ToLower(t.s), vals)
		}
		s := t.s
		return func(r *logparse.Record) bool { return strings.Contains(r.Raw, s) }, nil
	}
	return nil, fmt.Errorf("at %d: unexpected %q", t.pos, t.s)
}

func (p *parser) list() ([]string, error) {
	if p.next().kind != tLParen {
		return nil, p.errf("expected ( after in")
	}
	var vals []string
	for {
		t := p.next()
		switch t.kind {
		case tWord, tString:
			vals = append(vals, t.s)
		default:
			return nil, fmt.Errorf("at %d: expected a value", t.pos)
		}
		switch p.next().kind {
		case tComma:
			continue
		case tRParen:
			return vals, nil
		default:
			return nil, p.errf("expected , or )")
		}
	}
}

func compileCmp(field, op, val string) (Expr, error) {
	def := lookupField(field)
	if op == "~" || op == "!~" {
		re, err := regexp.Compile(val)
		if err != nil {
			return nil, fmt.Errorf("bad regexp %q: %v", val, err)
		}
		neg := op == "!~"
		get := def.str
		return func(r *logparse.Record) bool { return re.MatchString(get(r)) != neg }, nil
	}
	if def.kind == kindNumber {
		get := def.num
		// status = 5xx
		if len(val) == 3 && val[1:] == "xx" && val[0] >= '1' && val[0] <= '5' && (op == "=" || op == "!=") {
			lo := float64(val[0]-'0') * 100
			neg := op == "!="
			return func(r *logparse.Record) bool {
				v, ok := get(r)
				return ok && (v >= lo && v < lo+100) != neg
			}, nil
		}
		n, err := parseNumber(field, val)
		if err != nil {
			return nil, err
		}
		var cmp func(a float64) bool
		switch op {
		case "=":
			cmp = func(a float64) bool { return a == n }
		case "!=":
			cmp = func(a float64) bool { return a != n }
		case "<":
			cmp = func(a float64) bool { return a < n }
		case "<=":
			cmp = func(a float64) bool { return a <= n }
		case ">":
			cmp = func(a float64) bool { return a > n }
		case ">=":
			cmp = func(a float64) bool { return a >= n }
		}
		return func(r *logparse.Record) bool {
			v, ok := get(r)
			return ok && cmp(v)
		}, nil
	}
	get := def.str
	switch op {
	case "=", "!=":
		neg := op == "!="
		if strings.Contains(val, "*") {
			m := globMatcher(val)
			return func(r *logparse.Record) bool { return m(get(r)) != neg }, nil
		}
		return func(r *logparse.Record) bool { return (get(r) == val) != neg }, nil
	case "<":
		return func(r *logparse.Record) bool { return get(r) < val }, nil
	case "<=":
		return func(r *logparse.Record) bool { return get(r) <= val }, nil
	case ">":
		return func(r *logparse.Record) bool { return get(r) > val }, nil
	case ">=":
		return func(r *logparse.Record) bool { return get(r) >= val }, nil
	}
	return nil, fmt.Errorf("bad operator %s", op)
}

func compileIn(field string, vals []string) (Expr, error) {
	ors := make([]Expr, 0, len(vals))
	def := lookupField(field)
	if def.kind == kindString {
		set := make(map[string]bool, len(vals))
		for _, v := range vals {
			set[v] = true
		}
		get := def.str
		return func(r *logparse.Record) bool { return set[get(r)] }, nil
	}
	for _, v := range vals {
		e, err := compileCmp(field, "=", v)
		if err != nil {
			return nil, err
		}
		ors = append(ors, e)
	}
	return func(r *logparse.Record) bool {
		for _, e := range ors {
			if e(r) {
				return true
			}
		}
		return false
	}, nil
}

// globMatcher matches s against a pattern where * matches any run of bytes.
func globMatcher(pat string) func(string) bool {
	parts := strings.Split(pat, "*")
	return func(s string) bool {
		if !strings.HasPrefix(s, parts[0]) {
			return false
		}
		s = s[len(parts[0]):]
		last := len(parts) - 1
		for _, mid := range parts[1:last] {
			i := strings.Index(s, mid)
			if i < 0 {
				return false
			}
			s = s[i+len(mid):]
		}
		return strings.HasSuffix(s, parts[last])
	}
}

// parseNumber accepts plain numbers plus duration units (rt > 200ms, seconds)
// and size units (bytes > 1MB).
func parseNumber(field, s string) (float64, error) {
	if n, err := strconv.ParseFloat(s, 64); err == nil {
		return n, nil
	}
	if d, err := ParseDuration(s); err == nil {
		return d.Seconds(), nil
	}
	ls := strings.ToLower(s)
	for _, u := range []struct {
		suf string
		mul float64
	}{{"kb", 1 << 10}, {"mb", 1 << 20}, {"gb", 1 << 30}, {"k", 1e3}, {"m", 1e6}, {"b", 1}} {
		if strings.HasSuffix(ls, u.suf) {
			if n, err := strconv.ParseFloat(ls[:len(ls)-len(u.suf)], 64); err == nil {
				return n * u.mul, nil
			}
		}
	}
	return 0, fmt.Errorf("%s: %q is not a number", field, s)
}

// ParseDuration is time.ParseDuration plus d (days) and w (weeks).
func ParseDuration(s string) (time.Duration, error) {
	if n := len(s); n > 1 && (s[n-1] == 'd' || s[n-1] == 'w') {
		f, err := strconv.ParseFloat(s[:n-1], 64)
		if err != nil {
			return 0, err
		}
		day := 24 * time.Hour
		if s[n-1] == 'w' {
			day *= 7
		}
		return time.Duration(f * float64(day)), nil
	}
	return time.ParseDuration(s)
}

// ---- stages ----------------------------------------------------------------

func (p *parser) stage(st *Stage) error {
	kw := strings.ToLower(p.next().s)
	switch kw {
	case "tail":
		st.Kind, st.Limit = StageTail, 200
		return p.options(st, "limit")
	case "count":
		st.Kind, st.Limit = StageStats, 10
		st.Aggs = []Agg{{Fn: "count"}}
		return p.options(st, "by", "limit", "asc")
	case "top":
		st.Kind, st.Limit = StageStats, 10
		st.Aggs = []Agg{{Fn: "count"}}
		f := p.next()
		if f.kind != tWord {
			return fmt.Errorf("at %d: top needs a field, e.g. top path", f.pos)
		}
		st.By, st.by = strings.ToLower(f.s), lookupField(strings.ToLower(f.s))
		return p.options(st, "limit")
	case "stats":
		st.Kind, st.Limit = StageStats, 10
		for {
			a, err := p.agg()
			if err != nil {
				return err
			}
			st.Aggs = append(st.Aggs, a)
			if p.peek().kind != tComma {
				break
			}
			p.next()
		}
		return p.options(st, "by", "limit", "asc")
	case "timeseries", "ts":
		st.Kind, st.Limit = StageTimeseries, 5
		st.Aggs = []Agg{{Fn: "count"}}
		if t := p.peek(); t.kind == tWord && !p.isWord("by") && !p.isWord("every") && !p.isWord("limit") {
			a, err := p.agg()
			if err != nil {
				return err
			}
			st.Aggs = []Agg{a}
		}
		return p.options(st, "by", "every", "limit")
	case "trend":
		st.Kind, st.Limit = StageTrend, 10
		st.Aggs = []Agg{{Fn: "count"}}
		f := p.next()
		if f.kind != tWord {
			return fmt.Errorf("at %d: trend needs a field, e.g. trend host", f.pos)
		}
		st.By, st.by = strings.ToLower(f.s), lookupField(strings.ToLower(f.s))
		return p.options(st, "limit", "down", "up")
	}
	return fmt.Errorf("unknown stage %q", kw)
}

func (p *parser) options(st *Stage, allowed ...string) error {
	ok := func(w string) bool {
		for _, a := range allowed {
			if a == w {
				return true
			}
		}
		return false
	}
	for p.peek().kind != tEOF {
		t := p.next()
		w := strings.ToLower(t.s)
		if t.kind != tWord {
			return fmt.Errorf("at %d: unexpected %q", t.pos, t.s)
		}
		if n, err := strconv.Atoi(w); err == nil && ok("limit") {
			if n <= 0 {
				return fmt.Errorf("at %d: limit needs a positive number", t.pos)
			}
			st.Limit = n
			continue
		}
		if !ok(w) {
			return fmt.Errorf("at %d: unexpected %q (expected %s)", t.pos, t.s, strings.Join(allowed, ", "))
		}
		switch w {
		case "by":
			f := p.next()
			if f.kind != tWord {
				return fmt.Errorf("at %d: by needs a field", f.pos)
			}
			st.By, st.by = strings.ToLower(f.s), lookupField(strings.ToLower(f.s))
		case "limit":
			n, err := strconv.Atoi(p.next().s)
			if err != nil || n <= 0 {
				return fmt.Errorf("limit needs a positive number")
			}
			st.Limit = n
		case "every":
			d, err := ParseDuration(p.next().s)
			if err != nil || d <= 0 {
				return fmt.Errorf("every needs a duration such as 1m")
			}
			st.Every = d
		case "down":
			st.Down = true
		case "up":
			st.Down = false
		case "asc":
			st.Asc = true
		}
	}
	return nil
}

func (p *parser) agg() (Agg, error) {
	t := p.next()
	if t.kind != tWord {
		return Agg{}, fmt.Errorf("at %d: expected an aggregation", t.pos)
	}
	fn := strings.ToLower(t.s)
	switch fn {
	case "count", "rate":
		return Agg{Fn: fn}, nil
	case "pct":
		open := p.next()
		if open.kind != tLParen {
			return Agg{}, fmt.Errorf("at %d: pct needs a condition: pct(status >= 500)", t.pos)
		}
		e, err := p.or()
		if err != nil {
			return Agg{}, err
		}
		cl := p.next()
		if cl.kind != tRParen {
			return Agg{}, fmt.Errorf("at %d: missing )", cl.pos)
		}
		return Agg{Fn: "pct", cond: orAll(e), text: strings.TrimSpace(string(p.src[open.pos+1 : cl.pos]))}, nil
	case "sum", "avg", "min", "max", "distinct", "p50", "p75", "p90", "p95", "p99", "p999":
	default:
		return Agg{}, fmt.Errorf("at %d: unknown aggregation %q", t.pos, t.s)
	}
	if p.next().kind != tLParen {
		return Agg{}, fmt.Errorf("at %d: %s needs a field: %s(field)", t.pos, fn, fn)
	}
	f := p.next()
	if f.kind != tWord {
		return Agg{}, fmt.Errorf("at %d: expected a field", f.pos)
	}
	if p.next().kind != tRParen {
		return Agg{}, fmt.Errorf("at %d: missing )", f.pos)
	}
	a := Agg{Fn: fn, Field: strings.ToLower(f.s), def: lookupField(strings.ToLower(f.s))}
	if fn[0] == 'p' {
		n, _ := strconv.Atoi(fn[1:])
		a.q = float64(n) / 100
		if fn == "p999" {
			a.q = 0.999
		}
	}
	if fn != "distinct" && a.def.kind != kindNumber {
		if _, known := Fields[a.Field]; known {
			return Agg{}, fmt.Errorf("%s needs a numeric field; %s is text", fn, a.Field)
		}
		// extra variables are text; parse them as numbers on the fly
		get := a.def.str
		a.def = numField("", func(r *logparse.Record) (float64, bool) {
			v, err := strconv.ParseFloat(get(r), 64)
			return v, err == nil
		})
	}
	return a, nil
}

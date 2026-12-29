package query

import (
	"cmp"
	"math"
	"slices"
	"time"

	"ella.to/datacat/internal/logparse"
	"ella.to/datacat/internal/store"
)

// Options scope a query execution.
type Options struct {
	From, To int64 // unix ns window; From == 0 means from the oldest record
	Global   Expr  // extra filter ANDed to the query's own (the dashboard filter)
	Buckets  int   // time buckets for timeseries and sparklines (chart width)
}

// Row is one group of a stats or trend result.
type Row struct {
	Key   string
	Vals  []float64
	Spark []float64
}

// Series is one line of a timeseries.
type Series struct {
	Name  string
	Vals  []float64
	Other bool // the folded remainder of series beyond the limit
}

// Line is one tail entry.
type Line struct {
	Time   int64
	Status int
	Raw    string
}

// Result is the output of Exec. Which fields are set depends on Kind.
type Result struct {
	Kind    StageKind
	Cols    []string
	Rows    []Row
	Total   []float64 // per column total over all groups (share of count)
	Series  []Series
	Lines   []Line
	Spark   []float64 // stats without "by": first column over time
	From    int64     // effective window
	To      int64
	Step    int64 // bucket width, ns
	Matched int
	Groups  int // distinct groups before the limit
	Elapsed time.Duration
}

// Exec runs q against s.
func Exec(s *store.Store, q *Query, o Options) *Result {
	start := time.Now()
	info := s.Info()
	if o.To == 0 || o.To > info.MaxT {
		o.To = info.MaxT
	}
	if o.From == 0 || o.From < info.MinT {
		o.From = info.MinT
	}
	o.From = min(o.From, o.To) // a range older than the oldest record matches nothing
	if o.Buckets <= 0 {
		o.Buckets = 60
	}
	filter := And(q.Filter, o.Global)
	from, to := o.From, o.To
	match := func(r *logparse.Record) bool {
		return r.Time >= from && r.Time <= to && (filter == nil || filter(r))
	}

	var res *Result
	switch q.Stage.Kind {
	case StageTail:
		res = execTail(s, q, match)
	case StageStats:
		res = execStats(s, q, o, match)
	case StageTimeseries:
		res = execTimeseries(s, q, o, match)
	case StageTrend:
		res = execTrend(s, q, o, match)
	}
	res.Kind = q.Stage.Kind
	if res.From == 0 {
		res.From = o.From
	}
	res.To = o.To
	res.Elapsed = time.Since(start)
	return res
}

// ---- accumulators ----------------------------------------------------------

type acc struct {
	n, sum, lo, hi float64
	vals           []float64
	set            map[string]struct{}
}

func (a *acc) add(g *Agg, r *logparse.Record) {
	switch g.Fn {
	case "count", "rate":
		a.n++
		return
	case "pct":
		a.n++
		if g.cond(r) {
			a.sum++
		}
		return
	case "distinct":
		if a.set == nil {
			a.set = make(map[string]struct{})
		}
		a.set[g.def.str(r)] = struct{}{}
		return
	}
	v, ok := g.def.num(r)
	if !ok {
		return
	}
	if a.n == 0 || v < a.lo {
		a.lo = v
	}
	if a.n == 0 || v > a.hi {
		a.hi = v
	}
	a.n++
	a.sum += v
	if g.q > 0 {
		a.vals = append(a.vals, v)
	}
}

// value finalizes the accumulator; seconds is the span for rate.
func (a *acc) value(g *Agg, seconds float64) float64 {
	switch g.Fn {
	case "count":
		return a.n
	case "rate":
		return a.n / max(seconds, 1)
	case "pct":
		if a.n == 0 {
			return 0
		}
		return a.sum / a.n * 100
	case "distinct":
		return float64(len(a.set))
	case "sum":
		return a.sum
	case "min":
		return a.lo
	case "max":
		return a.hi
	case "avg":
		if a.n == 0 {
			return 0
		}
		return a.sum / a.n
	}
	if len(a.vals) == 0 {
		return 0
	}
	slices.Sort(a.vals)
	i := int(math.Ceil(g.q*float64(len(a.vals)))) - 1
	return a.vals[min(max(i, 0), len(a.vals)-1)]
}

func spanSeconds(from, to int64) float64 { return float64(to-from) / 1e9 }

// ---- tail ------------------------------------------------------------------

func execTail(s *store.Store, q *Query, match func(*logparse.Record) bool) *Result {
	res := &Result{}
	s.ScanBackward(func(r *logparse.Record) bool {
		if match(r) {
			res.Matched++
			res.Lines = append(res.Lines, Line{Time: r.Time, Status: r.Status, Raw: r.Raw})
		}
		return len(res.Lines) < q.Stage.Limit
	})
	return res
}

// ---- stats -----------------------------------------------------------------

func execStats(s *store.Store, q *Query, o Options, match func(*logparse.Record) bool) *Result {
	st := &q.Stage
	res := &Result{}
	for _, a := range st.Aggs {
		res.Cols = append(res.Cols, a.Label())
	}
	secs := spanSeconds(o.From, o.To)
	na := len(st.Aggs)

	if st.By == "" {
		total := make([]acc, na)
		step := bucketStep(o.From, o.To, o.Buckets, 0)
		nb := int((o.To-o.From)/step) + 1
		buckets := make([]acc, nb)
		first := &st.Aggs[0]
		s.Scan(func(r *logparse.Record) bool {
			if !match(r) {
				return true
			}
			res.Matched++
			for i := range st.Aggs {
				total[i].add(&st.Aggs[i], r)
			}
			buckets[int((r.Time-o.From)/step)].add(first, r)
			return true
		})
		row := Row{Vals: make([]float64, na)}
		for i := range st.Aggs {
			row.Vals[i] = total[i].value(&st.Aggs[i], secs)
		}
		res.Rows = []Row{row}
		res.Spark = make([]float64, nb)
		for i := range buckets {
			res.Spark[i] = buckets[i].value(first, float64(step)/1e9)
		}
		res.Step = step
		return res
	}

	groups := map[string][]acc{}
	totals := make([]acc, na)
	s.Scan(func(r *logparse.Record) bool {
		if !match(r) {
			return true
		}
		res.Matched++
		k := st.by.str(r)
		g := groups[k]
		if g == nil {
			g = make([]acc, na)
			groups[k] = g
		}
		for i := range st.Aggs {
			g[i].add(&st.Aggs[i], r)
			if st.Aggs[i].Fn == "count" || st.Aggs[i].Fn == "sum" || st.Aggs[i].Fn == "rate" {
				totals[i].add(&st.Aggs[i], r)
			}
		}
		return true
	})
	res.Groups = len(groups)
	res.Total = make([]float64, na)
	for i := range st.Aggs {
		res.Total[i] = totals[i].value(&st.Aggs[i], secs)
	}
	rows := make([]Row, 0, len(groups))
	for k, g := range groups {
		row := Row{Key: k, Vals: make([]float64, na)}
		for i := range st.Aggs {
			row.Vals[i] = g[i].value(&st.Aggs[i], secs)
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b Row) int {
		c := cmp.Compare(b.Vals[0], a.Vals[0])
		if st.Asc {
			c = -c
		}
		if c == 0 {
			c = cmp.Compare(a.Key, b.Key)
		}
		return c
	})
	res.Rows = rows[:min(len(rows), st.Limit)]
	return res
}

// bucketStep picks a bucket width for n buckets over [from, to], rounded up
// to a readable interval so bars line up with wall-clock minutes and hours.
func bucketStep(from, to int64, n int, every time.Duration) int64 {
	if every > 0 {
		return int64(every)
	}
	raw := time.Duration(max((to-from)/int64(max(n, 1)), 1))
	for _, d := range []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second, 30 * time.Second,
		time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
		time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour, 7 * 24 * time.Hour} {
		if raw <= d {
			return int64(d)
		}
	}
	return int64(raw)
}

// ---- timeseries ------------------------------------------------------------

const maxBuckets = 2000

func execTimeseries(s *store.Store, q *Query, o Options, match func(*logparse.Record) bool) *Result {
	st := &q.Stage
	agg := &st.Aggs[0]
	res := &Result{Cols: []string{agg.Label()}}
	step := bucketStep(o.From, o.To, o.Buckets, st.Every)
	start := o.From / step * step
	if n := (o.To-start)/step + 1; n > maxBuckets {
		start = (o.To/step - maxBuckets + 1) * step
	}
	nb := int((o.To-start)/step) + 1
	res.Step, res.From = step, start
	stepSecs := float64(step) / 1e9
	bucket := func(r *logparse.Record) int {
		if r.Time < start {
			return -1
		}
		return int((r.Time - start) / step)
	}

	if st.By == "" {
		accs := make([]acc, nb)
		s.Scan(func(r *logparse.Record) bool {
			if match(r) {
				if b := bucket(r); b >= 0 {
					res.Matched++
					accs[b].add(agg, r)
				}
			}
			return true
		})
		vals := make([]float64, nb)
		for i := range accs {
			vals[i] = accs[i].value(agg, stepSecs)
		}
		res.Series = []Series{{Name: agg.Label(), Vals: vals}}
		return res
	}

	// pass 1: rank groups by volume
	counts := map[string]int{}
	s.Scan(func(r *logparse.Record) bool {
		if match(r) && r.Time >= start {
			counts[st.by.str(r)]++
		}
		return true
	})
	res.Groups = len(counts)
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if c := cmp.Compare(counts[b], counts[a]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	top := keys[:min(len(keys), st.Limit)]
	index := make(map[string]int, len(top))
	for i, k := range top {
		index[k] = i
	}
	foldable := agg.Fn == "count" || agg.Fn == "sum" || agg.Fn == "rate"
	hasOther := foldable && len(keys) > len(top)
	ns := len(top)
	if hasOther {
		ns++
	}
	accs := make([][]acc, ns)
	for i := range accs {
		accs[i] = make([]acc, nb)
	}
	// pass 2: bucket the chosen groups
	s.Scan(func(r *logparse.Record) bool {
		if !match(r) {
			return true
		}
		b := bucket(r)
		if b < 0 {
			return true
		}
		i, ok := index[st.by.str(r)]
		if !ok {
			if !hasOther {
				return true
			}
			i = ns - 1
		}
		res.Matched++
		accs[i][b].add(agg, r)
		return true
	})
	for i := range ns {
		ser := Series{Vals: make([]float64, nb)}
		if i < len(top) {
			ser.Name = top[i]
		} else {
			ser.Name, ser.Other = "other", true
		}
		for b := range nb {
			ser.Vals[b] = accs[i][b].value(agg, stepSecs)
		}
		res.Series = append(res.Series, ser)
	}
	return res
}

// ---- trend -----------------------------------------------------------------

const trendSpark = 24

func execTrend(s *store.Store, q *Query, o Options, match func(*logparse.Record) bool) *Result {
	st := &q.Stage
	res := &Result{Cols: []string{"now", "before", "change"}}
	mid := o.From + (o.To-o.From)/2
	type pair struct{ cur, prev float64 }
	counts := map[string]*pair{}
	s.Scan(func(r *logparse.Record) bool {
		if !match(r) {
			return true
		}
		res.Matched++
		k := st.by.str(r)
		p := counts[k]
		if p == nil {
			p = &pair{}
			counts[k] = p
		}
		if r.Time >= mid {
			p.cur++
		} else {
			p.prev++
		}
		return true
	})
	res.Groups = len(counts)
	rows := make([]Row, 0, len(counts))
	for k, p := range counts {
		d := p.cur - p.prev
		if st.Down && d >= 0 || !st.Down && d <= 0 {
			continue
		}
		change := math.Inf(1) // new
		if p.prev > 0 {
			change = d / p.prev * 100
		}
		rows = append(rows, Row{Key: k, Vals: []float64{p.cur, p.prev, change}})
	}
	// rank by absolute movement, damped so 1 -> 3 requests doesn't beat 1000 -> 1500
	score := func(r Row) float64 { return math.Abs(r.Vals[0]-r.Vals[1]) * math.Log1p(r.Vals[0]+r.Vals[1]) }
	slices.SortFunc(rows, func(a, b Row) int {
		if c := cmp.Compare(score(b), score(a)); c != 0 {
			return c
		}
		return cmp.Compare(a.Key, b.Key)
	})
	rows = rows[:min(len(rows), st.Limit)]

	// sparklines for the survivors
	index := make(map[string]int, len(rows))
	for i := range rows {
		index[rows[i].Key] = i
		rows[i].Spark = make([]float64, trendSpark)
	}
	step := max((o.To-o.From)/trendSpark+1, 1)
	if len(rows) > 0 {
		s.Scan(func(r *logparse.Record) bool {
			if match(r) {
				if i, ok := index[st.by.str(r)]; ok {
					rows[i].Spark[min(int((r.Time-o.From)/step), trendSpark-1)]++
				}
			}
			return true
		})
	}
	res.Rows = rows
	return res
}

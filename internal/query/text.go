package query

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ella.to/datacat/internal/logparse"
	"ella.to/datacat/internal/store"
)

// Exact is FormatValue with plain numbers written in full (12345, not
// 12.3k), for readers that calculate with them.
func Exact(v float64, unit string) string {
	if unit == "" && !math.IsInf(v, 0) && !math.IsNaN(v) {
		return strconv.FormatFloat(math.Round(v*1000)/1000, 'f', -1, 64)
	}
	return FormatValue(v, unit)
}

// Table lays out any result except a tail (see Result.Lines) as rows of
// text. format renders a value for its unit: FormatValue or Exact.
func Table(q *Query, r *Result, format func(v float64, unit string) string) (header []string, rows [][]string) {
	st := q.Stage
	switch r.Kind {
	case StageStats:
		if st.By == "" {
			for i, c := range r.Cols {
				rows = append(rows, []string{c, format(r.Rows[0].Vals[i], st.Aggs[i].Unit(""))})
			}
			return nil, rows
		}
		header = append([]string{st.By}, r.Cols...)
		for _, row := range r.Rows {
			cells := []string{keyText(row.Key)}
			for i, v := range row.Vals {
				cells = append(cells, format(v, st.Aggs[i].Unit("")))
			}
			rows = append(rows, cells)
		}
	case StageTrend:
		header = []string{st.By, "now", "before", "change"}
		for _, row := range r.Rows {
			rows = append(rows, []string{keyText(row.Key), format(row.Vals[0], ""), format(row.Vals[1], ""), FormatValue(row.Vals[2], "percent")})
		}
	case StageTimeseries:
		header = []string{"time"}
		for _, s := range r.Series {
			header = append(header, keyText(s.Name))
		}
		if len(r.Series) == 0 {
			break
		}
		for b := range r.Series[0].Vals {
			cells := []string{time.Unix(0, r.From+int64(b)*r.Step).Format("2006-01-02 15:04:05")}
			for _, s := range r.Series {
				cells = append(cells, format(s.Vals[b], st.Aggs[0].Unit("")))
			}
			rows = append(rows, cells)
		}
	}
	return header, rows
}

func keyText(k string) string {
	if k == "" {
		return "(empty)"
	}
	return k
}

// Align renders a table as text lines: the first column flush left, the
// others flush right. Cells longer than maxCell runes are cut. header may be
// nil.
func Align(header []string, rows [][]string, maxCell int) []string {
	all := rows
	if header != nil {
		all = append([][]string{header}, rows...)
	}
	var widths []int
	clean := make([][]string, len(all))
	for i, row := range all {
		clean[i] = make([]string, len(row))
		for j, c := range row {
			c = Clip(c, maxCell)
			clean[i][j] = c
			if j == len(widths) {
				widths = append(widths, 0)
			}
			widths[j] = max(widths[j], len([]rune(c)))
		}
	}
	out := make([]string, len(clean))
	var b strings.Builder
	for i, row := range clean {
		b.Reset()
		for j, c := range row {
			pad := strings.Repeat(" ", widths[j]-len([]rune(c)))
			if j == 0 {
				b.WriteString(c + pad)
			} else {
				b.WriteString("  " + pad + c)
			}
		}
		out[i] = strings.TrimRight(b.String(), " ")
	}
	return out
}

// Clip makes logged text safe to embed in a document: control characters
// become spaces and anything past n runes is cut.
func Clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if rs := []rune(s); len(rs) > n {
		return string(rs[:n]) + "…"
	}
	return s
}

// Has reports whether any record carries the field. Fields the log format
// leaves out ($request_time, $host) otherwise read as zero or empty, which
// looks like a measurement.
func Has(s *store.Store, field string) bool {
	def, found := lookupField(field), false
	s.Scan(func(r *logparse.Record) bool {
		if def.kind == kindNumber {
			_, found = def.num(r)
		} else {
			v := def.str(r)
			found = v != "" && v != "-"
		}
		return !found
	})
	return found
}

// Help is the language reference shown in the Explore tab and given to MCP
// clients.
func Help() string {
	var b strings.Builder
	b.WriteString(`Syntax:  [filter] [| filter] [| stage]
Filters: field = value   != > >= < <=   ~ regex   !~   in (a, b)   status = 5xx   path = "/api/*"
         rt > 300ms   bytes > 1MB   bare words search the raw line   and / or / not / ( )
Stages:  count [by f] · top f [N] · stats agg, agg [by f] [limit N] [asc]
         timeseries [agg] [by f] [every 1m] [limit N] · trend f [down] [N] · tail [N]
Aggs:    count rate sum(f) avg(f) min(f) max(f) p50(f) p90(f) p95(f) p99(f) distinct(f) pct(condition)

Fields:`)
	names := slices.Concat([]string{"ip", "host", "method", "path", "path1", "path2", "query", "uri", "status", "class", "bytes", "rt", "urt",
		"referer", "refhost", "ua", "agent", "bot", "ext", "proto", "user", "source", "hour", "weekday", "depth", "line"}, GeoFields)
	for _, n := range names {
		fmt.Fprintf(&b, "\n  %-8s %s", n, Fields[n].Doc())
	}
	b.WriteString("\n  (any other $variable in your log_format is a field too, e.g. http_x_forwarded_for)")
	return b.String()
}

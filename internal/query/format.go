package query

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Unit picks how a column's numbers are shown. override (a widget's "unit")
// applies to columns that aren't plain counts.
func (a Agg) Unit(override string) string {
	switch a.Fn {
	case "count", "distinct":
		return ""
	case "rate":
		return "rate"
	case "pct":
		return "percent"
	}
	if override != "" {
		return override
	}
	switch a.Field {
	case "bytes":
		return "bytes"
	case "rt", "urt":
		return "seconds"
	}
	return ""
}

// FormatValue renders v compactly for a unit: "", "bytes", "seconds",
// "percent" or "rate".
func FormatValue(v float64, unit string) string {
	if math.IsInf(v, 1) {
		return "new"
	}
	if math.IsNaN(v) {
		return "-"
	}
	switch unit {
	case "bytes":
		return FormatBytes(v)
	case "seconds":
		switch {
		case v == 0:
			return "0"
		case v < 1:
			return fmt.Sprintf("%.0fms", v*1000)
		case v < 60:
			return fmt.Sprintf("%.2fs", v)
		}
		return time.Duration(v * float64(time.Second)).Round(time.Second).String()
	case "percent":
		if v < 10 {
			return fmt.Sprintf("%.2f%%", v)
		}
		return fmt.Sprintf("%.1f%%", v)
	case "rate":
		if v < 10 {
			return fmt.Sprintf("%.2f", v)
		}
		return Human(v)
	}
	return Human(v)
}

// Human renders 1234567 as 1.23M.
func Human(v float64) string {
	a := math.Abs(v)
	switch {
	case a >= 1e9:
		return trimZeros(fmt.Sprintf("%.2f", v/1e9)) + "G"
	case a >= 1e6:
		return trimZeros(fmt.Sprintf("%.2f", v/1e6)) + "M"
	case a >= 1e4:
		return trimZeros(fmt.Sprintf("%.1f", v/1e3)) + "k"
	case a == math.Trunc(a):
		return fmt.Sprintf("%.0f", v)
	case a >= 100:
		return fmt.Sprintf("%.0f", v)
	}
	return trimZeros(fmt.Sprintf("%.2f", v))
}

// FormatBytes renders a byte count with binary units.
func FormatBytes(v float64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for math.Abs(v) >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%.0fB", v)
	}
	return trimZeros(fmt.Sprintf("%.1f", v)) + units[i]
}

func trimZeros(s string) string {
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

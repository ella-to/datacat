// Package config loads datacat's JSON dashboard configuration.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"ella.to/datacat/internal/geo"
	"ella.to/datacat/internal/query"
	"ella.to/datacat/internal/source"
)

// Config is the whole dashboard file.
type Config struct {
	Title      string        `json:"title,omitempty"`
	Format     string        `json:"format,omitempty"`      // default log format: auto, combined, datacat, ... or a log_format string
	Window     string        `json:"window,omitempty"`      // initial time window: 5m 15m 1h 6h 24h 7d all
	Refresh    string        `json:"refresh,omitempty"`     // how often widgets recompute
	MaxRecords int           `json:"max_records,omitempty"` // records kept in memory
	Backfill   int           `json:"backfill,omitempty"`    // default lines loaded per source before following (-1 = all)
	Filter     string        `json:"filter,omitempty"`      // initial global filter, e.g. "bot = no"
	Sources    []source.Spec `json:"sources,omitempty"`
	Geo        *geo.Config   `json:"geo,omitempty"` // IP location lookups; off when absent
	Tabs       []Tab         `json:"tabs,omitempty"`
}

// Tab is one dashboard page.
type Tab struct {
	Name string `json:"name"`
	Rows []Row  `json:"rows"`
}

// Row is a horizontal band of widgets.
type Row struct {
	// Height in terminal rows; 0 shares the remaining height with other
	// flexible rows.
	Height  int      `json:"height,omitempty"`
	Widgets []Widget `json:"widgets"`
}

// Widget is one panel. Its look follows from the query: count/stats without
// "by" render as stat tiles, top/stats by as tables, timeseries as charts,
// trend as a rising/falling list, anything else as a log tail.
type Widget struct {
	Title  string `json:"title"`
	Query  string `json:"query"`
	Width  int    `json:"width,omitempty"`  // relative width within the row (default 1)
	Window string `json:"window,omitempty"` // override the dashboard window, e.g. "24h"
	Unit   string `json:"unit,omitempty"`   // value formatting: "", "bytes", "seconds", "percent"

	Compiled *query.Query  `json:"-"`
	Err      error         `json:"-"`
	Win      time.Duration `json:"-"` // parsed Window; 0 = dashboard window
}

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// Finish fills defaults and compiles every widget query. Query errors are
// kept on the widget (shown in the UI) and also returned joined, so
// "datacat check" can report them.
func (c *Config) Finish() error {
	if c.Title == "" {
		c.Title = "datacat"
	}
	if c.Format == "" {
		c.Format = "auto"
	}
	if c.Window == "" {
		c.Window = "1h"
	}
	if c.Refresh == "" {
		c.Refresh = "2s"
	}
	if c.MaxRecords <= 0 {
		c.MaxRecords = 500_000
	}
	if c.Backfill == 0 {
		c.Backfill = c.MaxRecords
	}
	if len(c.Tabs) == 0 {
		c.Tabs = DefaultTabs()
		if c.Geo.Enabled() {
			c.Tabs = append(c.Tabs, GeoTab())
		}
	}
	if c.Geo != nil {
		if err := c.Geo.Validate(); err != nil {
			return err
		}
	}
	if c.Window != "all" {
		if _, err := query.ParseDuration(c.Window); err != nil {
			return fmt.Errorf("window: %q is not a duration", c.Window)
		}
	}
	if d, err := query.ParseDuration(c.Refresh); err != nil || d <= 0 {
		return fmt.Errorf("refresh: %q is not a duration", c.Refresh)
	}
	if c.Filter != "" {
		if _, err := query.ParseFilter(c.Filter); err != nil {
			return fmt.Errorf("filter: %w", err)
		}
	}
	var errs []error
	for ti := range c.Tabs {
		t := &c.Tabs[ti]
		for ri := range t.Rows {
			if n := len(t.Rows[ri].Widgets); n > 16 {
				errs = append(errs, fmt.Errorf("tab %q row %d: at most 16 widgets per row, got %d", t.Name, ri+1, n))
			}
			for wi := range t.Rows[ri].Widgets {
				w := &t.Rows[ri].Widgets[wi]
				if w.Width <= 0 {
					w.Width = 1
				}
				w.Compiled, w.Err = query.Parse(w.Query)
				if w.Err == nil && w.Window != "" && w.Window != "all" {
					w.Win, w.Err = query.ParseDuration(w.Window)
				}
				if w.Window == "all" {
					w.Win = -1
				}
				if w.Err != nil {
					errs = append(errs, fmt.Errorf("tab %q widget %q: %w", t.Name, w.Title, w.Err))
				}
			}
		}
	}
	if len(errs) > 0 {
		return joinErrs(errs)
	}
	return nil
}

func joinErrs(errs []error) error {
	var b bytes.Buffer
	for i, e := range errs {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(e.Error())
	}
	return fmt.Errorf("%s", b.String())
}

// DefaultTabs is the dashboard used when the config defines none.
func DefaultTabs() []Tab {
	return []Tab{
		{Name: "Overview", Rows: []Row{
			{Height: 7, Widgets: []Widget{
				{Title: "Requests", Query: "count"},
				{Title: "Req/s", Query: "stats rate"},
				{Title: "5xx error rate", Query: "stats pct(status >= 500)", Unit: "percent"},
				{Title: "Unique IPs", Query: "stats distinct(ip)"},
				{Title: "Traffic", Query: "stats sum(bytes)", Unit: "bytes"},
			}},
			{Widgets: []Widget{
				{Title: "Requests by status class", Query: "timeseries by class", Width: 2},
				{Title: "Top domains", Query: "top host"},
			}},
			{Widgets: []Widget{
				{Title: "Top paths", Query: "top path 15"},
				{Title: "Rising domains", Query: "trend host"},
				{Title: "Top IPs", Query: "top ip 15"},
			}},
		}},
		{Name: "Traffic", Rows: []Row{
			{Widgets: []Widget{
				{Title: "Requests by domain", Query: "timeseries by host limit 6", Width: 2},
				{Title: "Methods", Query: "top method"},
			}},
			{Widgets: []Widget{
				{Title: "Rising paths", Query: "trend path2"},
				{Title: "Fading paths", Query: "trend path2 down"},
				{Title: "Bandwidth by path", Query: "stats sum(bytes), count by path limit 15", Unit: "bytes"},
			}},
			{Widgets: []Widget{
				{Title: "Top referrers", Query: "refhost != \"\" | top refhost"},
				{Title: "Browsers & bots", Query: "top agent"},
				{Title: "Extensions", Query: "top ext"},
			}},
		}},
		{Name: "Errors", Rows: []Row{
			{Height: 7, Widgets: []Widget{
				{Title: "4xx", Query: "status = 4xx | count"},
				{Title: "5xx", Query: "status = 5xx | count"},
				{Title: "404s", Query: "status = 404 | count"},
				{Title: "Error rate", Query: "stats pct(status >= 400)", Unit: "percent"},
				{Title: "Erroring IPs", Query: "status >= 400 | stats distinct(ip)"},
			}},
			{Widgets: []Widget{
				{Title: "Errors over time", Query: "status >= 400 | timeseries by status limit 6", Width: 2},
				{Title: "Error rate over time", Query: "timeseries pct(status >= 500)", Unit: "percent"},
				{Title: "5xx paths", Query: "status >= 500 | top path"},
			}},
			{Widgets: []Widget{
				{Title: "404 paths", Query: "status = 404 | top path 15"},
				{Title: "Error domains", Query: "status >= 400 | stats count by host"},
				{Title: "Latest errors", Query: "status >= 500 | tail 100", Width: 2},
			}},
		}},
		{Name: "Clients", Rows: []Row{
			{Widgets: []Widget{
				{Title: "Top IPs", Query: "top ip 20"},
				{Title: "Rising IPs", Query: "trend ip"},
				{Title: "Bots", Query: "bot = yes | top ua 20", Width: 2},
			}},
			{Widgets: []Widget{
				{Title: "Scanners (404-heavy IPs)", Query: "status = 404 | top ip 15"},
				{Title: "Suspicious probes", Query: "path ~ \"(?i)(wp-|\\\\.env|\\\\.git|phpmyadmin|\\\\.php)\" | top path 15"},
				{Title: "User agents", Query: "top ua 15", Width: 2},
			}},
		}},
		{Name: "Performance", Rows: []Row{
			{Height: 7, Widgets: []Widget{
				{Title: "p50 latency", Query: "stats p50(rt)", Unit: "seconds"},
				{Title: "p95 latency", Query: "stats p95(rt)", Unit: "seconds"},
				{Title: "p99 latency", Query: "stats p99(rt)", Unit: "seconds"},
				{Title: "Slow > 1s", Query: "rt > 1s | count"},
			}},
			{Widgets: []Widget{
				{Title: "p95 latency over time", Query: "timeseries p95(rt)", Unit: "seconds", Width: 2},
				{Title: "Slowest paths (p95)", Query: "stats p95(rt), count by path2 limit 15", Unit: "seconds"},
			}},
			{Widgets: []Widget{
				{Title: "p95 by domain", Query: "stats p95(rt), avg(rt), count by host", Unit: "seconds"},
				{Title: "Slow requests", Query: "rt > 1s | tail 100", Width: 2},
			}},
		}},
	}
}

// GeoTab is added to the default dashboard when geo lookups are on.
func GeoTab() Tab {
	return Tab{Name: "Geo", Rows: []Row{
		{Height: 7, Widgets: []Widget{
			{Title: "Countries", Query: "stats distinct(country)"},
			{Title: "Cities", Query: "stats distinct(city)"},
			{Title: "Networks", Query: "stats distinct(asn)"},
			{Title: "Unique IPs", Query: "stats distinct(ip)"},
		}},
		{Widgets: []Widget{
			{Title: "Requests by country", Query: "timeseries by country limit 6", Width: 2},
			{Title: "Top countries", Query: "top country 15"},
		}},
		{Widgets: []Widget{
			{Title: "Top cities", Query: "top city 15"},
			{Title: "Top networks", Query: "stats count, distinct(ip) by org limit 15"},
			{Title: "Rising countries", Query: "trend country"},
		}},
	}}
}

// Example returns a commented-by-example config for "datacat init".
func Example() *Config {
	follow := true
	return &Config{
		Title:      "my servers",
		Format:     "auto",
		Window:     "1h",
		Refresh:    "2s",
		MaxRecords: 500_000,
		Filter:     "",
		Sources: []source.Spec{
			{Name: "web1", Type: "ssh", Host: "deploy@web1.example.com", Path: "/var/log/nginx/access.log", Backfill: 50_000},
			{Name: "local", Type: "file", Path: "./access.log", Follow: &follow},
			{Name: "docker", Type: "command", Command: "docker logs -f --tail 1000 nginx 2>/dev/null"},
		},
		Geo:  &geo.Config{Provider: "ip-api"},
		Tabs: append(DefaultTabs(), GeoTab()),
	}
}

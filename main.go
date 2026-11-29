// Command datacat is a terminal dashboard for nginx-style access logs, local or
// streamed live from remote servers over ssh.
//
//	datacat access.log
//	datacat deploy@web1:/var/log/nginx/access.log
//	datacat -c datacat.json
//	datacat demo
//	datacat query 'status >= 500 | top path' access.log
//	datacat init > datacat.json
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"ella.to/datacat/internal/config"
	"ella.to/datacat/internal/geo"
	"ella.to/datacat/internal/query"
	"ella.to/datacat/internal/source"
	"ella.to/datacat/internal/store"
	"ella.to/datacat/internal/ui"
	"ella.to/microui/renderer"
)

const usage = `datacat - access log dashboard for the terminal

usage:
  datacat [flags] [source ...]     open the dashboard
  datacat demo                     dashboard over synthetic live traffic
  datacat query [flags] QUERY [source ...]
                                   run one query and print the result
  datacat init                     print an example config
  datacat check -c FILE            validate a config

sources:
  ./access.log  /var/log/nginx/access.log*     local files, globs, .gz
  user@host:/var/log/nginx/access.log         over ssh (key auth; uses ~/.ssh/config)
  ssh://user@host:2222/var/log/nginx/access.log
  cmd:docker logs -f --tail 1000 nginx          any command's output

flags:
`

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "init":
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(config.Example())
			return
		case "check":
			os.Exit(check(os.Args[2:]))
		case "query", "q":
			os.Exit(runQuery(os.Args[2:]))
		case "demo":
			os.Args = append([]string{os.Args[0], "cmd:demo"}, os.Args[2:]...)
		case "help", "-h", "--help":
			fmt.Fprint(os.Stderr, usage)
			newFlags(&options{}).PrintDefaults()
			return
		}
	}
	os.Exit(dashboard(os.Args[1:]))
}

type options struct {
	config   string
	format   string
	window   string
	backfill int
	max      int
	filter   string
	sudo     bool
	geo      string
}

func newFlags(o *options) *flag.FlagSet {
	fs := flag.NewFlagSet("datacat", flag.ContinueOnError)
	fs.StringVar(&o.config, "c", "", "dashboard config `file` (JSON)")
	fs.StringVar(&o.format, "format", "", "log format: auto, combined, common, vhost_combined, datacat, or an nginx log_format string")
	fs.StringVar(&o.window, "window", "", "initial time window: 5m 15m 1h 6h 24h 7d all")
	fs.IntVar(&o.backfill, "n", 0, "existing lines to load per source before following (-1 = all)")
	fs.IntVar(&o.max, "max", 0, "records kept in memory (default 500000)")
	fs.StringVar(&o.filter, "filter", "", "initial global filter, e.g. 'bot = no'")
	fs.BoolVar(&o.sudo, "sudo", false, "read remote files with sudo -n")
	fs.StringVar(&o.geo, "geo", "", "IP location `provider`: ip-api (free, no key), ipinfo (needs a token), off. Keys come from the config or $DATACAT_GEO_KEY")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, usage)
		fs.PrintDefaults()
	}
	return fs
}

// parseFlags allows flags before, between and after positional arguments.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var rest []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return rest, nil
		}
		if args[0] == "--" {
			return append(rest, args[1:]...), nil
		}
		rest = append(rest, args[0])
		args = args[1:]
	}
}

// load builds the config from flags, a config file and positional sources.
func load(o *options, args []string) (*config.Config, error) {
	cfg := &config.Config{}
	if o.config != "" {
		c, err := config.Load(o.config)
		if err != nil {
			return nil, err
		}
		cfg = c
	} else if _, err := os.Stat("datacat.json"); err == nil && len(args) == 0 {
		c, err := config.Load("datacat.json")
		if err != nil {
			return nil, err
		}
		cfg = c
	}
	if o.format != "" {
		cfg.Format = o.format
	}
	if o.window != "" {
		cfg.Window = o.window
	}
	if o.backfill != 0 {
		cfg.Backfill = o.backfill
	}
	if o.max > 0 {
		cfg.MaxRecords = o.max
	}
	if o.filter != "" {
		cfg.Filter = o.filter
	}
	if o.geo != "" {
		if cfg.Geo == nil {
			cfg.Geo = &geo.Config{}
		}
		cfg.Geo.Provider = o.geo
	}
	for _, a := range args {
		if a == "cmd:demo" {
			cfg.Sources = append(cfg.Sources, source.Spec{Name: "demo", Type: "demo"})
			if cfg.Title == "" {
				cfg.Title = "datacat demo"
			}
			continue
		}
		s, err := source.ParseTarget(a)
		if err != nil {
			return nil, err
		}
		s.Sudo = s.Sudo || o.sudo
		cfg.Sources = append(cfg.Sources, s)
	}
	if len(cfg.Sources) == 0 {
		return nil, fmt.Errorf("no sources: pass a log file, user@host:/path, or -c config.json (try: datacat demo)")
	}
	// unique names, so the "source" field can tell servers apart
	seen := map[string]int{}
	for i := range cfg.Sources {
		s := &cfg.Sources[i]
		if s.Name == "" {
			s.Name = s.Type
		}
		if n := seen[s.Name]; n > 0 {
			s.Name = fmt.Sprintf("%s#%d", s.Name, n+1)
		}
		seen[s.Name]++
	}
	return cfg, cfg.Finish()
}

func startSources(ctx context.Context, cfg *config.Config, st *store.Store, wg *sync.WaitGroup) ([]*source.Runner, error) {
	var runners []*source.Runner
	for _, spec := range cfg.Sources {
		r, err := source.New(spec, st, cfg.Format, cfg.Backfill)
		if err != nil {
			return nil, err
		}
		runners = append(runners, r)
	}
	for _, r := range runners {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Run(ctx)
		}()
	}
	return runners, nil
}

// startGeo starts IP location lookups when the config asks for them and
// makes the location fields use them. It returns nil when geo is off.
func startGeo(ctx context.Context, cfg *config.Config, wg *sync.WaitGroup) (*geo.Resolver, error) {
	if !cfg.Geo.Enabled() {
		return nil, nil
	}
	r, err := geo.New(*cfg.Geo)
	if err != nil {
		return nil, err
	}
	query.SetGeo(r)
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.Run(ctx)
	}()
	return r, nil
}

func dashboard(args []string) int {
	var o options
	fs := newFlags(&o)
	rest, err := parseFlags(fs, args)
	if err != nil {
		return 2
	}
	cfg, err := load(&o, rest)
	if err != nil {
		fmt.Fprintln(os.Stderr, "datacat:", err)
		return 1
	}
	term, err := renderer.NewTerminal()
	if err != nil {
		fmt.Fprintln(os.Stderr, "datacat:", err)
		return 1
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := store.New(cfg.MaxRecords)
	var wg sync.WaitGroup
	runners, err := startSources(ctx, cfg, st, &wg)
	if err == nil {
		_, err = startGeo(ctx, cfg, &wg)
	}
	if err != nil {
		cancel()
		wg.Wait()
		term.Close()
		fmt.Fprintln(os.Stderr, "datacat:", err)
		return 1
	}
	app := ui.New(cfg, st, runners, term.Size, cancel)
	wg.Add(1)
	go func() {
		defer wg.Done()
		app.Work(ctx)
	}()
	err = renderer.Run(term, app.UI, renderer.WithFPS(15), renderer.WithContext(ctx), renderer.WithSetup(app.Setup))
	cancel()
	wg.Wait()
	if err != nil {
		fmt.Fprintln(os.Stderr, "datacat:", err)
		return 1
	}
	return 0
}

func check(args []string) int {
	var o options
	fs := newFlags(&o)
	if _, err := parseFlags(fs, args); err != nil {
		return 2
	}
	if o.config == "" {
		o.config = "datacat.json"
	}
	cfg, err := config.Load(o.config)
	if err == nil {
		err = cfg.Finish()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, s := range cfg.Sources {
		if _, err := source.New(s, store.New(1), cfg.Format, 0); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	n := 0
	for _, t := range cfg.Tabs {
		for _, r := range t.Rows {
			n += len(r.Widgets)
		}
	}
	fmt.Printf("ok: %d sources, %d tabs, %d widgets\n", len(cfg.Sources), len(cfg.Tabs), n)
	return 0
}

// runQuery loads the sources without following them, runs one query and
// prints the result. Handy for scripts, cron reports and trying queries.
func runQuery(args []string) int {
	var o options
	fs := newFlags(&o)
	follow := false
	fs.BoolVar(&follow, "follow", false, "keep streaming and re-print every refresh")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return 2
	}
	if len(rest) < 1 {
		fmt.Fprintln(os.Stderr, "usage: datacat query [flags] QUERY [source ...]")
		return 2
	}
	q, err := query.Parse(rest[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "query:", err)
		return 1
	}
	if o.backfill == 0 {
		o.backfill = -1
	}
	cfg, err := load(&o, rest[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "datacat:", err)
		return 1
	}
	if !follow {
		f := false
		for i := range cfg.Sources {
			if cfg.Sources[i].Type != "demo" {
				cfg.Sources[i].Follow = &f
			}
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st := store.New(cfg.MaxRecords)
	var wg sync.WaitGroup
	srcCtx, cancelSrc := context.WithCancel(ctx)
	defer cancelSrc()
	runners, err := startSources(srcCtx, cfg, st, &wg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "datacat:", err)
		return 1
	}
	// geo gets its own context and wait group: it must outlive the sources
	// (it resolves after they finish) and save its cache before we exit
	geoCtx, cancelGeo := context.WithCancel(context.Background())
	var geoWG sync.WaitGroup
	defer func() { cancelGeo(); geoWG.Wait() }()
	resolver, err := startGeo(geoCtx, cfg, &geoWG)
	if err != nil {
		fmt.Fprintln(os.Stderr, "datacat:", err)
		return 1
	}
	var filter query.Expr
	if cfg.Filter != "" {
		filter, _ = query.ParseFilter(cfg.Filter)
	}
	run := func() *query.Result {
		info := st.Info()
		opt := query.Options{To: info.MaxT, Global: filter, Buckets: 60}
		if o.window != "" && o.window != "all" {
			d, _ := query.ParseDuration(o.window)
			opt.From = info.MaxT - int64(d)
		}
		return query.Exec(st, q, opt)
	}
	exec := func() { printResult(q, run()) }
	if !follow {
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		var settle <-chan time.Time
		if hasDemo(cfg) {
			settle = time.After(time.Second) // demo traffic never ends
		}
		select {
		case <-done:
		case <-settle:
		case <-ctx.Done():
			return 130
		}
		for _, r := range runners {
			if s := r.Status.Snapshot(); s.Err != "" {
				fmt.Fprintf(os.Stderr, "%s: %s\n", s.Name, s.Err)
			} else if s.Bad > 0 {
				fmt.Fprintf(os.Stderr, "%s: %d lines did not parse (format %q), e.g.\n  %s\n", s.Name, s.Bad, cfg.Format, s.BadSample)
			}
		}
		if resolver != nil {
			run() // queues the IPs the query needs located
			waitGeo(ctx, resolver)
		}
		exec()
		return 0
	}
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-t.C:
			fmt.Print("\033[H\033[2J")
			exec()
		}
	}
}

// waitGeo blocks until every queued IP is resolved, reporting progress on
// stderr. Ctrl-C stops waiting; the result then shows "(pending)" rows.
func waitGeo(ctx context.Context, r *geo.Resolver) {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	start, last := time.Now(), time.Time{}
	for !r.Idle() {
		select {
		case <-ctx.Done():
			fmt.Fprintln(os.Stderr, "\ngeo: interrupted, printing what is resolved")
			return
		case <-t.C:
		}
		if time.Since(start) > time.Second && time.Since(last) > 2*time.Second {
			last = time.Now()
			s := r.Stats()
			msg := fmt.Sprintf("geo: %d IPs left to locate via %s (%d resolved)", s.Pending, s.Provider, s.Resolved)
			if s.Err != "" {
				msg += ": " + s.Err
			}
			if d := time.Until(s.Wait); d > 0 {
				msg += fmt.Sprintf(", rate limited for %s", d.Round(time.Second))
			}
			fmt.Fprintf(os.Stderr, "\r\033[K%s", msg)
		}
	}
	if !last.IsZero() {
		fmt.Fprint(os.Stderr, "\r\033[K")
	}
}

func hasDemo(cfg *config.Config) bool {
	for _, s := range cfg.Sources {
		if s.Type == "demo" {
			return true
		}
	}
	return false
}

func printResult(q *query.Query, r *query.Result) {
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', tabwriter.AlignRight)
	defer tw.Flush()
	st := q.Stage
	switch r.Kind {
	case query.StageTail:
		for i := len(r.Lines) - 1; i >= 0; i-- {
			fmt.Println(r.Lines[i].Raw)
		}
	case query.StageStats:
		if st.By == "" {
			for i, c := range r.Cols {
				fmt.Fprintf(tw, "%s\t%s\t\n", c, query.FormatValue(r.Rows[0].Vals[i], st.Aggs[i].Unit("")))
			}
			break
		}
		fmt.Fprintf(tw, "%s\t%s\t\n", st.By, strings.Join(r.Cols, "\t"))
		for _, row := range r.Rows {
			vals := make([]string, len(row.Vals))
			for i, v := range row.Vals {
				vals[i] = query.FormatValue(v, st.Aggs[i].Unit(""))
			}
			fmt.Fprintf(tw, "%s\t%s\t\n", row.Key, strings.Join(vals, "\t"))
		}
		if r.Groups > len(r.Rows) {
			fmt.Fprintf(tw, "(%d more)\t\n", r.Groups-len(r.Rows))
		}
	case query.StageTrend:
		fmt.Fprintf(tw, "%s\tnow\tbefore\tchange\t\n", st.By)
		for _, row := range r.Rows {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t\n", row.Key, query.Human(row.Vals[0]), query.Human(row.Vals[1]), query.FormatValue(row.Vals[2], "percent"))
		}
	case query.StageTimeseries:
		names := make([]string, len(r.Series))
		for i, s := range r.Series {
			names[i] = s.Name
		}
		fmt.Fprintf(tw, "time\t%s\t\n", strings.Join(names, "\t"))
		if len(r.Series) == 0 {
			break
		}
		for b := range r.Series[0].Vals {
			vals := make([]string, len(r.Series))
			for i, s := range r.Series {
				vals[i] = query.FormatValue(s.Vals[b], st.Aggs[0].Unit(""))
			}
			t := time.Unix(0, r.From+int64(b)*r.Step)
			fmt.Fprintf(tw, "%s\t%s\t\n", t.Format("2006-01-02 15:04:05"), strings.Join(vals, "\t"))
		}
	}
}

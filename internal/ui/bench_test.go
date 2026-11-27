package ui

import (
	"testing"
	"time"

	"ella.to/datacat/internal/config"
	"ella.to/datacat/internal/logparse"
	"ella.to/datacat/internal/query"
	"ella.to/datacat/internal/source"
	"ella.to/datacat/internal/store"
)

// BenchmarkOverviewPass measures one worker pass over the Overview tab with
// the store at its default capacity.
func BenchmarkOverviewPass(b *testing.B) {
	st := store.New(500_000)
	p, _ := logparse.NewParser("auto")
	lines := source.DemoLines(500_000, 6*time.Hour)
	batch := make([]logparse.Record, len(lines))
	for i, l := range lines {
		p.Parse(l, &batch[i])
	}
	st.Add(batch)
	tabs := config.DefaultTabs()
	cfg := &config.Config{Tabs: tabs}
	cfg.Finish()
	ws := tabWidgets(&cfg.Tabs[0])
	info := st.Info()
	b.ResetTimer()
	for b.Loop() {
		for _, w := range ws {
			query.Exec(st, w.Compiled, query.Options{To: info.MaxT, Buckets: 100})
		}
	}
}

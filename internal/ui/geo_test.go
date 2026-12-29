package ui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ella.to/datacat/internal/config"
	"ella.to/datacat/internal/geo"
	"ella.to/datacat/internal/query"
)

func TestGeoTab(t *testing.T) {
	// a service that never answers keeps every IP pending; the tab must still
	// draw, with placeholders and the queue in the footer
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	gc := &geo.Config{Provider: "ip-api", URL: srv.URL, Cache: "off"}
	res, err := geo.New(*gc)
	if err != nil {
		t.Fatal(err)
	}
	query.SetGeo(res)
	defer query.SetGeo(nil)

	h := newHarness(t, 160, 48, &config.Config{Window: "all", Geo: gc})
	last := h.app.tabs[h.app.reportIndex()-1]
	if last.Name != "Geo" {
		t.Fatalf("geo tab not added: last tab %q", last.Name)
	}
	h.app.setTab(h.app.reportIndex() - 1)
	h.settle()
	txt := h.dump("Geo")
	for _, want := range []string{"Top countries", "(pending)", "geo ", "queued"} {
		if !strings.Contains(txt, want) {
			t.Errorf("geo tab: %q not drawn", want)
		}
	}
}

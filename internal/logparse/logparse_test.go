package logparse

import "testing"

func TestParseCombined(t *testing.T) {
	p, _ := NewParser("auto")
	var r Record
	line := `203.0.113.9 - - [26/Nov/2026:21:28:03 -0500] "GET /api/users?page=2 HTTP/1.1" 200 512 "https://example.com/" "curl/8.7.1"`
	if err := p.Parse(line, &r); err != nil {
		t.Fatal(err)
	}
	if p.Detected() != "combined" {
		t.Fatalf("detected %q", p.Detected())
	}
	if r.IP != "203.0.113.9" || r.Method != "GET" || r.Path != "/api/users" || r.Query != "page=2" || r.Status != 200 || r.Bytes != 512 || r.UA != "curl/8.7.1" || r.Referer != "https://example.com/" || r.Time == 0 {
		t.Fatalf("%+v", r)
	}
}

func TestParseDatacat(t *testing.T) {
	p, _ := NewParser("auto")
	var r Record
	line := `1.2.3.4 - bob [26/Nov/2026:21:28:03 +0000] "POST /login HTTP/2.0" 302 0 "-" "Mozilla/5.0" "app.example.com" 0.123 0.120, 0.003`
	if err := p.Parse(line, &r); err != nil {
		t.Fatal(err)
	}
	if p.Detected() != "datacat" || r.Host != "app.example.com" || r.RT != 0.123 || r.URT != 0.120 || r.User != "bob" || r.Referer != "" {
		t.Fatalf("%s %+v", p.Detected(), r)
	}
}

func TestParseCustomAndGarbage(t *testing.T) {
	p, err := NewParser(`$remote_addr [$time_iso8601] "$request" $status $http_x_forwarded_for`)
	if err != nil {
		t.Fatal(err)
	}
	var r Record
	if err := p.Parse(`10.0.0.1 [2026-11-26T10:00:00+00:00] "\x16\x03\x01" 400 9.9.9.9`, &r); err != nil {
		t.Fatal(err)
	}
	if r.Method != "" || r.Path != `\x16\x03\x01` || r.Status != 400 || r.Extra["http_x_forwarded_for"] != "9.9.9.9" {
		t.Fatalf("%+v", r)
	}
	if err := p.Parse(`not a log line`, &r); err == nil {
		t.Fatal("expected error")
	}
}

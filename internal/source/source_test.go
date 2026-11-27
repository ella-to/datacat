package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ella.to/datacat/internal/store"
)

func waitFor(t *testing.T, st *store.Store, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for st.Info().Len != n {
		if time.Now().After(deadline) {
			t.Fatalf("store has %d records, want %d", st.Info().Len, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestFollowFileWithRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	lines := DemoLines(300, time.Hour)
	write := func(p string, ls []string, flag int) {
		f, err := os.OpenFile(p, flag|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString(strings.Join(ls, "\n") + "\n")
		f.Close()
	}
	write(path, lines[:100], os.O_CREATE|os.O_TRUNC)

	st := store.New(1000)
	r, err := New(Spec{Name: "t", Type: "file", Path: path, Backfill: 40}, st, "auto", 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	waitFor(t, st, 40) // backfill: only the last 40 lines
	write(path, lines[100:150], os.O_APPEND)
	waitFor(t, st, 90)

	// a partial line is held until its newline arrives
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(lines[150][:20])
	f.Close()
	time.Sleep(400 * time.Millisecond)
	if st.Info().Len != 90 {
		t.Fatalf("partial line parsed early")
	}
	f, _ = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(lines[150][20:] + "\n")
	f.Close()
	waitFor(t, st, 91)

	// logrotate: move away, create a fresh file
	os.Rename(path, path+".1")
	write(path, lines[200:230], os.O_CREATE|os.O_TRUNC)
	waitFor(t, st, 121)
	if s := r.Status.Snapshot(); s.Bad != 0 || s.Format != "datacat" {
		t.Fatalf("status %+v", s)
	}
}

func TestCommandSource(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.log")
	os.WriteFile(path, []byte(strings.Join(DemoLines(25, time.Hour), "\n")+"\nnot a log line\n"), 0o644)
	st := store.New(100)
	r, err := New(Spec{Name: "c", Type: "command", Command: "cat " + path}, st, "auto", 0)
	if err != nil {
		t.Fatal(err)
	}
	r.Run(context.Background())
	if st.Info().Len != 25 {
		t.Fatalf("len %d", st.Info().Len)
	}
	s := r.Status.Snapshot()
	if s.State != Done || s.Bad != 1 || s.BadSample != "not a log line" {
		t.Fatalf("%+v", s)
	}
}

func TestParseTarget(t *testing.T) {
	cases := map[string]Spec{
		"deploy@web1:/var/log/nginx/access.log":       {Name: "web1", Type: "ssh", Host: "deploy@web1", Path: "/var/log/nginx/access.log"},
		"ssh://root@10.0.0.2:2222/var/log/access.log": {Name: "10.0.0.2", Type: "ssh", Host: "root@10.0.0.2", Port: 2222, Path: "/var/log/access.log"},
		"cmd:docker logs -f nginx":                    {Name: "cmd", Type: "command", Command: "docker logs -f nginx"},
		"./logs/access.log":                           {Name: "access.log", Type: "file", Path: "./logs/access.log"},
	}
	for in, want := range cases {
		got, err := ParseTarget(in)
		if err != nil || got.Name != want.Name || got.Type != want.Type || got.Host != want.Host || got.Path != want.Path || got.Port != want.Port || got.Command != want.Command {
			t.Errorf("%s: got %+v, want %+v (%v)", in, got, want, err)
		}
	}
}

func TestSSHArgv(t *testing.T) {
	r := &Runner{Spec: Spec{Type: "ssh", Host: "web1", Path: "/var/log/it's.log", Backfill: 500, Sudo: true, Port: 22}}
	got := strings.Join(r.sshArgv(false), " ")
	if !strings.Contains(got, "-p 22") || !strings.HasSuffix(got, `web1 -- sudo -n tail -n 500 -F '/var/log/it'\''s.log'`) {
		t.Fatal(got)
	}
	if got := strings.Join(r.sshArgv(true), " "); !strings.Contains(got, "tail -n 0 -F") {
		t.Fatal(got)
	}
}

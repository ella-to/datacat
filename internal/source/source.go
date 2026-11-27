// Package source streams log lines from local files, remote hosts over ssh,
// or any command, parses them and feeds the store.
package source

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"ella.to/datacat/internal/logparse"
	"ella.to/datacat/internal/store"
)

// Spec describes one source; it is also the JSON config schema.
type Spec struct {
	Name    string   `json:"name,omitempty"`
	Type    string   `json:"type"`               // file | ssh | command
	Path    string   `json:"path,omitempty"`     // file: path or glob; ssh: remote path
	Host    string   `json:"host,omitempty"`     // ssh: [user@]host, any ~/.ssh/config alias works
	Port    int      `json:"port,omitempty"`     // ssh
	SSHArgs []string `json:"ssh_args,omitempty"` // extra ssh flags, e.g. ["-i", "~/.ssh/prod"]
	Sudo    bool     `json:"sudo,omitempty"`     // ssh: read the file with sudo -n
	Command string   `json:"command,omitempty"`  // command: run with sh -c; ssh: remote command overriding tail
	// Backfill is how many existing lines to load before following:
	// 0 uses the default, -1 loads everything.
	Backfill int    `json:"backfill,omitempty"`
	Follow   *bool  `json:"follow,omitempty"` // keep reading new lines (default true)
	Format   string `json:"format,omitempty"` // per-source log format override
}

// State is a source's lifecycle phase.
type State string

const (
	Connecting State = "connecting"
	Streaming  State = "streaming"
	Retrying   State = "retrying"
	Done       State = "done"
	Failed     State = "failed"
)

// Status is a source's live status, safe for concurrent use.
type Status struct {
	mu       sync.Mutex
	name     string
	state    State
	err      string
	lines    uint64
	bad      uint64
	lastLine time.Time
	format   string
	sample   string // last line that failed to parse
}

// Snapshot is a copy of a Status.
type Snapshot struct {
	Name, Err, Format, BadSample string
	State                        State
	Lines, Bad                   uint64
	LastLine                     time.Time
}

func (s *Status) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Snapshot{Name: s.name, Err: s.err, Format: s.format, BadSample: s.sample, State: s.state, Lines: s.lines, Bad: s.bad, LastLine: s.lastLine}
}

func (s *Status) set(st State, err error) {
	s.mu.Lock()
	s.state = st
	if err != nil {
		s.err = err.Error()
	} else if st == Streaming {
		s.err = ""
	}
	s.mu.Unlock()
}

// Runner owns a source goroutine.
type Runner struct {
	Spec   Spec
	Status *Status
	store  *store.Store
	parser *logparse.Parser
}

// New prepares a runner. defaultFormat applies when the spec has none;
// defaultBackfill when the spec's Backfill is 0.
func New(spec Spec, st *store.Store, defaultFormat string, defaultBackfill int) (*Runner, error) {
	if spec.Format == "" {
		spec.Format = defaultFormat
	}
	p, err := logparse.NewParser(spec.Format)
	if err != nil {
		return nil, fmt.Errorf("source %s: %w", spec.Name, err)
	}
	if spec.Backfill == 0 {
		spec.Backfill = defaultBackfill
	}
	switch spec.Type {
	case "file":
		if spec.Path == "" {
			return nil, fmt.Errorf("source %s: file needs a path", spec.Name)
		}
	case "ssh":
		if spec.Host == "" || spec.Path == "" && spec.Command == "" {
			return nil, fmt.Errorf("source %s: ssh needs host and path", spec.Name)
		}
	case "command":
		if spec.Command == "" {
			return nil, fmt.Errorf("source %s: command needs a command", spec.Name)
		}
	case "demo":
	default:
		return nil, fmt.Errorf("source %s: unknown type %q (file, ssh, command)", spec.Name, spec.Type)
	}
	return &Runner{Spec: spec, Status: &Status{name: spec.Name, state: Connecting}, store: st, parser: p}, nil
}

func (r *Runner) follow() bool { return r.Spec.Follow == nil || *r.Spec.Follow }

// Run streams until ctx is done or the source ends.
func (r *Runner) Run(ctx context.Context) {
	var err error
	switch r.Spec.Type {
	case "file":
		err = r.runFile(ctx)
	case "ssh":
		err = r.runCommand(ctx, r.sshArgv)
	case "command":
		err = r.runCommand(ctx, func(bool) []string { return []string{"sh", "-c", r.Spec.Command} })
	case "demo":
		err = r.runDemo(ctx)
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		r.Status.set(Failed, err)
	} else {
		r.Status.set(Done, nil)
	}
}

// ---- line sink -------------------------------------------------------------

// sink batches parsed records into the store.
type sink struct {
	r     *Runner
	batch []logparse.Record
	last  time.Time
}

func (k *sink) line(b []byte) {
	b = bytes.TrimRight(b, "\r\n")
	if len(b) == 0 {
		return
	}
	var rec logparse.Record
	st := k.r.Status
	if err := k.r.parser.Parse(string(b), &rec); err != nil {
		st.mu.Lock()
		st.bad++
		st.sample = string(b)
		st.mu.Unlock()
		return
	}
	rec.Source = k.r.Spec.Name
	k.batch = append(k.batch, rec)
	if len(k.batch) >= 2000 || time.Since(k.last) > 200*time.Millisecond {
		k.flush()
	}
}

func (k *sink) flush() {
	k.last = time.Now()
	if len(k.batch) == 0 {
		return
	}
	k.r.store.Add(k.batch)
	st := k.r.Status
	st.mu.Lock()
	st.lines += uint64(len(k.batch))
	st.lastLine = time.Unix(0, k.batch[len(k.batch)-1].Time)
	st.format = k.r.parser.Detected()
	st.mu.Unlock()
	k.batch = k.batch[:0]
}

// pump reads lines from rd until EOF, flushing periodically.
func (k *sink) pump(rd io.Reader) error {
	br := bufio.NewReaderSize(rd, 256<<10)
	for {
		b, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// overlong line: consume and drop the rest
			for errors.Is(err, bufio.ErrBufferFull) {
				_, err = br.ReadSlice('\n')
			}
			continue
		}
		if len(b) > 0 {
			k.line(b)
		}
		if br.Buffered() == 0 {
			k.flush()
		}
		if err != nil {
			k.flush()
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// ---- files -----------------------------------------------------------------

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}

func (r *Runner) runFile(ctx context.Context) error {
	paths, err := filepath.Glob(expandHome(r.Spec.Path))
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return fmt.Errorf("no file matches %s", r.Spec.Path)
	}
	// oldest first, so rotated logs (access.log.2.gz, access.log.1) load before the live one
	slices.SortFunc(paths, func(a, b string) int {
		ia, _ := os.Stat(a)
		ib, _ := os.Stat(b)
		if ia == nil || ib == nil {
			return strings.Compare(a, b)
		}
		return ia.ModTime().Compare(ib.ModTime())
	})
	k := &sink{r: r, last: time.Now()}
	r.Status.set(Streaming, nil)
	for i, p := range paths {
		live := i == len(paths)-1 && r.follow() && !strings.HasSuffix(p, ".gz")
		if live {
			return r.followFile(ctx, k, p, len(paths) == 1)
		}
		if err := readWhole(ctx, k, p); err != nil {
			return err
		}
	}
	return nil
}

func readWhole(ctx context.Context, k *sink, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var rd io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		defer gz.Close()
		rd = gz
	}
	return k.pump(ctxReader{ctx, rd})
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// seekLastLines positions f so that about n lines remain before EOF.
func seekLastLines(f *os.File, n int) error {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	const chunk = 64 << 10
	buf := make([]byte, chunk)
	pos, lines := size, 0
	for pos > 0 {
		sz := int64(min(chunk, pos))
		pos -= sz
		if _, err := f.ReadAt(buf[:sz], pos); err != nil {
			return err
		}
		for i := sz - 1; i >= 0; i-- {
			if buf[i] == '\n' && pos+i != size-1 {
				lines++
				if lines >= n {
					_, err := f.Seek(pos+i+1, io.SeekStart)
					return err
				}
			}
		}
	}
	_, err = f.Seek(0, io.SeekStart)
	return err
}

// followFile is tail -F: backfill, then poll for appended data, reopening on
// rotation or truncation.
func (r *Runner) followFile(ctx context.Context, k *sink, path string, backfill bool) error {
	open := func(fromEnd bool) (*os.File, os.FileInfo, error) {
		f, err := os.Open(path)
		if err != nil {
			return nil, nil, err
		}
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, nil, err
		}
		if fromEnd && r.Spec.Backfill >= 0 {
			err = seekLastLines(f, r.Spec.Backfill)
		}
		return f, fi, err
	}
	f, fi, err := open(backfill)
	if err != nil {
		return err
	}
	defer func() { f.Close() }()

	var partial []byte
	buf := make([]byte, 256<<10)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		// drain everything available
		for {
			n, err := f.Read(buf)
			if n > 0 {
				data := buf[:n]
				for {
					i := bytes.IndexByte(data, '\n')
					if i < 0 {
						partial = append(partial, data...)
						break
					}
					if len(partial) > 0 {
						partial = append(partial, data[:i]...)
						k.line(partial)
						partial = partial[:0]
					} else {
						k.line(data[:i])
					}
					data = data[i+1:]
				}
			}
			if err != nil || n == 0 {
				break
			}
		}
		k.flush()
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		// rotation (new inode at path) or truncation
		nfi, err := os.Stat(path)
		if err != nil {
			continue // mid-rotation; the old handle stays valid
		}
		pos, _ := f.Seek(0, io.SeekCurrent)
		if !os.SameFile(fi, nfi) || nfi.Size() < pos {
			nf, nfi2, err := open(false)
			if err != nil {
				continue
			}
			f.Close()
			f, fi, partial = nf, nfi2, partial[:0]
		}
	}
}

// ---- commands and ssh ------------------------------------------------------

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// sshArgv builds the ssh command line. On reconnects, backfill is skipped so
// lines aren't loaded twice.
func (r *Runner) sshArgv(reconnect bool) []string {
	s := r.Spec
	argv := []string{"ssh", "-T",
		"-o", "BatchMode=yes", // never prompt: the terminal belongs to the UI
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=10",
	}
	if s.Port > 0 {
		argv = append(argv, "-p", strconv.Itoa(s.Port))
	}
	for _, a := range s.SSHArgs {
		argv = append(argv, expandHome(a))
	}
	remote := s.Command
	if remote == "" {
		n := "+1"
		if s.Backfill >= 0 {
			n = strconv.Itoa(s.Backfill)
		}
		if reconnect {
			n = "0"
		}
		flag := "-F"
		if !r.follow() {
			flag = ""
		}
		remote = fmt.Sprintf("tail -n %s %s %s", n, flag, shellQuote(s.Path))
		if s.Sudo {
			remote = "sudo -n " + remote
		}
	}
	return append(argv, s.Host, "--", remote)
}

// runCommand runs argv, streaming stdout as log lines. Followed sources are
// restarted with backoff when the command exits.
func (r *Runner) runCommand(ctx context.Context, argv func(reconnect bool) []string) error {
	k := &sink{r: r, last: time.Now()}
	backoff := time.Second
	for attempt := 0; ; attempt++ {
		r.Status.set(Connecting, nil)
		args := argv(attempt > 0)
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Stdin = nil
		var stderr tailBuffer
		cmd.Stderr = &stderr
		out, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		started := time.Now()
		r.Status.set(Streaming, nil)
		perr := k.pump(out)
		werr := cmd.Wait()
		if ctx.Err() != nil {
			return nil
		}
		msg := stderr.last()
		if msg == "" && werr != nil {
			msg = werr.Error()
		} else if msg == "" && perr != nil {
			msg = perr.Error()
		}
		if r.Spec.Type == "command" && r.Spec.Follow == nil || !r.follow() {
			// one-shot command: it ending is the normal case
			if werr != nil {
				return errors.New(msg)
			}
			return nil
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		if msg == "" {
			msg = "connection closed"
		}
		r.Status.set(Retrying, fmt.Errorf("%s (retry in %s)", msg, backoff))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// tailBuffer keeps the last line written to it (for stderr messages).
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > 4096 {
		t.buf = t.buf[len(t.buf)-4096:]
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *tailBuffer) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(string(t.buf)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// ParseTarget turns a command-line argument into a Spec:
//
//	./access.log  /var/log/nginx/*.log      local file or glob
//	ssh://user@host:2222/var/log/nginx/access.log
//	user@host:/var/log/nginx/access.log    scp-style
//	cmd:docker logs -f --tail 1000 nginx     any command
func ParseTarget(arg string) (Spec, error) {
	switch {
	case strings.HasPrefix(arg, "cmd:"):
		return Spec{Name: "cmd", Type: "command", Command: arg[4:]}, nil
	case strings.HasPrefix(arg, "ssh://"):
		rest := arg[len("ssh://"):]
		hostPort, path, ok := strings.Cut(rest, "/")
		if !ok {
			return Spec{}, fmt.Errorf("%s: missing remote path", arg)
		}
		s := Spec{Type: "ssh", Path: "/" + path, Host: hostPort}
		if h, p, ok := strings.Cut(hostPort, ":"); ok {
			port, err := strconv.Atoi(p)
			if err != nil {
				return Spec{}, fmt.Errorf("%s: bad port", arg)
			}
			s.Host, s.Port = h, port
		}
		s.Name = hostOnly(s.Host)
		return s, nil
	}
	if _, err := os.Stat(arg); err != nil {
		if host, path, ok := strings.Cut(arg, ":"); ok && host != "" && !strings.Contains(host, "/") && path != "" {
			return Spec{Name: hostOnly(host), Type: "ssh", Host: host, Path: path}, nil
		}
	}
	return Spec{Name: filepath.Base(arg), Type: "file", Path: arg}, nil
}

func hostOnly(h string) string {
	if _, after, ok := strings.Cut(h, "@"); ok {
		return after
	}
	return h
}

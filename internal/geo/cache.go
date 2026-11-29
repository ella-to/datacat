package geo

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// cacheFile is the on-disk format: resolved IPs with the time they were
// resolved, so stale entries can expire.
type cacheFile struct {
	Provider string                `json:"provider"`
	Entries  map[string]cacheEntry `json:"entries"`
}

type cacheEntry struct {
	Location
	Unknown bool  `json:"unknown,omitempty"` // the provider had no answer
	At      int64 `json:"at"`                // unix seconds
}

func (r *Resolver) load() error {
	data, err := os.ReadFile(r.cache)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var f cacheFile
	if err := json.Unmarshal(data, &f); err != nil {
		return err
	}
	cutoff := time.Now().Add(-r.ttl).Unix()
	r.mu.Lock()
	defer r.mu.Unlock()
	for ip, e := range f.Entries {
		if e.At <= cutoff {
			r.dirty = true // drop it from the file on the next save
			continue
		}
		st := Resolved
		if e.Unknown {
			st = Unknown
		}
		r.known[ip] = entry{loc: e.Location, state: st, at: e.At}
		if st == Resolved {
			r.resolved++
		}
	}
	return nil
}

// save writes the cache when it changed. Errors are reported in Stats.
func (r *Resolver) save() {
	if r.cache == "" {
		return
	}
	r.mu.Lock()
	if !r.dirty {
		r.mu.Unlock()
		return
	}
	f := cacheFile{Provider: r.p.name(), Entries: make(map[string]cacheEntry, len(r.known))}
	for ip, e := range r.known {
		// private and invalid addresses are decided locally; no point storing
		if e.at == 0 || e.state != Resolved && e.state != Unknown {
			continue
		}
		f.Entries[ip] = cacheEntry{Location: e.loc, Unknown: e.state == Unknown, At: e.at}
	}
	r.dirty = false
	r.mu.Unlock()

	err := writeJSON(r.cache, &f)
	if err != nil {
		r.mu.Lock()
		r.dirty = true
		r.err = "cache: " + err.Error()
		r.mu.Unlock()
	}
}

// writeJSON replaces path atomically, so a crash never leaves half a file.
func writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".geo-*.json")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

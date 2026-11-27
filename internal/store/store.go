// Package store keeps the most recent parsed records in a fixed-size ring.
package store

import (
	"sync"

	"ella.to/datacat/internal/logparse"
)

// Store is a bounded, concurrency-safe ring of records. Writers append in
// batches; readers scan under a read lock.
type Store struct {
	mu      sync.RWMutex
	recs    []logparse.Record
	start   int
	n       int
	version uint64
	total   uint64
	minT    int64
	maxT    int64
}

// New returns a store holding at most capacity records.
func New(capacity int) *Store {
	return &Store{recs: make([]logparse.Record, max(capacity, 1))}
}

// Add appends a batch, evicting the oldest records when full.
func (s *Store) Add(batch []logparse.Record) {
	if len(batch) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := len(s.recs)
	for i := range batch {
		r := &batch[i]
		if s.n < c {
			s.recs[(s.start+s.n)%c] = *r
			s.n++
		} else {
			s.recs[s.start] = *r
			s.start = (s.start + 1) % c
		}
		if r.Time > s.maxT {
			s.maxT = r.Time
		}
	}
	s.total += uint64(len(batch))
	s.version++
	s.minT = s.oldest()
}

// oldest returns the smallest timestamp in the ring. Logs are close to time
// ordered, so looking at the first few records is enough.
func (s *Store) oldest() int64 {
	var m int64
	c := len(s.recs)
	for i := 0; i < min(s.n, 64); i++ {
		t := s.recs[(s.start+i)%c].Time
		if m == 0 || t > 0 && t < m {
			m = t
		}
	}
	return m
}

// Info is a snapshot of the store's counters.
type Info struct {
	Len, Cap   int
	Total      uint64 // records ever added
	Version    uint64 // changes on every Add
	MinT, MaxT int64  // unix nanoseconds
}

// Info returns the store counters.
func (s *Store) Info() Info {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return Info{Len: s.n, Cap: len(s.recs), Total: s.total, Version: s.version, MinT: s.minT, MaxT: s.maxT}
}

// Scan calls fn for every record, oldest first, under the read lock. fn must
// not retain the pointer or call back into the store. Returning false stops.
func (s *Store) Scan(fn func(r *logparse.Record) bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := len(s.recs)
	for i := range s.n {
		if !fn(&s.recs[(s.start+i)%c]) {
			return
		}
	}
}

// ScanBackward is Scan from newest to oldest.
func (s *Store) ScanBackward(fn func(r *logparse.Record) bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := len(s.recs)
	for i := s.n - 1; i >= 0; i-- {
		if !fn(&s.recs[(s.start+i)%c]) {
			return
		}
	}
}

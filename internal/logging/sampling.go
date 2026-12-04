package logging

import (
	"sync"
	"sync/atomic"
	"time"
)

// Gate is a lock-free, per-event rate gate for log statements on hot paths.
// The first event always passes; subsequent events inside the window are
// counted and reported as "suppressed" in the next emitted record.
//
// The zero value is ready to use.
type Gate struct {
	last       atomic.Int64 // unix nano of the last emitted record
	suppressed atomic.Int64
}

// Allow reports whether the event should be logged. When it returns true, the
// returned count is the number of same-key events suppressed since the last
// emitted record.
func (g *Gate) Allow(now time.Time, every time.Duration) (bool, int64) {
	if every <= 0 {
		return true, g.suppressed.Swap(0)
	}
	n := now.UnixNano()
	for {
		last := g.last.Load()
		if last != 0 && n >= last && n-last < int64(every) {
			g.suppressed.Add(1)
			return false, 0
		}
		if g.last.CompareAndSwap(last, n) {
			return true, g.suppressed.Swap(0)
		}
	}
}

// KeyedSampler is a bounded token-bucket sampler keyed by an arbitrary string
// (IP, domain, event reason, ...). It is used for events that happen before a
// connection has its own per-context gate, for example handshake failures.
//
// Entries are evicted by TTL and, if the map is full, by oldest last-seen time,
// so an attacker-controlled key space cannot grow memory without bound.
type KeyedSampler struct {
	mu        sync.Mutex
	rate      float64 // tokens per second
	burst     float64
	max       int
	ttl       time.Duration
	lastSweep time.Time
	entries   map[string]*sampleEntry
}

type sampleEntry struct {
	tokens     float64
	last       time.Time
	suppressed int64
}

// NewKeyedSampler creates a sampler with rate tokens/second, a burst capacity,
// a hard entry limit and an idle TTL.
func NewKeyedSampler(rate, burst float64, max int, ttl time.Duration) *KeyedSampler {
	if burst < 1 {
		burst = 1
	}
	if max < 1 {
		max = 1
	}
	if ttl <= 0 {
		ttl = time.Minute
	}
	return &KeyedSampler{
		rate:    rate,
		burst:   burst,
		max:     max,
		ttl:     ttl,
		entries: make(map[string]*sampleEntry),
	}
}

// Allow reports whether an event with key should be logged at now. When it
// returns true, the returned count is the number of same-key events suppressed
// since the last emitted record.
func (s *KeyedSampler) Allow(key string, now time.Time) (bool, int64) {
	if s == nil {
		return true, 0
	}
	if s.rate <= 0 {
		return true, 0
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.lastSweep.IsZero() || now.Sub(s.lastSweep) >= s.ttl {
		s.sweepLocked(now)
	}

	e := s.entries[key]
	if e == nil {
		if len(s.entries) >= s.max {
			s.evictOldestLocked()
		}
		e = &sampleEntry{tokens: s.burst, last: now}
		s.entries[key] = e
	}
	if elapsed := now.Sub(e.last).Seconds(); elapsed > 0 {
		e.tokens += elapsed * s.rate
		if e.tokens > s.burst {
			e.tokens = s.burst
		}
	}
	e.last = now
	if e.tokens < 1 {
		e.suppressed++
		return false, 0
	}
	e.tokens--
	n := e.suppressed
	e.suppressed = 0
	return true, n
}

func (s *KeyedSampler) sweepLocked(now time.Time) {
	for key, e := range s.entries {
		if now.Sub(e.last) >= s.ttl {
			delete(s.entries, key)
		}
	}
	s.lastSweep = now
}

func (s *KeyedSampler) evictOldestLocked() {
	var (
		oldestKey string
		oldest    time.Time
	)
	for key, e := range s.entries {
		if oldestKey == "" || e.last.Before(oldest) {
			oldestKey, oldest = key, e.last
		}
	}
	if oldestKey != "" {
		delete(s.entries, oldestKey)
	}
}

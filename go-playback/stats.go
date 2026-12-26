package main

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"time"
)

// playStats tracks redirect cache efficiency and resolve latency for the
// loopback /stats diagnostics endpoint. All fields are atomics so request
// handlers stay lock-free.
type playStats struct {
	hits          atomic.Int64
	misses        atomic.Int64
	resolves      atomic.Int64
	resolveErrors atomic.Int64
	resolveTotal  atomic.Int64 // milliseconds
	resolveMax    atomic.Int64 // milliseconds
}

func (s *playStats) hit()  { s.hits.Add(1) }
func (s *playStats) miss() { s.misses.Add(1) }

func (s *playStats) observe(start time.Time, ok bool) {
	ms := time.Since(start).Milliseconds()
	if ms < 0 {
		ms = 0
	}
	s.resolves.Add(1)
	if !ok {
		s.resolveErrors.Add(1)
	}
	s.resolveTotal.Add(ms)
	for {
		cur := s.resolveMax.Load()
		if ms <= cur || s.resolveMax.CompareAndSwap(cur, ms) {
			break
		}
	}
}

func (s *playStats) snapshot() map[string]any {
	hits, misses := s.hits.Load(), s.misses.Load()
	total := hits + misses
	hitRate := 0.0
	if total > 0 {
		hitRate = float64(hits) / float64(total)
	}
	resolves := s.resolves.Load()
	avg := int64(0)
	if resolves > 0 {
		avg = s.resolveTotal.Load() / resolves
	}
	return map[string]any{
		"CacheHits":     hits,
		"CacheMisses":   misses,
		"HitRate":       hitRate,
		"Resolves":      resolves,
		"ResolveErrors": s.resolveErrors.Load(),
		"ResolveAvgMs":  avg,
		"ResolveMaxMs":  s.resolveMax.Load(),
	}
}

var (
	legacy115Stats playStats
	gyStats        playStats
)

// statsHandler serves loopback-only adapter metrics consumed by woniu4k's
// /admin/status. It never exposes URLs, member names or credentials.
func statsHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err := json.NewEncoder(w).Encode(map[string]any{"P115": legacy115Stats.snapshot(), "Guangya": gyStats.snapshot()}); err != nil {
			logErr("encode stats", err)
		}
	}
}

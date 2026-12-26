package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestPlayStatsSnapshot(t *testing.T) {
	var s playStats
	s.hit()
	s.hit()
	s.miss()
	start := time.Now().Add(-40 * time.Millisecond)
	s.observe(start, true)
	s.observe(start, false)
	snap := s.snapshot()
	if snap["CacheHits"] != int64(2) || snap["CacheMisses"] != int64(1) {
		t.Fatalf("counters = %v", snap)
	}
	if rate, _ := snap["HitRate"].(float64); rate < 0.66 || rate > 0.67 {
		t.Fatalf("hit rate = %v", snap["HitRate"])
	}
	if snap["Resolves"] != int64(2) || snap["ResolveErrors"] != int64(1) {
		t.Fatalf("resolve counters = %v", snap)
	}
	if avg, _ := snap["ResolveAvgMs"].(int64); avg < 40 {
		t.Fatalf("avg = %v", snap["ResolveAvgMs"])
	}
	if max, _ := snap["ResolveMaxMs"].(int64); max < 40 {
		t.Fatalf("max = %v", snap["ResolveMaxMs"])
	}
	// An empty stats set reports zeroes rather than dividing by zero.
	var empty playStats
	if e := empty.snapshot(); e["HitRate"] != 0.0 || e["ResolveAvgMs"] != int64(0) {
		t.Fatalf("empty snapshot = %v", e)
	}
}

func TestStatsHandler(t *testing.T) {
	w := httptest.NewRecorder()
	statsHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/stats", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d", w.Code)
	}
	w = httptest.NewRecorder()
	statsHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stats", nil))
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET status = %d headers = %v", w.Code, w.Header())
	}
	var out map[string]map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"P115", "Guangya"} {
		stats, ok := out[key]
		if !ok {
			t.Fatalf("missing %s stats: %v", key, out)
		}
		for _, field := range []string{"CacheHits", "CacheMisses", "HitRate", "Resolves", "ResolveErrors", "ResolveAvgMs", "ResolveMaxMs"} {
			if _, ok := stats[field]; !ok {
				t.Fatalf("%s missing %s: %v", key, field, stats)
			}
		}
	}
}

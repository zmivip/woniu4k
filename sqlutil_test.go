package main

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPlaceholders(t *testing.T) {
	for _, tc := range []struct {
		n    int
		want string
	}{{0, ""}, {1, "?"}, {2, "?,?"}, {4, "?,?,?,?"}} {
		if got := placeholders(tc.n); got != tc.want {
			t.Fatalf("placeholders(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

func TestGYCarrierWhitelist(t *testing.T) {
	p := testPlaybackFront(t, "")
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"http://172.17.0.1:19120/s?code=a", true},
		{"http://101.42.104.195:19120/s?code=a", true},
		{"http://101.42.104.195:19120/s/episodeep1.mkv", true},
		{"http://172.17.0.1:19120/s/episodeep1.mkv", false}, // bridge host: /s only
		{"http://172.17.0.1:19120/other", false},
		{"http://example.com:19120/s?code=a", false},
		{"http://172.17.0.1:9100/s?code=a", false},
	} {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.isGYPlaybackURL(u); got != tc.want {
			t.Errorf("isGYPlaybackURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
	// Zero-value playbackFront falls back to the built-in carrier list.
	zero := &playbackFront{}
	if u, _ := url.Parse("http://101.42.104.195:19120/s/episodeep1.mkv"); !zero.isGYPlaybackURL(u) {
		t.Fatal("zero-value playbackFront lost default carriers")
	}
}

func TestGYCarrierHostsFromEnv(t *testing.T) {
	t.Setenv("GY_STRM_HOSTS", "")
	hosts, err := gyCarrierHostsFromEnv()
	if err != nil || len(hosts) != 2 || hosts["172.17.0.1"].EpisodePaths || !hosts["101.42.104.195"].EpisodePaths {
		t.Fatalf("defaults: %v %v", hosts, err)
	}
	t.Setenv("GY_STRM_HOSTS", " Carrier.Example , media.example/* ")
	hosts, err = gyCarrierHostsFromEnv()
	if err != nil || len(hosts) != 2 || hosts["carrier.example"].EpisodePaths || !hosts["media.example"].EpisodePaths {
		t.Fatalf("custom hosts: %v %v", hosts, err)
	}
	for _, bad := range []string{"http://carrier.example", "carrier.example:19120", "carrier.example/path", " , "} {
		t.Setenv("GY_STRM_HOSTS", bad)
		if _, err := gyCarrierHostsFromEnv(); err == nil {
			t.Fatalf("malformed GY_STRM_HOSTS %q accepted", bad)
		}
	}
}

func TestGYCarrierCustomHostRewrite(t *testing.T) {
	dir := writeGYFixture(t)
	p := testPlaybackFront(t, dir)
	p.gyHosts, _ = parseGYCarrierHosts("carrier.example/*")
	now := time.Unix(1_800_000_000, 0)
	raw := "http://carrier.example:19120/s/episodeep1.mkv"
	if s, ok := p.rewriteGY(raw, "alice", now); !ok || !strings.HasPrefix(s, "https://play.example/gy/s?") {
		t.Fatalf("custom carrier not rewritten: ok=%v url=%q", ok, s)
	}
	// The built-in carriers are no longer accepted once overridden.
	if _, ok := p.rewriteGY("http://172.17.0.1:19120/s?code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302", "alice", now); ok {
		t.Fatal("default carrier accepted after override")
	}
}

package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestIsGYURL(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"http://172.17.0.1:19120/s?code=a", true},
		{"http://101.42.104.195:19120/s?code=a", true},
		{"http://101.42.104.195:19120/s/episodeep1.mkv", true},
		{"http://172.17.0.1:19120/s/episodeep1.mkv", false},
		{"http://172.17.0.1:19120/other", false},
		{"http://example.com:19120/s?code=a", false},
		{"http://172.17.0.1:9100/s?code=a", false},
		{"not a url", false},
	}
	for _, tc := range cases {
		if got := isGYURL([]byte(tc.raw)); got != tc.want {
			t.Errorf("isGYURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

func TestIsGYURLCarrierEnvOverride(t *testing.T) {
	t.Setenv("GY_STRM_HOSTS", "carrier.example,media.example/*")
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"http://carrier.example:19120/s?code=a", true},
		{"http://carrier.example:19120/s/ep1.mkv", false},
		{"http://media.example:19120/s/ep1.mkv", true},
		{"http://172.17.0.1:19120/s?code=a", false}, // overridden defaults
		{"http://101.42.104.195:19120/s?code=a", false},
	} {
		if got := isGYURL([]byte(tc.raw)); got != tc.want {
			t.Errorf("isGYURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
	// Invalid entries are ignored; valid siblings still apply.
	t.Setenv("GY_STRM_HOSTS", "http://evil.example, carrier.example:19120, good.example")
	if isGYURL([]byte("http://evil.example:19120/s")) || isGYURL([]byte("http://carrier.example:19120/s")) {
		t.Fatal("invalid carrier entry accepted")
	}
	if !isGYURL([]byte("http://good.example:19120/s")) {
		t.Fatal("valid carrier entry rejected")
	}
}

func TestP115CarrierHostsEnvOverride(t *testing.T) {
	const public = "https://emby.example.com"
	const raw = "http://172.17.0.1:9100/s?u=__ME__&code=a&fid=b&size=1"
	if !isVerified115URL(raw, public) {
		t.Fatal("default 115 carrier rejected")
	}
	if !isVerified115URL("https://emby.example.com/s?u=__ME__&code=a&fid=b&size=1", public) {
		t.Fatal("public /s route rejected")
	}
	t.Setenv("P115_CARRIER_HOSTS", "carrier.example:9100")
	if isVerified115URL(raw, public) {
		t.Fatal("default carrier accepted after override")
	}
	if !isVerified115URL("http://carrier.example:9100/s?u=__ME__&code=a&fid=b&size=1", public) {
		t.Fatal("custom 115 carrier rejected")
	}
}

func writeGYFixture(t *testing.T, key string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret.key"), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	episodes := `{"ep1":{"share_id":"SHARE1","share_code":"pwd1","share_fid":"FID1","size":123456}}`
	if err := os.WriteFile(filepath.Join(dir, "episodes.json"), []byte(episodes), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GY_DIR", dir)
	return dir
}

func signHex(key, msg string) string {
	h := hmac.New(sha256.New, []byte(key))
	h.Write([]byte(msg))
	return hex.EncodeToString(h.Sum(nil))
}

func TestRewriteGYURLSignsKnownShare(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	writeGYFixture(t, key)

	raw := "http://172.17.0.1:19120/s?code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302"
	out := string(rewriteGYURL([]byte(raw), "alice", "https://emby.example.com"))
	u, err := url.Parse(out)
	if err != nil {
		t.Fatalf("parse rewritten url: %v", err)
	}
	if u.Scheme != "https" || u.Host != "emby.example.com" || u.Path != "/gy/s" {
		t.Fatalf("unexpected base url: %s", out)
	}
	q := u.Query()
	if q.Get("u") != "alice" || q.Get("mode") != "302" || q.Get("code") != "SHARE1" ||
		q.Get("pwd") != "pwd1" || q.Get("fid") != "FID1" || q.Get("size") != "123456" {
		t.Fatalf("unexpected query: %s", u.RawQuery)
	}
	wantSig := signHex(key, "gy-params-v1|u=alice&code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302")
	if q.Get("sig") != wantSig {
		t.Fatalf("sig = %q, want %q", q.Get("sig"), wantSig)
	}
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil {
		t.Fatalf("exp not integer: %q", q.Get("exp"))
	}
	delta := time.Until(time.Unix(exp, 0))
	if delta < 5*time.Hour+55*time.Minute || delta > 6*time.Hour+5*time.Minute {
		t.Fatalf("exp delta out of range: %v", delta)
	}
	wantPlay := signHex(key, "play|ep1|alice|"+q.Get("exp"))
	if q.Get("play") != wantPlay {
		t.Fatalf("play = %q, want %q", q.Get("play"), wantPlay)
	}
}

func TestRewriteGYURLEpisodeCarrier(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	writeGYFixture(t, key)

	out := string(rewriteGYURL([]byte("http://101.42.104.195:19120/s/episodeep1.mkv"), "bob", "https://emby.example.com"))
	u, err := url.Parse(out)
	if err != nil {
		t.Fatalf("parse rewritten url: %v", err)
	}
	if u.Path != "/gy/s" {
		t.Fatalf("episode carrier not rewritten: %s", out)
	}
	q := u.Query()
	if q.Get("code") != "SHARE1" || q.Get("pwd") != "pwd1" || q.Get("fid") != "FID1" || q.Get("size") != "123456" {
		t.Fatalf("share params not filled: %s", u.RawQuery)
	}
	if q.Get("u") != "bob" || q.Get("play") == "" {
		t.Fatalf("missing member signature: %s", u.RawQuery)
	}
}

func TestRewriteGYURLUnknownShare(t *testing.T) {
	writeGYFixture(t, "0123456789abcdef0123456789abcdef")

	out := string(rewriteGYURL([]byte("http://172.17.0.1:19120/s?code=NOPE&fid=X&size=1&mode=302"), "alice", "https://emby.example.com"))
	if out != "https://invalid.local/gy-unknown" {
		t.Fatalf("unknown share = %q", out)
	}
}

package main

import (
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func writeGYAuthFixture(t *testing.T, key, user, generation, accessToken string) string {
	t.Helper()
	dir := t.TempDir()
	const episodes = `{"ep1":{"name":"Movie","size":123456,"share_id":"SHARE1","share_code":"pwd1","share_fid":"FID1"}}`
	if err := os.WriteFile(filepath.Join(dir, "secret.key"), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "episodes.json"), []byte(episodes), 0o600); err != nil {
		t.Fatal(err)
	}
	if user != "" {
		if err := os.MkdirAll(filepath.Join(dir, "users"), 0o700); err != nil {
			t.Fatal(err)
		}
		cred := `{"generation":"` + generation + `","state":{"headers":{"X-Device-Id":"dev"},"client_id":"cid","token_endpoint":"https://account.guangyapan.com/v1/auth/token"},"tokens":{"access_token":"` + accessToken + `","refresh_token":"r"}}`
		if err := os.WriteFile(filepath.Join(dir, "users", user+".json"), []byte(cred), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GY_DIR", dir)
	return dir
}

func TestGYAuthorizedMainPath(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	dir := writeGYAuthFixture(t, key, "alice", "gen-1", "token-1")
	raw := "http://172.17.0.1:19120/s?code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302"
	rewritten, err := url.Parse(string(rewriteGYURL([]byte(raw), "alice", "https://emby.example.com")))
	if err != nil {
		t.Fatal(err)
	}
	memberActive := map[string]bool{"alice": true, "bob": false}
	g := &gyBackend{
		dir: dir,
		key: []byte(key),
		memberAuth: func(_ context.Context, u string) bool {
			return memberActive[u]
		},
	}
	req := httptest.NewRequest("GET", rewritten.RequestURI(), nil)
	u, index, entry, cred, err := g.authorized(req)
	if err != nil {
		t.Fatalf("authorized: %v", err)
	}
	if u != "alice" || index != "ep1" || entry.Size != 123456 || entry.Name != "Movie" || cred.Generation != "gen-1" {
		t.Fatalf("authorized returned u=%q index=%q entry=%+v cred=%+v", u, index, entry, cred)
	}
	if cred.Tokens["access_token"] != "token-1" {
		t.Fatalf("access token = %v", cred.Tokens["access_token"])
	}

	// Changing the member without re-signing must fail even if the target is active.
	memberActive["bob"] = true
	tamperedMember := httptest.NewRequest("GET", rewritten.RequestURI(), nil)
	tamperedMember.URL.RawQuery = replaceQueryValue(tamperedMember.URL.RawQuery, "u", "bob")
	if _, _, _, _, err := g.authorized(tamperedMember); err == nil {
		t.Fatal("tampered member accepted")
	}

	// An inactive member with a properly signed URL is still rejected.
	memberActive["alice"] = false
	if _, _, _, _, err := g.authorized(httptest.NewRequest("GET", rewritten.RequestURI(), nil)); err == nil {
		t.Fatal("inactive member accepted")
	}
	memberActive["alice"] = true

	// Tampered signature, expiry, playback proof, mode or parameters must fail.
	for name, mutation := range map[string]func(url.Values){
		"bad signature": func(v url.Values) { v.Set("sig", "deadbeef") },
		"expired":       func(v url.Values) { v.Set("exp", strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)) },
		"exp too large": func(v url.Values) { v.Set("exp", "99999999999") },
		"bad play":      func(v url.Values) { v.Set("play", "bad") },
		"bad mode":      func(v url.Values) { v.Set("mode", "proxy") },
		"repeated u":    func(v url.Values) { v["u"] = []string{"alice", "bob"} },
		"missing sig":   func(v url.Values) { v.Del("sig") },
	} {
		bad := *rewritten
		mut := bad.Query()
		mutation(mut)
		bad.RawQuery = mut.Encode()
		if _, _, _, _, err := g.authorized(httptest.NewRequest("GET", bad.RequestURI(), nil)); err == nil {
			t.Errorf("%s: mutated URL accepted: %q", name, bad.RawQuery)
		}
	}

	// A missing credential file is reported as authorization failure.
	if err := os.Remove(filepath.Join(dir, "users", "alice.json")); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := g.authorized(httptest.NewRequest("GET", rewritten.RequestURI(), nil)); err == nil {
		t.Fatal("missing credential accepted")
	}
}

func replaceQueryValue(raw, key, value string) string {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return raw
	}
	q.Set(key, value)
	return q.Encode()
}

func TestGYServeHTTPRejectsWithoutCloudCalls(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	dir := writeGYAuthFixture(t, key, "alice", "gen-1", "token-1")
	g := &gyBackend{dir: dir, key: []byte(key), memberAuth: func(context.Context, string) bool { return true }}

	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest("GET", "/other?u=alice", nil))
	if w.Code != 404 {
		t.Fatalf("wrong path status = %d, want 404", w.Code)
	}

	// Valid signature but unsupported method is rejected before authorization.
	raw := "http://172.17.0.1:19120/s?code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302"
	rewritten, _ := url.Parse(string(rewriteGYURL([]byte(raw), "alice", "https://emby.example.com")))
	req := httptest.NewRequest("POST", rewritten.RequestURI(), nil)
	w = httptest.NewRecorder()
	g.ServeHTTP(w, req)
	if w.Code != 405 {
		t.Fatalf("POST status = %d, want 405", w.Code)
	}

	// Unauthorized request is rejected without touching provider endpoints.
	g.memberAuth = func(context.Context, string) bool { return false }
	w = httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest("GET", rewritten.RequestURI(), nil))
	if w.Code != 403 {
		t.Fatalf("unauthorized status = %d, want 403", w.Code)
	}
}

func TestGYStateBindAndHelpers(t *testing.T) {
	state := &gyUserState{}
	state.bind("gen-1")
	state.cache = map[string]gyDirectURL{"ep1": {Target: "https://cdn.example/x", Expires: time.Now().Add(time.Minute)}}
	if len(state.cache) != 1 {
		t.Fatal("cache setup failed")
	}
	// Same generation keeps the cache; a new binding generation clears it.
	state.bind("gen-1")
	if len(state.cache) != 1 {
		t.Fatal("same generation cleared cache")
	}
	state.bind("gen-2")
	if len(state.cache) != 0 {
		t.Fatal("new generation did not clear cache")
	}

	now := time.Now()
	if got := gyURLExpiry(&url.URL{}, now); !got.Equal(now.Add(20 * time.Second)) {
		t.Fatalf("default expiry = %v", got)
	}
	exp := now.Add(5 * time.Second).Unix()
	u := &url.URL{RawQuery: "exp=" + strconv.FormatInt(exp, 10)}
	if got := gyURLExpiry(u, now); !got.Equal(time.Unix(exp, 0)) {
		t.Fatalf("absolute expiry = %v, want %v", got, time.Unix(exp, 0))
	}
	ms := now.Add(3 * time.Second).UnixMilli()
	u = &url.URL{RawQuery: "expires=" + strconv.FormatInt(ms, 10)}
	if got := gyURLExpiry(u, now); !got.Equal(time.Unix(ms/1000, 0)) {
		t.Fatalf("millisecond expiry = %v", got)
	}
	if got := gyURLExpiry(&url.URL{RawQuery: "exp=not-a-number"}, now); !got.Equal(now) {
		t.Fatalf("unparsable expiry = %v, want now", got)
	}

	for _, tc := range []struct {
		actual, original string
		want             bool
	}{
		{"Movie.mkv", "Movie.mkv", true},
		{"Movie(1).mkv", "Movie.mkv", true},
		{"Movie(12).mkv", "Movie.mkv", true},
		{"Movie(0).mkv", "Movie.mkv", false},
		{"Movie(01).mkv", "Movie.mkv", false},
		{"Movie(other).mkv", "Movie.mkv", false},
		{"Movie(1).mp4", "Movie.mkv", false},
		{"Other(1).mkv", "Movie.mkv", false},
	} {
		if got := gyRestoredName(tc.actual, tc.original); got != tc.want {
			t.Errorf("gyRestoredName(%q, %q) = %v, want %v", tc.actual, tc.original, got, tc.want)
		}
	}
}

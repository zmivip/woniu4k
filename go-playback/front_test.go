package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type frontUpstreamFixture struct {
	server      *httptest.Server
	itemHits    atomic.Int32
	identityHit atomic.Int32
	disabled    atomic.Bool
}

func newFrontUpstreamFixture(t *testing.T) *frontUpstreamFixture {
	t.Helper()
	f := &frontUpstreamFixture{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_identity":
			f.identityHit.Add(1)
			token := r.Header.Get("X-Emby-Token")
			if token != "tok-good" && token != "tok-flip" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if f.disabled.Load() {
				_, _ = w.Write([]byte(`{"Id":"uid1","Name":"alice","Policy":{"IsDisabled":true}}`))
				return
			}
			_, _ = w.Write([]byte(`{"Id":"uid1","Name":"alice","Policy":{"IsDisabled":false}}`))
		case "/Items/1", "/Items/1/PlaybackInfo":
			f.itemHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"1","MediaSources":[` +
				`{"Id":"s1","Path":"http://172.17.0.1:9100/s?u=__ME__&code=CODE&pwd=P&fid=77&size=10"},` +
				`{"Id":"s2","Path":"http://172.17.0.1:19120/s?code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302"}` +
				`]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func TestFrontRewrites115AndGYLinks(t *testing.T) {
	const keyString = "0123456789abcdef0123456789abcdef"
	key := []byte(keyString)
	writeGYFixture(t, keyString)
	upstream := newFrontUpstreamFixture(t)
	const public = "https://emby.example.com"
	front := newFrontWithPlaybackTTL(upstream.server.URL, public, key, time.Minute)

	req := httptest.NewRequest("GET", "/Items/1", nil)
	req.Header.Set("X-Emby-Token", "tok-good")
	w := httptest.NewRecorder()
	front.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Id           string
		MediaSources []struct{ Id, Path string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, w.Body.String())
	}
	if body.Id != "1" || len(body.MediaSources) != 2 {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}

	// 115 source is signed for the resolved member and moved to the public route.
	u115, err := url.Parse(body.MediaSources[0].Path)
	if err != nil {
		t.Fatal(err)
	}
	if u115.Scheme != "https" || u115.Host != "emby.example.com" || u115.Path != "/s" {
		t.Fatalf("115 rewritten URL = %q", u115.String())
	}
	q := u115.Query()
	if q.Get("u") != "alice" || q.Get("mode") != "302" || q.Get("code") != "CODE" || q.Get("fid") != "77" {
		t.Fatalf("115 rewritten query = %q", u115.RawQuery)
	}
	if q.Get("sig") != signature(key, q) {
		t.Fatalf("115 signature mismatch: %q", u115.RawQuery)
	}
	// The rewritten 115 URL must verify against the standalone p115 handler.
	p115 := newP115(key, func(_ context.Context, u string, query url.Values) (string, error) {
		if u != "alice" || query.Get("code") != "CODE" {
			t.Fatalf("p115 resolver saw u=%q code=%q", u, query.Get("code"))
		}
		return "https://cdn.example/ok", nil
	})
	pw := httptest.NewRecorder()
	p115.ServeHTTP(pw, httptest.NewRequest("GET", u115.RequestURI(), nil))
	if pw.Code != 302 || pw.Header().Get("Location") != "https://cdn.example/ok" {
		t.Fatalf("p115 replay status=%d location=%q", pw.Code, pw.Header().Get("Location"))
	}

	// GY source is rewritten from the fixture allowlist with member binding.
	ugy, err := url.Parse(body.MediaSources[1].Path)
	if err != nil {
		t.Fatal(err)
	}
	if ugy.Scheme != "https" || ugy.Host != "emby.example.com" || ugy.Path != "/gy/s" {
		t.Fatalf("GY rewritten URL = %q", ugy.String())
	}
	q = ugy.Query()
	if q.Get("u") != "alice" || q.Get("mode") != "302" || q.Get("code") != "SHARE1" ||
		q.Get("pwd") != "pwd1" || q.Get("fid") != "FID1" || q.Get("size") != "123456" {
		t.Fatalf("GY rewritten query = %q", ugy.RawQuery)
	}
	if q.Get("sig") == "" || q.Get("play") == "" || q.Get("exp") == "" {
		t.Fatalf("GY signature fields missing: %q", ugy.RawQuery)
	}
}

func TestFrontRequiresActiveIdentityAndRevalidatesCache(t *testing.T) {
	const keyString = "0123456789abcdef0123456789abcdef"
	writeGYFixture(t, keyString)
	upstream := newFrontUpstreamFixture(t)
	const public = "https://emby.example.com"
	front := newFrontWithPlaybackTTL(upstream.server.URL, public, []byte(keyString), time.Minute)

	// Missing token must not receive rewritten links.
	w := httptest.NewRecorder()
	front.ServeHTTP(w, httptest.NewRequest("GET", "/Items/1/PlaybackInfo", nil))
	if w.Code != 403 || !strings.Contains(w.Body.String(), "member identity required") {
		t.Fatalf("missing token status=%d body=%s", w.Code, w.Body.String())
	}
	if upstream.itemHits.Load() != 1 {
		t.Fatalf("missing token itemHits=%d, want 1", upstream.itemHits.Load())
	}

	// First authorized request populates the raw JSON cache and signs links.
	req := httptest.NewRequest("GET", "/Items/1/PlaybackInfo", nil)
	req.Header.Set("X-Emby-Token", "tok-flip")
	w = httptest.NewRecorder()
	front.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "https://emby.example.com/s?") {
		t.Fatalf("first request status=%d body=%s", w.Code, w.Body.String())
	}
	if upstream.itemHits.Load() != 2 || upstream.identityHit.Load() != 1 {
		t.Fatalf("upstream itemHits=%d identityHit=%d", upstream.itemHits.Load(), upstream.identityHit.Load())
	}

	// Second request reuses cached raw JSON but must revalidate identity.
	req = httptest.NewRequest("GET", "/Items/1/PlaybackInfo", nil)
	req.Header.Set("X-Emby-Token", "tok-flip")
	w = httptest.NewRecorder()
	front.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("second request status=%d body=%s", w.Code, w.Body.String())
	}
	if upstream.itemHits.Load() != 2 || upstream.identityHit.Load() != 2 {
		t.Fatalf("cached request itemHits=%d identityHit=%d", upstream.itemHits.Load(), upstream.identityHit.Load())
	}

	// If the member is disabled, the cached raw response must not be served.
	upstream.disabled.Store(true)
	req = httptest.NewRequest("GET", "/Items/1/PlaybackInfo", nil)
	req.Header.Set("X-Emby-Token", "tok-flip")
	w = httptest.NewRecorder()
	front.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatalf("disabled member status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "emby.example.com") {
		t.Fatal("disabled member response leaked rewritten links")
	}
	if upstream.itemHits.Load() != 2 {
		t.Fatalf("disabled request bypassed cache: itemHits=%d", upstream.itemHits.Load())
	}
}

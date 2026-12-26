package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

type resolverAdapter struct {
	mu       sync.Mutex
	path     string
	rawQuery string
	method   string
	encoding string
	rangeHdr string
	ua       string
	status   int
	location string
}

func newResolverAdapter(t *testing.T, a *resolverAdapter) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.path, a.rawQuery, a.method = r.URL.Path, r.URL.RawQuery, r.Method
		a.encoding, a.rangeHdr, a.ua = r.Header.Get("Accept-Encoding"), r.Header.Get("Range"), r.Header.Get("User-Agent")
		status, location := a.status, a.location
		a.mu.Unlock()
		if status != 0 && status != 302 {
			http.Error(w, "adapter failure", status)
			return
		}
		w.Header().Set("Location", location)
		w.WriteHeader(302)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLocalStreamResolverRoutesProviders(t *testing.T) {
	const public = "https://emby.example.com"
	p115 := &resolverAdapter{location: "https://cdn.example/115?token=1"}
	gy := &resolverAdapter{location: "https://cdn.example/gy?token=2"}
	p115Srv := newResolverAdapter(t, p115)
	gySrv := newResolverAdapter(t, gy)
	resolve := localStreamResolver(public, p115Srv.URL, gySrv.URL)

	// 115 route.
	r := httptest.NewRequest("GET", public+"/s?u=alice&code=c&fid=1", nil)
	r.Header.Set("Range", "bytes=0-1")
	r.Header.Set("User-Agent", "player")
	target, status := resolve(r, r.URL)
	if status != 0 || target != "https://cdn.example/115?token=1" {
		t.Fatalf("115 resolve = %q, status %d", target, status)
	}
	p115.mu.Lock()
	got := struct{ path, query, method, enc, rng, ua string }{p115.path, p115.rawQuery, p115.method, p115.encoding, p115.rangeHdr, p115.ua}
	p115.mu.Unlock()
	if got.path != "/s" || got.query != "u=alice&code=c&fid=1" || got.method != "GET" || got.enc != "identity" || got.rng != "bytes=0-1" || got.ua != "player" {
		t.Fatalf("115 adapter saw %+v", got)
	}
	gy.mu.Lock()
	gyPath := gy.path
	gy.mu.Unlock()
	if gyPath != "" {
		t.Fatal("115 route called gy adapter")
	}
	r = httptest.NewRequest("HEAD", public+"/gy/s?u=alice&code=c&fid=1", nil)
	target, status = resolve(r, r.URL)
	if status != 0 || target != "https://cdn.example/gy?token=2" {
		t.Fatalf("gy resolve = %q, status %d", target, status)
	}
	gy.mu.Lock()
	if gy.path != "/gy/s" || gy.method != "HEAD" || gy.rawQuery != "u=alice&code=c&fid=1" {
		t.Fatalf("gy adapter saw path=%q method=%q query=%q", gy.path, gy.method, gy.rawQuery)
	}
	gy.mu.Unlock()
}

func TestLocalStreamResolverRejectsUnsafeTargets(t *testing.T) {
	const public = "https://emby.example.com"
	p115 := &resolverAdapter{location: "https://cdn.example/115"}
	gy := &resolverAdapter{location: "https://cdn.example/gy"}
	p115Srv := newResolverAdapter(t, p115)
	gySrv := newResolverAdapter(t, gy)
	resolve := localStreamResolver(public, p115Srv.URL, gySrv.URL)
	r := httptest.NewRequest("GET", public+"/s", nil)

	cases := []struct {
		name string
		url  string
	}{
		{"foreign host", "https://evil.example/s"},
		{"foreign scheme", "http://emby.example.com/s"},
		{"unsupported path", "https://emby.example.com/other"},
		{"fragment", "https://emby.example.com/s#frag"},
		{"userinfo", "https://user@emby.example.com/s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.url)
			if err != nil {
				t.Fatal(err)
			}
			if target, status := resolve(r, u); target != "" || status != 502 {
				t.Fatalf("resolved %q to %q status=%d, want 502", tc.url, target, status)
			}
		})
	}
	p115.mu.Lock()
	p115Path := p115.path
	p115.mu.Unlock()
	gy.mu.Lock()
	gyPath := gy.path
	gy.mu.Unlock()
	if p115Path != "" || gyPath != "" {
		t.Fatal("rejected destination reached an adapter")
	}

	// Adapter error statuses are propagated or mapped without following redirects.
	for _, tc := range []struct {
		status int
		want   int
	}{
		{403, 403},
		{503, 503},
		{500, 502},
	} {
		adapter := &resolverAdapter{status: tc.status}
		srv := newResolverAdapter(t, adapter)
		target, status := localStreamResolver(public, srv.URL, gySrv.URL)(httptest.NewRequest("GET", public+"/s", nil), mustURL(t, public+"/s"))
		if target != "" || status != tc.want {
			t.Fatalf("adapter status %d -> target=%q status=%d, want %d", tc.status, target, status, tc.want)
		}
	}

	// Redirects back to the public front are rejected to prevent loops.
	loop := &resolverAdapter{location: public + "/s?x=1"}
	loopSrv := newResolverAdapter(t, loop)
	target, status := localStreamResolver(public, loopSrv.URL, gySrv.URL)(httptest.NewRequest("GET", public+"/s", nil), mustURL(t, public+"/s"))
	if target != "" || status != 502 {
		t.Fatalf("same-host redirect = %q status=%d, want 502", target, status)
	}
}

func TestStreamProviderForPath(t *testing.T) {
	for raw, want := range map[string]string{
		"/gy/s":     "guangya",
		"/s":        "115",
		"/s/":       "115",
		"/s/file":   "115",
		"/videos/1": "",
		"/other":    "",
	} {
		if got := streamProviderForPath(raw); got != want {
			t.Errorf("streamProviderForPath(%q) = %q, want %q", raw, got, want)
		}
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

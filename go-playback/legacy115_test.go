package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestLegacy115ShareResolverMainPath(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	dir := t.TempDir()
	const cookie = "UID=alice; CID=abc; SEID=def"
	if err := commitCookie(dir, key, "alice", cookie, func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	var sawCookie, sawFile, sawCode, sawPwd string
	target := "https://cdn.example/download.mkv?t=1900000000"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		sawCookie = r.Header.Get("Cookie")
		sawFile, sawCode, sawPwd = r.URL.Query().Get("file_id"), r.URL.Query().Get("share_code"), r.URL.Query().Get("receive_code")
		if r.URL.Path != "/os_windows/2.0/share/downurl" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"state":true,"data":{"url":"` + target + `"}}`))
	}))
	defer srv.Close()

	resolve := legacyShareResolver(key, dir, srv.URL)
	q := url.Values{"fid": {"123"}, "code": {"SHARE"}, "pwd": {"PWD"}}
	got, err := resolve(context.Background(), "alice", q)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got != target {
		t.Fatalf("target = %q, want %q", got, target)
	}
	if sawCookie != cookie {
		t.Fatalf("upstream cookie = %q, want decrypted binding", sawCookie)
	}
	if sawFile != "123" || sawCode != "SHARE" || sawPwd != "PWD" {
		t.Fatalf("upstream params = file:%q code:%q pwd:%q", sawFile, sawCode, sawPwd)
	}
	// Same share parameters are served from cache.
	if got, err = resolve(context.Background(), "alice", q); err != nil || got != target {
		t.Fatalf("cached resolve = %q, %v", got, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits.Load())
	}
	// A different file bypasses the cache entry.
	q2 := url.Values{"fid": {"456"}, "code": {"SHARE"}, "pwd": {"PWD"}}
	if _, err = resolve(context.Background(), "alice", q2); err != nil {
		t.Fatalf("resolve different file: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("upstream hits after different fid = %d, want 2", hits.Load())
	}
}

func TestLegacy115ShareResolverNestedAndErrors(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	dir := t.TempDir()
	if err := commitCookie(dir, key, "alice", "UID=1; CID=2; SEID=3", func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	response := atomic.Value{}
	response.Store(`{"state":true,"data":{"file_url":{"url":"https://cdn.example/nested.mkv"}}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(response.Load().(string)))
	}))
	defer srv.Close()
	resolve := legacyShareResolver(key, dir, srv.URL)
	q := url.Values{"fid": {"1"}, "code": {"S"}, "pwd": {"P"}}

	got, err := resolve(context.Background(), "alice", q)
	if err != nil || got != "https://cdn.example/nested.mkv" {
		t.Fatalf("nested resolve = %q, %v", got, err)
	}

	// Invalid file id is rejected before any upstream call.
	if _, err = resolve(context.Background(), "alice", url.Values{"fid": {"not-a-number"}, "code": {"S"}, "pwd": {"P"}}); err == nil {
		t.Fatal("invalid fid accepted")
	}
	// Missing and malformed bindings are rejected.
	if _, err = resolve(context.Background(), "bob", q); err == nil {
		t.Fatal("missing binding accepted")
	}
	if err = os.WriteFile(filepath.Join(dir, "bob.ck.enc"), []byte("not-base64"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = resolve(context.Background(), "bob", q); err == nil {
		t.Fatal("malformed binding accepted")
	}
	// Reserved identities never touch bindings.
	for _, u := range []string{"", "__ME__", "default"} {
		if _, err = resolve(context.Background(), u, q); err == nil {
			t.Fatalf("identity %q accepted", u)
		}
	}
	// Provider errors are reported as lookup failures.
	response.Store(`{"state":false,"data":{}}`)
	if _, err = resolve(context.Background(), "alice", url.Values{"fid": {"2"}, "code": {"S"}, "pwd": {"P"}}); err == nil {
		t.Fatal("state=false accepted")
	}
	response.Store(`{"state":true,"data":{}}`)
	if _, err = resolve(context.Background(), "alice", url.Values{"fid": {"3"}, "code": {"S"}, "pwd": {"P"}}); err == nil {
		t.Fatal("missing url accepted")
	}
	response.Store(`not json`)
	if _, err = resolve(context.Background(), "alice", url.Values{"fid": {"4"}, "code": {"S"}, "pwd": {"P"}}); err == nil {
		t.Fatal("invalid json accepted")
	}
}

func TestLegacy115ShareResolverCoalescesConcurrentLookups(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	dir := t.TempDir()
	if err := commitCookie(dir, key, "alice", "UID=1; CID=2; SEID=3", func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	target := "https://cdn.example/coalesce.mkv?t=1900000000"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		_, _ = w.Write([]byte(`{"state":true,"data":{"url":"` + target + `"}}`))
	}))
	defer srv.Close()
	resolve := legacyShareResolver(key, dir, srv.URL)
	q := url.Values{"fid": {"789"}, "code": {"SHARE"}, "pwd": {"PWD"}}
	type result struct {
		target string
		err    error
	}
	out := make(chan result, 2)
	go func() {
		got, err := resolve(context.Background(), "alice", q)
		out <- result{got, err}
	}()
	<-entered
	go func() {
		got, err := resolve(context.Background(), "alice", q)
		out <- result{got, err}
	}()
	time.Sleep(150 * time.Millisecond)
	close(release)
	for i := 0; i < 2; i++ {
		select {
		case r := <-out:
			if r.err != nil || r.target != target {
				t.Fatalf("resolve = %q, %v", r.target, r.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent resolve timed out")
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits.Load())
	}
}

func TestLegacy115ShareResolverRespectsURLExpiry(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	dir := t.TempDir()
	if err := commitCookie(dir, key, "alice", "UID=1; CID=2; SEID=3", func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	target := "https://cdn.example/short.mkv?t=" + strconv.FormatInt(time.Now().Add(2*time.Second).Unix(), 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"state":true,"data":{"url":"` + target + `"}}`))
	}))
	defer srv.Close()
	resolve := legacyShareResolver(key, dir, srv.URL)
	q := url.Values{"fid": {"321"}, "code": {"SHARE"}, "pwd": {"PWD"}}
	for i := 0; i < 2; i++ {
		got, err := resolve(context.Background(), "alice", q)
		if err != nil || got != target {
			t.Fatalf("resolve %d = %q, %v", i, got, err)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("upstream hits = %d, want 2 (expiring URL must not be cached)", hits.Load())
	}
}

func TestLegacyShareHTTPClientKeepsConnectionsWarm(t *testing.T) {
	tr, ok := legacyShareHTTPClient().Transport.(*http.Transport)
	if !ok {
		t.Fatal("custom transport required")
	}
	if tr.IdleConnTimeout < 5*time.Minute || tr.TLSClientConfig == nil || tr.TLSClientConfig.ClientSessionCache == nil {
		t.Fatal("keep-alive or TLS session cache not configured")
	}
}

func TestWarm115OnceTouchesEndpoint(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/" {
			t.Errorf("warm path = %q, want /", r.URL.Path)
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	warm115Once(legacyShareHTTPClient(), srv.URL)
	if hits.Load() != 1 {
		t.Fatalf("warm hits = %d, want 1", hits.Load())
	}
}

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func signedP115Query(key []byte, u, code, pwd, fid, mode string) string {
	q := url.Values{}
	if u != "" {
		q.Set("u", u)
	}
	q.Set("code", code)
	q.Set("pwd", pwd)
	q.Set("fid", fid)
	q.Set("size", "123")
	if mode != "" {
		q.Set("mode", mode)
	}
	q.Set("sig", signature(key, q))
	return "/s?" + q.Encode()
}

func TestP115RejectsInvalidRequests(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	resolved := 0
	h := newP115(key, func(context.Context, string, url.Values) (string, error) {
		resolved++
		return "https://cdn.example/file", nil
	})
	badSigURL, err := url.Parse(signedP115Query(key, "alice", "c", "p", "1", "302"))
	if err != nil {
		t.Fatal(err)
	}
	badSig := badSigURL.Query()
	badSig.Set("sig", "deadbeef")
	badSigURL.RawQuery = badSig.Encode()

	cases := []struct {
		name   string
		method string
		target string
		status int
	}{
		{"other path", "GET", "/other", 404},
		{"bad signature", "GET", badSigURL.String(), 403},
		{"tampered fid", "GET", strings.Replace(signedP115Query(key, "alice", "c", "p", "1", "302"), "fid=1", "fid=2", 1), 403},
		{"missing identity", "GET", signedP115Query(key, "", "c", "p", "1", "302"), 403},
		{"reserved identity", "GET", signedP115Query(key, "__ME__", "c", "p", "1", "302"), 403},
		{"default identity", "GET", signedP115Query(key, "default", "c", "p", "1", "302"), 403},
		{"missing fid", "GET", signedP115Query(key, "alice", "c", "p", "", "302"), 400},
		{"missing code", "GET", signedP115Query(key, "alice", "", "p", "1", "302"), 400},
		{"save mode", "GET", signedP115Query(key, "alice", "c", "p", "1", "save"), 503},
		{"own mode", "GET", signedP115Query(key, "alice", "c", "p", "1", "own"), 503},
		{"unsupported mode", "GET", signedP115Query(key, "alice", "c", "p", "1", "proxy2"), 400},
		{"unsupported method", "POST", signedP115Query(key, "alice", "c", "p", "1", "302"), 405},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.target, nil))
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d; body=%s", w.Code, tc.status, w.Body.String())
			}
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control = %q", w.Header().Get("Cache-Control"))
			}
		})
	}
	if resolved != 0 {
		t.Fatalf("resolver called %d times for rejected requests", resolved)
	}
}

func TestP115SignatureExpiry(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	resolved := 0
	h := newP115(key, func(context.Context, string, url.Values) (string, error) {
		resolved++
		return "https://cdn.example/file", nil
	})
	withExp := func(exp string) string {
		q := url.Values{}
		q.Set("u", "alice")
		q.Set("code", "c")
		q.Set("pwd", "p")
		q.Set("fid", "1")
		q.Set("size", "123")
		q.Set("mode", "302")
		if exp != "" {
			q.Set("exp", exp)
		}
		q.Set("sig", signature(key, q))
		return "/s?" + q.Encode()
	}
	future := time.Now().Add(time.Hour).Unix()
	// A valid future exp is accepted, and exp is part of the signed message.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", withExp(strconv.FormatInt(future, 10)), nil))
	if w.Code != 302 {
		t.Fatalf("valid exp rejected: %d %s", w.Code, w.Body.String())
	}
	// Tampering with exp after signing invalidates the signature.
	tampered, _ := url.Parse(withExp(strconv.FormatInt(future, 10)))
	q := tampered.Query()
	q.Set("exp", strconv.FormatInt(future+3600, 10))
	tampered.RawQuery = q.Encode()
	// Expired (beyond the 60s clock grace) and malformed exp values are rejected.
	before := resolved
	for _, tc := range []struct{ name, target string }{
		{"tampered exp", tampered.String()},
		{"expired", withExp(strconv.FormatInt(time.Now().Add(-2*time.Minute).Unix(), 10))},
		{"malformed exp", withExp("not-a-number")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", tc.target, nil))
			if w.Code != 403 {
				t.Fatalf("status = %d, want 403; body=%s", w.Code, w.Body.String())
			}
		})
	}
	if resolved != before {
		t.Fatalf("resolver called for rejected exp requests")
	}
	// Legacy signed URLs without exp remain accepted during rollout.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", withExp(""), nil))
	if w.Code != 302 {
		t.Fatalf("legacy signature rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestP115RedirectAndResolverFailures(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	location := "https://cdn.example/path/video.mkv?t=1"
	h := newP115(key, func(context.Context, string, url.Values) (string, error) {
		return location, nil
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", signedP115Query(key, "alice", "c", "p", "1", "302"), nil))
	if w.Code != 302 {
		t.Fatalf("status = %d, want 302", w.Code)
	}
	if got := w.Header().Get("Location"); got != location {
		t.Fatalf("Location = %q, want %q", got, location)
	}
	if got := w.Header().Get("Content-Length"); got != "0" {
		t.Fatalf("Content-Length = %q, want 0", got)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("unexpected redirect body: %q", w.Body.String())
	}

	for _, tc := range []struct {
		name     string
		resolver func(context.Context, string, url.Values) (string, error)
	}{
		{"lookup error", func(context.Context, string, url.Values) (string, error) {
			return "", errors.New("boom")
		}},
		{"invalid scheme", func(context.Context, string, url.Values) (string, error) {
			return "javascript:alert(1)", nil
		}},
		{"userinfo", func(context.Context, string, url.Values) (string, error) {
			return "https://user:pass" + "@cdn.example/x", nil
		}},
		{"relative", func(context.Context, string, url.Values) (string, error) {
			return "/relative", nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newP115(key, tc.resolver)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", signedP115Query(key, "alice", "c", "p", "1", "302"), nil))
			if w.Code != 502 {
				t.Fatalf("status = %d, want 502", w.Code)
			}
		})
	}
}

func TestP115ProxyMode(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	var seenRange, seenEncoding, seenUA string
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenRange, seenEncoding, seenUA = r.Header.Get("Range"), r.Header.Get("Accept-Encoding"), r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "video/x-matroska")
		w.Header().Set("Content-Range", "bytes 0-4/100")
		w.Header().Set("Set-Cookie", "secret=1")
		w.WriteHeader(206)
		if r.Method != "HEAD" {
			_, _ = w.Write([]byte("hello"))
		}
	}))
	defer cdn.Close()

	h := newP115(key, func(context.Context, string, url.Values) (string, error) {
		return cdn.URL + "/file", nil
	})
	req := httptest.NewRequest("GET", signedP115Query(key, "alice", "c", "p", "1", "proxy"), nil)
	req.Header.Set("Range", "bytes=0-4")
	req.Header.Set("User-Agent", "test-player")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 206 {
		t.Fatalf("status = %d, want 206; body=%s", w.Code, w.Body.String())
	}
	if w.Body.String() != "hello" {
		t.Fatalf("body = %q", w.Body.String())
	}
	if seenRange != "bytes=0-4" || seenEncoding != "identity" || seenUA != "test-player" {
		t.Fatalf("forwarded headers range=%q encoding=%q ua=%q", seenRange, seenEncoding, seenUA)
	}
	if w.Header().Get("Set-Cookie") != "" {
		t.Fatal("upstream Set-Cookie leaked to client")
	}
	if w.Header().Get("Content-Range") != "bytes 0-4/100" {
		t.Fatalf("Content-Range = %q", w.Header().Get("Content-Range"))
	}

	// HEAD must not copy the body.
	req = httptest.NewRequest("HEAD", signedP115Query(key, "alice", "c", "p", "1", ""), nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 206 || w.Body.Len() != 0 {
		t.Fatalf("HEAD status=%d body=%q", w.Code, w.Body.String())
	}

	// Upstream rejection must map to 502 without forwarding its response.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer bad.Close()
	h = newP115(key, func(context.Context, string, url.Values) (string, error) {
		return bad.URL + "/file", nil
	})
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", signedP115Query(key, "alice", "c", "p", "1", "proxy"), nil))
	if w.Code != 502 {
		t.Fatalf("rejected upstream status = %d, want 502", w.Code)
	}
}

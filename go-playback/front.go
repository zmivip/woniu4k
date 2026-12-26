package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var mediaURL = regexp.MustCompile(`https?://[^\s"'<>]+`)
var authToken = regexp.MustCompile(`Token="([^"]+)"`)

func tokenOf(r *http.Request) string {
	for _, k := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		if v := r.Header.Get(k); v != "" {
			return v
		}
	}
	for _, k := range []string{"X-Emby-Authorization", "Authorization"} {
		if m := authToken.FindStringSubmatch(r.Header.Get(k)); len(m) > 1 {
			return m[1]
		}
	}
	for _, k := range []string{"api_key", "ApiKey", "api-key"} {
		if v := r.URL.Query().Get(k); v != "" {
			return v
		}
	}
	return ""
}
func signature(key []byte, q url.Values) string {
	msg := strings.Join([]string{q.Get("code"), q.Get("pwd"), q.Get("fid"), q.Get("cid")}, "|")
	if u := q.Get("u"); u != "" {
		msg = u + "|" + msg
	}
	if exp := q.Get("exp"); exp != "" {
		msg += "|" + exp
	}
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return hex.EncodeToString(h.Sum(nil))[:40]
}
func newFront(upstream, public string, key []byte) http.Handler {
	return newFrontWithPlaybackTTL(upstream, public, key, 10*time.Second)
}

func newFrontWithPlaybackTTL(upstream, public string, key []byte, ttl time.Duration, resolvers ...streamResolver) http.Handler {
	target, err := url.Parse(upstream)
	if err != nil {
		panic(err)
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = &playbackTransport{base: http.DefaultTransport, ttl: ttl, entries: make(map[[32]byte]playbackEntry), pending: make(map[[32]byte]chan struct{})}
	original := proxy.Director
	proxy.Director = func(r *http.Request) { original(r); r.Host = target.Host; r.Header.Set("Accept-Encoding", "identity") }
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, e error) { http.Error(w, "upstream unavailable", 502) }
	proxy.ModifyResponse = func(resp *http.Response) error {
		if !strings.Contains(resp.Header.Get("Content-Type"), "json") {
			return nil
		}
		if resp.ContentLength > 16<<20 {
			return fmt.Errorf("response too large")
		}
		b, e := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
		closeQuietly(resp.Body)
		if e != nil {
			return e
		}
		if len(b) > 16<<20 {
			return fmt.Errorf("response too large")
		}
		hasGY := false
		for _, raw := range mediaURL.FindAll(b, -1) {
			if isGYURL(raw) {
				hasGY = true
				break
			}
		}
		if bytes.Contains(b, []byte("__ME__")) || hasGY {
			token := tokenOf(resp.Request)
			name := ""
			if token != "" {
				path := "/_identity"
				// Validate the actual token every time, including raw cache hits.
				// /Users/{id} may remain readable after token revocation.
				req, _ := http.NewRequestWithContext(resp.Request.Context(), "GET", strings.TrimRight(upstream, "/")+path, nil)
				req.Header.Set("X-Emby-Token", token)
				r, e := client.Do(req)
				if e == nil {
					var user struct {
						Id, Name string
						Policy   struct{ IsDisabled bool }
					}
					if r.StatusCode == 200 && json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&user) == nil && !user.Policy.IsDisabled && user.Id != "" {
						name = user.Name
					}
					closeQuietly(r.Body)
				}
			}

			if name == "" {
				resp.StatusCode = 403
				resp.Status = "403 Forbidden"
				b = []byte(`{"error":"member identity required"}`)
			} else {
				b = mediaURL.ReplaceAllFunc(b, func(raw []byte) []byte {
					if isGYURL(raw) {
						return rewriteGYURL(raw, name, public)
					}
					u, e := url.Parse(string(raw))
					if e != nil {
						return raw
					}
					q := u.Query()
					if q.Get("u") != "__ME__" {
						return raw
					}
					q.Set("u", name)
					q.Set("mode", "302")
					q.Set("sig", signature(key, q))
					base, _ := url.Parse(public)
					u.Scheme = base.Scheme
					u.Host = base.Host
					u.RawQuery = q.Encode()
					return []byte(u.String())
				})
			}
		}
		resp.Body = io.NopCloser(bytes.NewReader(b))
		resp.ContentLength = int64(len(b))
		resp.Header.Set("Content-Length", strconv.Itoa(len(b)))
		resp.Header.Del("ETag")
		resp.Header.Set("Cache-Control", "no-store")
		return nil
	}
	var resolve streamResolver
	if len(resolvers) > 0 {
		resolve = resolvers[0]
	}
	return clientStreamResolved(verifiedFastPlayback(proxy, client, upstream, public, key), public, resolve, func(r *http.Request) (string, error) {
		user, err := resolveFrontIdentity(client, upstream, r)
		return user.Id, err
	})
}

// playbackTransport stores only raw upstream JSON. ReverseProxy still runs
// ModifyResponse for every request, so membership and signatures are never cached.
type playbackEntry struct {
	header  http.Header
	body    []byte
	expires time.Time
}
type playbackTransport struct {
	base    http.RoundTripper
	ttl     time.Duration
	mu      sync.Mutex
	entries map[[32]byte]playbackEntry
	pending map[[32]byte]chan struct{}
}

var playbackInfoPath = regexp.MustCompile(`(?i)/items/[^/]+/playbackinfo/?$`)

func (c *playbackTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !playbackInfoPath.MatchString(r.URL.Path) || tokenOf(r) == "" || (r.Method != "GET" && r.Method != "POST") {
		return c.base.RoundTrip(r)
	}
	var body []byte
	if r.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
		if err != nil {
			return nil, err
		}
		if len(body) > 1<<20 {
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
			return c.base.RoundTrip(r)
		}
		closeQuietly(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	// Include all client parameters, body and headers: device profiles and user /
	// source selection can affect PlaybackInfo. Actual token is always explicit.
	material, _ := json.Marshal(struct {
		Token, Method, URL string
		Header             http.Header
		Body               []byte
	}{tokenOf(r), r.Method, r.URL.String(), r.Header, body})
	key := sha256.Sum256(material)
	for {
		c.mu.Lock()
		now := time.Now()
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
			}
		}
		if e, ok := c.entries[key]; ok {
			c.mu.Unlock()
			return &http.Response{StatusCode: 200, Status: "200 OK", Header: e.header.Clone(), Body: io.NopCloser(bytes.NewReader(e.body)), ContentLength: int64(len(e.body)), Request: r}, nil
		}
		if wait, ok := c.pending[key]; ok {
			c.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		c.pending[key] = make(chan struct{})
		c.mu.Unlock()
		break
	}
	defer func() { c.mu.Lock(); close(c.pending[key]); delete(c.pending, key); c.mu.Unlock() }()
	resp, err := c.base.RoundTrip(r)
	if err != nil || resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Type"), "json") {
		return resp, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil {
		closeQuietly(resp.Body)
		return nil, err
	}
	if len(raw) > 1<<20 {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
		return resp, nil
	}
	closeQuietly(resp.Body)
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	if json.Valid(raw) {
		c.mu.Lock()
		// Bound retained raw metadata to at most 16 MiB.
		total := len(raw)
		for _, v := range c.entries {
			total += len(v.body)
		}
		if total <= 16<<20 && len(c.entries) < 128 {
			c.entries[key] = playbackEntry{resp.Header.Clone(), raw, time.Now().Add(c.ttl)}
		}
		c.mu.Unlock()
	}
	return resp, nil
}

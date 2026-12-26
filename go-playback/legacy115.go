package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// legacy115CacheTTL caches resolved 115 CDN URLs across plays and viewers;
	// entries are always capped by the CDN URL's own t= expiry (minus 5s).
	legacy115CacheTTL = 60 * time.Minute
	legacy115CacheMax = 2048
	legacy115API      = "https://proapi.115.com"
)

type legacyCached struct {
	target string
	until  time.Time
}

type legacyFlightCall struct {
	done   chan struct{}
	target string
	err    error
}

type legacyFlights struct {
	mu sync.Mutex
	m  map[string]*legacyFlightCall
}

func (g *legacyFlights) join(key string) (*legacyFlightCall, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m == nil {
		g.m = make(map[string]*legacyFlightCall)
	}
	if c, ok := g.m[key]; ok {
		return c, false
	}
	c := &legacyFlightCall{done: make(chan struct{})}
	g.m[key] = c
	return c, true
}

func (g *legacyFlights) finish(key string, c *legacyFlightCall, target string, err error) {
	g.mu.Lock()
	if g.m[key] == c {
		delete(g.m, key)
	}
	g.mu.Unlock()
	c.target, c.err = target, err
	close(c.done)
}

// legacyShareHTTPClient keeps TCP/TLS connections to the 115 API warm and
// enables TLS session resumption: 115 only speaks TLS 1.2, so a full
// handshake costs two round trips from overseas hosts.
func legacyShareHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 25 * time.Second,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       5 * time.Minute,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 20 * time.Second,
			TLSClientConfig:       &tls.Config{ClientSessionCache: tls.NewLRUClientSessionCache(32)},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// warm115Once touches the 115 API to establish or keep alive the shared
// HTTP connection. Errors are ignored; the next play reconnects normally.
func warm115Once(client *http.Client, endpoint string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/", nil)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	discardBody(resp.Body, 1<<12)
	closeQuietly(resp.Body)
}

// keepLegacy115Warm keeps the shared 115 API connection warm between plays
// so the first share lookup does not pay a fresh TCP/TLS handshake.
func keepLegacy115Warm(client *http.Client, endpoint string) {
	go func() {
		for {
			warm115Once(client, endpoint)
			time.Sleep(30 * time.Second)
		}
	}()
}

func legacyShareResolver(key []byte, dir, endpoint string) shareResolver {
	return newLegacyShareResolver(key, dir, endpoint, legacyShareHTTPClient())
}

func newLegacyShareResolver(key []byte, dir, endpoint string, client *http.Client) shareResolver {
	var cache sync.Map
	var flights legacyFlights
	return func(ctx context.Context, u string, q url.Values) (string, error) {
		if !memberName.MatchString(u) || u == "default" || u == "__ME__" {
			return "", errors.New("member required")
		}
		if _, err := strconv.ParseUint(q.Get("fid"), 10, 64); err != nil {
			return "", errors.New("invalid file")
		}
		path := filepath.Join(dir, u+".ck.enc")
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 131072 {
			return "", errors.New("binding unavailable")
		}
		encrypted, err := os.ReadFile(path)
		if err != nil {
			return "", errors.New("binding unavailable")
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encrypted)))
		if err != nil || len(raw) < 9 || len(key) == 0 {
			return "", errors.New("binding invalid")
		}
		nonce, ct := raw[:8], raw[8:]
		plain := make([]byte, len(ct))
		for i := 0; i < len(ct); i += 32 {
			counter := make([]byte, 8)
			binary.BigEndian.PutUint64(counter, uint64(i/32))
			h := sha256.New()
			h.Write(key)
			h.Write(nonce)
			h.Write(counter)
			block := h.Sum(nil)
			for j := 0; j < 32 && i+j < len(ct); j++ {
				plain[i+j] = ct[i+j] ^ block[j]
			}
		}
		cookie := strings.TrimSpace(string(plain))
		if cookie == "" || strings.ContainsAny(cookie, "\r\n") {
			return "", errors.New("binding invalid")
		}
		binding := sha256.Sum256(encrypted)
		cacheKey := fmt.Sprintf("%s|%x|%s|%s|%s", u, binding, q.Get("code"), q.Get("pwd"), q.Get("fid"))
		if v, ok := cache.Load(cacheKey); ok {
			c := v.(legacyCached)
			if time.Now().Before(c.until) {
				legacy115Stats.hit()
				return c.target, nil
			}
			cache.Delete(cacheKey)
		}
		legacy115Stats.miss()
		remember := func(target string) (string, error) {
			count := 0
			cache.Range(func(k, v interface{}) bool {
				count++
				if time.Now().After(v.(legacyCached).until) {
					cache.Delete(k)
				}
				return true
			})
			if count > legacy115CacheMax {
				cache.Range(func(k, v interface{}) bool { cache.Delete(k); return true })
			}
			until := time.Now().Add(legacy115CacheTTL)
			if parsed, e := url.Parse(target); e == nil {
				if exp, e := strconv.ParseInt(parsed.Query().Get("t"), 10, 64); e == nil && time.Unix(exp, 0).Add(-5*time.Second).Before(until) {
					until = time.Unix(exp, 0).Add(-5 * time.Second)
				}
			}
			if until.After(time.Now()) {
				cache.Store(cacheKey, legacyCached{target, until})
			}
			return target, nil
		}
		call, leader := flights.join(cacheKey)
		if !leader {
			select {
			case <-call.done:
				return call.target, call.err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		start := time.Now()
		target, err := fetch115ShareURL(ctx, client, endpoint, cookie, q)
		legacy115Stats.observe(start, err == nil)
		if err == nil {
			target, err = remember(target)
		}
		flights.finish(cacheKey, call, target, err)
		return target, err
	}
}

// fetch115ShareURL performs the single upstream share/downurl call. Concurrent
// requests for the same share are coalesced by legacyShareResolver.
func fetch115ShareURL(ctx context.Context, client *http.Client, endpoint, cookie string, q url.Values) (string, error) {
	payload := url.Values{"file_id": {q.Get("fid")}, "share_code": {q.Get("code")}, "receive_code": {q.Get("pwd")}}
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(endpoint, "/")+"/os_windows/2.0/share/downurl?"+payload.Encode(), nil)
	if err != nil {
		return "", errors.New("lookup unavailable")
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("lookup unavailable")
	}
	defer closeQuietly(resp.Body)
	if resp.StatusCode != 200 {
		return "", errors.New("lookup rejected")
	}
	var result struct {
		State bool            `json:"state"`
		Data  json.RawMessage `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result) != nil || !result.State {
		return "", errors.New("lookup rejected")
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(result.Data, &data) != nil {
		return "", errors.New("file unavailable")
	}
	for _, name := range []string{"url", "file_url"} {
		var s string
		if json.Unmarshal(data[name], &s) == nil && s != "" {
			return s, nil
		}
		var nested struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(data[name], &nested) == nil && nested.URL != "" {
			return nested.URL, nil
		}
	}
	return "", errors.New("file unavailable")
}

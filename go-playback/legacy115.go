package main

import (
	"context"
	"crypto/sha256"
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

func legacyShareResolver(key []byte, dir, endpoint string) shareResolver {
	client := &http.Client{Timeout: 25 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	type cached struct {
		target string
		until  time.Time
	}
	var cache sync.Map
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
			c := v.(cached)
			if time.Now().Before(c.until) {
				return c.target, nil
			}
			cache.Delete(cacheKey)
		}
		remember := func(target string) (string, error) {
			count := 0
			cache.Range(func(k, v interface{}) bool {
				count++
				if time.Now().After(v.(cached).until) {
					cache.Delete(k)
				}
				return true
			})
			if count > 2048 {
				cache.Range(func(k, v interface{}) bool { cache.Delete(k); return true })
			}
			until := time.Now().Add(20 * time.Second)
			if parsed, e := url.Parse(target); e == nil {
				if exp, e := strconv.ParseInt(parsed.Query().Get("t"), 10, 64); e == nil && time.Unix(exp, 0).Add(-5*time.Second).Before(until) {
					until = time.Unix(exp, 0).Add(-5 * time.Second)
				}
			}
			if until.After(time.Now()) {
				cache.Store(cacheKey, cached{target, until})
			}
			return target, nil
		}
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
				return remember(s)
			}
			var nested struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(data[name], &nested) == nil && nested.URL != "" {
				return remember(nested.URL)
			}
		}
		return "", errors.New("file unavailable")
	}
}

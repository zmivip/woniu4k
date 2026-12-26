package main

import (
	"context"
	"crypto/hmac"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type shareResolver func(context.Context, string, url.Values) (string, error)

var memberName = regexp.MustCompile(`^[A-Za-z0-9_\p{Han}-]{2,20}$`)

func newP115(key []byte, resolve shareResolver) http.Handler {
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: 45 * time.Second}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path != "/s" && !strings.HasPrefix(r.URL.Path, "/s/") {
			http.NotFound(w, r)
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", 405)
			return
		}
		q := r.URL.Query()
		u := q.Get("u")
		fileID := q.Get("fid")
		if len(key) == 0 || !hmac.Equal([]byte(q.Get("sig")), []byte(signature(key, q))) {
			logPlaybackError("", u, "115", "p115", "", fileID, 403, "bad_signature")
			http.Error(w, "bad signature", 403)
			return
		}
		if exp := q.Get("exp"); exp != "" {
			ts, err := strconv.ParseInt(exp, 10, 64)
			if err != nil || time.Now().Unix() > ts+60 {
				logPlaybackError("", u, "115", "p115", "", fileID, 403, "signature_expired")
				http.Error(w, "signature expired", 403)
				return
			}
		}
		if u == "" || u == "default" || u == "__ME__" || !memberName.MatchString(u) {
			logPlaybackError("", u, "115", "p115", "", fileID, 403, "identity_required")
			http.Error(w, "member identity required", 403)
			return
		}
		if fileID == "" || q.Get("code") == "" {
			logPlaybackError("", u, "115", "p115", "", fileID, 400, "missing_share_parameters")
			http.Error(w, "missing share parameters", 400)
			return
		}
		mode := strings.ToLower(q.Get("mode"))
		if mode == "save" || mode == "own" {
			logPlaybackError("", u, "115", "p115", "", fileID, 503, "save_adapter_unavailable")
			http.Error(w, "save adapter not available", 503)
			return
		}
		if mode != "" && mode != "302" && mode != "proxy" {
			logPlaybackError("", u, "115", "p115", "", fileID, 400, "unsupported_mode")
			http.Error(w, "unsupported mode", 400)
			return
		}
		location, err := resolve(r.Context(), u, q)
		if err != nil {
			logPlaybackError("", u, "115", "p115", "", fileID, 502, "share_lookup_unavailable")
			http.Error(w, "share lookup unavailable", 502)
			return
		}
		dest, err := url.Parse(location)
		if err != nil || (dest.Scheme != "https" && dest.Scheme != "http") || dest.Host == "" || dest.User != nil {
			logPlaybackError("", u, "115", "p115", "", fileID, 502, "invalid_download_address")
			http.Error(w, "invalid download address", 502)
			return
		}
		if mode == "302" {
			w.Header().Set("Location", location)
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(302)
			return
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, location, nil)
		if err != nil {
			logPlaybackError("", u, "115", "p115", "", fileID, 502, "upstream_request_error")
			http.Error(w, "upstream unavailable", 502)
			return
		}
		for _, k := range []string{"Range", "If-Range", "User-Agent"} {
			if v := r.Header.Get(k); v != "" {
				req.Header.Set(k, v)
			}
		}
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := client.Do(req)
		if err != nil {
			logPlaybackError("", u, "115", "p115", "", fileID, 502, "upstream_unavailable")
			http.Error(w, "upstream unavailable", 502)
			return
		}
		defer closeQuietly(resp.Body)
		// Never forward upstream Set-Cookie or an unchecked redirect to the client.
		if resp.StatusCode != 200 && resp.StatusCode != 206 && resp.StatusCode != 416 {
			logPlaybackError("", u, "115", "p115", "", fileID, 502, "upstream_rejected")
			http.Error(w, "upstream rejected download", 502)
			return
		}
		for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "ETag"} {
			if v := resp.Header.Get(k); v != "" {
				w.Header().Set(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		if r.Method != "HEAD" {
			_, _ = io.Copy(w, resp.Body)
		}
	})
}

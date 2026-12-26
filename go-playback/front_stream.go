package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var streamUserID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

var clientStreamPath = regexp.MustCompile(`(?i)^/videos/([0-9]+)/stream(?:\.[a-z0-9]+)?$`)

func streamProviderForPath(path string) string {
	switch {
	case path == "/gy/s":
		return "guangya"
	case path == "/s" || strings.HasPrefix(path, "/s/"):
		return "115"
	default:
		return ""
	}
}

type streamResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (s *streamResponse) Header() http.Header { return s.header }
func (s *streamResponse) WriteHeader(n int)   { s.status = n }
func (s *streamResponse) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = 200
	}
	return s.body.Write(b)
}

// The optional resolver enables user-scoped metadata for production. The legacy
// PlaybackInfo path remains available to standalone handlers without a resolver.
func clientStream(proxy http.Handler, public string, identity ...func(*http.Request) (string, error)) http.Handler {
	return clientStreamResolved(proxy, public, nil, identity...)
}

type streamResolver func(*http.Request, *url.URL) (string, int)

// Only signed, same-origin member routes can reach the fixed local adapters.
// Never follow the returned CDN redirect or carry Emby credentials to adapters.
func localStreamResolver(public, p115, gy string) streamResolver {
	base, _ := url.Parse(public)
	client := &http.Client{Timeout: 150 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(r *http.Request, dest *url.URL) (string, int) {
		if base == nil || dest.Scheme != base.Scheme || dest.Host != base.Host || dest.User != nil || dest.Fragment != "" || dest.RawPath != "" {
			return "", 502
		}
		endpoint := ""
		switch {
		case dest.Path == "/s" || strings.HasPrefix(dest.Path, "/s/"):
			endpoint = p115
		case dest.Path == "/gy/s":
			endpoint = gy
		default:
			return "", 502
		}
		local, err := url.Parse(endpoint)
		if err != nil || local.Scheme != "http" || local.Host == "" {
			return "", 502
		}
		local.Path, local.RawQuery = dest.Path, dest.RawQuery
		// HEAD must not trigger a cloud restore; preserve the adapter's HEAD policy.
		method := r.Method
		if method != "HEAD" {
			method = "GET"
		}
		req, err := http.NewRequestWithContext(r.Context(), method, local.String(), nil)
		if err != nil {
			return "", 502
		}
		for _, h := range []string{"User-Agent", "Range", "If-Range"} {
			req.Header[h] = append([]string(nil), r.Header.Values(h)...)
		}
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := client.Do(req)
		if err != nil {
			return "", 502
		}
		defer closeQuietly(resp.Body)
		if resp.StatusCode != 302 {
			switch resp.StatusCode {
			case 400, 401, 403, 404, 409, 429, 503:
				return "", resp.StatusCode
			}
			return "", 502
		}
		target, err := url.Parse(resp.Header.Get("Location"))
		if err != nil || (target.Scheme != "https" && target.Scheme != "http") || target.Host == "" || target.User != nil || target.Fragment != "" || target.Host == base.Host || strings.ContainsAny(target.String(), "\r\n") {
			return "", 502
		}
		return target.String(), 0
	}
}

func clientStreamResolved(proxy http.Handler, public string, resolve streamResolver, identity ...func(*http.Request) (string, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.Clone(r.Context())
		u := *r.URL
		r.URL = &u
		if strings.HasPrefix(strings.ToLower(r.URL.Path), "/emby/") {
			r.URL.Path = r.URL.Path[5:]
		}
		match := clientStreamPath.FindStringSubmatch(r.URL.Path)
		if len(match) == 0 {
			proxy.ServeHTTP(w, r)
			return
		}
		itemID := match[1]
		if r.Method != "GET" && r.Method != "HEAD" {
			logPlaybackError("", "", "", "front", itemID, "", 405, "method_not_allowed")
			http.Error(w, "method not allowed", 405)
			return
		}
		if tokenOf(r) == "" {
			logPlaybackError("", "", "", "front", itemID, "", 403, "identity_required")
			http.Error(w, "member identity required", 403)
			return
		}
		q := r.URL.Query()
		source := q.Get("MediaSourceId")
		req := r.Clone(r.Context())
		ru := *r.URL
		req.URL = &ru
		req.Method = "GET"
		req.Body = nil
		req.ContentLength = 0
		req.URL.Path = "/Items/" + match[1] + "/PlaybackInfo"
		userID := ""
		if len(identity) > 0 {
			id, err := identity[0](r)
			if err != nil || !streamUserID.MatchString(id) {
				logPlaybackError("", "", "", "front", itemID, "", 403, "identity_denied")
				http.Error(w, "member identity required", 403)
				return
			}
			userID = id
			req.URL.Path = "/Users/" + id + "/Items/" + match[1]
			req.URL.RawQuery = url.Values{"Fields": {"MediaSources"}}.Encode()
		}
		req.URL.RawPath = ""
		req.Header = req.Header.Clone()
		req.Header.Set("X-Emby-Token", tokenOf(r))
		req.Header.Del("Range")
		req.Header.Del("If-Range")
		req.Header.Del("Content-Length")
		out := &streamResponse{header: make(http.Header)}
		proxy.ServeHTTP(out, req)
		if out.status != 200 {
			logPlaybackError(userID, "", "", "front", itemID, "", out.status, "playback_info_unavailable")
			http.Error(w, "playback information unavailable", out.status)
			return
		}
		var data struct {
			Id           string
			MediaSources []struct{ Id, Path string }
		}
		if json.Unmarshal(out.body.Bytes(), &data) != nil || (len(identity) > 0 && data.Id != match[1]) {
			logPlaybackError(userID, "", "", "front", itemID, "", 502, "invalid_playback_info")
			http.Error(w, "invalid playback information", 502)
			return
		}
		base, _ := url.Parse(public)
		for _, s := range data.MediaSources {
			if source != "" && s.Id != source {
				continue
			}
			dest, e := url.Parse(s.Path)
			if e == nil && dest.Scheme == base.Scheme && dest.Host == base.Host && (dest.Path == "/s" || strings.HasPrefix(dest.Path, "/s/") || dest.Path == "/gy/s") {
				location := dest.String()
				if resolve != nil {
					var status int
					location, status = resolve(r, dest)
					if status != 0 {
						logPlaybackError(userID, "", streamProviderForPath(dest.Path), "front", itemID, "", status, "stream_unavailable")
						w.Header().Set("Cache-Control", "no-store")
						http.Error(w, "member stream unavailable", status)
						return
					}
				}
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Length", "0")
				w.Header().Set("Location", location)
				w.WriteHeader(302)
				return
			}
		}
		logPlaybackError(userID, "", "", "front", itemID, "", 502, "stream_source_unavailable")
		http.Error(w, "member stream unavailable", 502)
	})
}

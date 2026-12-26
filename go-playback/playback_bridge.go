package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

// Every request checks current membership; no legacy portal.db fallback/cache.
func playbackBridgeFromEnv(provider string) (func(context.Context, string) bool, error) {
	endpoint := os.Getenv("MEMBER_AUTH_URL")
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "/internal/member/authorize" {
		return nil, errors.New("loopback MEMBER_AUTH_URL required")
	}
	key, err := os.ReadFile(os.Getenv("MEMBER_AUTH_KEY_FILE"))
	if err != nil || len(key) < 32 {
		return nil, errors.New("MEMBER_AUTH_KEY_FILE required")
	}
	client := &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, member string) bool {
		if !memberName.MatchString(member) || member == "default" || member == "__ME__" {
			return false
		}
		q := url.Values{"member": {member}, "provider": {provider}}
		req, err := http.NewRequestWithContext(ctx, "GET", endpoint+"?"+q.Encode(), nil)
		if err != nil {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+hex.EncodeToString(key))
		res, err := client.Do(req)
		if err != nil {
			return false
		}
		defer closeQuietly(res.Body)
		var data struct {
			Allowed bool `json:"allowed"`
		}
		return res.StatusCode == 200 && json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&data) == nil && data.Allowed
	}, nil
}
func bridgeMemberGate(check func(context.Context, string) bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(q["u"]) != 1 || !check(r.Context(), q.Get("u")) {
			http.Error(w, "active member required", 403)
			return
		}
		next.ServeHTTP(w, r)
	})
}

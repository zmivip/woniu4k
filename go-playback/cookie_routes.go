package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

func cookieRoutes(db *sql.DB, key []byte, dir string, cookieKey []byte, validate func(string) bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bind/cookie" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		sid, e := r.Cookie("sid")
		if e != nil {
			http.Redirect(w, r, "/login", 302)
			return
		}
		id, ok := parsePortalSession(key, sid.Value, time.Now())
		if !ok {
			http.Redirect(w, r, "/login", 302)
			return
		}
		var name, status string
		if db.QueryRowContext(r.Context(), "SELECT name,status FROM users WHERE id=?", id).Scan(&name, &status) != nil || status != "active" {
			http.Error(w, "active member required", 403)
			return
		}
		h := hmac.New(sha256.New, key)
		h.Write([]byte("cookie-bind:" + strconv.FormatInt(id, 10)))
		csrf := hex.EncodeToString(h.Sum(nil))
		if r.Method == "GET" {
			_, _ = fmt.Fprintf(w, `<!doctype html><meta charset=utf-8><title>绑定115</title><h1>输入115 Cookie</h1><form method=post><input type=hidden name=csrf value="%s"><textarea name=cookie required autocomplete=off></textarea><button>验证并绑定</button></form>`, csrf)
			return
		}
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 65536)
		if r.ParseForm() != nil {
			http.Error(w, "invalid form", 400)
			return
		}
		if !hmac.Equal([]byte(r.PostForm.Get("csrf")), []byte(csrf)) {
			http.Error(w, "页面已失效，请刷新", 403)
			return
		}
		err := commitCookie(dir, cookieKey, name, r.PostForm.Get("cookie"), func(c string) bool {
			if !validate(c) {
				return false
			}
			var current string
			return db.QueryRowContext(r.Context(), "SELECT status FROM users WHERE id=?", id).Scan(&current) == nil && current == "active"
		})
		if err != nil {
			http.Error(w, "绑定失败，原绑定未更改", 400)
			return
		}
		http.Redirect(w, r, "/dashboard?bound=115", 302)
	})
}
func validate115Cookie(cookie string) bool {
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("GET", "https://passportapi.115.com/app/1.0/web/1.0/check/sso/", nil)
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	res, e := client.Do(req)
	if e != nil {
		return false
	}
	defer closeQuietly(res.Body)
	if res.StatusCode != 200 {
		return false
	}
	var result struct {
		State bool `json:"state"`
	}
	return json.NewDecoder(io.LimitReader(res.Body, 131072)).Decode(&result) == nil && result.State
}

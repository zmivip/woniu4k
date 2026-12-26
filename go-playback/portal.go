package main

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func makePortalSession(key []byte, id int64, expires time.Time) string {
	body := []byte(fmt.Sprintf("%d|%d", id, expires.Unix()))
	h := hmac.New(sha256.New, key)
	h.Write(body)
	return hex.EncodeToString(body) + "." + hex.EncodeToString(h.Sum(nil))[:32]
}
func parsePortalSession(key []byte, token string, now time.Time) (int64, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 || len(key) == 0 {
		return 0, false
	}
	body, err := hex.DecodeString(parts[0])
	if err != nil {
		return 0, false
	}
	h := hmac.New(sha256.New, key)
	h.Write(body)
	if !hmac.Equal([]byte(parts[1]), []byte(hex.EncodeToString(h.Sum(nil))[:32])) {
		return 0, false
	}
	fields := strings.Split(string(body), "|")
	if len(fields) != 2 {
		return 0, false
	}
	id, e := strconv.ParseInt(fields[0], 10, 64)
	expiry, e2 := strconv.ParseInt(fields[1], 10, 64)
	return id, e == nil && e2 == nil && id > 0 && expiry > now.Unix()
}
func newPortal(db *sql.DB, key []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if len(key) == 0 {
			http.Error(w, "service unavailable", 503)
			return
		}
		if r.URL.Path == "/login" {
			if r.Method == "GET" {
				_, _ = fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><title>会员登录</title><form method="post"><input name="name" autocomplete="username" required><input name="pw" type="password" autocomplete="current-password" required><button>登录</button></form><h2>注册</h2><form method=post action=/register><input name=name placeholder=会员名 required><input name=pw type=password placeholder=密码 required><input name=qq placeholder=QQ><button>注册</button></form>`)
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
			var id int64
			var salt, stored, status string
			err := db.QueryRowContext(r.Context(), "SELECT id,salt,pw,status FROM users WHERE name=?", strings.TrimSpace(r.PostForm.Get("name"))).Scan(&id, &salt, &stored, &status)
			// Run the expensive hash even when the account does not exist.
			raw, e := hex.DecodeString(salt)
			if e != nil || len(raw) == 0 {
				raw = make([]byte, 8)
			}
			derived, e := pbkdf2.Key(sha256.New, r.PostForm.Get("pw"), raw, 120000, 32)
			if err != nil || e != nil || !hmac.Equal([]byte(hex.EncodeToString(derived)), []byte(stored)) {
				http.Error(w, "会员名或密码错误", 401)
				return
			}
			if status != "active" {
				http.Error(w, "账号已被停用", 403)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: makePortalSession(key, id, time.Now().Add(24*time.Hour)), Path: "/", HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode, MaxAge: 86400})
			http.Redirect(w, r, "/dashboard", 302)
			return
		}
		cookie, err := r.Cookie("sid")
		var id int64
		var valid bool
		if err == nil {
			id, valid = parsePortalSession(key, cookie.Value, time.Now())
		}
		if !valid {
			http.Redirect(w, r, "/login", 302)
			return
		}
		var name, status string
		if db.QueryRowContext(r.Context(), "SELECT name,status FROM users WHERE id=?", id).Scan(&name, &status) != nil {
			http.Redirect(w, r, "/login", 302)
			return
		}
		if status != "active" {
			http.Error(w, "账号已被停用", 403)
			return
		}
		switch r.URL.Path {
		case "/":
			http.Redirect(w, r, "/dashboard", 302)
		case "/dashboard":
			if r.Method != "GET" {
				http.Error(w, "method not allowed", 405)
				return
			}
			_, _ = fmt.Fprintf(w, "<!doctype html><meta charset=utf-8><title>会员中心</title><h1>%s</h1><p>账号正常</p><p><a href=/bind/cookie>绑定115 Cookie</a> · <a href=/admin>会员管理</a> · <a href=/logout>退出登录</a></p>", html.EscapeString(name))
		default:
			http.NotFound(w, r)
		}
	})
}

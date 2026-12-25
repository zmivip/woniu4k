package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var registrationName = regexp.MustCompile(`^[a-zA-Z0-9_\x{4e00}-\x{9fff}]{2,20}$`)

func registration(db *sql.DB, key []byte, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/register" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 65536)
		if r.ParseForm() != nil {
			http.Error(w, "invalid form", 400)
			return
		}
		name, pw := strings.TrimSpace(r.PostForm.Get("name")), r.PostForm.Get("pw")
		if !registrationName.MatchString(name) || len(pw) < 6 || len(pw) > 256 || len(r.PostForm.Get("qq")) > 64 {
			http.Error(w, "会员名或密码格式错误", 400)
			return
		}
		salt := make([]byte, 8)
		if _, e := rand.Read(salt); e != nil {
			http.Error(w, "service unavailable", 503)
			return
		}
		hash, e := pbkdf2.Key(sha256.New, pw, salt, 120000, 32)
		if e != nil {
			http.Error(w, "invalid password", 400)
			return
		}
		result, e := db.ExecContext(r.Context(), "INSERT INTO users(name,salt,pw,role,status,qq,created) VALUES(?,?,?, ?,?,?,?)", name, hex.EncodeToString(salt), hex.EncodeToString(hash), "user", "active", r.PostForm.Get("qq"), float64(time.Now().Unix()))
		if e != nil {
			http.Error(w, "会员名已存在或暂时无法注册", 409)
			return
		}
		id, _ := result.LastInsertId()
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: makePortalSession(key, id, time.Now().Add(24*time.Hour)), Path: "/", HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode, MaxAge: 86400})
		http.Redirect(w, r, "/dashboard", 302)
	})
}

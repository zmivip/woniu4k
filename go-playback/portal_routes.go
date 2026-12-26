package main

import (
	"database/sql"
	"fmt"
	"html"
	"net/http"
	"time"
)

func portalRoutes(db *sql.DB, key []byte, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin" && r.URL.Path != "/logout" {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.Method != "GET" {
			http.Error(w, "method not allowed", 405)
			return
		}
		if r.URL.Path == "/logout" {
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
			http.Redirect(w, r, "/login", 302)
			return
		}
		cookie, e := r.Cookie("sid")
		if e != nil {
			http.Redirect(w, r, "/login", 302)
			return
		}
		id, ok := parsePortalSession(key, cookie.Value, time.Now())
		if !ok {
			http.Redirect(w, r, "/login", 302)
			return
		}
		var role, status string
		if db.QueryRowContext(r.Context(), "SELECT role,status FROM users WHERE id=?", id).Scan(&role, &status) != nil || role != "admin" || status != "active" {
			http.Error(w, "administrator required", 403)
			return
		}
		rows, e := db.QueryContext(r.Context(), "SELECT id,name,status,role FROM users ORDER BY id")
		if e != nil {
			http.Error(w, "database unavailable", 503)
			return
		}
		defer closeQuietly(rows)
		_, _ = fmt.Fprint(w, "<!doctype html><meta charset=utf-8><title>会员管理</title><h1>会员管理</h1><table><tr><th>ID</th><th>会员</th><th>状态</th><th>角色</th></tr>")
		for rows.Next() {
			var uid int64
			var name, st, rl string
			if rows.Scan(&uid, &name, &st, &rl) != nil {
				return
			}
			_, _ = fmt.Fprintf(w, "<tr><td>%d</td><td>%s</td><td>%s</td><td>%s</td></tr>", uid, html.EscapeString(name), html.EscapeString(st), html.EscapeString(rl))
		}
		_, _ = fmt.Fprint(w, "</table>")
	})
}

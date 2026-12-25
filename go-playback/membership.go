package main

import (
	"database/sql"
	"net/http"
)

func memberGate(db *sql.DB, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var status string
		name := r.URL.Query().Get("u")
		if name == "" || db.QueryRowContext(r.Context(), "SELECT status FROM users WHERE name=?", name).Scan(&status) != nil || status != "active" {
			http.Error(w, "active member required", 403)
			return
		}
		next.ServeHTTP(w, r)
	})
}
